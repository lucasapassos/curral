package engine

import (
	"context"
	"database/sql"
	"strings"
	"sync"
)

// retiredTables tracks names dropped through this engine. Without a stable
// catalog object identity, an old document cannot bind to their replacements.
type retiredTables struct {
	mu    sync.RWMutex
	names map[string]bool
}

// RetiredTableNames returns the legacy document names of relations dropped
// through this engine, including names that have since been reused.
func (e *Engine) RetiredTableNames() []string {
	e.retired.mu.RLock()
	defer e.retired.mu.RUnlock()
	names := make([]string, 0, len(e.retired.names))
	for name := range e.retired.names {
		names = append(names, name)
	}
	return names
}

func (e *Engine) commitWithRetiredTables(ctx context.Context, conn *sql.Conn, query string, dropped []string) error {
	if len(dropped) == 0 {
		_, err := conn.ExecContext(ctx, "COMMIT")
		return err
	}
	if inner, _, ok := stripExplain(query); ok {
		query = inner
	}
	tokens, ok := tokenize(query)
	cur := cursor{toks: tokens}
	if !ok || !cur.accept("DROP") || !cur.accept("TABLE", "VIEW") {
		_, err := conn.ExecContext(ctx, "COMMIT")
		return err
	}
	e.retired.mu.Lock()
	defer e.retired.mu.Unlock()
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	if e.retired.names == nil {
		e.retired.names = map[string]bool{}
	}
	for _, name := range dropped {
		if parts, err := tableDisplayParts(name); err == nil {
			e.retired.names[strings.Join(parts[:], ".")] = true
		}
	}
	return nil
}
