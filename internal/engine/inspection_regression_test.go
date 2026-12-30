package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"slices"
	"testing"
)

func TestTablePolicyNameAcrossStatements(t *testing.T) {
	e := newEngine(t, Options{})
	const name = `sales.main."Mixed.Name"`
	create, _, err := run(e, Request{SQL: `CREATE TABLE "Mixed.Name"(id INT)`}, allowAll)
	if err != nil || !slices.Equal(create.Targets, []string{name}) {
		t.Fatalf("create inspection %+v, %v", create, err)
	}
	for _, q := range []string{
		`SELECT * FROM "MIXED.NAME"`,
		`INSERT INTO "MIXED.NAME" VALUES (1)`,
		`DROP TABLE "MIXED.NAME"`,
	} {
		insp, _, err := run(e, Request{SQL: q}, func(context.Context, Inspection) error { return ErrDryRun })
		got := append(insp.Tables, insp.Targets...)
		if !errors.Is(err, ErrDryRun) || !slices.Equal(got, []string{name}) || !insp.Resolved {
			t.Fatalf("%s: inspection %+v, %v", q, insp, err)
		}
	}
	tables, err := e.Schema(t.Context(), SchemaFilter{Table: "mixed.name"},
		func(_ context.Context, table TableSchema, insp Inspection) (bool, error) {
			if !slices.Equal(insp.Tables, []string{name}) || table.Qualified() != name {
				t.Errorf("schema inspection %+v, name %q", insp, table.Qualified())
			}
			return true, nil
		})
	if err != nil || len(tables) != 1 {
		t.Fatalf("schema %+v, %v", tables, err)
	}
}

func TestDescribeArgsKeepOuterBindings(t *testing.T) {
	parameter := func(name string) map[string]any {
		return map[string]any{"class": "PARAMETER", "identifier": name}
	}
	named, positional, repeated := parameter("y"), parameter("3"), parameter("Y")
	args, ok := describeArgs([]any{named, positional, repeated}, map[string]driver.NamedValue{
		"x": {Ordinal: 1, Value: "padding"},
		"y": {Ordinal: 2, Value: "named value"},
		"3": {Ordinal: 3, Value: 55},
	})
	if !ok || len(args) != 2 || args[0].Value != "named value" || args[1].Value != 55 ||
		named["identifier"] != args[0].Name || repeated["identifier"] != args[0].Name ||
		positional["identifier"] != args[1].Name {
		t.Fatalf("bindings %+v and nodes %+v, %+v, %+v", args, named, positional, repeated)
	}
}

func TestParameterizedDescribe(t *testing.T) {
	e := newEngine(t, Options{})
	for _, query := range []string{
		`SELECT $pad AS pad, d.* FROM (DESCRIBE SELECT id FROM orders WHERE id = $needle) d`,
		`SELECT ? AS pad, d.* FROM (DESCRIBE SELECT id FROM orders WHERE id = ?) d`,
		`SELECT $1 AS pad, d.* FROM (DESCRIBE SELECT id FROM orders WHERE id = $2) d`,
	} {
		insp, _, err := run(e, Request{SQL: query, Params: []any{"padding", int64(5)}}, allowAll)
		if err != nil || !insp.Resolved || !slices.Equal(insp.Tables, []string{"sales.main.orders"}) {
			t.Errorf("%s: %+v, %v", query, insp, err)
		}
	}
}

func TestSessionSettingAccess(t *testing.T) {
	e := newEngine(t, Options{})
	for _, query := range []string{
		`SELECT current_setting('TimeZone')`, `SELECT current_setting('Calendar')`, `SELECT version()`,
	} {
		if _, _, err := run(e, Request{SQL: query}, allowAll); err != nil {
			t.Errorf("%s: %v", query, err)
		}
	}
	for _, query := range []string{
		`SELECT current_setting('temp_directory')`,
		`SELECT * FROM duckdb_settings()`,
		`SELECT current_setting(?)`,
	} {
		if _, _, err := run(e, Request{SQL: query}, allowAll); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: got %v, want refusal", query, err)
		}
	}
}

func TestProtectedQueryIntrospectionRefused(t *testing.T) {
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {Filter: "id = 1"}}
	for _, q := range []string{"SELECT current_query() FROM orders", "SELECT stats(amount) FROM orders"} {
		_, rows, err := run(e, Request{SQL: q, Protect: &p}, allowAll)
		if !errors.Is(err, ErrForbidden) || len(rows) != 0 {
			t.Errorf("%s returned %v, %v", q, rows, err)
		}
	}
}

func TestProtectedMaskSaltError(t *testing.T) {
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {
		Masks: map[string]string{"amount": "CAST(" + maskSaltPlaceholder + " AS INTEGER)"},
	}}
	_, rows, err := run(e, Request{SQL: "SELECT amount FROM orders", Protect: &p, MaskSalt: "fixture_salt"}, allowAll)
	var protected *ProtectedQueryError
	if !errors.As(err, &protected) || err.Error() != "protected query failed" ||
		errors.Unwrap(err) != nil || len(rows) != 0 {
		t.Fatalf("protected mask returned %v, %v", rows, err)
	}
}

func TestNextvalInspectionReportsTarget(t *testing.T) {
	e := newEngine(t, Options{})
	if _, _, err := run(e, Request{SQL: `CREATE SEQUENCE crm."Report.Sequence"`}, allowAll); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT nextval('crm."report.sequence"')`, `SELECT nextval('sales.crm."report.sequence"') AS n`} {
		insp, _, err := run(e, Request{SQL: q}, func(context.Context, Inspection) error { return ErrDryRun })
		if !errors.Is(err, ErrDryRun) || !insp.Resolved || !slices.Equal(insp.Targets, []string{`sales.crm."Report.Sequence"`}) {
			t.Errorf("%s: %+v, %v", q, insp, err)
		}
	}
}

func TestSpillEncryptionDefault(t *testing.T) {
	e := newEngine(t, Options{TempDir: t.TempDir()})
	var encrypted bool
	if err := e.db.QueryRowContext(t.Context(), "SELECT current_setting('temp_file_encryption')").Scan(&encrypted); err != nil || !encrypted {
		t.Fatalf("spill encryption enabled=%v, %v", encrypted, err)
	}
}
