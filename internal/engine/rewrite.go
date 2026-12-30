package engine

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

// Protection is how one table must be read: rows limited by Filter (a SQL
// predicate; empty for none) and columns replaced by Masks (column -> SQL
// expression). Both come from configuration and policy, never from users.
type Protection struct {
	Filter  string            `json:"filter,omitempty"`
	Masks   map[string]string `json:"masks,omitempty"`
	Isolate bool              `json:"isolate,omitempty"`
}

// maxViewDepth caps recursive local view expansion during protection rewriting.
const maxViewDepth = 8

// errProtected marks a statement refused because of protected tables.
func errProtected(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrForbidden, fmt.Sprintf(format, a...))
}

// protect proves coverage from the admitted syntax and catalog bindings. The
// final plan is a cross-check for dependencies, never evidence of scan origin.
func (e *Engine) protect(ctx context.Context, c *duckdb.Conn, query string, args []driver.NamedValue,
	database string, prot map[string]Protection, maskSalt string, insp Inspection, schemaOnly bool,
	startStaging func() context.Context,
) (string, bool, error) {
	if insp.HiddenRemoteScans > 0 {
		return "", false, errProtected("cannot verify an indirect catalog read")
	}
	rw, err := e.buildRewrite(ctx, c, query, database, prot, maskSalt, schemaOnly)
	if err != nil {
		return "", false, err
	}
	if rw.sql == "" {
		for _, table := range insp.Tables {
			name, err := ParseTableName(table)
			if err != nil {
				return "", false, errProtected("cannot verify table in original statement")
			}
			for key := range prot {
				if protected, _ := ParseTableName(key); name == protected {
					return "", false, errProtected("cannot verify protected table in original statement")
				}
			}
		}
		return query, false, nil
	}
	if len(rw.stages) > 0 && !schemaOnly {
		ctx = startStaging()
	}
	for _, stage := range rw.stages {
		if err := stage.create(ctx, c); err != nil {
			return "", false, err
		}
	}
	tables, funcs, chunks, err := planSources(ctx, c, rw.sql, args)
	if err != nil {
		return "", false, safeProtectedError(ctx, "prepare", err)
	}
	authorized := make(map[TableName]bool, len(insp.Tables))
	for _, table := range insp.Tables {
		if name, err := ParseTableName(table); err == nil {
			authorized[name] = true
		}
	}
	for _, table := range tables {
		name, err := ParseTableName(table)
		if err != nil {
			return "", false, errProtected("unexpected table in protected statement")
		}
		if rw.stages[name] != nil {
			return "", false, errProtected("isolated table remained in the query plan")
		}
		if !rw.stageNames[name] && ((rw.tables[name] && !authorized[name]) || (!rw.tables[name] && !rw.ruleTables[name])) {
			return "", false, errProtected("unexpected table in protected statement")
		}
	}
	for table := range rw.tables {
		if e.IsRemote(table.String()) && !authorized[table] {
			return "", false, errProtected("unexpected remote table in protected statement")
		}
	}
	for _, fn := range funcs {
		if !rw.funcs[fn] && !(rw.remote && e.scanFuncs[fn]) &&
			!(rw.metadata && fn == "pragma_show") {
			return "", false, errProtected("unexpected scan in protected statement")
		}
	}
	if chunks > 0 && !rw.metadata {
		return "", false, errProtected("unexpected metadata in protected statement")
	}
	return rw.sql, rw.needVars, nil
}

type rewrite struct {
	sql                        string
	tables, ruleTables         map[TableName]bool
	funcs                      map[string]bool
	stages                     map[TableName]*tableStage
	stageNames                 map[TableName]bool
	remote, metadata, needVars bool
}

