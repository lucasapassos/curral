package engine

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	mapping "github.com/duckdb/duckdb-go-bindings"
	duckdb "github.com/duckdb/duckdb-go/v2"
)

// resolveCatalogScans fills in the tables behind scans of attached non-DuckDB
// catalogs (e.g. ICEBERG_SCAN), whose plan nodes carry no table name. The
// names come from the parsed statement (json_serialize_sql), which DuckDB only
// supports for SELECT; anything else that reads such a catalog is marked
// unresolved so the policy fails closed.
func (e *Engine) resolveCatalogScans(ctx context.Context, c *duckdb.Conn, typ duckdb.StmtType, query, database string, insp *Inspection) {
	scans := 0
	others := []string{}
	for _, f := range insp.Functions {
		if e.scanFuncs[f] {
			scans++
		} else {
			others = append(others, f)
		}
	}
	if scans == 0 {
		return
	}
	if typ != duckdb.STATEMENT_TYPE_SELECT {
		insp.Resolved = false
		insp.HiddenRemoteScans = scans // none can be attributed to a table
		return
	}
	stmts, err := parseSQL(ctx, c, query)
	if err != nil || len(stmts) != 1 {
		insp.Resolved = false
		insp.HiddenRemoteScans = scans
		return
	}
	calls := map[functionRef]bool{}
	tables, funcs := []string{}, []string{}
	hasRemote, hasPathScan := false, false
	_, err = walkSourceTree(stmts, nil, func(n map[string]any, ctes []string) (any, bool, error) {
		if err := collectFunction(n, calls); err != nil {
			return nil, true, err
		}
		switch n["type"] {
		case "BASE_TABLE":
			parts := tableParts(n)
			if len(parts) == 1 && slices.Contains(ctes, foldIdentifier(parts[0])) {
				return n, true, nil
			}
			relation, err := e.sourceRelation(ctx, c, parts, database, e.schemas[database], false)
			if err != nil {
				return nil, true, err
			}
			name := e.policyName(relation.display)
			tables = append(tables, name)
			hasRemote = hasRemote || e.IsRemote(name)
		case "TABLE_FUNCTION":
			fn, _ := n["function"].(map[string]any)
			name, _ := fn["function_name"].(string)
			name = foldIdentifier(name)
			if !e.scanFuncs[name] && !safeTableFunction(name) {
				return nil, true, errProtected("opaque function in catalog read")
			}
			hasPathScan = hasPathScan || e.scanFuncs[name]
			funcs = append(funcs, name)
		case "RECURSIVE_CTE_NODE":
			return nil, true, errProtected("cannot verify recursive catalog read")
		case "SHOW_REF":
			if n["show_type"] != "SUMMARY" {
				return nil, true, errProtected("metadata mixed with anonymous catalog scans")
			}
		}
		return n, false, nil
	})
	if err == nil {
		_, err = e.verifyFunctions(ctx, c, calls, false, 0)
	}
	// Every admitted source is a physical table, a scoped CTE, or a
	// verified table function. A syntactic occurrence never offsets an
	// unclassified scan, even inside an unused branch.
	if err != nil || (!hasRemote && !hasPathScan) || (hasPathScan && len(tables) > 0) {
		insp.Resolved = false
		insp.HiddenRemoteScans = scans
		return
	}
	insp.Tables = append(insp.Tables, tables...)
	insp.Functions = append(others, funcs...)
}

// physicalTable performs a point lookup in this transaction. DuckDB's
// table-description API excludes views and avoids listing attached catalogs.
func physicalTable(c *duckdb.Conn, name TableName) bool {
	found := false
	_ = duckdb.WithNativeConnection(c, func(conn mapping.Connection) error {
		var desc mapping.TableDescription
		defer mapping.TableDescriptionDestroy(&desc)
		found = mapping.TableDescriptionCreateExt(conn, name[0], name[1], name[2], &desc) == mapping.StateSuccess
		return nil
	})
	return found
}

type catalogRelation struct {
	name    TableName
	display [3]string
	viewSQL string
}

