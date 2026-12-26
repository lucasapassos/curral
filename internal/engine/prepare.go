package engine

import (
	"context"
	"database/sql/driver"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/duckdb/duckdb-go/v2/mapping"
)

// prepareSingle keeps the driver's single-statement check. PrepareContext
// executes all but the last statement of a multi-statement string.
func prepareSingle(ctx context.Context, c *duckdb.Conn, query string) (stmt driver.Stmt, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	err = duckdb.WithNativeConnection(c, func(conn mapping.Connection) error {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(done)
			mapping.Interrupt(conn)
		})
		defer func() {
			// Join the interrupt before reuse, rollback or close.
			if !stop() {
				<-done
			}
		}()
		stmt, err = c.Prepare(query)
		return err
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		if stmt != nil {
			_ = stmt.Close()
		}
		return nil, ctxErr
	}
	return stmt, err
}
