package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

// macroDef is one macro of a local catalog.
type macroDef struct{ catalog, schema, name, kind, body string }

// macroCache keeps the macros of the local catalogs between requests. DuckDB
// lists functions by walking every attached catalog, lakes included, whatever
// the filter, so protected queries must not do it each time.
//
// A stale list would let a new macro shadow a built-in function unnoticed, so
// an entry is used only by a transaction that sees exactly the same macros.
// Every commit that may change them moves gen before it starts and is counted
// in changing until it ends. A request notes gen before its transaction
// begins; if gen is still the same when the list is read or stored, no such
// commit started or was running in between.
type macroCache struct {
	mu       sync.Mutex
	gen      uint64
	changing int
	loaded   bool // list belongs to gen
	list     []macroDef
}

type macroGenKey struct{}

// pin notes the current generation in ctx. Call it before BEGIN. Without it,
// or while a change is being committed, the macros are read from the catalog.
func (m *macroCache) pin(ctx context.Context) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changing > 0 {
		return ctx
	}
	return context.WithValue(ctx, macroGenKey{}, m.gen)
}

// change brackets a commit that may alter macros.
func (m *macroCache) change() (done func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	m.changing++
	m.loaded, m.list = false, nil
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.changing--
	}
}

func (m *macroCache) get(ctx context.Context) ([]macroDef, bool) {
	gen, pinned := ctx.Value(macroGenKey{}).(uint64)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !pinned || gen != m.gen || !m.loaded {
		return nil, false
	}
	return m.list, true
}

func (m *macroCache) put(ctx context.Context, list []macroDef) {
	gen, pinned := ctx.Value(macroGenKey{}).(uint64)
	m.mu.Lock()
	defer m.mu.Unlock()
	if pinned && gen == m.gen {
		m.loaded, m.list = true, list
	}
}

// keepsMacros are the statements that cannot create, change or drop a macro.
var keepsMacros = map[duckdb.StmtType]bool{
	duckdb.STATEMENT_TYPE_SELECT: true,
	duckdb.STATEMENT_TYPE_INSERT: true,
	duckdb.STATEMENT_TYPE_UPDATE: true,
	duckdb.STATEMENT_TYPE_DELETE: true,
}

// localMacros lists the macros of the local catalogs as c's transaction sees
// them. The slice is shared: do not change it.
func (e *Engine) localMacros(ctx context.Context, c *duckdb.Conn) ([]macroDef, error) {
	if list, ok := e.macros.get(ctx); ok {
		return list, nil
	}
	release, err := e.acquireMetadata(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if list, ok := e.macros.get(ctx); ok {
		return list, nil // loaded while this request waited
	}
	catalogs := []string{"'system'", "'memory'", "'temp'"}
	for _, db := range e.databases {
		if db.Type == "duckdb" {
			catalogs = append(catalogs, quoteString(db.Name))
		}
	}
	raw, err := scalarString(ctx, c, `SELECT coalesce(system.main.to_json(system.main.list([database_name, schema_name,
		function_name, function_type, cast(macro_definition AS VARCHAR)]))::VARCHAR, '[]')
		FROM system.main.duckdb_functions()
		WHERE database_name IN (`+strings.Join(catalogs, ",")+`) AND function_type IN ('macro', 'table_macro')`)
	if err != nil {
		return nil, err
	}
	var found [][5]string
	if err := json.Unmarshal([]byte(raw), &found); err != nil {
		return nil, err
	}
	list := make([]macroDef, len(found))
	for i, f := range found {
		list[i] = macroDef{f[0], f[1], f[2], f[3], f[4]}
	}
	e.macros.put(ctx, list)
	return list, nil
}
