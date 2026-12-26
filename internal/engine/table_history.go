package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// tableHistory tells a rebuilt table from another one under the same name.
// DuckDB has no table identity that outlives a DROP or a restart, so the
// identity here is who made the change: a table dropped and created again by
// the same person or key is the same table, as in jobs that rebuild tables
// every day; created by someone else, it is another table, and what was
// written about the old one is not about it. Changes made outside curral are
// not seen.
type tableHistory struct {
	mu   sync.RWMutex
	path string // empty: kept in memory only
	historyData
}

type historyData struct {
	// Dropped names that have not been created again.
	Dropped map[string]droppedTable `json:"dropped"`
	// Names created again by someone other than who dropped them, and when.
	Replaced map[string]time.Time `json:"replaced"`
}

type droppedTable struct {
	By string    `json:"by"` // hash of the identity
	At time.Time `json:"at"`
}

// maxTableHistory bounds each list; the oldest names go first.
const maxTableHistory = 10_000

func (h *tableHistory) load(path string) error {
	h.path = path
	h.Dropped, h.Replaced = map[string]droppedTable{}, map[string]time.Time{}
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(b, &h.historyData)
	}
	if err != nil {
		return fmt.Errorf("table history %s: %w", path, err)
	}
	if h.Dropped == nil {
		h.Dropped = map[string]droppedTable{}
	}
	if h.Replaced == nil {
		h.Replaced = map[string]time.Time{}
	}
	return nil
}

// save replaces the file. Callers hold mu.
func (h *tableHistory) save() error {
	if h.path == "" {
		return nil
	}
	b, err := json.Marshal(h.historyData)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(h.path), filepath.Base(h.path)+".*.tmp") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), h.path)
}

// record notes a committed change. Callers hold mu.
func (h *tableHistory) record(ch tableChange, by string, now time.Time) (replaced []string) {
	for _, name := range ch.dropped {
		// A name already here has no table: DROP ... IF EXISTS must not
		// change who dropped the last one.
		if _, gone := h.Dropped[name]; !gone {
			h.Dropped[name] = droppedTable{By: by, At: now}
		}
	}
	for _, name := range ch.created {
		if old, gone := h.Dropped[name]; gone {
			delete(h.Dropped, name)
			if old.By != by {
				h.Replaced[name] = now
				replaced = append(replaced, name)
			}
		}
	}
	trimOldest(h.Dropped, func(d droppedTable) time.Time { return d.At })
	trimOldest(h.Replaced, func(t time.Time) time.Time { return t })
	return replaced
}

func trimOldest[V any](m map[string]V, at func(V) time.Time) {
	for len(m) > maxTableHistory {
		var oldest string
		var when time.Time
		for name, v := range m {
			if t := at(v); oldest == "" || t.Before(when) {
				oldest, when = name, t
			}
		}
		delete(m, oldest)
	}
}

// DroppedTables returns the names, in lower case and without quotes, of the
// tables and views dropped through curral and not created again.
func (e *Engine) DroppedTables() []string {
	e.history.mu.RLock()
	defer e.history.mu.RUnlock()
	names := make([]string, 0, len(e.history.Dropped))
	for name := range e.history.Dropped {
		names = append(names, name)
	}
	return names
}

// ReplacedTables returns the names that now belong to another table, created
// by someone other than who dropped the previous one, and since when.
func (e *Engine) ReplacedTables() map[string]time.Time {
	e.history.mu.RLock()
	defer e.history.mu.RUnlock()
	out := make(map[string]time.Time, len(e.history.Replaced))
	for name, at := range e.history.Replaced {
		out[name] = at
	}
	return out
}

type tableChange struct{ dropped, created []string }

// tableChangeOf reads what a statement does to table and view names. targets
// are the ones its inspection found.
func tableChangeOf(query string, targets []string) (ch tableChange) {
	if inner, _, ok := stripExplain(query); ok {
		query = inner
	}
	tokens, ok := tokenize(query)
	if !ok || len(targets) == 0 {
		return ch
	}
	var names []string
	for _, t := range targets {
		parts, err := tableDisplayParts(t)
		if err != nil {
			return ch
		}
		names = append(names, foldIdentifier(strings.Join(parts[:], ".")))
	}
	c := cursor{toks: tokens}
	switch {
	case c.accept("DROP"):
		if c.accept("TABLE", "VIEW") {
			ch.dropped = names
		}
	case c.accept("ALTER"):
		if !c.accept("TABLE", "VIEW") {
			return ch
		}
		if c.accept("IF") {
			c.accept("EXISTS")
		}
		old, ok := c.targetName()
		if !ok || !c.accept("RENAME") || !c.accept("TO") {
			return ch
		}
		to, ok := c.targetName()
		if !ok || foldIdentifier(to[0]) == foldIdentifier(old[len(old)-1]) {
			return ch
		}
		ch.dropped, ch.created = named(names, old), named(names, to)
	case c.accept("CREATE"):
		if c.accept("OR") {
			c.accept("REPLACE")
		}
		if !c.accept("TABLE", "VIEW") {
			return ch
		}
		if c.accept("IF") {
			c.accept("NOT")
			c.accept("EXISTS")
		}
		// The targets may also have a sequence that the statement advances.
		if name, ok := c.targetName(); ok {
			ch.created = named(names, name)
		}
	}
	return ch
}

// named keeps the targets, which come sorted, that a written name can mean.
func named(targets, written []string) (out []string) {
	suffix := "." + foldIdentifier(strings.Join(written, "."))
	for _, t := range targets {
		if strings.HasSuffix("."+t, suffix) {
			out = append(out, t)
		}
	}
	return out
}

// commit ends the transaction and records what it did to table names. The
// lock spans both, so no reader sees one without the other.
func (e *Engine) commit(ctx context.Context, conn *sql.Conn, ch tableChange, identity string) error {
	if len(ch.dropped) == 0 && len(ch.created) == 0 {
		_, err := conn.ExecContext(ctx, "COMMIT")
		return err
	}
	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	if len(ch.dropped) == 0 && !slices.ContainsFunc(ch.created, func(name string) bool {
		_, gone := h.Dropped[name]
		return gone
	}) {
		return nil // a new name, or a table replaced in place
	}
	sum := sha256.Sum256([]byte(identity))
	for _, name := range h.record(ch, hex.EncodeToString(sum[:]), time.Now().UTC()) {
		e.log.Warn("table created again by someone other than who dropped it: documents about the old one are kept from readers until an admin saves them again", "table", name)
	}
	if err := h.save(); err != nil {
		// The change is committed: keep it in memory and say so.
		e.log.Error("table history not saved; it is lost on a restart", "file", h.path, "err", err)
	}
	return nil
}