func (e *Engine) sourceRelation(ctx context.Context, c *duckdb.Conn, parts []string, db, schema string, views bool) (catalogRelation, error) {
	for _, p := range parts {
		if p == "" || strings.ContainsRune(p, 0) {
			return catalogRelation{}, errProtected("cannot verify catalog relation")
		}
	}
	defaultSchema := func(db string) string {
		if catalog := e.catalogs[foldIdentifier(db)]; e.schemas[catalog] != "" {
			return e.schemas[catalog]
		}
		return "main"
	}
	var candidates [][3]string
	switch len(parts) {
	case 1:
		candidates = [][3]string{
			{db, schema, parts[0]},
			{db, defaultSchema(db), parts[0]},
			{"temp", "main", parts[0]},
		}
	case 2:
		if foldIdentifier(parts[0]) == "recurring" {
			return catalogRelation{}, errProtected("recurring CTE sources are unsupported")
		}
		candidates = [][3]string{{db, parts[0], parts[1]}}
		if catalog := e.catalogs[foldIdentifier(parts[0])]; catalog != "" {
			candidates = append(candidates, [3]string{catalog, defaultSchema(catalog), parts[1]})
		}
	case 3:
		candidates = [][3]string{{parts[0], parts[1], parts[2]}}
	default:
		return catalogRelation{}, errProtected("cannot verify catalog relation")
	}

	var relation catalogRelation
	for _, display := range slices.Compact(candidates) {
		if catalog := e.catalogs[foldIdentifier(display[0])]; catalog != "" {
			display[0] = catalog
		}
		candidate := NewTableName(display[0], display[1], display[2])
		if physicalTable(c, candidate) {
			if relation.name != (TableName{}) {
				return catalogRelation{}, errProtected("ambiguous catalog relation")
			}
			relation = catalogRelation{name: candidate, display: display}
			continue
		}
		if !views || e.IsRemote(candidate.String()) {
			continue
		}
		body, found, err := e.lookupLocalView(ctx, c, display[0], candidate[1], candidate[2])
		if err != nil {
			return catalogRelation{}, errProtected("cannot verify local view")
		}
		if found {
			if relation.name != (TableName{}) || body == "" {
				return catalogRelation{}, errProtected("ambiguous catalog relation")
			}
			relation = catalogRelation{name: candidate, display: display, viewSQL: body}
		}
	}
	if relation.name == (TableName{}) {
		return catalogRelation{}, errProtected("relation may be read indirectly or cannot be verified")
	}
	return relation, nil
}

// walkSourceTree visits user or view syntax, never a generated replacement.
// CTEs bind in declaration order. A recursive name is in scope only in
// its recursive member; ambiguous references and shadowing are refused.
func walkSourceTree(n any, ctes []string, visit func(map[string]any, []string) (any, bool, error)) (any, error) {
	switch v := n.(type) {
	case []any:
		for i, child := range v {
			updated, err := walkSourceTree(child, ctes, visit)
			if err != nil {
				return nil, err
			}
			v[i] = updated
		}
	case map[string]any:
		if cm, ok := v["cte_map"].(map[string]any); ok {
			if v["type"] != "SELECT_NODE" && v["type"] != "SET_OPERATION_NODE" && v["type"] != "RECURSIVE_CTE_NODE" {
				return nil, errProtected("unsupported query node")
			}
			entries, _ := cm["map"].([]any)
			for i, entry := range entries {
				m, ok := entry.(map[string]any)
				if !ok {
					return nil, errProtected("cannot verify CTE declaration")
				}
				key, _ := m["key"].(string)
				key = foldIdentifier(key)
				if key == "" || slices.Contains(ctes, key) {
					return nil, errProtected("ambiguous CTE declaration")
				}
				if _, err := walkSourceTree(m["value"], ctes, func(n map[string]any, scope []string) (any, bool, error) {
					if n["type"] == "BASE_TABLE" {
						parts := tableParts(n)
						if len(parts) == 1 && !slices.Contains(scope, foldIdentifier(parts[0])) {
							for _, later := range entries[i:] {
								decl, _ := later.(map[string]any)
								name, _ := decl["key"].(string)
								if foldIdentifier(parts[0]) == foldIdentifier(name) {
									return nil, true, errProtected("ambiguous CTE reference")
								}
							}
						}
					}
					return visit(n, scope)
				}); err != nil {
					return nil, err
				}
				ctes = append(ctes[:len(ctes):len(ctes)], key)
			}
		}
		if _, relation := v["alias"]; relation && v["class"] == nil {
			switch v["type"] {
			case "BASE_TABLE", "EMPTY", "JOIN", "SUBQUERY", "EXPRESSION_LIST", "SHOW_REF", "TABLE_FUNCTION":
			default:
				return nil, errProtected("unsupported relation in SELECT")
			}
		}
		replacement, stop, err := visit(v, ctes)
		if stop || err != nil {
			return replacement, err
		}
		for k, child := range v {
			if k == "cte_map" {
				continue
			}
			scope := ctes
			if v["type"] == "RECURSIVE_CTE_NODE" && k == "right" {
				name, _ := v["cte_name"].(string)
				if name == "" {
					return nil, errProtected("cannot verify recursive CTE name")
				}
				scope = append(ctes[:len(ctes):len(ctes)], foldIdentifier(name))
			}
			updated, err := walkSourceTree(child, scope, visit)
			if err != nil {
				return nil, err
			}
			v[k] = updated
		}
	}
	return n, nil
}

