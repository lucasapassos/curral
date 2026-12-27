package engine

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSnapshotTableStoredColumnsOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.duckdb")
	seed(t, path,
		"CREATE TABLE orders(id BIGINT, amount BIGINT DEFAULT 0)",
		"CREATE VIEW order_view AS SELECT * FROM orders",
		"CREATE TABLE volatile_key(amount BIGINT, id BIGINT GENERATED ALWAYS AS (floor(random() * 100)))",
		"CREATE TABLE derived_value(id BIGINT, amount AS (id + 1))",
		"CREATE SCHEMA other",
		"CREATE TABLE other.orders(id BIGINT, amount BIGINT, extra AS (42))",
	)
	db, err := sql.Open("duckdb", path+"?access_mode=read_only")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &Engine{db: db}
	for _, tc := range []struct {
		schema, table string
		want          bool
	}{
		{"main", "orders", true},
		{"main", "order_view", false},
		{"main", "volatile_key", false},
		{"main", "derived_value", false},
		{"other", "orders", false},
		{"main", "missing", false},
	} {
		if got := e.SnapshotTable(t.Context(), "snapshot", tc.schema, tc.table); got != tc.want {
			t.Errorf("SnapshotTable(%s.%s) = %t, want %t", tc.schema, tc.table, got, tc.want)
		}
	}
}