func (e *Engine) buildRewrite(ctx context.Context, c *duckdb.Conn, query, database string, prot map[string]Protection, maskSalt string, schemaOnly bool) (*rewrite, error) {
	byKey := make(map[TableName]Protection, len(prot))
	for t, p := range prot {
		key, err := ParseTableName(t)
		if err != nil {
			return nil, errProtected("invalid protected table identity")
		}
		if _, dup := byKey[key]; dup {
			return nil, errProtected("duplicate protected table identity")
		}
		byKey[key] = p
	}

	raw, err := e.protectionSyntax(ctx, c, query)
	if err != nil {
		return nil, errProtected("statement cannot be checked for protected tables")
	}
	doc, err := decodeJSON(raw)
	if err != nil {
		return nil, err
	}

	rw := &rewrite{tables: map[TableName]bool{}, ruleTables: map[TableName]bool{}, funcs: map[string]bool{}}
	var columns *stageColumns
	for _, p := range byKey {
		if p.Isolate {
			columns = stageColumnReferences(doc)
			break
		}
	}
	var protectedRead, recursive, sampledView bool
	calls := map[functionRef]bool{}
	ruleCalls := map[functionRef]bool{}
	seen := map[TableName]bool{}
	var rewriteTree func(any, string, string, int) (any, error)
	rewriteTree = func(tree any, db, schema string, depth int) (any, error) {
		return walkSourceTree(tree, nil, func(ref map[string]any, ctes []string) (any, bool, error) {
			if err := collectFunction(ref, calls); err != nil {
				return nil, true, err
			}
			switch ref["type"] {
			case "RECURSIVE_CTE_NODE":
				recursive = true
			case "TABLE_FUNCTION":
				fn, _ := ref["function"].(map[string]any)
				name, _ := fn["function_name"].(string)
				name = foldIdentifier(name)
				if !safeTableFunction(name) {
					return nil, true, errProtected("table function may read indirectly")
				}
				rw.funcs[name] = true
			case "SHOW_REF":
				switch ref["show_type"] {
				case "SUMMARY":
				case "DESCRIBE", "SHOW":
					rw.metadata = true
				default:
					return nil, true, errProtected("cannot verify metadata source")
				}
				if ref["query"] == nil {
					name, ok := showName(ref)
					if !ok {
						return nil, true, errProtected("cannot verify metadata source")
					}
					stmts, err := parseSQL(ctx, c, "SELECT * FROM "+quoteIdent(name))
					if err != nil || len(stmts) != 1 {
						return nil, true, errProtected("cannot verify metadata source")
					}
					stmt, _ := stmts[0].(map[string]any)
					ref["query"] = stmt["node"]
				}
				if ref["show_type"] == "SHOW" {
					// SHOW's serializer can collapse its query to the original
					// name. DESCRIBE keeps the verified and rewritten query.
					ref["show_type"] = "DESCRIBE"
					ref["table_name"], ref["catalog_name"], ref["schema_name"] = "", "", ""
					ref["qualified_name"] = map[string]any{"path": []any{}}
				}
			case "BASE_TABLE":
				parts := tableParts(ref)
				if len(parts) == 1 && slices.Contains(ctes, foldIdentifier(parts[0])) {
					return ref, true, nil
				}
				relation, err := e.sourceRelation(ctx, c, parts, db, schema, true)
				if err != nil {
					return nil, true, err
				}
				key := relation.name
				p, protected := byKey[key]
				// The reserved audit views are terminal scan sources owned by
				// the engine. Apply protections to their exposed columns.
				if e.auditTablesEnabled() && key[0] == auditCatalog && key[1] == auditSchema &&
					((key[2] == "running_queries" && e.opts.Running != nil) || (key[2] == "query_history" && e.opts.AuditHistory != nil)) {
					relation.viewSQL = ""
				}
				if protected && relation.viewSQL != "" {
					return nil, true, errProtected("view cannot be named in a row filter or mask")
				}
				if relation.viewSQL != "" {
					sampledView = sampledView || ref["sample"] != nil || ref["at_clause"] != nil
					if depth >= maxViewDepth || seen[key] {
						return nil, true, errProtected("view nesting depth or cycle prevents verification")
					}
					aliases, sql, ok := parseViewSQL(relation.viewSQL)
					if !ok {
						return nil, true, errProtected("cannot inspect local view")
					}
					stmts, err := parseSQL(ctx, c, sql)
					if err != nil || len(stmts) != 1 {
						return nil, true, errProtected("cannot inspect local view")
					}
					seen[key] = true
					body, err := rewriteTree(stmts[0], key[0], key[1], depth+1)
					delete(seen, key)
					if err != nil {
						return nil, true, err
					}
					return subqueryRef(ref, mergeColumnAliases(aliases, ref["column_name_alias"]), body), true, nil
				}
				rw.tables[key] = true
				rw.remote = rw.remote || e.IsRemote(key.String())
				if protected {
					protectedRead = true
					if ref["sample"] != nil || ref["at_clause"] != nil {
						return nil, true, errProtected("TABLESAMPLE/AT on a protected source is unsupported")
					}
					if protectionUsesMaskSalt(p) {
						if maskSalt == "" {
							return nil, true, errProtected("hash mask requires --mask-salt")
						}
						if strings.ContainsRune(maskSalt, 0) {
							return nil, true, errProtected("mask salt contains a NUL byte")
						}
						p = bindMaskSalt(p, maskSalt)
					}
					if p.Isolate {
						if depth != 0 {
							// A view can name columns that do not occur in its caller.
							columns = nil
						}
						return e.isolatedSubquery(ctx, c, rw, key, p, ref, ruleCalls, columns, schemaOnly)
					}
					sub, err := e.protectedSubquery(ctx, c, key, p, ref, ruleCalls, rw.ruleTables)
					return sub, true, err
				}
				// Explicit qualification prevents CTE capture after expanding a view.
				qualifySource(ref, key)
			}
			return ref, false, nil
		})
	}
	doc, err = rewriteTree(doc, database, e.schemas[database], 0)
	if err != nil {
		return nil, err
	}
	if _, err := e.verifyFunctions(ctx, c, calls, false, 0); err != nil {
		return nil, err
	}
	if !protectedRead {
		return rw, nil
	}
	if recursive {
		return nil, errProtected("recursive queries over protected sources are unsupported")
	}
	if sampledView {
		return nil, errProtected("TABLESAMPLE/AT on a view over a protected source is unsupported")
	}
	for table := range rw.ruleTables {
		rw.remote = rw.remote || e.IsRemote(table.String())
	}
	rw.needVars, err = e.verifyFunctions(ctx, c, ruleCalls, true, 0)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	// Rendering and reparsing depend on the tree alone, so a tree that passed
	// the round trip once does not need it again.
	if sql, ok := e.renderedSQL.get(string(out)); ok {
		rw.sql = sql
		return rw, nil
	}
	sql, final, err := renderVerifiedSQL(ctx, c, string(out))
	if err != nil {
		return nil, errProtected("cannot render and reparse protected statement")
	}
	if err := checkRoundTrip(string(out), final); err != nil {
		return nil, err
	}
	if len(out)+len(sql) <= 32<<10 {
		e.renderedSQL.put(string(out), sql)
	}
	rw.sql = sql
	return rw, nil
}