func qualifySource(ref map[string]any, name TableName) {
	ref["catalog_name"], ref["schema_name"], ref["table_name"] = name[0], name[1], name[2]
	ref["qualified_name"] = map[string]any{"path": []any{name[0], name[1], name[2]}}
}

// scalar runs a one-value query with a single VARCHAR parameter.
func scalar(ctx context.Context, c *duckdb.Conn, query, arg string) (string, error) {
	ds, err := prepareSingle(ctx, c, query)
	if err != nil {
		return "", err
	}
	defer ds.Close()
	rows, err := ds.(*duckdb.Stmt).QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: arg}})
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
	v, _ := dest[0].(string)
	return v, nil
}

// parseSQL returns the statements of DuckDB's parse tree (json_serialize_sql,
// which only supports SELECT).
func parseSQL(ctx context.Context, c *duckdb.Conn, query string) ([]any, error) {
	raw, err := scalar(ctx, c, "SELECT system.main.json_serialize_sql($1::VARCHAR)::VARCHAR", query)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Error        bool   `json:"error"`
		ErrorMessage string `json:"error_message"`
		Statements   []any  `json:"statements"`
	}
	// Numbers stay json.Number: query_location is often MaxUint64, which a
	// float64 round trip would corrupt for json_deserialize_sql.
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if doc.Error {
		return nil, errors.New(doc.ErrorMessage)
	}
	return doc.Statements, nil
}

// mayShow reports whether a statement could contain DESCRIBE, SHOW or
// SUMMARIZE. Keywords always appear literally, so a plain substring test
// never misses one (ORDER BY ... DESC merely costs a parse).
func mayShow(query string) bool {
	q := strings.ToLower(query)
	return strings.Contains(q, "desc") || strings.Contains(q, "show") || strings.Contains(q, "summarize")
}

// showKeyword reports DESCRIBE, SHOW or SUMMARIZE in a statement, or DESC
// used as DESCRIBE: at the start of a (sub)query rather than after an ORDER
// BY expression. Statements the lexer cannot read reliably count as yes.
func showKeyword(query string) bool {
	toks, ok := tokenize(query)
	if !ok {
		return true
	}
	for i, t := range toks {
		if t.kind != tokWord {
			continue
		}
		switch t.up {
		case "DESCRIBE", "SHOW", "SUMMARIZE":
			return true
		case "DESC":
			if i == 0 {
				return true
			}
			// After an expression (name, literal, closing parenthesis) DESC
			// orders; anything else (an opening parenthesis, a keyword such
			// as AS or UNION) starts a DESCRIBE.
			p := toks[i-1]
			switch {
			case p.kind == tokQuoted, p.kind == tokNumber, p.kind == tokString,
				p.kind == tokPunct && p.text == ")",
				p.kind == tokWord && !showStarters[p.up]:
			default:
				return true
			}
		}
	}
	return false
}

