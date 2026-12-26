package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/lucasapassos/curral/internal/config"
)

// runProtected runs sql with orders protected (only id=1 visible, amount
// masked to 0) unless prot is given.
func runProtected(e *Engine, sql string, prot map[string]Protection, params ...any) ([][]driver.Value, error) {
	if prot == nil {
		prot = map[string]Protection{"sales.main.orders": {Filter: "id = 1", Masks: map[string]string{"amount": "0"}}}
	}
	var rows [][]driver.Value
	err := e.Query(context.Background(), Request{SQL: sql, Params: params, Protect: &prot, User: "ana", Roles: []string{"analyst"}},
		func(context.Context, Inspection) error { return nil },
		func(cols []Column, rs Rows) error {
			for {
				dest := make([]driver.Value, len(cols))
				if err := rs.Next(dest); err != nil {
					return nil
				}
				rows = append(rows, dest)
			}
		})
	return rows, err
}

func TestProtectRewrite(t *testing.T) {
	e := newEngine(t, Options{})
	cases := []struct {
		sql  string
		want string
	}{
		{"SELECT id, amount FROM orders ORDER BY id", "[[1 0]]"},
		{"SELECT o.id, o.amount FROM sales.main.orders AS o", "[[1 0]]"},
		{"SELECT count(*) FROM orders a JOIN orders b USING (id)", "[[1]]"},
		{"SELECT count(*) FROM crm.clients WHERE id IN (SELECT id FROM orders)", "[[0]]"},
		{"SELECT count(*) FROM orders WHERE amount = 10.50", "[[0]]"}, // no oracle on the real value
		{"SELECT max(amount) FROM orders", "[[0]]"},
		{"WITH orders AS (SELECT 5 AS id) SELECT id FROM orders", "[[5]]"}, // a CTE, not the table
		{"WITH x AS (SELECT * FROM orders) SELECT count(*) FROM x a, x b", "[[1]]"},
		{"SELECT p.x FROM orders AS p(x, y)", "[[1]]"},
		{"SELECT count(*) FROM orders, LATERAL (SELECT orders.id + 1 AS z)", "[[1]]"},
	}
	for _, c := range cases {
		rows, err := runProtected(e, c.sql, nil)
		if err != nil || fmt.Sprint(rows) != c.want {
			t.Errorf("%s\n  got %v err=%v, want %s", c.sql, rows, err, c.want)
		}
	}

	// Parameters survive the rewrite.
	if rows, err := runProtected(e, "SELECT id FROM orders WHERE id = $1", nil, int64(1)); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Errorf("params: %v %v", rows, err)
	}
	// Session variables reach filters.
	prot := map[string]Protection{"sales.main.orders": {Filter: "getvariable('curral_user') = 'ana' AND list_contains(getvariable('curral_roles'), 'analyst')"}}
	if rows, err := runProtected(e, "SELECT count(*) FROM orders", prot); err != nil || fmt.Sprint(rows) != "[[2]]" {
		t.Errorf("session variables: %v %v", rows, err)
	}
	// Unprotected queries are untouched.
	if rows, err := runProtected(e, "SELECT count(*) FROM crm.clients", nil); err != nil || fmt.Sprint(rows) != "[[0]]" {
		t.Errorf("unprotected: %v %v", rows, err)
	}
}

func TestCallerVariablesAcrossProtectionPaths(t *testing.T) {
	e := newEngine(t, Options{})
	const q = "SELECT getvariable('curral_user'), id FROM orders WHERE id = 1"
	for _, user := range []string{"ana", "ben", ""} {
		_, rows, err := run(e, Request{SQL: q, User: user}, allowAll)
		if err != nil || len(rows) != 1 || rows[0][0] != user {
			t.Fatalf("user=%q rows=%v err=%v", user, rows, err)
		}
	}
	rows, err := runProtected(e, q, nil)
	if err != nil || fmt.Sprint(rows) != "[[ana 1]]" {
		t.Fatalf("protected rows=%v err=%v", rows, err)
	}
}

