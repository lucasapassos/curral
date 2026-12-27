package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

const (
	compareBatchRows = 4096
	compareReadSize  = 64 << 10
	compareTimeout   = 30 * time.Second
	compareMinCap    = 32 << 20
)

var compareSchema = arrow.NewSchema([]arrow.Field{
	{Name: "id", Type: arrow.PrimitiveTypes.Int64},
	{Name: "score", Type: arrow.PrimitiveTypes.Float64},
	{Name: "label", Type: arrow.BinaryTypes.String},
	{Name: "active", Type: arrow.FixedWidthTypes.Boolean},
}, nil)

type compareRow struct {
	ID     int64   `json:"id"`
	Score  float64 `json:"score"`
	Label  string  `json:"label"`
	Active bool    `json:"active"`
}

func syntheticCompareRow(index int) compareRow {
	value := uint64(index+1) * 0x9e3779b97f4a7c15
	return compareRow{
		ID:     int64(index + 1),
		Score:  float64(int64(value>>41)-(1<<22)) / 8,
		Label:  fmt.Sprintf("region-%02d/%016x", index%13, value),
		Active: value&8 != 0,
	}
}

func makeComparePayload(tb testing.TB, format string, rows int) []byte {
	tb.Helper()
	var payload bytes.Buffer
	switch format {
	case "arrow":
		builder := array.NewRecordBuilder(memory.DefaultAllocator, compareSchema)
		defer builder.Release()
		writer := ipc.NewWriter(&payload, ipc.WithSchema(compareSchema))
		for start := 0; start < rows; start += compareBatchRows {
			count := min(compareBatchRows, rows-start)
			builder.Reserve(count)
			ids := builder.Field(0).(*array.Int64Builder)
			scores := builder.Field(1).(*array.Float64Builder)
			labels := builder.Field(2).(*array.StringBuilder)
			active := builder.Field(3).(*array.BooleanBuilder)
			for i := start; i < start+count; i++ {
				row := syntheticCompareRow(i)
				ids.Append(row.ID)
				scores.Append(row.Score)
				labels.Append(row.Label)
				active.Append(row.Active)
			}
			batch := builder.NewRecordBatch()
			err := writer.Write(batch)
			batch.Release()
			if err != nil {
				tb.Fatalf("write Arrow batch: %v", err)
			}
		}
		if err := writer.Close(); err != nil {
			tb.Fatalf("finish Arrow stream: %v", err)
		}
	case "ndjson":
		encoder := json.NewEncoder(&payload)
		for i := range rows {
			if err := encoder.Encode(syntheticCompareRow(i)); err != nil {
				tb.Fatalf("write NDJSON row: %v", err)
			}
		}
	default:
		tb.Fatalf("unknown comparison format %q", format)
	}
	return payload.Bytes()
}

func verifyCompareRows(t *testing.T, format string, payload []byte, wantRows int) {
	t.Helper()
	rows := 0
	checkRow := func(row compareRow) {
		if want := syntheticCompareRow(rows); row != want {
			t.Fatalf("row %d = %+v, want %+v", rows, row, want)
		}
		rows++
	}
	switch format {
	case "arrow":
		input := bytes.NewReader(payload)
		reader, err := ipc.NewReader(input)
		if err != nil {
			t.Fatalf("open Arrow IPC: %v", err)
		}
		defer reader.Release()
		if !compareSchema.Equal(reader.Schema()) {
			t.Fatalf("Arrow schema = %v, want %v", reader.Schema(), compareSchema)
		}
		for reader.Next() {
			batch := reader.RecordBatch()
			if want := min(compareBatchRows, wantRows-rows); batch.NumRows() != int64(want) || want <= 0 {
				t.Fatalf("Arrow batch at row %d has %d rows, want %d", rows, batch.NumRows(), want)
			}
			for _, col := range batch.Columns() {
				if col.NullN() != 0 {
					t.Fatal("unexpected null in Arrow batch")
				}
			}
			ids := batch.Column(0).(*array.Int64)
			scores := batch.Column(1).(*array.Float64)
			labels := batch.Column(2).(*array.String)
			active := batch.Column(3).(*array.Boolean)
			for i := range int(batch.NumRows()) {
				checkRow(compareRow{ids.Value(i), scores.Value(i), labels.Value(i), active.Value(i)})
			}
		}
		if err := reader.Err(); err != nil {
			t.Fatalf("read Arrow IPC: %v", err)
		}
		if input.Len() != 0 {
			t.Fatalf("Arrow IPC has %d trailing bytes", input.Len())
		}
	case "ndjson":
		if len(payload) == 0 || payload[len(payload)-1] != '\n' {
			t.Fatal("NDJSON is missing its final newline")
		}
		lines := bufio.NewScanner(bytes.NewReader(payload))
		for lines.Scan() {
			var row compareRow
			if err := json.Unmarshal(lines.Bytes(), &row); err != nil {
				t.Fatalf("decode NDJSON row %d: %v", rows, err)
			}
			checkRow(row)
		}
		if err := lines.Err(); err != nil {
			t.Fatalf("read NDJSON: %v", err)
		}
	}
	if rows != wantRows {
		t.Fatalf("decoded %d rows, want %d", rows, wantRows)
	}
}

