package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
)

func TestSpillHTTPFSRejectsUntrustedConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "httpfs.duckdb_extension")
	if err := os.WriteFile(path, []byte("invalid extension"), 0600); err != nil {
		t.Fatal(err)
	}
	cat := &config.Catalog{
		Databases: []config.Database{{Name: "fixture", Path: ":memory:"}},
		Default:   "fixture",
	}
	for _, opts := range []Options{
		{SpillHTTPFS: "httpfs.duckdb_extension"},
		{SpillHTTPFS: filepath.Join(dir, "other.duckdb_extension")},
		{SpillHTTPFS: path, ExternalAccess: true},
		{SpillHTTPFS: path, AllowedPaths: []string{dir}},
		{SpillHTTPFS: path},
	} {
		e, err := Open(t.Context(), cat, opts, slog.New(slog.DiscardHandler))
		if err == nil {
			e.Close()
			t.Fatal("opened engine despite incompatible settings or invalid artifact")
		}
	}
}

func TestSpillHTTPFSKeepsWorkerRestrictions(t *testing.T) {
	source := os.Getenv("CURRAL_TEST_SPILL_HTTPFS")
	if source == "" {
		t.Skip("set CURRAL_TEST_SPILL_HTTPFS to a trusted signed local extension")
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "httpfs.duckdb_extension")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	e := newEngine(t, Options{SpillHTTPFS: path, TempDir: t.TempDir()})
	for name, want := range map[string]bool{
		"temp_file_encryption": true, "lock_configuration": true, "enable_external_access": false,
		"autoinstall_known_extensions": false, "autoload_known_extensions": false,
		"allow_community_extensions": false, "allow_unsigned_extensions": false,
	} {
		var got bool
		if err := e.db.QueryRowContext(t.Context(), "SELECT current_setting("+quoteString(name)+")").Scan(&got); err != nil || got != want {
			t.Fatalf("%s=%v want %v, error %v", name, got, want, err)
		}
	}
	if _, err := e.db.ExecContext(t.Context(), "SELECT * FROM read_blob("+quoteString(path)+")"); err == nil {
		t.Fatal("staged extension was readable from SQL")
	}
}

func TestReadOnlyNativeStatementKind(t *testing.T) {
	e := newEngine(t, Options{})
	for _, query := range []string{
		"EXPLAIN SELECT 1",
		"/* report */ EXPLAIN ANALYZE SELECT * FROM orders",
		"CREATE TEMP TABLE scratch AS SELECT 42",
		"SET VARIABLE other = 1",
	} {
		for _, dry := range []bool{false, true} {
			called := false
			_, _, err := run(e, Request{ReadOnly: true, SQL: query}, func(context.Context, Inspection) error {
				called = true
				if dry {
					return ErrDryRun
				}
				return nil
			})
			if !errors.Is(err, ErrForbidden) || called {
				t.Errorf("%s dry=%v: authorization called=%v, err=%v", query, dry, called, err)
			}
		}
	}
	// Standalone still authorizes EXPLAIN ANALYZE as its inner query.
	insp, _, err := run(e, Request{SQL: "EXPLAIN ANALYZE SELECT 1"}, allowAll)
	if err != nil || insp.StatementType != "SELECT" {
		t.Fatalf("standalone inspection: %+v, %v", insp, err)
	}
}

func TestReadOnlyStagingAndTransaction(t *testing.T) {
	e := newEngine(t, Options{})
	p := map[string]Protection{"sales.main.orders": {Filter: "id = 1", Isolate: true}}
	_, rows, err := run(e, Request{ReadOnly: true, SQL: "WITH visible AS (SELECT id FROM orders) SELECT * FROM visible", Protect: &p}, allowAll)
	if err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("temporary protection staging: %v, %v", rows, err)
	}

	// Create the view after boot on this deliberately writable fixture. It
	// cannot be in the frozen name index, so this exercises DuckDB's own
	// transaction protection independently of the worker checks.
	for _, sql := range []string{"CREATE SEQUENCE counter", "CREATE VIEW advance_counter AS SELECT nextval('counter') AS n"} {
		if _, _, err := run(e, Request{SQL: sql}, allowAll); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := run(e, Request{ReadOnly: true, SQL: "SELECT n FROM advance_counter"}, allowAll); err == nil {
		t.Fatal("read-only transaction advanced a persistent sequence through a view")
	}
	_, rows, err = run(e, Request{SQL: "SELECT n FROM advance_counter"}, allowAll)
	if err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("standalone sequence changed: %v, %v", rows, err)
	}
}

func TestReadOnlySnapshotEffects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.duckdb")
	seed(t, path, "CREATE SEQUENCE seq", "CREATE MACRO bump() AS nextval('seq')", "CREATE VIEW changes AS SELECT bump() AS n", "CREATE VIEW outer_changes AS SELECT * FROM changes")
	cat := &config.Catalog{Default: "snapshot", Databases: []config.Database{{Name: "snapshot", Path: path, Options: map[string]any{"READ_ONLY": true}}}}
	e, err := Open(t.Context(), cat, Options{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, query := range []string{`SELECT "nextval"('seq')`, "SELECT setval('seq',42)", "SELECT setseed(0.1)", "SELECT bump()", "SELECT * FROM outer_changes"} {
		for _, dry := range []bool{false, true} {
			_, _, err := run(e, Request{ReadOnly: true, SQL: query}, func(context.Context, Inspection) error {
				if dry {
					return ErrDryRun
				}
				return nil
			})
			if !errors.Is(err, ErrForbidden) {
				t.Errorf("%s dry=%v: %v", query, dry, err)
			}
		}
	}
	if _, _, err := run(e, Request{ReadOnly: true, SQL: "SELECT 'nextval()' AS setval /* setseed(0) */"}, allowAll); err != nil {
		t.Fatalf("harmless text refused: %v", err)
	}
}