func safeTableFunction(name string) bool {
	return name == "range" || name == "generate_series" || name == "unnest"
}

type functionRef struct {
	catalog, schema, name string
}

func collectFunction(node map[string]any, calls map[functionRef]bool) error {
	name, ok := node["function_name"].(string)
	if !ok || name == "" {
		return nil
	}
	name = foldIdentifier(name)
	if isDynamicSQL(name) || name == "stats" || name == "current_query" {
		return errProtected("function cannot be verified for protected sources")
	}
	catalog, _ := node["catalog"].(string)
	schema, _ := node["schema"].(string)
	calls[functionRef{foldIdentifier(catalog), foldIdentifier(schema), name}] = true
	return nil
}

// verifyFunctions rules out macro expansion. A fully qualified macro in a
// trusted rule may be used if its body and any built-in macro it calls can
// be checked as expressions without sources. Unqualified calls are checked
// against every local catalog so a user-defined macro cannot shadow a
// built-in when the caller selects another database.
func (e *Engine) verifyFunctions(ctx context.Context, c *duckdb.Conn, calls map[functionRef]bool, rules bool, depth int) (bool, error) {
	if len(calls) == 0 {
		return false, nil
	}
	if depth >= maxViewDepth {
		return false, errProtected("macro nesting prevents verification")
	}
	var needsVars bool
	for call := range calls {
		needsVars = needsVars || call.name == "getvariable"
	}
	macros, err := e.localMacros(ctx, c)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errProtected("cannot verify functions in protected statement")
	}
	for _, macro := range macros {
		for call := range calls {
			qualified := call.catalog != "" && call.schema != ""
			if call.name != foldIdentifier(macro.name) || (qualified &&
				(call.catalog != foldIdentifier(macro.catalog) || call.schema != foldIdentifier(macro.schema))) {
				continue
			}
			builtin := macro.catalog == "system" && macro.schema == "main"
			if macro.kind != "macro" || (!builtin && (!rules || !qualified)) {
				return false, errProtected("macro may read indirectly")
			}
			body, err := parseSQL(ctx, c, "SELECT ("+macro.body+")")
			if err != nil || len(body) != 1 {
				return false, errProtected("cannot verify rule macro")
			}
			nested := map[functionRef]bool{}
			if err := verifyRuleTree(body, nested, nil); err != nil {
				return false, err
			}
			vars, err := e.verifyFunctions(ctx, c, nested, false, depth+1)
			if err != nil {
				return false, err
			}
			needsVars = needsVars || vars
		}
	}
	return needsVars, nil
}

