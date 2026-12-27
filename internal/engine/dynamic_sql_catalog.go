package engine

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// storedDynamicSQL lists the local views and macros whose definition reaches
// a blocked dynamic SQL function, directly or through another one. DuckDB
// expands them while binding and the plan omits the function, so statements
// are refused by name.
//
// The list is complete once the server has started: rejectDynamicSQL refuses
// to create, replace or rename such an object, and ATTACH is always denied.
type storedDynamicSQL struct {
	mu      sync.RWMutex
	objects map[storedObject]string // function, or "" when it could not be checked
}

type storedObject struct {
	macro bool
	name  TableName
}

type storedDefinition struct {
	storedObject
	kind, database, schema, display, sql string
}

// rejectDynamicSQL refuses direct calls and any mention of a stored object
// that makes one. Names are compared without their catalog and schema: an
// object of the same name elsewhere is refused too, until the listed one is
// migrated.
func (e *Engine) rejectDynamicSQL(query string) error {
	if err := rejectDirectDynamicSQL(query); err != nil {
		return err
	}
	name, ambiguous := e.stored.mentioned(query)
	if ambiguous {
		return fmt.Errorf("%w: cannot check the statement for views and macros that run dynamic SQL", ErrForbidden)
	}
	if name != "" {
		return fmt.Errorf("%w: %s names a view or macro that runs dynamic SQL: drop it and write its SQL directly", ErrForbidden, name)
	}
	return nil
}

func (s *storedDynamicSQL) mentioned(query string) (name string, ambiguous bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.objects) == 0 {
		return "", false
	}
	toks, ok := tokenize(normalizeSQLWhitespace(query))
	if !ok {
		return "", true
	}
	if (&cursor{toks: toks}).accept("DROP") {
		return "", false // removes objects, never expands one
	}
	views, macros := map[string]bool{}, map[string]bool{}
	for o := range s.objects {
		if o.macro {
			macros[strings.ToLower(o.name[2])] = true
		} else {
			views[strings.ToLower(o.name[2])] = true
		}
	}
	for i, t := range toks {
		// DuckDB also takes a string where it expects a name: FROM 'v'.
		if t.kind != tokWord && t.kind != tokQuoted && t.kind != tokString {
			continue
		}
		n := strings.ToLower(t.text)
		if views[n] || macros[n] && hasPunct(toks, i+1, "(") {
			return t.text, false
		}
	}
	return "", false
}

func (s *storedDynamicSQL) add(o storedObject, function string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.objects == nil {
		s.objects = map[storedObject]string{}
	}
	s.objects[o] = function
}

// dropView forgets views removed by a committed DROP VIEW. Requests that
// began earlier were checked before their snapshot, with the view listed.
// Macros stay listed until a restart: one name can hold a scalar and a table
// macro, dropped separately.
func (s *storedDynamicSQL) dropView(query string, targets []string) {
	toks, ok := tokenize(normalizeSQLWhitespace(query))
	c := cursor{toks: toks}
	if !ok || !c.accept("DROP") || !c.accept("VIEW") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range targets {
		if name, err := ParseTableName(t); err == nil {
			delete(s.objects, storedObject{name: name})
		}
	}
}

// reaches reports the blocked function a definition leads to.
func (e *Engine) reaches(definition string) (function string, found bool) {
	function, ambiguous := directDynamicSQL(definition)
	if function != "" || ambiguous {
		return function, true
	}
	name, ambiguous := e.stored.mentioned(definition)
	if name != "" {
		return "through " + name, true
	}
	return "", ambiguous
}

