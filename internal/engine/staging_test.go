package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
)

func TestIsolatedReadsMatchFilteredCopy(t *testing.T) {
	a, b := diffEngines(t)
	for _, e := range []*Engine{a, b} {
		if _, err := e.db.Exec("ALTER TABLE sales.main.orders ADD COLUMN detail STRUCT(value INTEGER) DEFAULT {'value': 9}"); err != nil {
			t.Fatal(err)
		}
	}
	p := diffProt["sales.main.orders"]
	p.Isolate = true
	protections := map[string]Protection{"sales.main.orders": p}
	for _, q := range []struct {
		sql    string
		params []any
	}{
		{sql: "SELECT id, amount FROM orders WHERE id = $1", params: []any{int64(4)}},
		{sql: `SELECT "orders"."note" FROM orders WHERE "orders"."id" = 4`},
		{sql: "SELECT sum(o.id) FROM orders o WHERE o.id < 20"},
		{sql: "SELECT main.orders.note FROM main.orders WHERE main.orders.id = 4"},
		{sql: "SELECT sales.main.orders.note FROM sales.main.orders WHERE sales.main.orders.id = 4"},
		{sql: "SELECT detail.value FROM orders WHERE id = 4"},
		{sql: "SELECT o.detail.value FROM orders o WHERE o.id = 4"},
		{sql: "SELECT a.id, a.note FROM orders a JOIN crm.clients b USING (id) ORDER BY a.id"},
		{sql: "SELECT a.id, b.note FROM orders a JOIN orders b ON a.id + 1 = b.id ORDER BY a.id"},
		{sql: "WITH x AS (SELECT * FROM orders WHERE id < 10) SELECT count(*) FROM x a JOIN x b USING (id)"},
		{sql: "SELECT oid, tag FROM v_orders_alias WHERE oid < 20 ORDER BY oid"},
		{sql: "SELECT id % 5, sum(id), max(note) FROM orders GROUP BY ALL ORDER BY 1"},
		{sql: "SELECT id, sum(id) OVER (PARTITION BY id % 5 ORDER BY id) FROM orders ORDER BY id"},
		{sql: "SELECT id FROM orders ORDER BY amount NULLS LAST, id LIMIT 5"},
		{sql: "SELECT o FROM orders o WHERE id = 4"},
		{sql: "SELECT COLUMNS('id|note') FROM orders WHERE id = 4"},
	} {
		t.Run(q.sql, func(t *testing.T) {
			req := Request{SQL: q.sql, Params: q.params, User: "ana"}
			_, want, err := run(b, req, allowAll)
			if err != nil {
				t.Fatal(err)
			}
			req.Protect = &protections
			_, got, err := run(a, req, allowAll)
			if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("got %v, %v; want %v", got, err, want)
			}
		})
	}
}

func TestIsolationStagesOnceAndMetadataDoesNotRead(t *testing.T) {
	e := newEngine(t, Options{})
	for _, q := range []string{
		"CREATE SEQUENCE sales.main.filter_calls",
		"CREATE SEQUENCE sales.main.mask_calls",
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	p := map[string]Protection{"sales.main.orders": {
		Filter:  "nextval('sales.main.filter_calls') > 0 AND (id % 2) = 1",
		Masks:   map[string]string{"amount": "nextval('sales.main.mask_calls')"},
		Isolate: true,
	}}
	req := Request{SQL: "SELECT a.amount, b.amount FROM orders a JOIN orders b USING (id)", Protect: &p}
	_, _, err := run(e, req, func(context.Context, Inspection) error { return ErrDryRun })
	if !errors.Is(err, ErrDryRun) {
		t.Fatalf("dry run: %v", err)
	}
	req.Describe = func(d Description) error {
		if len(d.Columns) != 2 {
			t.Fatalf("description: %+v", d)
		}
		return nil
	}
	if _, _, err := run(e, req, allowAll); err != nil {
		t.Fatal(err)
	}
	var evaluated int
	err = e.db.QueryRow("SELECT count(last_value) FROM duckdb_sequences() WHERE sequence_name IN ('filter_calls', 'mask_calls')").Scan(&evaluated)
	if err != nil || evaluated != 0 {
		t.Fatalf("metadata evaluated stage expressions: %d sequences, %v", evaluated, err)
	}
	req.Describe = nil
	if _, rows, err := run(e, req, allowAll); err != nil || fmt.Sprint(rows) != "[[1 1]]" {
		t.Fatalf("got %v, %v; each mask must run once on the only admitted row", rows, err)
	}
}

func TestProtectedArrowError(t *testing.T) {
	if !ArrowAvailable {
		t.Skip("requires Arrow build")
	}
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {Filter: "true", Isolate: true}}
	req := Request{
		SQL: "SELECT CAST(? AS INTEGER) FROM orders", Params: []any{"marker_parameter"}, Protect: &p,
		EmitArrow: func(rr array.RecordReader) error {
			for rr.Next() {
			}
			return rr.Err()
		},
	}
	err := e.Query(context.Background(), req, allowAll, nil)
	var protected *ProtectedQueryError
	if !errors.As(err, &protected) || err.Error() != "protected query failed" || errors.Unwrap(err) != nil {
		t.Fatalf("protected Arrow error: %#v, %v", err, err)
	}
}