func TestProtectRefusals(t *testing.T) {
	e := newEngine(t, Options{})
	if _, err := e.db.Exec("CREATE MACRO sales.main.orders_macro() AS TABLE SELECT * FROM sales.main.orders"); err != nil {
		t.Fatal(err)
	}
	for sql, want := range map[string]string{
		"SELECT * FROM orders_macro()":                  "indirectly", // table macro over the table
		"INSERT INTO crm.clients SELECT id FROM orders": "only be read with SELECT",
		"CREATE TABLE crm.copy AS SELECT * FROM orders": "only be read with SELECT",
		"SELECT * FROM orders TABLESAMPLE 50%":          "TABLESAMPLE",
		"SELECT * FROM big_orders TABLESAMPLE 50%":      "TABLESAMPLE",
		"EXPLAIN SELECT * FROM orders":                  "only be read with SELECT",
	} {
		_, err := runProtected(e, sql, nil)
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", sql, err)
		}
	}
	// DESCRIBE and SHOW return column names and types, as GET /v1/schema
	// does for the same caller, never rows: they are answered over the
	// protected subquery (the masked column keeps the mask's type).
	for _, sql := range []string{"DESCRIBE orders", "SHOW orders", "SHOW sales.main.orders", "SELECT * FROM (SHOW orders)",
		"DESCRIBE SELECT amount FROM orders", "SELECT column_name FROM (DESCRIBE orders), (SELECT 1)"} {
		rows, err := runProtected(e, sql, nil)
		if err != nil || len(rows) == 0 {
			t.Errorf("%s: %v %v", sql, rows, err)
		}
	}
	// A local view over a protected table describes and queries transparently.
	if rows, err := runProtected(e, "DESCRIBE big_orders", nil); err != nil || len(rows) == 0 {
		t.Errorf("DESCRIBE of a view over the table: %v %v", rows, err)
	}
	if rows, err := runProtected(e, "SELECT * FROM big_orders", nil); err != nil || len(rows) != 0 {
		t.Errorf("SELECT from big_orders with id=1, amount=0: got %v err=%v, want []", rows, err)
	}
	// PIVOT expands into several statements and is refused before any check.
	if _, err := runProtected(e, "PIVOT orders ON id USING sum(amount)", nil); err == nil {
		t.Error("PIVOT accepted")
	}
	// The refused write left the table alone.
	_, rows, _ := run(e, Request{SQL: "SELECT count(*) FROM crm.clients"}, nil)
	if rows[0][0] != int64(0) {
		t.Fatalf("write happened: %v", rows)
	}
}