// findStoredDynamicSQL fills the list from the attached catalogs. It must run
// while only DuckDB files are attached: listing a remote catalog's objects is
// slow and can crash the process on Iceberg.
func (e *Engine) findStoredDynamicSQL(ctx context.Context, conn *sql.Conn) error {
	var nativeOnly bool
	if err := conn.QueryRowContext(ctx,
		"SELECT count(*) FILTER (WHERE type <> 'duckdb') = 0 FROM system.main.duckdb_databases()",
	).Scan(&nativeOnly); err != nil {
		return err
	}
	if !nativeOnly {
		return fmt.Errorf("a remote catalog is attached before the check")
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT 'view' AS kind, database_name, schema_name, view_name AS name, sql AS definition
		FROM system.main.duckdb_views() WHERE NOT internal
		UNION ALL
		SELECT 'macro', database_name, schema_name, function_name, macro_definition
		FROM system.main.duckdb_functions()
		WHERE NOT internal AND function_type IN ('macro', 'table_macro')
		ORDER BY 2, 3, 4, 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending []storedDefinition
	for rows.Next() {
		var d storedDefinition
		var definition sql.NullString
		if err := rows.Scan(&d.kind, &d.database, &d.schema, &d.display, &definition); err != nil {
			return err
		}
		d.storedObject = storedObject{d.kind == "macro", NewTableName(d.database, d.schema, d.display)}
		d.sql = definition.String
		pending = append(pending, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	e.indexReadEffects(pending)
	// Each pass can reveal objects that use one found in the pass before.
	for found := true; found; {
		found = false
		var rest []storedDefinition
		for _, d := range pending {
			function, ok := e.reaches(d.sql)
			if !ok {
				rest = append(rest, d)
				continue
			}
			found = true
			// Overloads of a macro have one row each.
			if _, seen := e.stored.objects[d.storedObject]; !seen {
				e.log.Warn("local catalog definition uses blocked dynamic SQL: statements that name it are refused",
					"kind", d.kind, "database", d.database, "schema", d.schema, "name", d.display, "function", function)
			}
			e.stored.add(d.storedObject, function)
		}
		pending = rest
	}
	return nil
}

// checkInitSQL covers views and macros an init_sql entry creates, which runs
// after findStoredDynamicSQL and can follow a remote catalog.
func (e *Engine) checkInitSQL(database, entry string) error {
	toks, ok := tokenize(normalizeSQLWhitespace(entry))
	if !ok {
		if _, found := e.reaches(entry); found {
			return fmt.Errorf("cannot check it for dynamic SQL")
		}
		return nil
	}
	start := 0
	for i := 0; i <= len(toks); i++ {
		if i < len(toks) && !hasPunct(toks, i, ";") {
			continue
		}
		part := toks[start:i]
		start = i + 1
		c := cursor{toks: part}
		if c.accept("ATTACH") {
			e.log.Warn("init_sql attaches a catalog: its views and macros are not checked for dynamic SQL; list it under databases instead")
			continue
		}
		if !c.accept("CREATE") {
			continue
		}
		if c.accept("OR") {
			c.accept("REPLACE")
		}
		c.accept("TEMP", "TEMPORARY")
		c.accept("PERSISTENT")
		c.accept("RECURSIVE")
		view := c.accept("VIEW")
		if !view && !c.accept("MACRO", "FUNCTION") {
			continue
		}
		text := normalizeSQLWhitespace(entry)[part[0].pos:part[len(part)-1].end]
		function, found := e.reaches(text)
		if !found {
			continue
		}
		_, targets, _, ok := writeTargets(text)
		if !ok || len(targets) != 1 {
			return fmt.Errorf("cannot tell which view or macro runs dynamic SQL")
		}
		parts := e.qualifyParts(targets[0], database)
		if len(parts) != 3 {
			return fmt.Errorf("cannot tell which view or macro runs dynamic SQL")
		}
		e.log.Warn("init_sql creates a view or macro that uses blocked dynamic SQL: statements that name it are refused",
			"name", strings.Join(parts, "."), "function", function)
		e.stored.add(storedObject{!view, NewTableName(parts[0], parts[1], parts[2])}, function)
	}
	return nil
}

// DuckDB's transaction protects persistent data, but a dry run never starts
// execution and a plan may omit scalar calls. Reuse the stored SQL name
// checks for known sequence, session and logging effects, including chains
// of views and macros. This index is only consulted by immutable workers.
//
// This is not an inventory of arbitrary extensions or a proof of scalar
// purity. Workers require trusted snapshot definitions and protection SQL,
// no extra extensions, and the engine's locked external-access settings.
// Recheck built-ins and temporary-write semantics when upgrading DuckDB.
var workerEffectFunctions = [...]string{"nextval", "setval", "setseed", "write_log"}

func (e *Engine) indexReadEffects(defs []storedDefinition) {
	for _, name := range workerEffectFunctions {
		// Like a macro, block a function only when it is called.
		e.readEffects.add(storedObject{macro: true, name: NewTableName("", "", name)}, name)
	}
	for {
		changed := false
		for _, d := range defs {
			if _, known := e.readEffects.objects[d.storedObject]; known {
				continue
			}
			if d.sql == "" || e.hasReadEffect(d.sql) {
				e.readEffects.add(d.storedObject, "effect")
				changed = true
			}
		}
		if !changed {
			return
		}
	}
}

func (e *Engine) hasReadEffect(query string) bool {
	// The index is frozen at boot. Skip tokenization for ordinary queries
	// when no stored definitions transitively reach an effect.
	if len(e.readEffects.objects) == len(workerEffectFunctions) {
		lower := strings.ToLower(query)
		if !slices.ContainsFunc(workerEffectFunctions[:], func(name string) bool { return strings.Contains(lower, name) }) {
			return false
		}
	}
	name, ambiguous := e.readEffects.mentioned(query)
	return ambiguous || name != ""
}
