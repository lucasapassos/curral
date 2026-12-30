package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/config"
)

func TestRunningQueries(t *testing.T) {
	calls := 0
	e := newEngine(t, Options{Running: func() []audit.Event {
		calls++
		return []audit.Event{{RequestID: "one", User: "alice", SQL: "select 1"}, {RequestID: "two", User: "bob", SQL: "select 2"}}
	}})
	query := Request{SQL: "SELECT request_id, sql FROM curral.system.running_queries ORDER BY request_id"}
	i, _, err := run(e, query, func(context.Context, Inspection) error { return ErrForbidden })
	if !errors.Is(err, ErrForbidden) || !i.Resolved || !slices.Equal(i.Tables, []string{runningTable}) || calls != 0 {
		t.Fatalf("inspection=%+v calls=%d err=%v", i, calls, err)
	}

	protect := map[string]Protection{runningTable: {Filter: `"user" = 'alice'`, Masks: map[string]string{"sql": "'masked'"}}}
	query.Protect = &protect
	_, rows, err := run(e, query, allowAll)
	if err != nil || calls != 1 || len(rows) != 1 || !slices.Equal(rows[0], []driver.Value{"one", "masked"}) {
		t.Fatalf("rows=%v calls=%d err=%v", rows, calls, err)
	}

	for _, sql := range []string{
		"SELECT * FROM curral_internal_running_queries_scan()",
		"DROP VIEW curral.system.running_queries",
		"CREATE SCHEMA curral.other",
	} {
		if _, _, err := run(e, Request{SQL: sql}, allowAll); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", sql, err)
		}
	}

	if ArrowAvailable {
		var count int64
		query.EmitArrow = func(records array.RecordReader) error {
			for records.Next() {
				count += records.RecordBatch().NumRows()
			}
			return records.Err()
		}
		if err := e.Query(context.Background(), query, allowAll, nil); err != nil || count != 1 {
			t.Fatalf("arrow rows=%d err=%v", count, err)
		}
	}
}

func TestAuditExecutionScope(t *testing.T) {
	calls := 0
	e := newEngine(t, Options{Running: func() []audit.Event {
		calls++
		return []audit.Event{{RequestID: "one"}}
	}})
	const query = "SELECT request_id FROM curral.system.running_queries WHERE request_id = ?"
	for _, sql := range []string{query + "; SELECT 1", "SELECT 1; " + query} {
		if _, _, err := run(e, Request{SQL: sql, Params: []any{"one"}}, allowAll); err == nil || calls != 0 {
			t.Fatalf("multi-statement request: calls=%d err=%v", calls, err)
		}
	}
	req := Request{SQL: query, Params: []any{"one"}}
	stop := errors.New("stop emitting")
	err := e.Query(context.Background(), req, allowAll, func([]Column, Rows) error { return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	e.auditScopes.Range(func(_, _ any) bool { t.Error("audit scope survived emitter failure"); return false })
	if _, _, err := run(e, req, func(context.Context, Inspection) error { return ErrDryRun }); !errors.Is(err, ErrDryRun) || calls != 1 {
		t.Fatalf("dry run: calls=%d err=%v", calls, err)
	}
}

func TestQueryHistory(t *testing.T) {
	dir := t.TempDir()
	e := newEngine(t, Options{AuditHistory: &audit.SinkConfig{Type: "parquet", Path: dir}})
	query := Request{SQL: `SELECT request_id, "user", "rows", duration_ms FROM curral.system.query_history ORDER BY request_id`}
	i, rows, err := run(e, query, allowAll)
	if err != nil || !i.Resolved || !slices.Equal(i.Tables, []string{historyTable}) || len(rows) != 0 {
		t.Fatalf("inspection=%+v rows=%v err=%v", i, rows, err)
	}
	for _, id := range []string{"one", "two"} {
		path := filepath.Join(dir, "audit-"+id+".parquet")
		data := "SELECT 'query' AS event, " + quoteString(id) + ` AS request_id, 'alice' AS "user", 7::BIGINT AS "rows", '{"total":12.5}'::JSON AS timing_ms ` +
			"UNION ALL SELECT 'schema', 'metadata', 'alice', 1, NULL"
		if _, err := e.auditDB.Exec("COPY (" + data + ") TO " + quoteString(path) + " (FORMAT PARQUET)"); err != nil {
			t.Fatal(err)
		}
	}
	_, rows, err = run(e, query, allowAll)
	if err != nil || len(rows) != 2 || !slices.Equal(rows[0], []driver.Value{"one", "alice", int64(7), float64(12.5)}) {
		t.Fatalf("rows=%v err=%v", rows, err)
	}

	_, rows, err = run(e, Request{SQL: "SELECT count(*) FROM curral.system.query_history a JOIN curral.system.query_history b USING (request_id)"}, allowAll)
	if err != nil || len(rows) != 1 || rows[0][0] != int64(2) {
		t.Fatalf("join rows=%v err=%v", rows, err)
	}
}

func TestAuditCatalogConflict(t *testing.T) {
	cat := &config.Catalog{Default: "CuRRaL", Databases: []config.Database{{Name: "CuRRaL", Path: ":memory:"}}}
	e, err := Open(context.Background(), cat, Options{Running: func() []audit.Event { return nil }}, slog.New(slog.DiscardHandler))
	if err == nil {
		e.Close()
		t.Fatal("opening the reserved catalog succeeded")
	}
}