// Keywords after which DESC begins a DESCRIBE rather than ordering.
var showStarters = map[string]bool{
	"AS": true, "UNION": true, "ALL": true, "INTERSECT": true, "EXCEPT": true,
	"FROM": true, "JOIN": true, "SELECT": true, "INSERT": true, "INTO": true, "TABLE": true,
	"DISTINCT": true, "BY": true, "WITH": true,
}

// inspectShows covers DESCRIBE and SHOW, which DuckDB answers while binding:
// their plan reads no table (a CHUNK_GET, or a PRAGMA_SHOW scan for SHOW of
// a bare name), so the plan-based inspection sees nothing and the metadata of
// any table would be readable. Each DESCRIBE's inner query is inspected as if
// it ran, so the policy sees the tables whose columns it reveals; SHOW of a
// bare name is inspected as SELECT * FROM that name. SHOW of the catalog
// itself (SHOW TABLES, SHOW DATABASES, ...) lists objects the policy cannot
// attribute: unresolved. SUMMARIZE scans its input, so the plan already
// covers it.
//
// It returns the number of DESCRIBEs found, to be matched against the plan.
func (e *Engine) inspectShows(ctx context.Context, c *duckdb.Conn, query string, args []driver.NamedValue, database string, insp *Inspection) (int, error) {
	stmts, err := parseSQL(ctx, c, query)
	if err != nil {
		e.log.Debug("json_serialize_sql failed", "err", err)
		insp.Resolved = false
		return 0, nil
	}
	var inner []any
	var arguments map[string]driver.NamedValue
	var named []string    // SHOW <bare name>, answered by a pragma_show scan
	directPragmaShow := 0 // pragma_show('...') written as a table function
	unresolved := false
	var walk func(n any, inCTE bool)
	walk = func(n any, inCTE bool) {
		switch v := n.(type) {
		case []any:
			for _, x := range v {
				walk(x, inCTE)
			}
		case map[string]any:
			switch v["type"] {
			case "SHOW_REF":
				// DuckDB does not plan a CTE nobody reads, so a DESCRIBE or
				// SHOW there would be counted below without a result in the
				// plan, leaving room for one hidden in a view.
				if inCTE && v["show_type"] != "SUMMARY" {
					unresolved = true
				}
				q, ok := v["query"].(map[string]any)
				switch v["show_type"] {
				case "SUMMARY":
				case "DESCRIBE":
					if !ok {
						unresolved = true
						break
					}
					inner = append(inner, q)
				case "SHOW":
					if ok {
						// SHOW SELECT ... and SHOW of a qualified name, which
						// DuckDB describes through this inner query.
						inner = append(inner, q)
					} else if name, ok := showName(v); ok {
						named = append(named, name)
					} else {
						unresolved = true
					}
				default:
					// SHOW_SPECIAL (TABLES, DATABASES, ...), SHOW_FROM and
					// anything newer.
					unresolved = true
				}
				// The inner query is inspected separately below. Its metadata
				// results do not appear in this plan and must not count toward
				// matching this statement's bind-time results or pragma scans.
				if v["show_type"] != "SUMMARY" {
					return
				}
			case "TABLE_FUNCTION":
				if fn, ok := v["function"].(map[string]any); ok {
					if name, ok := fn["function_name"].(string); ok && strings.EqualFold(name, "pragma_show") {
						directPragmaShow++
					}
				}
			}
			for k, x := range v {
				walk(x, inCTE || k == "cte_map")
			}
		}
	}
	walk(stmts, false)
	if len(named) > 0 || len(inner) > 0 {
		// A metadata reference inside a discarded macro argument is not
		// evidence that a metadata result in the plan came from that reference.
		calls := map[functionRef]bool{}
		_, err := walkSourceTree(stmts, nil, func(node map[string]any, _ []string) (any, bool, error) {
			return node, false, collectFunction(node, calls)
		})
		if err == nil {
			_, err = e.verifyFunctions(ctx, c, calls, false, 0)
		}
		unresolved = unresolved || err != nil
	}
	if unresolved {
		insp.Resolved = false
	}
	type subquery struct {
		sql  string
		args []driver.NamedValue
	}
	subs := make([]subquery, 0, len(inner)+len(named))
	if len(inner) > 0 && len(args) > 0 {
		arguments, err = statementArgs(ctx, c, query, args)
		if err != nil {
			return 0, err
		}
	}
	for _, node := range inner {
		subArgs, ok := describeArgs(node, arguments)
		if !ok {
			insp.Resolved = false
			continue
		}
		doc, err := json.Marshal(map[string]any{
			"error":      false,
			"statements": []any{map[string]any{"node": node, "named_param_map": []any{}}},
		})
		if err != nil {
			return 0, err
		}
		sub, err := scalar(ctx, c, "SELECT system.main.json_deserialize_sql($1::JSON)::VARCHAR", string(doc))
		if err != nil {
			e.log.Debug("json_deserialize_sql failed", "err", err)
			insp.Resolved = false
			continue
		}
		subs = append(subs, subquery{sub, subArgs})
	}
	for _, name := range named {
		// DuckDB describes the table or view of that name, falling back to a
		// setting when there is none; the SELECT then fails to plan, which
		// leaves the statement unresolved.
		subs = append(subs, subquery{sql: "SELECT * FROM " + quoteIdent(name)})
	}
	for _, sub := range subs {
		si, err := e.inspect(ctx, c, duckdb.STATEMENT_TYPE_SELECT, sub.sql, sub.args, database)
		if err != nil {
			return 0, err
		}
		insp.Tables = append(insp.Tables, si.Tables...)
		insp.Functions = append(insp.Functions, si.Functions...)
		insp.Resolved = insp.Resolved && si.Resolved
		insp.HiddenRemoteScans += si.HiddenRemoteScans
	}
	// Each SHOW of a bare name runs as one pragma_show scan, which is how
	// DuckDB answers it, not a function the caller chose. The plan does not
	// say which name a scan reads, so the scans are taken off the functions
	// only when they are exactly those SHOWs. Otherwise the statement is
	// unresolved: a direct pragma_show('...') call next to a SHOW cannot be
	// told apart from it, and any scan beyond the statement's own is hidden
	// in a view or table macro, describing a table nobody named. Direct
	// calls always stay in the functions, for the allowlist to decide.
	pragmaShows := 0
	for _, f := range insp.Functions {
		if f == "pragma_show" {
			pragmaShows++
		}
	}
	switch {
	case pragmaShows != len(named)+directPragmaShow, len(named) > 0 && directPragmaShow > 0:
		insp.Resolved = false
	case len(named) > 0:
		insp.Functions = slices.DeleteFunc(insp.Functions, func(f string) bool { return f == "pragma_show" })
	}
	return len(inner), nil
}