func TestProtectLocalViews(t *testing.T) {
	e := newEngine(t, Options{})
	for _, ddl := range []string{
		"INSERT INTO sales.main.salaries VALUES ('alice', 100), ('bob', 200)",
		"CREATE VIEW sales.main.v_orders AS SELECT id, amount FROM sales.main.orders",
		"CREATE VIEW sales.main.v_nested AS SELECT id, amount FROM v_orders WHERE id >= 1",
		"CREATE VIEW sales.main.v_aliased(a, b) AS SELECT id, amount FROM sales.main.orders",
		"CREATE SCHEMA sales.analytics",
		"CREATE VIEW sales.analytics.v_analytics AS SELECT id, amount FROM sales.main.orders",
		"CREATE VIEW sales.analytics.v_analytics_nested AS SELECT id, amount FROM analytics.v_analytics",
		"CREATE MACRO sales.main.m_orders() AS TABLE SELECT id, amount FROM sales.main.orders",
	} {
		if _, err := e.db.Exec(ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	// Also test a view in a non-default schema created via Engine.Query referencing
	// a 1-part table/view name in its own schema.
	for _, ddl := range []string{
		"CREATE TABLE sales.analytics.local_orders AS SELECT id, amount FROM sales.main.orders",
		"CREATE VIEW sales.analytics.v_local AS SELECT id, amount FROM local_orders",
	} {
		if _, err := e.db.Exec(ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}

	// Simple local view, nested view, aliased view, outer alias, non-default schema.
	for _, tc := range []struct {
		sql  string
		want string
	}{
		{"SELECT id, amount FROM v_orders ORDER BY id", "[[1 0]]"},
		{"SELECT id, amount FROM v_nested ORDER BY id", "[[1 0]]"},
		{"SELECT a, b FROM v_aliased ORDER BY a", "[[1 0]]"},
		{"SELECT c, d FROM v_aliased AS u(c, d) ORDER BY c", "[[1 0]]"},
		{"SELECT c, b FROM v_aliased AS u(c) ORDER BY c", "[[1 0]]"},
		{"SELECT id, amount FROM analytics.v_analytics ORDER BY id", "[[1 0]]"},
		{"SELECT id, amount FROM analytics.v_analytics_nested ORDER BY id", "[[1 0]]"},
		{"SELECT a.id, b.id FROM v_orders a JOIN v_orders b ON a.id = b.id", "[[1 1]]"},
	} {
		rows, err := runProtected(e, tc.sql, nil)
		if err != nil || fmt.Sprint(rows) != tc.want {
			t.Errorf("%s\n  got %v err=%v, want %s", tc.sql, rows, err, tc.want)
		}
	}

	// JOIN between a local view and another protected table.
	multiProt := map[string]Protection{
		"sales.main.orders":            {Filter: "id = 1", Masks: map[string]string{"amount": "0"}},
		"sales.main.salaries":          {Filter: "name = 'alice'", Masks: map[string]string{"value": "-1"}},
		"sales.analytics.local_orders": {Filter: "id = 2", Masks: map[string]string{"amount": "99"}},
	}
	rows, err := runProtected(e, "SELECT v.id, v.amount, s.name, s.value FROM v_orders v CROSS JOIN salaries s", multiProt)
	if err != nil || fmt.Sprint(rows) != "[[1 0 alice -1]]" {
		t.Errorf("view join protected table: got %v err=%v, want [[1 0 alice -1]]", rows, err)
	}
	// View in non-default schema referencing a 1-part protected table in its own schema.
	if rows, err := runProtected(e, "SELECT id, amount FROM analytics.v_local", multiProt); err != nil || fmt.Sprint(rows) != "[[2 99]]" {
		t.Errorf("analytics.v_local: got %v err=%v, want [[2 99]]", rows, err)
	}

	// DESCRIBE on a view over a protected table.
	if rows, err := runProtected(e, "DESCRIBE v_aliased", nil); err != nil || len(rows) != 2 {
		t.Errorf("DESCRIBE v_aliased: got %v err=%v", rows, err)
	}

	// TABLESAMPLE on a view over a protected table MUST be refused.
	if _, err := runProtected(e, "SELECT * FROM v_orders TABLESAMPLE 50%", nil); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "TABLESAMPLE") {
		t.Errorf("TABLESAMPLE on view: got %v, want ErrForbidden with TABLESAMPLE", err)
	}

	// Table macro reading a protected table MUST STILL be refused.
	if _, err := runProtected(e, "SELECT * FROM m_orders()", nil); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "indirectly") {
		t.Errorf("table macro: got %v, want ErrForbidden with indirectly", err)
	}

	// Exceeding maxViewDepth MUST fail closed.
	prev := "orders"
	for i := range maxViewDepth + 1 {
		name := fmt.Sprintf("v_depth_%d", i)
		if _, err := e.db.Exec(fmt.Sprintf("CREATE VIEW sales.main.%s AS SELECT * FROM %s", name, prev)); err != nil {
			t.Fatal(err)
		}
		prev = name
	}
	if _, err := runProtected(e, "SELECT * FROM "+prev, nil); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "nesting depth") {
		t.Errorf("deep nested view: got %v, want ErrForbidden with nesting depth", err)
	}

	// DDL via Engine.Query clears the rewrite cache so updated views apply immediately.
	if _, _, err := run(e, Request{SQL: "CREATE OR REPLACE VIEW sales.main.v_orders AS SELECT id, amount + 5 AS amount FROM orders"}, nil); err != nil {
		t.Fatalf("redefine view via Query: %v", err)
	}
	if rows, err := runProtected(e, "SELECT id, amount FROM v_orders ORDER BY id", nil); err != nil || fmt.Sprint(rows) != "[[1 5]]" {
		t.Errorf("after CREATE OR REPLACE VIEW: got %v err=%v, want [[1 5]]", rows, err)
	}
}