func verifyRuleTree(tree any, calls map[functionRef]bool, bindTable func(map[string]any) error) error {
	_, err := walkSourceTree(tree, nil, func(node map[string]any, ctes []string) (any, bool, error) {
		switch node["type"] {
		case "BASE_TABLE":
			parts := tableParts(node)
			if len(parts) == 1 && slices.Contains(ctes, foldIdentifier(parts[0])) {
				return node, true, nil
			}
			if bindTable == nil {
				return nil, true, errProtected("rule macro cannot read relations")
			}
			return node, true, bindTable(node)
		case "RECURSIVE_CTE_NODE", "SHOW_REF", "TABLE_FUNCTION", "PARAMETER", "VALUE_PARAMETER":
			return nil, true, errProtected("unverifiable source or parameter in rule expression")
		case "SUBQUERY":
			if bindTable == nil {
				return nil, true, errProtected("rule macro cannot contain subqueries")
			}
		}
		return node, false, collectFunction(node, calls)
	})
	return err
}

// bindRule verifies the rule template's outer source separately from the
// sources in its expressions. Those reads are authorized by the operator's
// rule and are never used to authorize a user-written reference. Unqualified
// names use the server's default database during validation and execution.
func (e *Engine) bindRule(ctx context.Context, c *duckdb.Conn, stmt any, source TableName,
	calls map[functionRef]bool, deps map[TableName]bool,
) error {
	wrapper, _ := stmt.(map[string]any)
	node, _ := wrapper["node"].(map[string]any)
	outer, _ := node["from_table"].(map[string]any)
	parts := tableParts(outer)
	if node["type"] != "SELECT_NODE" || outer["type"] != "BASE_TABLE" || len(parts) != 3 ||
		NewTableName(parts[0], parts[1], parts[2]) != source {
		return errProtected("rule source could not be verified")
	}
	expressions := maps.Clone(node)
	delete(expressions, "from_table")
	return verifyRuleTree(expressions, calls, func(ref map[string]any) error {
		if ref["sample"] != nil || ref["at_clause"] != nil {
			return errProtected("TABLESAMPLE/AT in rule expressions is unsupported")
		}
		parts := tableParts(ref)
		schema := e.schemas[e.def]
		if len(parts) == 1 {
			// A bare rule name belongs to the default schema, independent
			// of any temporary tables on the request connection.
			parts = []string{e.def, schema, parts[0]}
		}
		relation, err := e.sourceRelation(ctx, c, parts, e.def, schema, false)
		if err != nil {
			return errProtected("rule dependencies must resolve to physical tables")
		}
		deps[relation.name] = true
		qualifySource(ref, relation.name)
		return nil
	})
}

// protectionSQL is the query a protected table is replaced with.
func protectionSQL(table string, p Protection) string {
	var b strings.Builder
	b.WriteString("SELECT *")
	if len(p.Masks) > 0 {
		b.WriteString(" REPLACE (")
		for i, col := range slices.Sorted(maps.Keys(p.Masks)) {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "(%s) AS %s", p.Masks[col], quoteIdent(col))
		}
		b.WriteString(")")
	}
	b.WriteString(" FROM ")
	name, err := ParseTableName(table)
	if err != nil {
		return ""
	}
	b.WriteString(name.sql())
	if p.Filter != "" {
		fmt.Fprintf(&b, " WHERE (%s)", p.Filter)
	}
	return b.String()
}