// statementArgs gives positional values their DuckDB names before an inner
// query is detached from the statement that originally assigned its ordinals.
func statementArgs(ctx context.Context, c *duckdb.Conn, query string, args []driver.NamedValue) (map[string]driver.NamedValue, error) {
	ds, err := prepareSingle(ctx, c, query)
	if err != nil {
		return nil, err
	}
	defer ds.Close()
	st := ds.(*duckdb.Stmt)
	out := make(map[string]driver.NamedValue, st.NumInput())
	for i := 1; i <= st.NumInput() && i <= len(args); i++ {
		name, err := st.ParamName(i)
		if err != nil {
			return nil, err
		}
		for _, arg := range args {
			if arg.Name == name || (arg.Name == "" && arg.Ordinal == i) {
				out[foldIdentifier(name)] = arg
			}
		}
	}
	return out, nil
}

// describeArgs gives every referenced parameter a name, including numeric
// ones, so that recompiling the inner query cannot shift its argument values.
func describeArgs(node any, outer map[string]driver.NamedValue) ([]driver.NamedValue, bool) {
	args := []driver.NamedValue{}
	names := map[string]string{}
	bound := true
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case []any:
			for _, child := range v {
				walk(child)
			}
		case map[string]any:
			if v["class"] == "PARAMETER" {
				id, _ := v["identifier"].(string)
				key := foldIdentifier(id)
				arg, ok := outer[key]
				if !ok {
					bound = false
					return
				}
				if names[key] == "" {
					arg.Name = fmt.Sprintf("curral_param_%d", len(args)+1)
					names[key] = arg.Name
					args = append(args, arg)
				}
				v["identifier"] = names[key]
				return
			}
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(node)
	return args, bound
}