func TestCheckProtection(t *testing.T) {
	e := newEngine(t, Options{})
	ctx := context.Background()
	if err := e.CheckProtection(ctx, "sales.main.orders", Protection{Filter: "id > 0", Masks: map[string]string{"amount": "0"}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Protection{{Filter: "nope > 0"}, {Masks: map[string]string{"nope": "0"}}, {Filter: "id >"}} {
		if err := e.CheckProtection(ctx, "sales.main.orders", p); err == nil {
			t.Errorf("%+v accepted", p)
		}
	}
	if err := e.CheckProtection(ctx, "orders", Protection{}); err == nil {
		t.Error("unqualified table accepted")
	}
}

func TestProtectRechecksViewDefinition(t *testing.T) {
	e := newEngine(t, Options{})
	if _, err := e.db.Exec("CREATE VIEW sales.crm.v AS SELECT id FROM sales.crm.clients"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT count(*) FROM orders, crm.v"
	for i := range 2 {
		if rows, err := runProtected(e, q, nil); err != nil || fmt.Sprint(rows) != "[[0]]" {
			t.Fatalf("run %d: %v %v", i, rows, err)
		}
	}
	if _, err := e.db.Exec("CREATE OR REPLACE VIEW sales.crm.v AS SELECT id FROM sales.main.orders"); err != nil {
		t.Fatal(err)
	}
	if rows, err := runProtected(e, q, nil); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("redefined view: %v %v", rows, err)
	}
	prot := map[string]Protection{"sales.main.orders": {Filter: "id = 2"}}
	if rows, err := runProtected(e, "SELECT id FROM orders", prot); err != nil || fmt.Sprint(rows) != "[[2]]" {
		t.Fatalf("different protection: %v %v", rows, err)
	}
	if rows, err := runProtected(e, "SELECT id FROM orders", nil); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("original protection: %v %v", rows, err)
	}
}

func TestProtectRejectsOpaqueSourcesWithUnusedBranches(t *testing.T) {
	e := newEngine(t, Options{})
	for _, ddl := range []string{
		"CREATE MACRO sales.main.constant_rows() AS TABLE SELECT 1 AS id",
		"CREATE MACRO sales.main.ignore_arg(x) AS true",
	} {
		if _, err := e.db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		"WITH u AS (SELECT 1) SELECT * FROM orders, query('SELECT 1')",
		"WITH u AS (SELECT 1) SELECT * FROM orders, constant_rows()",
		"SELECT * FROM orders WHERE ignore_arg((SELECT count(*) FROM range(1)))",
		"SELECT * FROM query_table('sales.crm.clients')",
	} {
		if _, err := runProtected(e, query, nil); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: got %v, want ErrForbidden", query, err)
		}
	}
	// The same unused branch with ordinary SQL can still be protected.
	if rows, err := runProtected(e, "WITH u AS (SELECT * FROM orders) SELECT id FROM orders", nil); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("ordinary SELECT with unused CTE: %v %v", rows, err)
	}
}

// A macro the caller created must never stand in for a function of a rule.
func TestRuleFunctionsCannotBeShadowed(t *testing.T) {
	e := newEngine(t, Options{})
	prot := map[string]Protection{"sales.main.orders": {Filter: "getvariable('curral_user') = 'boss' AND lower('A') = 'a'"}}
	req := Request{SQL: "SELECT id FROM sales.main.orders", User: "analyst", Protect: &prot}
	if _, rows, err := run(e, req, nil); err != nil || len(rows) != 0 {
		t.Fatalf("before the macro: %v %v", rows, err)
	}
	for _, ddl := range []string{"CREATE MACRO sales.main.getvariable(x) AS 'boss'", "CREATE MACRO sales.main.lower(x) AS 'a'"} {
		if _, _, err := run(e, Request{SQL: ddl}, allowAll); err != nil {
			t.Fatal(err)
		}
		if _, rows, err := run(e, req, nil); len(rows) != 0 || (err != nil && !errors.Is(err, ErrForbidden)) {
			t.Errorf("%s changed the rule: %v %v", ddl, rows, err)
		}
	}
}

func TestProtectQuotedTableName(t *testing.T) {
	e := newEngine(t, Options{})
	for _, name := range []string{`"With space"`, `"A.B"`, `"Has""Quote"`} {
		if _, err := e.db.Exec("CREATE TABLE sales.main." + name + " AS SELECT * FROM sales.main.orders"); err != nil {
			t.Fatal(err)
		}
		prot := map[string]Protection{"sales.main." + name: {Filter: "id = 1", Masks: map[string]string{"amount": "0"}}}
		q := "SELECT id, amount FROM sales.main." + name
		if rows, err := runProtected(e, q, prot); err != nil || fmt.Sprint(rows) != "[[1 0]]" {
			t.Errorf("%s: %v %v", name, rows, err)
		}
	}
}

func TestProtectRejectsViewKey(t *testing.T) {
	e := newEngine(t, Options{})
	p := Protection{Filter: "id = 1"}
	if err := e.CheckProtection(context.Background(), "sales.main.big_orders", p); err == nil || !strings.Contains(err.Error(), "physical table") {
		t.Fatalf("view validation: %v", err)
	}
	for _, sql := range []string{"SELECT * FROM big_orders", "SHOW big_orders", "DESCRIBE big_orders"} {
		if _, err := runProtected(e, sql, map[string]Protection{"sales.main.big_orders": p}); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: got %v, want ErrForbidden", sql, err)
		}
	}
}

