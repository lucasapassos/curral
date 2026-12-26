package engine

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

func TestTableHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".table-history")
	e := newEngine(t, Options{TableHistory: path})
	run := func(who, sql string) {
		t.Helper()
		if err := e.Query(context.Background(), Request{SQL: sql, Identity: who},
			func(context.Context, Inspection) error { return nil }, func([]Column, Rows) error { return nil }); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	check := func(step string, dropped, replaced bool) {
		t.Helper()
		var fresh tableHistory
		if err := fresh.load(path); err != nil {
			t.Fatal(err)
		}
		const name = "sales.main.orders"
		_, r := e.ReplacedTables()[name]
		_, fd := fresh.Dropped[name]
		_, fr := fresh.Replaced[name]
		if d := slices.Contains(e.DroppedTables(), name); d != dropped || r != replaced || fd != dropped || fr != replaced {
			t.Fatalf("%s: dropped %v (file %v), replaced %v (file %v); want %v, %v", step, d, fd, r, fr, dropped, replaced)
		}
	}
	run("a", "DROP TABLE Orders")
	check("drop", true, false)
	run("b", "DROP TABLE IF EXISTS orders")
	run("a", "CREATE TABLE orders(id INT)")
	check("rebuilt by the same", false, false)
	run("b", "CREATE OR REPLACE TABLE orders(id INT)")
	check("replaced in place", false, false)
	run("a", "ALTER TABLE orders RENAME TO old_orders")
	check("renamed away", true, false)
	run("b", "EXPLAIN CREATE TABLE orders(id INT)")
	check("only explained", true, false)
	run("b", "CREATE TABLE fresh(id INT)")
	run("b", "ALTER TABLE fresh RENAME TO orders")
	check("another one renamed to it", false, true)
}

func TestMisspelledNames(t *testing.T) {
	e := newEngine(t, Options{})
	got, err := e.MisspelledNames(context.Background(), []string{
		"sales.main.orders", "sales.main.Orders", `sales.main."orders"`, "sales.CRM.", "sales.crm.",
		"sales", "SELECT", "other.main.Orders", "sales.main.missing", "a.b",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []NameSpelling{
		{"sales.main.Orders", "sales.main.orders"}, {`sales.main."orders"`, "sales.main.orders"}, {"sales.CRM.", "sales.crm"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestComputedNextval(t *testing.T) {
	e := newEngine(t, Options{})
	run := func(sql string) error {
		return e.Query(context.Background(), Request{SQL: sql}, func(context.Context, Inspection) error { return nil },
			func([]Column, Rows) error { return nil })
	}
	for _, sql := range []string{"CREATE SEQUENCE ids", "SELECT nextval('ids')", "SELECT 'nextval(x)' AS nextval"} {
		if err := run(sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		"SELECT nextval('i' || 'ds')", "SELECT NEXTVAL(lower('IDS'))", `SELECT "nextval"(n) FROM (SELECT 'ids' AS n)`,
		"CREATE MACRO advance(n) AS nextval(n)",
	} {
		if err := run(sql); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: %v, want it refused", sql, err)
		}
	}
}
