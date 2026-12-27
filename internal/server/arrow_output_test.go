package server

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/lucasapassos/curral/internal/engine"
)

// Construct physical NULL slots deliberately. Builders can zero them and
// accidentally make an unsanitized writer look correct.
func dirtyArrowArray(t *testing.T, typ arrow.DataType, n int, valid, values []byte) arrow.Array {
	t.Helper()
	d := array.NewData(typ, n, []*memory.Buffer{memory.NewBufferBytes(valid), memory.NewBufferBytes(values)}, nil, array.UnknownNullCount, 0)
	defer d.Release()
	a := array.MakeFromData(d)
	t.Cleanup(a.Release)
	return a
}

func TestArrowOutputPhysicalNullsAndPadding(t *testing.T) {
	ints := []int32{101, 11, 0x12345678, 33, 0x34567812}
	bits := []byte{0xff}
	valid := []byte{0xfb} // row two is NULL and unused tail bits are dirty
	i := dirtyArrowArray(t, arrow.PrimitiveTypes.Int32, 5, valid, arrow.Int32Traits.CastToBytes(ints))
	b := dirtyArrowArray(t, arrow.FixedWidthTypes.Boolean, 5, valid, bits)
	meta := arrow.NewMetadata([]string{"tag"}, []string{"sample"})
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "number", Type: i.DataType(), Nullable: true}, {Name: "flag", Type: b.DataType(), Nullable: true},
	}, &meta)
	rec := array.NewRecordBatchWithMetadata(schema, []arrow.Array{i, b}, 5, meta)
	defer rec.Release()
	part := rec.NewSlice(1, 5)
	defer part.Release()
	reader := func() array.RecordReader {
		rr, err := array.NewRecordReader(schema, []arrow.RecordBatch{part})
		if err != nil {
			t.Fatal(err)
		}
		return rr
	}
	check := func(got arrow.RecordBatch) {
		t.Helper()
		if got.NumRows() != 3 || !got.Schema().Equal(schema) || !got.Schema().Metadata().Equal(meta) {
			t.Fatalf("unexpected schema or size: %v", got)
		}
		numbers := got.Column(0).(*array.Int32)
		flags := got.Column(1).(*array.Boolean)
		if !slices.Equal(numbers.Int32Values(), []int32{11, 0, 33}) || !numbers.IsNull(1) || numbers.NullN() != 1 {
			t.Fatalf("physical integers: %v, validity %08b", numbers.Int32Values(), numbers.NullBitmapBytes())
		}
		if !flags.Value(0) || flags.Value(1) || !flags.IsNull(1) || !flags.Value(2) || flags.NullN() != 1 {
			t.Fatal("boolean values or validity changed")
		}
		for _, buf := range [][]byte{numbers.NullBitmapBytes(), flags.NullBitmapBytes(), flags.Data().Buffers()[1].Bytes()} {
			if buf[0] != 0b101 || !bytes.Equal(buf[1:], make([]byte, len(buf)-1)) {
				t.Fatalf("dirty bitmap %08b", buf)
			}
		}
		raw := numbers.Data().Buffers()[1].Bytes()
		if len(raw) < 12 || !bytes.Equal(raw[12:], make([]byte, len(raw)-12)) {
			t.Fatalf("sliced row leaked into padding: %x", raw)
		}
	}
	// Flight retains the batch for a later consumer.
	var held arrow.RecordBatch
	rr := reader()
	n, err := eachRecord(rr, 3, func(batch arrow.RecordBatch) error {
		batch.Retain()
		held = batch
		return nil
	})
	rr.Release()
	if n != 3 || !errors.Is(err, engine.ErrMaxRows) || held == nil {
		t.Fatal(n, err)
	}
	defer held.Release()
	check(held)
	if !held.(arrow.RecordBatchWithMetadata).Metadata().Equal(meta) {
		t.Fatal("custom metadata lost")
	}
	var wire bytes.Buffer
	rr = reader()
	n, err = writeIPC(&wire, rr, 3)
	rr.Release()
	if n != 3 || !errors.Is(err, engine.ErrMaxRows) {
		t.Fatal(n, err)
	}
	decoded, err := ipc.NewReader(&wire)
	if err != nil {
		t.Fatal(err)
	}
	defer decoded.Release()
	if !decoded.Next() {
		t.Fatal(decoded.Err())
	}
	check(decoded.RecordBatch())
	if decoded.Next() || decoded.Err() != nil {
		t.Fatal("invalid IPC termination", decoded.Err())
	}
	if ints[2] != 0x12345678 || ints[4] != 0x34567812 || bits[0] != 0xff || valid[0] != 0xfb {
		t.Fatal("reader-owned storage mutated")
	}
}

func TestArrowOutputNestedNulls(t *testing.T) {
	values := []int32{9, 11, 22, 33, 44, 55, 66, 77}
	child := dirtyArrowArray(t, arrow.PrimitiveTypes.Int32, 8, []byte{0xfd}, arrow.Int32Traits.CastToBytes(values))
	offsets := []int32{0, 1, 3, 5, 6, 8}
	data := array.NewData(arrow.ListOf(child.DataType()), 5, []*memory.Buffer{
		memory.NewBufferBytes([]byte{0xfb}), memory.NewBufferBytes(arrow.Int32Traits.CastToBytes(offsets)),
	}, []arrow.ArrayData{child.Data()}, 1, 0)
	defer data.Release()
	lists := array.NewListData(data)
	defer lists.Release()
	parent, err := array.NewStructArrayWithNulls([]arrow.Array{lists}, []string{"items"}, memory.NewBufferBytes([]byte{0xf7}), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Release()
	part := array.NewSlice(parent, 1, 4)
	defer part.Release()
	clean, err := arrowOutputColumn(part, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clean.Release()
	got := clean.(*array.Struct).Field(0).(*array.List)
	numbers := got.ListValues().(*array.Int32)
	// Child NULL, valid child, two hidden by a NULL list, one by a NULL struct.
	if !slices.Equal(numbers.Int32Values(), []int32{0, 22, 0, 0, 0}) ||
		!numbers.IsNull(0) || !got.IsNull(1) || !clean.IsNull(2) || !slices.Equal(got.Offsets(), []int32{0, 2, 4, 5}) {
		t.Fatalf("nested result %v, physical values %v, offsets %v", clean, numbers.Int32Values(), got.Offsets())
	}
	if !slices.Equal(values, []int32{9, 11, 22, 33, 44, 55, 66, 77}) {
		t.Fatal("input child changed")
	}
}

func TestArrowOutputFixedBinaryAndZeroOffsetCut(t *testing.T) {
	raw := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	a := dirtyArrowArray(t, &arrow.FixedSizeBinaryType{ByteWidth: 3}, 4, []byte{0xfd}, raw)
	for _, n := range []int64{1, 2} {
		part := array.NewSlice(a, 0, n)
		clean, err := arrowOutputColumn(part, nil)
		part.Release()
		if err != nil {
			t.Fatal(err)
		}
		got := clean.Data().Buffers()[1].Bytes()
		if !bytes.Equal(got, []byte{1, 2, 3, 0, 0, 0}[:3*n]) {
			t.Errorf("cut %d: %x", n, got)
		}
		clean.Release()
	}
	if raw[3] != 4 {
		t.Fatal("input binary changed")
	}
}
