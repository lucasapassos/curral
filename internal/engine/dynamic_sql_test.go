package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDynamicSQLDeclarationPositions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "input.csv")
	if err := os.WriteFile(file, []byte("id\n2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEngine(t, Options{AllowedPaths: []string{dir + string(os.PathSeparator)}})
	for _, q := range []string{
		`CREATE TABLE query (id INT PRIMARY KEY)`,
		`INSERT INTO sales.main."query" /* columns */ (id) VALUES (1)`,
		`WITH query (a) AS (SELECT 1) SELECT a FROM query`,
		`WITH first AS (SELECT 1), "QuErY" (a) AS NOT MATERIALIZED (SELECT * FROM first) SELECT a FROM "QuErY"`,
		`CREATE INDEX query_idx ON sales.main.query (id)`,
		`CREATE TABLE ref_query (id INT REFERENCES query (id))`,
		`CREATE TABLE ref_query_qualified (id INT, FOREIGN KEY (id) REFERENCES sales.main."query" (id))`,
	} {
		if _, _, err := run(e, Request{SQL: q}, allowAll); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
	if _, _, err := run(e, Request{SQL: `COPY sales.main."query" /* columns */ (id) FROM ` + quoteString(file)}, allowAll); err != nil {
		t.Error(err)
	}
}

func TestDirectDynamicSQLBeforeBinding(t *testing.T) {
	for _, q := range []string{
		`INSERT INTO query (id) SELECT * FROM query /* call */ ('SELECT 1')`,
		`CREATE TABLE "query" (id INT DEFAULT (SELECT * FROM "QuErY"('SELECT 1')))`,
		`WITH query (a) AS (SELECT * FROM "memory"."main"."query"('SELECT 1')) SELECT a FROM query`,
		`COPY (SELECT * FROM "main".query('SELECT 1')) TO 'output.csv'`,
		`CREATE INDEX idx ON query ((SELECT * FROM query_table('orders')))`,
		`CREATE TABLE child (id INT REFERENCES query (id), CHECK ((SELECT * FROM query('SELECT 1')) = 1))`,
		`SELECT * FROM remote.query /* SQL */ ('SELECT 1')`,
		"FROM -- note\r \"query\"\u00a0('SELECT 1')",
		`CALL "query"('SELECT 1')`,
		`PRAGMA json_execute_serialized_sql = '{}'`,
		`PREPARE example AS FROM query('SELECT 1')`,
		`EXECUTE query`,
	} {
		if err := rejectDirectDynamicSQL(q); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: got %v, want ErrForbidden", q, err)
		}
	}
	for _, name := range dynamicSQL {
		if err := rejectDirectDynamicSQL("CALL " + name + "()"); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: got %v, want ErrForbidden", name, err)
		}
	}

	e := newEngine(t, Options{})
	if err := e.ValidateSQL(t.Context(), `FROM query('SELECT 1')`); !errors.Is(err, ErrForbidden) {
		t.Errorf("ValidateSQL: %v", err)
	}
}
