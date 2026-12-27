package server

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/bitutil"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// IPC and Flight serialize physical buffers, including unspecified NULL values.
// Keep the reader's memory immutable. The callback may retain the result
// (Flight does), otherwise the temporary buffers live for just one batch.
func emitArrowBatch(rec arrow.RecordBatch, rows int64, fn func(arrow.RecordBatch) error) error {
	cols := make([]arrow.Array, rec.NumCols())
	for i, col := range rec.Columns() {
		if int64(col.Len()) != rows {
			col = array.NewSlice(col, 0, rows)
			defer col.Release()
		}
		clean, err := arrowOutputColumn(col, nil)
		if err != nil {
			return err
		}
		defer clean.Release()
		cols[i] = clean
	}
	var meta arrow.Metadata
	if m, ok := rec.(arrow.RecordBatchWithMetadata); ok {
		meta = m.Metadata()
	}
	out := array.NewRecordBatchWithMetadata(rec.Schema(), cols, rows, meta)
	defer out.Release()
	return fn(out)
}

// hidden marks values masked by an enclosing NULL, independently of the
// child's own validity. The original validity and field nullability survive.
// This targets fixed-width slots in DuckDB's Arrow layouts. It does not
// redact variable-length payloads or prune unreferenced dictionary entries.
func arrowOutputColumn(a arrow.Array, hidden []bool) (arrow.Array, error) {
	switch v := a.(type) {
	case array.ExtensionArray:
		storage, err := arrowOutputColumn(v.Storage(), hidden)
		if err != nil {
			return nil, err
		}
		defer storage.Release()
		return array.NewExtensionArrayWithStorage(a.DataType().(arrow.ExtensionType), storage), nil
	case *array.Dictionary:
		indices, err := arrowOutputColumn(v.Indices(), hidden)
		if err != nil {
			return nil, err
		}
		defer indices.Release()
		dict, err := arrowOutputColumn(v.Dictionary(), nil)
		if err != nil {
			return nil, err
		}
		defer dict.Release()
		return array.NewDictionaryArray(a.DataType(), indices, dict), nil
	}
	d := a.Data()
	n := a.Len()
	if fixed, ok := a.DataType().(arrow.FixedWidthDataType); ok {
		// The IPC encoder may send the next row as alignment padding even
		// on a zero-offset prefix slice. Only reuse exact, fully valid buffers.
		if hidden == nil && d.NullN() == 0 && d.Offset() == 0 && fixed.BitWidth() != 1 && d.Buffers()[1] != nil && d.Buffers()[1].Len() == n*fixed.Bytes() {
			a.Retain()
			return a, nil
		}
		// Concatenate materializes just the logical slice, rebasing both
		// bitmaps and copying bytes without decoding decimals, NaNs, etc.
		out, err := array.Concatenate([]arrow.Array{a}, memory.DefaultAllocator)
		if err != nil {
			return nil, err
		}
		bufs := out.Data().Buffers()
		values := bufs[1].Bytes()
		if bufs[0] != nil {
			clearArrowTail(bufs[0].Bytes(), n)
		}
		if fixed.BitWidth() == 1 {
			clearArrowTail(values, n)
		}
		if hidden != nil || d.NullN() != 0 {
			for i := range n {
				if a.IsNull(i) || hidden != nil && hidden[i] {
					if fixed.BitWidth() == 1 {
						bitutil.ClearBit(values, i)
					} else {
						width := fixed.Bytes()
						clear(values[i*width : (i+1)*width])
					}
				}
			}
		}
		return out, nil
	}
	if len(d.Children()) == 0 {
		a.Retain()
		return a, nil
	}

	// Rebase nested slices before descending, so hidden child ranges and
	// padding are computed against exactly the rows that will be serialized.
	bufs := []*memory.Buffer{nil}
	if bits := a.NullBitmapBytes(); len(bits) > 0 && n > 0 {
		valid := make([]byte, (n+7)/8)
		bitutil.CopyBitmap(bits, d.Offset(), n, valid, 0)
		clearArrowTail(valid, n)
		bufs[0] = memory.NewBufferBytes(valid)
	}
	children := make([]arrow.ArrayData, len(d.Children()))
	masked := func(i int) bool { return a.IsNull(i) || hidden != nil && hidden[i] }
	switch v := a.(type) {
	case *array.Struct, *array.SparseUnion:
		fields := v.(interface{ Field(int) arrow.Array })
		union, _ := a.(*array.SparseUnion)
		if union != nil {
			codes := memory.SliceBuffer(d.Buffers()[1], d.Offset(), n)
			defer codes.Release()
			bufs = append(bufs, codes)
		}
		for k := range children {
			var mask []bool
			if hidden != nil || d.NullN() != 0 || union != nil {
				mask = make([]bool, n)
				for i := range n {
					mask[i] = masked(i) || union != nil && union.ChildID(i) != k
				}
			}
			child, err := arrowOutputColumn(fields.Field(k), mask)
			if err != nil {
				return nil, err
			}
			defer child.Release()
			children[k] = child.Data()
		}
	case *array.List, *array.LargeList, *array.Map, *array.FixedSizeList:
		list := v.(array.ListLike)
		var start, end int64
		if n > 0 {
			start, _ = list.ValueOffsets(0)
			_, end = list.ValueOffsets(n - 1)
		}
		var mask []bool
		if hidden != nil || d.NullN() != 0 {
			mask = make([]bool, end-start)
		}
		var small []int32
		var large []int64
		switch a.DataType().ID() {
		case arrow.LIST, arrow.MAP:
			small = make([]int32, n+1)
			bufs = append(bufs, memory.NewBufferBytes(arrow.Int32Traits.CastToBytes(small)))
		case arrow.LARGE_LIST:
			large = make([]int64, n+1)
			bufs = append(bufs, memory.NewBufferBytes(arrow.Int64Traits.CastToBytes(large)))
		}
		for i := range n {
			lo, hi := list.ValueOffsets(i)
			if small != nil {
				small[i+1] = int32(hi - start)
			}
			if large != nil {
				large[i+1] = hi - start
			}
			if mask != nil && masked(i) {
				for j := lo; j < hi; j++ {
					mask[j-start] = true
				}
			}
		}
		values := array.NewSlice(list.ListValues(), start, end)
		defer values.Release()
		child, err := arrowOutputColumn(values, mask)
		if err != nil {
			return nil, err
		}
		defer child.Release()
		children[0] = child.Data()
	default:
		// Dense unions, list views and run-end encodings can share values
		// between rows. Never modify or pass through an unhandled child layout.
		return nil, fmt.Errorf("unsupported nested Arrow output type %s", a.DataType().Name())
	}
	data := array.NewData(a.DataType(), n, bufs, children, d.NullN(), 0)
	defer data.Release()
	return array.MakeFromData(data), nil
}

func clearArrowTail(bits []byte, n int) {
	if rem := n % 8; rem != 0 {
		bits[n/8] &= (1 << rem) - 1
	}
}