// ErrProtectionTableMissing reports a protection whose own table is absent.
var ErrProtectionTableMissing = errors.New("protection table missing")

// CheckProtection prepares a protection against its table, so a broken
// filter or mask is reported at load time instead of on every query.
func (e *Engine) CheckProtection(ctx context.Context, table string, p Protection) error {
	name, err := ParseTableName(table)
	if err != nil {
		return err
	}
	if p.Isolate && e.IsRemote(name.String()) {
		return fmt.Errorf("%s: isolate requires a local DuckDB table", table)
	}
	conn, err := e.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(dc any) error {
		c := dc.(*duckdb.Conn)
		if !physicalTable(c, name) {
			// A successful bind without a physical table is a view or another
			// unsupported source. Preserve the missing-table error for startup.
			ds, err := c.Prepare("SELECT * FROM " + name.sql() + " LIMIT 0")
			if err != nil {
				var dbErr *duckdb.Error
				if errors.As(err, &dbErr) && dbErr.Type == duckdb.ErrorTypeCatalog &&
					strings.Contains(err.Error(), "Table with name ") && strings.Contains(err.Error(), " does not exist") {
					return fmt.Errorf("%s: %w (%w)", table, err, ErrProtectionTableMissing)
				}
				return fmt.Errorf("%s: %w", table, err)
			}
			ds.Close()
			return fmt.Errorf("%s: row filters and masks require a physical table", table)
		}
		sql := protectionSQL(table, p)
		stmts, err := parseSQL(ctx, c, sql)
		if err != nil || len(stmts) != 1 {
			return fmt.Errorf("%s: cannot parse protection", table)
		}
		calls := map[functionRef]bool{}
		if err := e.bindRule(ctx, c, stmts[0], name, calls, map[TableName]bool{}); err != nil {
			return err
		}
		if _, err := e.verifyFunctions(ctx, c, calls, true, 0); err != nil {
			return err
		}
		doc, err := json.Marshal(map[string]any{"error": false, "statements": stmts})
		if err != nil {
			return err
		}
		sql, err = deserializeSQL(ctx, c, string(doc))
		if err != nil {
			return errProtected("cannot render protection")
		}
		ds, err := c.Prepare(sql + " LIMIT 0")
		if err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		return ds.Close()
	})
}

// protectedSubquery builds the replacement for one table reference,
// keeping its alias (or name) so qualified column references still work.
func (e *Engine) protectedSubquery(ctx context.Context, c *duckdb.Conn, table TableName, p Protection,
	ref map[string]any, calls map[functionRef]bool, deps map[TableName]bool,
) (map[string]any, error) {
	raw, err := e.protectionSyntax(ctx, c, protectionSQL(table.String(), p))
	if err != nil {
		return nil, errProtected("cannot parse protection")
	}
	doc, err := decodeJSON(raw)
	if err != nil {
		return nil, err
	}
	stmts, _ := doc.(map[string]any)["statements"].([]any)
	if len(stmts) != 1 {
		return nil, fmt.Errorf("protection for %s is not a single statement", table)
	}
	if err := e.bindRule(ctx, c, stmts[0], table, calls, deps); err != nil {
		return nil, err
	}
	return subqueryRef(ref, ref["column_name_alias"], stmts[0]), nil
}

func subqueryRef(ref map[string]any, cols any, body any) map[string]any {
	alias, _ := ref["alias"].(string)
	if alias == "" {
		alias, _ = ref["table_name"].(string)
	}
	if cols == nil {
		cols = []any{}
	}
	return map[string]any{
		"type":                  "SUBQUERY",
		"alias":                 alias,
		"column_name_alias":     cols,
		"sample":                nil,
		"query_location":        ref["query_location"],
		"query_location_length": ref["query_location_length"],
		"subquery":              body,
	}
}