// showName returns the table a DuckDB 2.0 SHOW of a bare name describes. Its
// name reaches pragma_show as a string that DuckDB parses again as a
// qualified name, and the catalog listings (SHOW TABLES, ...) are matched,
// ignoring case, on names carrying literal quotes or __show_tables_expanded,
// so only a plain name, without dots or quotes and none of those, is taken
// at face value; anything else is unresolved.
// Names DuckDB's SHOW answers with a catalog listing, without their quotes.
var showListings = map[string]bool{"tables": true, "databases": true, "schemas": true, "variables": true}

func showName(ref map[string]any) (string, bool) {
	name, _ := ref["table_name"].(string)
	cat, _ := ref["catalog_name"].(string)
	sch, _ := ref["schema_name"].(string)
	qn, _ := ref["qualified_name"].(map[string]any)
	path, _ := qn["path"].([]any)
	if name == "" || cat != "" || sch != "" || len(path) != 1 || path[0] != name {
		return "", false
	}
	if strings.ContainsAny(name, `."`) || showListings[strings.ToLower(name)] || strings.HasPrefix(strings.ToLower(name), "__show") {
		return "", false
	}
	return name, true
}

// astSources lists base table references (minus CTE names in scope) and table
// function calls of a SELECT, from DuckDB's own parser. Tables named by SHOW
// count as references (CTEs do not shadow them); a SHOW whose table cannot be
// told (a catalog listing, a name DuckDB parses again) is an error.
func astSources(ctx context.Context, c *duckdb.Conn, query string) (tables [][]string, funcs []string, err error) {
	stmts, err := parseSQL(ctx, c, query)
	if err != nil {
		return nil, nil, err
	}

	unknownShow := false
	var walk func(n any, ctes []string)
	walk = func(n any, ctes []string) {
		switch v := n.(type) {
		case []any:
			for _, x := range v {
				walk(x, ctes)
			}
		case map[string]any:
			// CTEs defined on a query node are visible in that whole node,
			// including their own bodies (recursive CTEs).
			if cm, ok := v["cte_map"].(map[string]any); ok {
				entries, _ := cm["map"].([]any)
				for _, en := range entries {
					if m, ok := en.(map[string]any); ok {
						if k, ok := m["key"].(string); ok {
							ctes = append(ctes[:len(ctes):len(ctes)], strings.ToLower(k))
						}
					}
				}
			}
			switch v["type"] {
			case "SHOW_REF":
				// With an inner query, its tables are found below.
				if _, ok := v["query"].(map[string]any); ok {
					if t := v["show_type"]; t != "DESCRIBE" && t != "SUMMARY" && t != "SHOW" {
						unknownShow = true
					}
				} else if name, ok := showName(v); ok && v["show_type"] == "SHOW" {
					tables = append(tables, []string{name})
				} else {
					unknownShow = true
				}
			case "BASE_TABLE":
				parts := tableParts(v)
				if len(parts) == 1 && contains(ctes, strings.ToLower(parts[0])) {
					break
				}
				tables = append(tables, parts)
			case "TABLE_FUNCTION":
				if fn, ok := v["function"].(map[string]any); ok {
					if name, ok := fn["function_name"].(string); ok {
						funcs = append(funcs, strings.ToLower(name))
					}
				}
			}
			for _, x := range v {
				walk(x, ctes)
			}
		}
	}
	walk(stmts, nil)
	if unknownShow {
		return nil, nil, errors.New("SHOW of a catalog listing or an unparseable name")
	}
	return tables, funcs, nil
}