func TestLRU(t *testing.T) {
	c := newLRU[int](2)
	c.put("a", 1)
	c.put("b", 2)
	c.get("a") // a is now most recent
	c.put("c", 3)
	if _, ok := c.get("b"); ok {
		t.Fatal("b should have been evicted")
	}
	if v, ok := c.get("a"); !ok || v != 1 || c.len() != 2 {
		t.Fatalf("a=%v ok=%v len=%d", v, ok, c.len())
	}
}

func TestUsesSessionVariables(t *testing.T) {
	e := newEngine(t, Options{})
	if _, err := e.db.Exec("CREATE MACRO sales.main.my_user() AS getvariable('curral_user')"); err != nil {
		t.Fatal(err)
	}
	conn, _ := e.db.Conn(context.Background())
	defer conn.Close()
	for filter, want := range map[string]bool{
		"id > 1":                                  false,
		"upper(CAST(id AS VARCHAR)) <> 'x'":       false,
		"getvariable('curral_user') = 'ana'":      true,
		"GETVARIABLE('curral_roles') IS NOT NULL": true,
		"sales.main.my_user() = 'ana'":            true, // a user macro might read variables
	} {
		var got bool
		err := conn.Raw(func(dc any) error {
			ctx := context.Background()
			c := dc.(*duckdb.Conn)
			name := NewTableName("sales", "main", "orders")
			stmts, err := parseSQL(ctx, c, protectionSQL(name.String(), Protection{Filter: filter}))
			if err != nil {
				return err
			}
			calls := map[functionRef]bool{}
			if err := e.bindRule(ctx, c, stmts[0], name, calls, map[TableName]bool{}); err != nil {
				return err
			}
			got, err = e.verifyFunctions(ctx, c, calls, true, 0)
			return err
		})
		if err != nil || got != want {
			t.Errorf("%s: got %v, err %v, want %v", filter, got, err, want)
		}
	}
	// A filter through a user macro still sees the caller.
	prot := map[string]Protection{"sales.main.orders": {Filter: "sales.main.my_user() = 'ana'"}}
	if rows, err := runProtected(e, "SELECT count(*) FROM orders", prot); err != nil || fmt.Sprint(rows) != "[[2]]" {
		t.Fatalf("macro filter: %v %v", rows, err)
	}
}

func TestUnprotectedQueriesWithRules(t *testing.T) {
	e := newEngine(t, Options{})
	for sql, want := range map[string]string{
		"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM r WHERE x < 3) SELECT sum(x) FROM r": "[[6]]",
		"SELECT * FROM (VALUES (1)) v(x)": "[[1]]",
		"WITH RECURSIVE r(x) AS (SELECT count(*) FROM salaries UNION ALL SELECT x + 1 FROM r WHERE x < 2) SELECT sum(x) FROM r": "[[3]]",
	} {
		rows, err := runProtected(e, sql, nil)
		if err != nil || fmt.Sprint(rows) != want {
			t.Errorf("%s: got %v %v, want %s", sql, rows, err, want)
		}
	}
}

func TestRecursiveProtectedQueryRefused(t *testing.T) {
	e := newEngine(t, Options{})
	sql := "WITH RECURSIVE r(x) AS (SELECT id FROM orders UNION ALL SELECT x + 1 FROM r WHERE x < 3) SELECT sum(x) FROM r"
	if _, err := runProtected(e, sql, nil); !errors.Is(err, ErrForbidden) {
		t.Errorf("recursive query over protected table: %v", err)
	}
}

func TestTrustedRulePhysicalDependencies(t *testing.T) {
	e := newEngine(t, Options{})
	prot := map[string]Protection{"sales.main.orders": {
		Filter: "id = (SELECT min(id) FROM sales.main.orders)",
	}}
	q := "WITH orders AS (SELECT 2 AS id) SELECT id FROM sales.main.orders"
	if rows, err := runProtected(e, q, prot); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("rule reading its own physical table: %v %v", rows, err)
	}
	if _, err := e.db.Exec("CREATE TABLE sales.main.acl AS SELECT 1 AS id"); err != nil {
		t.Fatal(err)
	}
	prot["sales.main.orders"] = Protection{Filter: "id IN (SELECT id FROM acl)"}
	q = "WITH acl AS (SELECT 2 AS id) SELECT id FROM sales.main.orders"
	if rows, err := runProtected(e, q, prot); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("caller CTE changed ACL binding: %v %v", rows, err)
	}

	prot["sales.main.orders"] = Protection{Filter: "id = (SELECT min(id) FROM big_orders)"}
	if _, err := runProtected(e, "SELECT id FROM orders", prot); !errors.Is(err, ErrForbidden) {
		t.Fatalf("rule reading a view: %v", err)
	}
}