// IsRemote reports whether a qualified table lives in an attached
// non-DuckDB catalog (e.g. Iceberg), whose plan scans have no table name.
func (e *Engine) IsRemote(qualified string) bool {
	name, err := ParseTableName(qualified)
	if err != nil {
		return false
	}
	for _, d := range e.databases {
		if foldIdentifier(d.Name) == name[0] {
			return d.Type != "duckdb"
		}
	}
	return false
}

// checkRoundTrip refuses statements whose parse tree does not survive
// being turned back into SQL and parsed again (ignoring source positions):
// the rewrite relies on that conversion being faithful.
func checkRoundTrip(raw, again string) error {
	a, err1 := decodeJSON(raw)
	b, err2 := decodeJSON(again)
	if err1 != nil || err2 != nil || !reflect.DeepEqual(stripLocations(a), stripLocations(b)) {
		return errProtected("statement does not survive rewriting unchanged; simplify it to read protected tables")
	}
	return nil
}

// protectionSyntax caches only immutable parser output. Catalog binding,
// macro checks, view expansion and the final plan are request-local.
func (e *Engine) protectionSyntax(ctx context.Context, c *duckdb.Conn, query string) (string, error) {
	if raw, ok := e.protectionASTs.get(query); ok {
		return raw, nil
	}
	raw, err := serializeSQL(ctx, c, query)
	if err == nil && len(query)+len(raw) <= 16<<10 {
		e.protectionASTs.put(query, raw)
	}
	return raw, err
}

// renderVerifiedSQL returns the executable SQL and its reparsed tree in one
// engine call so the caller can compare it with the verified constructed tree.
func renderVerifiedSQL(ctx context.Context, c *duckdb.Conn, doc string) (string, string, error) {
	ds, err := c.Prepare(`WITH rendered AS MATERIALIZED (SELECT system.main.json_deserialize_sql($1::JSON) AS sql)
		SELECT sql, system.main.json_serialize_sql(sql)::VARCHAR FROM rendered`)
	if err != nil {
		return "", "", err
	}
	defer ds.Close()
	rows, err := ds.(*duckdb.Stmt).QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: doc}})
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	out := make([]driver.Value, 2)
	if err := rows.Next(out); err != nil {
		return "", "", err
	}
	sql, _ := out[0].(string)
	raw, _ := out[1].(string)
	return sql, raw, nil
}

func stripLocations(n any) any {
	switch v := n.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			if k == "query_location" || k == "query_location_length" {
				continue
			}
			out[k] = stripLocations(x)
			if k == "replace_list" && v["type"] == "STAR" {
				// DuckDB serializes these named replacements from a map.
				entries, _ := out[k].([]any)
				byName := map[string]any{}
				for _, entry := range entries {
					pair, _ := entry.(map[string]any)
					name, _ := pair["key"].(string)
					byName[name] = pair["value"]
				}
				if len(byName) == len(entries) {
					out[k] = byName
				}
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = stripLocations(x)
		}
		return out
	}
	return n
}

// decodeJSON keeps numbers as json.Number so nothing changes in transit.
func decodeJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	return v, dec.Decode(&v)
}

func serializeSQL(ctx context.Context, c *duckdb.Conn, query string) (string, error) {
	s, err := scalarString(ctx, c, "SELECT system.main.json_serialize_sql($1::VARCHAR)::VARCHAR", query)
	if err != nil {
		return "", err
	}
	var head struct {
		Error        bool   `json:"error"`
		ErrorMessage string `json:"error_message"`
	}
	if err := json.Unmarshal([]byte(s), &head); err != nil {
		return "", err
	}
	if head.Error {
		return "", errors.New(head.ErrorMessage)
	}
	return s, nil
}

func deserializeSQL(ctx context.Context, c *duckdb.Conn, doc string) (string, error) {
	return scalarString(ctx, c, "SELECT system.main.json_deserialize_sql($1::JSON)", doc)
}

// lookupLocalView returns the CREATE VIEW SQL for a non-internal local DuckDB
// view, or ("", false, nil) if no such view exists. Keep database_name as
// a direct equality against the catalog's actual spelling. DuckDB 2.0.1's
// SystemCatalogScanner applies it before scanning schemas in other catalogs, so
// this does not touch a lake and needs no turn in acquireMetadata: a protected
// query must not wait for a listing of the lakes.
const localViewSQL = `SELECT sql FROM system.main.duckdb_views()
		WHERE NOT internal
		  AND database_name = $1
		  AND system.main.translate(schema_name, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz') = $2
		  AND system.main.translate(view_name, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz') = $3
		LIMIT 1`