func openCompareLab(tb testing.TB, protocol string, payload []byte) *Lab {
	tb.Helper()
	lab, err := Start(protocol, payload)
	if err != nil {
		tb.Fatalf("start %s lab: %v", protocol, err)
	}
	tb.Cleanup(lab.Close)
	return lab
}

func TestCompareTransportParity(t *testing.T) {
	const rows = 2*compareBatchRows + 1
	for _, format := range []string{"arrow", "ndjson"} {
		t.Run(format, func(t *testing.T) {
			payload := makeComparePayload(t, format, rows)
			digest := sha256.Sum256(payload)
			for _, protocol := range []string{"http", "grpc"} {
				t.Run(protocol, func(t *testing.T) {
					lab := openCompareLab(t, protocol, payload)
					ctx, cancel := context.WithTimeout(t.Context(), compareTimeout)
					defer cancel()
					stream, err := lab.Open(ctx, false)
					if err != nil {
						t.Fatal(err)
					}
					defer stream.Close()
					received, err := io.ReadAll(io.LimitReader(stream, int64(len(payload))+1))
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(received, payload) || sha256.Sum256(received) != digest {
						t.Fatalf("received %d bytes, want %d with SHA-256 %x", len(received), len(payload), digest)
					}
					verifyCompareRows(t, format, received, rows)
				})
			}
		})
	}
}

func TestCompareTransportTermination(t *testing.T) {
	payload := make([]byte, compareMinCap)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	digest := sha256.Sum256(payload)
	for _, protocol := range []string{"http", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			lab := openCompareLab(t, protocol, payload)
			t.Run("shared-limit-slow-reader", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), compareTimeout)
				defer cancel()
				result, err := readCompareStream(ctx, lab, len(payload), make([]byte, compareReadSize), time.Millisecond)
				if err != nil {
					t.Fatal(err)
				}
				if result.digest != digest {
					t.Fatalf("slow reader SHA-256 = %x, want %x", result.digest, digest)
				}
			})
			t.Run("cancel", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), compareTimeout)
				defer cancel()
				stream, err := lab.Open(ctx, false)
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				first := make([]byte, compareReadSize)
				if _, err := io.ReadFull(stream, first); err != nil {
					t.Fatalf("read before cancel: %v", err)
				}
				if !bytes.Equal(first, payload[:len(first)]) {
					t.Fatal("invalid payload prefix before cancel")
				}
				cancel()
				n, err := io.Copy(io.Discard, io.LimitReader(stream, int64(len(payload))))
				if n+int64(len(first)) >= int64(len(payload)) || !errors.Is(err, context.Canceled) {
					t.Fatalf("after cancel read %d more bytes and got %v, want a canceled partial stream", n, err)
				}
			})
			t.Run("truncate", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), compareTimeout)
				defer cancel()
				stream, err := lab.Open(ctx, true)
				if err != nil {
					t.Fatalf("open stream for a midstream failure: %v", err)
				}
				defer stream.Close()
				partial, err := io.ReadAll(io.LimitReader(stream, int64(len(payload))))
				if err == nil || ctx.Err() != nil || len(partial) == 0 || len(partial) >= len(payload) ||
					!bytes.Equal(partial, payload[:len(partial)]) {
					t.Fatalf("truncated stream read %d of %d bytes with error %v and context %v", len(partial), len(payload), err, ctx.Err())
				}
			})
		})
	}
}

type compareTransfer struct {
	firstByte time.Duration
	lastByte  time.Duration
	complete  time.Duration
	digest    [sha256.Size]byte
}

// Pacing is per application byte window, independent of transport frame size.
func readCompareStream(ctx context.Context, lab *Lab, wantBytes int, buffer []byte, pause time.Duration) (compareTransfer, error) {
	var result compareTransfer
	hash := sha256.New()
	start := time.Now()
	stream, err := lab.Open(ctx, false)
	if err != nil {
		return result, err
	}
	defer stream.Close()
	total := 0
	for {
		n, err := stream.Read(buffer[:len(buffer)-total%len(buffer)])
		if n > 0 {
			result.lastByte = time.Since(start)
			if total == 0 {
				result.firstByte = result.lastByte
			}
			total += n
			if total > wantBytes {
				return result, fmt.Errorf("received more than %d payload bytes", wantBytes)
			}
			_, _ = hash.Write(buffer[:n])
		}
		if err == io.EOF {
			result.complete = time.Since(start)
			break
		}
		if err != nil {
			return result, err
		}
		if pause > 0 && n > 0 && total%len(buffer) == 0 && total < wantBytes {
			time.Sleep(pause)
		}
	}
	if total != wantBytes {
		return result, fmt.Errorf("received %d payload bytes, want %d", total, wantBytes)
	}
	hash.Sum(result.digest[:0])
	return result, nil
}