func TestRuleBindingsUseDefaultCatalog(t *testing.T) {
	dir := t.TempDir()
	defaultPath := filepath.Join(dir, "sales.duckdb")
	otherPath := filepath.Join(dir, "branch.duckdb")
	seed(t, defaultPath,
		"CREATE TABLE orders AS SELECT * FROM (VALUES (1, 10), (2, 20)) t(id, amount)",
		"CREATE TABLE acl AS SELECT 1 AS id, 101 AS marker",
		"CREATE MACRO acl_id() AS 1",
	)
	seed(t, otherPath,
		"CREATE TABLE acl AS SELECT 2 AS id, 202 AS marker",
		"CREATE TABLE other_acl AS SELECT 2 AS id",
		"CREATE MACRO acl_id() AS 2",
	)
	ctx := context.Background()
	e, err := Open(ctx, &config.Catalog{
		Default: "sales",
		Databases: []config.Database{
			{Name: "sales", Path: defaultPath},
			{Name: "branch", Path: otherPath},
		},
	}, Options{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	const table = "sales.main.orders"
	for _, tc := range []struct {
		name string
		rule Protection
		want string
	}{
		{
			name: "default ACL",
			rule: Protection{
				Filter: "id IN (SELECT id FROM acl)",
				Masks:  map[string]string{"amount": "(SELECT max(marker) FROM acl)"},
			},
			want: "[[1 101]]",
		},
		{
			name: "qualified ACL",
			rule: Protection{
				Filter: "id IN (SELECT id FROM branch.main.acl)",
				Masks:  map[string]string{"amount": "(SELECT max(marker) FROM branch.main.acl)"},
			},
			want: "[[2 202]]",
		},
		{
			name: "qualified macro",
			rule: Protection{Filter: "id = sales.main.acl_id()"},
			want: "[[1 10]]",
		},
		{name: "ACL missing in default catalog", rule: Protection{Filter: "id IN (SELECT id FROM other_acl)"}},
		{name: "unqualified macro", rule: Protection{Filter: "id = acl_id()"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := e.CheckProtection(ctx, table, tc.rule)
			if (err == nil) != (tc.want != "") {
				t.Fatalf("rule validation: %v", err)
			}
			prot := map[string]Protection{table: tc.rule}
			for _, db := range []string{"sales", "branch"} {
				_, rows, err := run(e, Request{
					SQL: "SELECT id, amount FROM " + table + " ORDER BY id", Database: db, Protect: &prot,
				}, nil)
				if tc.want == "" {
					if !errors.Is(err, ErrForbidden) {
						t.Errorf("database %s: expected refusal, got %v %v", db, rows, err)
					}
				} else if err != nil || fmt.Sprint(rows) != tc.want {
					t.Errorf("database %s: got %v %v, want %s", db, rows, err, tc.want)
				}
			}
		})
	}
}

func TestProtectedLocalViewWithRemoteCatalog(t *testing.T) {
	e := newEngine(t, Options{})
	// The fixture has multiple attached catalogs. Mark the unused one
	// remote to exercise source resolution without live R2 credentials.
	for i := range e.databases {
		if e.databases[i].Name == "logs" {
			e.databases[i].Type = "iceberg"
		}
	}
	if _, err := e.db.Exec("CREATE VIEW sales.main.local_orders AS SELECT * FROM sales.main.orders"); err != nil {
		t.Fatal(err)
	}
	rows, err := runProtected(e, "SELECT id, amount FROM local_orders", nil)
	if err != nil || fmt.Sprint(rows) != "[[1 0]]" {
		t.Fatalf("local view with remote catalog: %v %v", rows, err)
	}
}

func TestLocalViewLookupScansOnlyItsCatalog(t *testing.T) {
	e := newEngine(t, Options{})
	var kind, profile string
	err := e.db.QueryRow("EXPLAIN ANALYZE "+localViewSQL, "sales", "main", "big_orders").Scan(&kind, &profile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, "Catalogs Scanned: 1/") {
		t.Fatalf("view lookup did not limit the catalog scan:\n%s", profile)
	}
}