func TestProtectedQueryError(t *testing.T) {
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {Filter: "true"}}
	for _, q := range []struct{ sql, class string }{
		{"SELECT marker_column FROM orders", "bind"},
		{"SELECT CAST(? AS INTEGER) FROM orders", "execute"},
	} {
		req := Request{SQL: q.sql}
		if q.class == "execute" {
			req.Params = []any{"marker_parameter"}
		}
		_, _, err := run(e, req, allowAll)
		if err == nil || !strings.Contains(err.Error(), "marker_") {
			t.Fatalf("unprotected error omitted details: %v", err)
		}
		var enforcement map[string]Protection
		req.Protect = &enforcement
		_, _, err = run(e, req, func(context.Context, Inspection) error {
			enforcement = p
			return nil
		})
		var protected *ProtectedQueryError
		if !errors.As(err, &protected) || protected.SafeClass() != q.class ||
			err.Error() != "protected query failed" || errors.Unwrap(err) != nil {
			t.Fatalf("protected error: %#v, %v", err, err)
		}
	}
	p["sales.main.orders"] = Protection{Masks: map[string]string{"amount": "'marker_mask'"}}
	_, _, err := run(e, Request{SQL: "SELECT sum(amount) FROM orders", Protect: &p}, allowAll)
	var protected *ProtectedQueryError
	if !errors.As(err, &protected) || protected.SafeClass() != "prepare" ||
		err.Error() != "protected query failed" || errors.Unwrap(err) != nil {
		t.Fatalf("protected rewrite error: %#v, %v", err, err)
	}
}

func TestIsolationStageFailureAndTimeout(t *testing.T) {
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {
		Filter: "id = nextval('sales.main.missing_stage_sequence')", Isolate: true,
	}}
	req := Request{SQL: "SELECT id FROM orders", Protect: &p}
	_, rows, err := run(e, req, allowAll)
	var protected *ProtectedQueryError
	if len(rows) != 0 || !errors.As(err, &protected) || protected.SafeClass() != "stage" {
		t.Fatalf("stage failure returned %v, %v", rows, err)
	}
	p["sales.main.orders"] = Protection{Filter: "true", Isolate: true}
	timeout := time.Nanosecond
	req.ExecTimeout = &timeout
	if _, rows, err := run(e, req, allowAll); len(rows) != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stage timeout returned %v, %v", rows, err)
	}
	req.ExecTimeout = nil
	if _, rows, err := run(e, req, allowAll); len(rows) != 2 || err != nil {
		t.Fatalf("following request returned %v, %v", rows, err)
	}
	var remaining int
	if err := e.db.QueryRow("SELECT count(*) FROM duckdb_tables() WHERE temporary AND prefix(table_name, 'curral_stage_')").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("temporary state after request: %d, %v", remaining, err)
	}
}

func TestIsolationValidationRejectsUnsupportedSources(t *testing.T) {
	e := newEngine(t, Options{})
	e.databases = append(e.databases, DatabaseInfo{Name: "lake", Type: "iceberg"})
	for table, want := range map[string]string{
		"lake.main.orders":      "isolate requires a local DuckDB table",
		"sales.main.big_orders": "require a physical table",
		"sales.main.missing":    "does not exist",
	} {
		if err := e.CheckProtection(t.Context(), table, Protection{Isolate: true}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", table, err)
		}
	}
}

func TestIsolationRefusesBaseReadInSecondPlan(t *testing.T) {
	e := newEngine(t, Options{})
	protections := map[string]Protection{
		"sales.main.orders": {Filter: "id = 1", Isolate: true},
		"sales.crm.clients": {Filter: "EXISTS (SELECT 1 FROM sales.main.orders)"},
	}
	_, _, err := run(e, Request{
		SQL: "SELECT o.id FROM orders o CROSS JOIN crm.clients c", Protect: &protections,
	}, allowAll)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "isolated table remained") {
		t.Fatalf("query with isolated base-table dependency: %v", err)
	}
}

func TestStageIsPrivateWhileAnotherCallerQueries(t *testing.T) {
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {Filter: "id = 1", Isolate: true}}
	checkOtherConnection := func() {
		t.Helper()
		var stages int
		err := e.db.QueryRow("SELECT count(*) FROM duckdb_tables() WHERE temporary AND prefix(table_name, 'curral_stage_')").Scan(&stages)
		if err != nil || stages != 0 {
			t.Fatalf("another connection sees %d stage tables, %v", stages, err)
		}
	}
	req := Request{SQL: "SELECT id FROM orders", User: "ana", Protect: &p}
	err := e.Query(t.Context(), req, allowAll, func(_ []Column, rs Rows) error {
		checkOtherConnection()
		_, otherRows, err := run(e, Request{SQL: "SELECT id FROM orders ORDER BY id", User: "ben"}, allowAll)
		if err != nil || fmt.Sprint(otherRows) != "[[1] [2]]" {
			t.Fatalf("another caller: %v, %v", otherRows, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	checkOtherConnection()
}
