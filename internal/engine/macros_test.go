package engine

import (
	"context"
	"testing"
	"time"
)

func TestProtectedQueriesSeeMacroChangesAtOnce(t *testing.T) {
	e := newEngine(t, Options{MaxConcurrency: 4})
	prot := map[string]Protection{"sales.main.orders": {Filter: "id > 0"}}
	const query = "SELECT abs(id) FROM orders"
	read := func() error { _, err := runProtected(e, query, prot); return err }
	admin := func(sql string) {
		t.Helper()
		if _, _, err := run(e, Request{SQL: sql}, allowAll); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for range 3 {
		if err := read(); err != nil {
			t.Fatal(err)
		}
		if !e.macros.loaded {
			t.Fatal("the macros were not kept")
		}
		admin("CREATE MACRO abs(x) AS (SELECT max(id) FROM orders)")
		if err := read(); err == nil {
			t.Fatal("a macro shadowing a built-in function was not noticed")
		}
		admin("CREATE OR REPLACE MACRO abs(x) AS x")
		if err := read(); err == nil {
			t.Fatal("a replaced macro was not noticed")
		}
		admin("DROP MACRO abs")
	}
}

// A list may be used or stored only if no macro change started or was running
// since before the transaction began.
func TestMacroCacheGenerations(t *testing.T) {
	var m macroCache
	list := []macroDef{{name: "m"}}
	hit := func(ctx context.Context) bool { _, ok := m.get(ctx); return ok }

	old := m.pin(t.Context())
	m.put(old, list)
	if !hit(old) || hit(t.Context()) {
		t.Fatal("only a pinned request may use the list")
	}
	done := m.change()
	during := m.pin(t.Context())
	m.put(during, list)
	m.put(old, list)
	if hit(old) || hit(during) {
		t.Fatal("list used while a change is committed")
	}
	done()
	after := m.pin(t.Context())
	m.put(old, list)
	m.put(during, list)
	if hit(old) || hit(during) || hit(after) {
		t.Fatal("a request from before the change filled the cache")
	}
	m.put(after, list)
	if !hit(after) || hit(old) {
		t.Fatal("the new generation was not kept apart")
	}
}

// A listing of slow lakes holds the metadata turn; protected queries go on.
func TestProtectedQueriesDoNotWaitForListing(t *testing.T) {
	e := newEngine(t, Options{MaxConcurrency: 4, QueryTimeout: 5 * time.Second})
	prot := map[string]Protection{"sales.main.orders": {Filter: "id > 0"}}
	const query = "SELECT count(*) FROM orders"
	if _, err := runProtected(e, query, prot); err != nil {
		t.Fatal(err)
	}
	release, err := e.acquireMetadata(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := runProtected(e, query, prot); err != nil {
		t.Fatalf("protected query waited for the listing: %v", err)
	}
}
