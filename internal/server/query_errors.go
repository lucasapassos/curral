package server

import (
	"context"
	"errors"
	"fmt"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/lucasapassos/curral/internal/engine"
)

func protectedQueryFailure(err error) bool {
	var protected *engine.ProtectedQueryError
	return errors.As(err, &protected)
}

// queryLogError never interprets DuckDB's free-form diagnostic as a category.
func (s *Server) queryLogError(err error) string {
	var protected *engine.ProtectedQueryError
	if errors.As(err, &protected) {
		return protected.SafeClass()
	}
	if s.AuditSQLMode() != AuditSQLFull {
		var driverErr *duckdb.Error
		if errors.As(err, &driverErr) {
			switch driverErr.Type {
			case duckdb.ErrorTypeBinder:
				return "duckdb binder"
			case duckdb.ErrorTypeCatalog:
				return "duckdb catalog"
			case duckdb.ErrorTypeConversion:
				return "duckdb conversion"
			case duckdb.ErrorTypeParser:
				return "duckdb parser"
			default:
				return fmt.Sprintf("duckdb category %d", driverErr.Type)
			}
		}
		// The driver can also return untyped errors while decoding a row.
		// Keep known gateway signals and use a fixed fallback for everything
		// else so untyped diagnostics cannot expose values either.
		for _, signal := range []error{engine.ErrMaxRows, engine.ErrBusy, engine.ErrForbidden, errAudit,
			errConcurrency, context.Canceled, context.DeadlineExceeded} {
			if errors.Is(err, signal) {
				return signal.Error()
			}
		}
		return "query error"
	}
	return oneLine(err.Error())
}
