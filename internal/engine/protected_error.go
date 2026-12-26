package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"

	"github.com/apache/arrow-go/v18/arrow/array"
)

// ProtectedQueryError is a DuckDB failure affecting a protected request.
// It deliberately stores no driver error or SQL text.
type ProtectedQueryError struct {
	class string
}

func (*ProtectedQueryError) Error() string { return "protected query failed" }

// SafeClass identifies the engine phase for operational and audit logs.
func (e *ProtectedQueryError) SafeClass() string { return e.class }

func safeProtectedError(ctx context.Context, class string, err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, signal := range []error{context.Canceled, context.DeadlineExceeded, ErrMaxRows, ErrBusy, ErrForbidden, ErrArrowUnavailable} {
		if errors.Is(err, signal) {
			return signal
		}
	}
	return &ProtectedQueryError{class: class}
}

func bindQueryError(ctx context.Context, protect *map[string]Protection, err error) error {
	if protect != nil && len(*protect) > 0 {
		return safeProtectedError(ctx, "bind", err)
	}
	return err
}

// Protect the reader itself because encoders can publish its error before
// control returns to Query.
type protectedRows struct {
	Rows
	ctx context.Context
}

func (r protectedRows) Next(dest []driver.Value) error {
	return safeProtectedError(r.ctx, "read", r.Rows.Next(dest))
}

type protectedRecords struct {
	array.RecordReader
	ctx context.Context
}

func (r protectedRecords) Err() error {
	return safeProtectedError(r.ctx, "read", r.RecordReader.Err())
}

// ExecutionContext keeps the deadline visible to a sink that streams, as
// executionRecordReader does for unprotected results.
func (r protectedRecords) ExecutionContext() context.Context { return r.ctx }
