package engine

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
)

func openWithStoredDynamicSQL(t *testing.T, initSQL ...string) *Engine {
	t.Helper()
	path := filepath.Join(t.TempDir(), "local.duckdb")
	seed(t, path,
		`CREATE TABLE secrets AS SELECT 1 AS id`,
		`CREATE VIEW dyn AS SELECT * FROM query('SELECT * FROM secrets')`,
		`CREATE VIEW over_dyn AS SELECT * FROM dyn`,
		`CREATE VIEW "Over Twice" AS SELECT * FROM over_dyn`,
		`CREATE MACRO dyn_count(q) AS (SELECT count(*) FROM query(q))`,
		`CREATE MACRO dyn_rows(q) AS TABLE SELECT * FROM query(q)`,
		`CREATE VIEW over_macro AS SELECT dyn_count('SELECT 1') AS n`,
		`CREATE VIEW clean AS SELECT id FROM secrets`,
	)
	e, err := Open(t.Context(), &config.Catalog{
		Default: "localdb", Databases: []config.Database{{Name: "localdb", Path: path}}, InitSQL: initSQL,
	}, Options{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func TestStoredDynamicSQLRefused(t *testing.T) {
	e := openWithStoredDynamicSQL(t,
		`CREATE VIEW localdb.main.from_init AS SELECT * FROM query('SELECT 1'); CREATE MACRO localdb.main.init_macro() AS TABLE FROM localdb.main.dyn`)
	for _, sql := range []string{
		`SELECT * FROM dyn`,
		`FROM DYN`,
		`FROM "dyn"`,
		`FROM 'dyn'`,
		`FROM localdb.main.dyn`,
		`FROM /* c */ over_dyn`,
		`SELECT * FROM "over twice"`,
		`SELECT dyn_count('SELECT 1')`,
		`SELECT localdb.main."DYN_COUNT" /* c */ ('SELECT 1')`,
		`SELECT ('SELECT 1').dyn_count()`,
		`FROM dyn_rows('SELECT 1')`,
		`CALL dyn_rows('SELECT 1')`,
		`SELECT n FROM over_macro`,
		`FROM from_init`,
		`FROM init_macro()`,
		`WITH x AS (SELECT * FROM dyn) SELECT 1`,
		`SELECT (SELECT count(*) FROM dyn)`,
		`EXPLAIN SELECT * FROM dyn`,
		`DESCRIBE dyn`,
		`CREATE TABLE copied AS SELECT * FROM dyn`,
		`INSERT INTO secrets SELECT * FROM dyn`,
		`CREATE VIEW again AS SELECT * FROM dyn`,
		`CREATE MACRO again() AS TABLE SELECT * FROM dyn_rows('SELECT 1')`,
		`ALTER VIEW dyn RENAME TO innocent`,
	} {
		_, _, err := run(e, Request{SQL: sql}, func(context.Context, Inspection) error {
			t.Errorf("%s: reached authorization", sql)
			return nil
		})
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", sql, err)
		}
		if err := e.ValidateSQL(t.Context(), sql); !errors.Is(err, ErrForbidden) {
			t.Errorf("validating %s: %v", sql, err)
		}
	}
	for _, sql := range []string{`SELECT * FROM clean`, `SELECT 1 AS dyn_count`, `SELECT id FROM secrets`} {
		if _, _, err := run(e, Request{SQL: sql}, allowAll); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
}

func TestDroppedDynamicSQLViewCanBeReplaced(t *testing.T) {
	e := openWithStoredDynamicSQL(t)
	drop := Request{SQL: `DROP VIEW dyn`}
	if _, _, err := run(e, drop, func(context.Context, Inspection) error { return ErrForbidden }); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if _, _, err := run(e, Request{SQL: `FROM dyn`}, allowAll); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a refused DROP unlisted the view: %v", err)
	}
	for _, sql := range []string{
		`DROP VIEW dyn`,
		`CREATE VIEW dyn AS SELECT id FROM secrets`,
		`SELECT * FROM dyn`,
	} {
		if _, _, err := run(e, Request{SQL: sql}, allowAll); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if _, _, err := run(e, Request{SQL: `FROM over_dyn`}, allowAll); !errors.Is(err, ErrForbidden) {
		t.Errorf("view listed on its own: %v", err)
	}
}

func TestInitSQLThatCannotBeCheckedStopsBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.duckdb")
	seed(t, path, `CREATE TABLE t AS SELECT 1 AS id`)
	_, err := Open(t.Context(), &config.Catalog{
		Default: "localdb", Databases: []config.Database{{Name: "localdb", Path: path}},
		InitSQL: []string{`CREATE VIEW v AS SELECT $$x$$ AS a FROM query('SELECT 1')`},
	}, Options{}, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "init_sql[0]") {
		t.Fatalf("boot: %v", err)
	}
}
