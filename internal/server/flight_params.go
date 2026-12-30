package server

import (
	"errors"
	"io"
	"unsafe"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var errFlightParameterBytes = status.Error(codes.ResourceExhausted, "Flight SQL parameter byte limit exceeded")

type flightRPC struct {
	flight.FlightServer
	sql *flightServer
}

func (f *flightRPC) DoPut(stream flight.FlightService_DoPutServer) error {
	maxBytes := f.sql.limits.ParameterBytes
	input := &flightPutStream{FlightService_DoPutServer: stream, remaining: maxBytes, ipcBudget: maxBytes, first: true}
	mem := &flightPutAllocator{Allocator: memory.DefaultAllocator, remaining: maxBytes}
	err := flightsql.NewFlightServerWithAllocator(f.sql, mem).DoPut(input)
	// Arrow's IPC reader can wrap errors from Recv and the allocator.
	if mem.exhausted || input.exhausted {
		return errFlightParameterBytes
	}
	return err
}

type flightPutStream struct {
	flight.FlightService_DoPutServer
	remaining int64
	ipcBudget int64
	first     bool
	exhausted bool
}

func (s *flightPutStream) Recv() (*flight.FlightData, error) {
	data, err := s.FlightService_DoPutServer.Recv()
	if err != nil {
		return nil, err
	}
	// Include the gRPC envelope so even empty protobuf messages use budget.
	s.remaining -= int64(proto.Size(data)) + 5
	if s.remaining < 0 {
		s.exhausted = true
		return nil, errFlightParameterBytes
	}
	if s.first {
		s.first = false
		if data.GetFlightDescriptor() == nil {
			return nil, status.Error(codes.InvalidArgument, "missing Flight SQL command descriptor")
		}
	}
	if len(data.DataHeader) != 0 {
		if err := validateParameterIPC(data.DataHeader, len(data.DataBody), &s.ipcBudget); err != nil {
			s.exhausted = errors.Is(err, errFlightParameterBytes)
			return nil, err
		}
	}
	return data, nil
}

// Arrow's allocator is also used for decompressed buffers. Charge allocations
// up front, independently of how small the compressed data was on the wire.
type flightPutAllocator struct {
	memory.Allocator
	remaining int64
	exhausted bool
}

func (a *flightPutAllocator) charge(size int) {
	if size < 0 || int64(size) > a.remaining {
		a.exhausted = true
		panic(errFlightParameterBytes) // recovered by Arrow's IPC reader
	}
	a.remaining -= int64(size)
}

func (a *flightPutAllocator) Allocate(size int) []byte {
	a.charge(size)
	return a.Allocator.Allocate(size)
}

func (a *flightPutAllocator) Reallocate(size int, b []byte) []byte {
	a.charge(size)
	return a.Allocator.Reallocate(size, b)
}

// readParams reads one set per row, validating the entire batch before any
// bound value is accessed. Finish reading before any update can take effect.
func readParams(rdr flight.MessageReader, maxSets int, remaining int64, query bool) ([][]flightParam, error) {
	const rowBytes = int64(unsafe.Sizeof([]flightParam{}))
	const cellBytes = int64(unsafe.Sizeof(flightParam{}))
	var sets [][]flightParam
	for rdr.Next() {
		rec := rdr.RecordBatch()
		rows, cols := rec.NumRows(), rec.NumCols()
		if rows < 0 {
			return nil, status.Error(codes.InvalidArgument, "invalid parameter row count")
		}
		if rows > int64(maxSets-len(sets)) {
			if query {
				return nil, status.Error(codes.InvalidArgument, "a query takes a single set of parameters")
			}
			return nil, status.Error(codes.ResourceExhausted, "Flight SQL parameter set limit exceeded")
		}
		if cols > (remaining-rowBytes)/cellBytes && rows > 0 {
			return nil, errFlightParameterBytes
		}
		rowSize := rowBytes + cellBytes*cols
		if rows > remaining/rowSize {
			return nil, errFlightParameterBytes
		}
		remaining -= rows * rowSize
		for i, col := range rec.Columns() {
			if int64(col.Len()) != rows || !arrow.TypeEqual(col.DataType(), rec.Schema().Field(i).Type) {
				return nil, status.Errorf(codes.InvalidArgument, "parameter column %d does not match its batch", i+1)
			}
			if err := validateParamType(col.DataType()); err != nil {
				return nil, err
			}
			if err := array.ValidateFull(col); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid parameter column %d: %v", i+1, err)
			}
		}
		for row := range int(rows) {
			set := make([]flightParam, cols)
			for i, col := range rec.Columns() {
				// Variable-width values may alias the same bytes (e.g. via a
				// dictionary). Check their size before converting every cell.
				if n := paramValueBytes(col, row); n > remaining {
					return nil, errFlightParameterBytes
				}
				set[i] = paramOf(col, row)
				remaining -= int64(len(set[i].Value))
				if remaining < 0 {
					return nil, errFlightParameterBytes
				}
			}
			sets = append(sets, set)
		}
	}
	if err := rdr.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, status.Errorf(codes.InvalidArgument, "reading parameters: %v", err)
	}
	return sets, nil
}

func validateParamType(typ arrow.DataType) error {
	if dict, ok := typ.(*arrow.DictionaryType); ok {
		typ = dict.ValueType
	}
	switch typ.ID() {
	case arrow.NULL, arrow.BOOL, arrow.INT8, arrow.UINT8, arrow.INT16, arrow.UINT16,
		arrow.INT32, arrow.UINT32, arrow.INT64, arrow.UINT64, arrow.FLOAT16, arrow.FLOAT32,
		arrow.FLOAT64, arrow.STRING, arrow.LARGE_STRING, arrow.STRING_VIEW, arrow.BINARY,
		arrow.LARGE_BINARY, arrow.BINARY_VIEW, arrow.FIXED_SIZE_BINARY, arrow.DATE32,
		arrow.DATE64, arrow.TIMESTAMP, arrow.TIME32, arrow.TIME64, arrow.DURATION,
		arrow.INTERVAL_MONTHS, arrow.INTERVAL_DAY_TIME, arrow.INTERVAL_MONTH_DAY_NANO:
		return nil
	case arrow.DECIMAL32, arrow.DECIMAL64, arrow.DECIMAL128, arrow.DECIMAL256:
		d := typ.(arrow.DecimalType)
		var maxDigits int32
		switch d.BitWidth() {
		case 32:
			maxDigits = 9
		case 64:
			maxDigits = 18
		case 128:
			maxDigits = 38
		case 256:
			maxDigits = 76
		}
		if d.GetPrecision() > 0 && d.GetPrecision() <= maxDigits &&
			d.GetScale() >= -maxDigits && d.GetScale() <= maxDigits {
			return nil
		}
		return status.Error(codes.InvalidArgument, "invalid Arrow decimal parameter precision or scale")
	}
	return status.Error(codes.InvalidArgument, "unsupported Arrow parameter type")
}

func paramValueBytes(col arrow.Array, row int) int64 {
	if col.IsNull(row) {
		return 0
	}
	switch a := col.(type) {
	case *array.Dictionary:
		return paramValueBytes(a.Dictionary(), a.GetValueIndex(row))
	case array.StringLike:
		return int64(a.ValueLen(row))
	case array.BinaryLike:
		return ((int64(a.ValueLen(row)) + 2) / 3) * 4
	case *array.FixedSizeBinary:
		return ((int64(len(a.Value(row))) + 2) / 3) * 4
	}
	return 0
}