// TableName is a catalog, schema and object identity folded the same way
// DuckDB folds identifiers (ASCII only, including quoted identifiers).
type TableName [3]string

func foldIdentifier(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// NewTableName constructs an identity from decoded catalog fields.
func NewTableName(catalog, schema, name string) TableName {
	return TableName{foldIdentifier(catalog), foldIdentifier(schema), foldIdentifier(name)}
}

// ParseTableName accepts SQL-quoted fields and legacy raw fields containing
// spaces. A dot inside a field must be quoted.
func ParseTableName(s string) (TableName, error) {
	name, err := tableDisplayParts(s)
	if err != nil {
		return TableName{}, err
	}
	return NewTableName(name[0], name[1], name[2]), nil
}

func tableDisplayParts(s string) ([3]string, error) {
	var name [3]string
	bad := func() ([3]string, error) {
		return [3]string{}, fmt.Errorf("table %q must be catalog.schema.table", s)
	}
	rest := s
	for i := range name {
		var part string
		if strings.HasPrefix(rest, `"`) {
			var b strings.Builder
			rest = rest[1:]
			for {
				before, after, found := strings.Cut(rest, `"`)
				if !found {
					return bad()
				}
				b.WriteString(before)
				rest = after
				if !strings.HasPrefix(rest, `"`) {
					break
				}
				b.WriteByte('"')
				rest = rest[1:]
			}
			part = b.String()
		} else {
			end := strings.IndexByte(rest, '.')
			if end < 0 {
				end = len(rest)
			}
			part, rest = rest[:end], rest[end:]
			if strings.ContainsRune(part, '"') || strings.TrimSpace(part) == "" {
				return bad()
			}
		}
		if part == "" || !utf8.ValidString(part) || strings.ContainsRune(part, 0) {
			return bad()
		}
		name[i] = part
		if i < len(name)-1 {
			if !strings.HasPrefix(rest, ".") {
				return bad()
			}
			rest = rest[1:]
		}
	}
	if rest != "" {
		return bad()
	}
	return name, nil
}

func (n TableName) sql() string { return quoteCatalogName(n) }

func quoteCatalogName(n [3]string) string {
	return quoteIdent(n[0]) + "." + quoteIdent(n[1]) + "." + quoteIdent(n[2])
}

func (n TableName) String() string { return formatCatalogName(n) }

func formatCatalogName(n [3]string) string {
	var parts [3]string
	for i, part := range n {
		tokens, ok := tokenize(part)
		// DuckDB's plans quote every name outside [A-Za-z0-9_], accented
		// ones included: match them, so a target reads like a source.
		ascii := !strings.ContainsFunc(part, func(r rune) bool { return r >= utf8.RuneSelf || r == '$' })
		if !ok || !ascii || len(tokens) != 1 || tokens[0].kind != tokWord || tokens[0].text != part {
			part = quoteIdent(part)
		}
		parts[i] = part
	}
	return strings.Join(parts[:], ".")
}

// parsePlanTable requires a complete three-part identity from DuckDB.
func parsePlanTable(s string) (TableName, error) {
	tokens, ok := tokenize(s)
	c := cursor{toks: tokens}
	parts, valid := c.name()
	if !ok || !valid || len(parts) != 3 || c.i != len(tokens) || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return TableName{}, fmt.Errorf("cannot resolve table in query plan")
	}
	return NewTableName(parts[0], parts[1], parts[2]), nil
}

// tableParts returns the name of a BASE_TABLE reference as written. Since
// DuckDB 2.0 a name may have more than three parts (nested schemas), which
// catalog_name, schema_name and table_name cannot hold: the full path is in
// qualified_name, and the separate fields are only a fallback.
func tableParts(ref map[string]any) []string {
	qn, _ := ref["qualified_name"].(map[string]any)
	if path, ok := qn["path"].([]any); ok && len(path) > 0 {
		parts := make([]string, 0, len(path))
		for _, p := range path {
			if s, ok := p.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) == len(path) {
			return parts
		}
	}
	var parts []string
	for _, k := range []string{"catalog_name", "schema_name", "table_name"} {
		if p, _ := ref[k].(string); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