func (e *Engine) lookupLocalView(ctx context.Context, c *duckdb.Conn, db, schema, name string) (string, bool, error) {
	ds, err := prepareSingle(ctx, c, localViewSQL)
	if err != nil {
		return "", false, err
	}
	defer ds.Close()
	rows, err := ds.(*duckdb.Stmt).QueryContext(ctx, []driver.NamedValue{
		{Ordinal: 1, Value: db},
		{Ordinal: 2, Value: schema},
		{Ordinal: 3, Value: name},
	})
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		if errors.Is(err, io.EOF) {
			return "", false, nil
		}
		return "", false, err
	}
	s, _ := dest[0].(string)
	return s, true, nil
}

// parseViewSQL extracts optional declared column aliases and the underlying
// SELECT statement from a CREATE VIEW DDL string returned by duckdb_views().
func parseViewSQL(viewSQL string) (aliases []string, selectSQL string, ok bool) {
	toks, lexOK := tokenize(viewSQL)
	if !lexOK {
		return nil, "", false
	}
	c := &cursor{toks: toks}
	if !c.accept("CREATE") {
		return nil, "", false
	}
	if c.accept("OR") && !c.accept("REPLACE") {
		return nil, "", false
	}
	c.accept("TEMP", "TEMPORARY")
	c.accept("RECURSIVE")
	if !c.accept("VIEW") {
		return nil, "", false
	}
	if c.accept("IF") && !(c.accept("NOT") && c.accept("EXISTS")) {
		return nil, "", false
	}
	if _, ok := c.name(); !ok {
		return nil, "", false
	}
	if p := c.peek(); p.kind == tokPunct && p.text == "(" {
		c.i++
		for {
			t := c.peek()
			if t.kind != tokWord && t.kind != tokQuoted {
				return nil, "", false
			}
			aliases = append(aliases, t.text)
			c.i++
			if p := c.peek(); p.kind == tokPunct && p.text == "," {
				c.i++
				continue
			}
			if p := c.peek(); p.kind == tokPunct && p.text == ")" {
				c.i++
				break
			}
			return nil, "", false
		}
	}
	if !c.accept("AS") {
		return nil, "", false
	}
	if c.i >= len(c.toks) {
		return nil, "", false
	}
	start := c.toks[c.i].pos
	end := len(viewSQL)
	if last := c.toks[len(c.toks)-1]; last.kind == tokPunct && last.text == ";" {
		end = last.pos
	}
	selectSQL = strings.TrimSpace(viewSQL[start:end])
	if selectSQL == "" {
		return nil, "", false
	}
	return aliases, selectSQL, true
}

// mergeColumnAliases combines a view's declared column aliases with any outer
// FROM v AS u(c, d) column alias list, with outer aliases overriding positionally.
func mergeColumnAliases(viewAliases []string, outer any) []any {
	outerList, _ := outer.([]any)
	if len(viewAliases) == 0 {
		if outerList == nil {
			return []any{}
		}
		return outerList
	}
	n := max(len(viewAliases), len(outerList))
	out := make([]any, n)
	for i, a := range viewAliases {
		out[i] = a
	}
	for i, a := range outerList {
		out[i] = a
	}
	return out
}

func scalarString(ctx context.Context, c *duckdb.Conn, query string, args ...any) (string, error) {
	ds, err := c.Prepare(query)
	if err != nil {
		return "", err
	}
	defer ds.Close()
	named := make([]driver.NamedValue, len(args))
	for i, a := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	rows, err := ds.(*duckdb.Stmt).QueryContext(ctx, named)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		if errors.Is(err, io.EOF) {
			err = errors.New("no result")
		}
		return "", err
	}
	switch v := dest[0].(type) {
	case string:
		return v, nil
	case []byte:
		return string(bytes.Clone(v)), nil
	}
	b, err := json.Marshal(dest[0])
	return string(b), err
}
