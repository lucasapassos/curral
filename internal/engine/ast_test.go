package engine

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

func TestASTSources(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, _ := db.Conn(context.Background())
	defer conn.Close()

	cases := []struct {
		sql    string
		tables []string
		funcs  []string
	}{
		{"SELECT * FROM lake.s.t", []string{"lake.s.t"}, nil},
		{"SELECT * FROM a JOIN b USING (id)", []string{"a", "b"}, nil},
		{"WITH c AS (SELECT * FROM s.real) SELECT * FROM c", []string{"s.real"}, nil},
		// A CTE only hides names inside the query node that defines it.
		{"SELECT * FROM (WITH pii AS (SELECT 1) SELECT * FROM pii), pii", []string{"pii"}, nil},
		// A qualified name is never a CTE.
		{"WITH t AS (SELECT 1) SELECT * FROM t, s.t", []string{"s.t"}, nil},
		{"WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 3) SELECT * FROM r", nil, nil},
		{"SELECT * FROM x WHERE id IN (SELECT id FROM y) UNION SELECT * FROM iceberg_scan('s3://b/t')", []string{"x", "y"}, []string{"iceberg_scan"}},
		// Names deeper than catalog.schema.table (nested schemas) keep every part.
		{"SELECT * FROM a.b.c.d", []string{"a.b.c.d"}, nil},
		// SHOW names its table directly, or through an inner query; CTEs do
		// not shadow a SHOW.
		{"WITH t AS (SELECT 1) SELECT * FROM (SHOW t), (SHOW s.u), (DESCRIBE v)", []string{"s.u", "t", "v"}, nil},
	}
	for _, c := range cases {
		var tables [][]string
		var funcs []string
		err := conn.Raw(func(dc any) error {
			var err error
			tables, funcs, err = astSources(context.Background(), dc.(*duckdb.Conn), c.sql)
			return err
		})
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		var got []string
		for _, p := range tables {
			got = append(got, strings.Join(p, "."))
		}
		slices.Sort(got)
		if !slices.Equal(got, c.tables) || !slices.Equal(funcs, c.funcs) {
			t.Errorf("%s\n  tables=%v funcs=%v", c.sql, got, funcs)
		}
	}
	// A SHOW whose table cannot be told is an error, not an empty list.
	for _, q := range []string{"SHOW TABLES", `SHOW "tables"`, `SHOW """tables"""`, `SHOW "a.b"`, "SHOW TABLES FROM s", "SELECT * FROM x, (SHOW ALL TABLES)",
		// pragma_show matches its special names ignoring case.
		"SHOW __SHOW_TABLES_EXPANDED", "SHOW __Show_Tables_Expanded", `SHOW "TABLES"`, `SHOW "Variables"`} {
		err := conn.Raw(func(dc any) error {
			_, _, err := astSources(context.Background(), dc.(*duckdb.Conn), q)
			return err
		})
		if err == nil {
			t.Errorf("%s: no error", q)
		}
	}
}

func TestCatalogScanAttributionRequiresEverySource(t *testing.T) {
	e := newEngine(t, Options{})
	if _, err := e.db.Exec("CREATE VIEW memory.main.v AS SELECT * FROM sales.main.orders"); err != nil {
		t.Fatal(err)
	}
	// Use local storage for the fixture. The anonymous plan leaf and
	// catalog type are supplied directly to exercise attribution offline.
	for i := range e.databases {
		if e.databases[i].Name == "sales" {
			e.databases[i].Type = "iceberg"
		}
	}
	e.scanFuncs["iceberg_scan"] = true
	ctx := context.Background()
	c, err := e.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for sql, hidden := range map[string]int{
		"SELECT * FROM sales.main.orders":                                         0,
		"WITH u AS (SELECT * FROM sales.main.orders) SELECT * FROM memory.main.v": 1,
		"SELECT * FROM (DESCRIBE sales.main.orders), memory.main.v":               1,
		"SELECT * FROM memory.main.v, pg_am":                                      1,
		"WITH RECURSIVE r(a) USING KEY (a) AS (SELECT 1 UNION SELECT k.a FROM r, recurring.r AS k WHERE false) SELECT v.* FROM memory.main.v v, r": 1,
	} {
		insp := Inspection{Resolved: true, Functions: []string{"iceberg_scan"}}
		if err := c.Raw(func(dc any) error {
			e.resolveCatalogScans(ctx, dc.(*duckdb.Conn), duckdb.STATEMENT_TYPE_SELECT, sql, "sales", &insp)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if insp.HiddenRemoteScans != hidden || insp.Resolved != (hidden == 0) {
			t.Errorf("%s: got hidden=%d, resolved=%v", sql, insp.HiddenRemoteScans, insp.Resolved)
		}
	}
}
