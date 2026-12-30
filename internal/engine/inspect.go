package engine

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	mapping "github.com/duckdb/duckdb-go-bindings"
	duckdb "github.com/duckdb/duckdb-go/v2"
)

// Statement types the driver does not export constants for.
var (
	stmtMergeInto        = duckdb.StmtType(mapping.StatementTypeMergeInto)
	stmtCopyDatabase     = duckdb.StmtType(mapping.StatementTypeCopyDatabase)
	stmtUpdateExtensions = duckdb.StmtType(mapping.StatementTypeUpdateExtensions)
)

var stmtTypeNames = map[duckdb.StmtType]string{
	duckdb.STATEMENT_TYPE_INVALID:      "INVALID",
	duckdb.STATEMENT_TYPE_SELECT:       "SELECT",
	duckdb.STATEMENT_TYPE_INSERT:       "INSERT",
	duckdb.STATEMENT_TYPE_UPDATE:       "UPDATE",
	duckdb.STATEMENT_TYPE_EXPLAIN:      "EXPLAIN",
	duckdb.STATEMENT_TYPE_DELETE:       "DELETE",
	duckdb.STATEMENT_TYPE_PREPARE:      "PREPARE",
	duckdb.STATEMENT_TYPE_CREATE:       "CREATE",
	duckdb.STATEMENT_TYPE_EXECUTE:      "EXECUTE",
	duckdb.STATEMENT_TYPE_ALTER:        "ALTER",
	duckdb.STATEMENT_TYPE_TRANSACTION:  "TRANSACTION",
	duckdb.STATEMENT_TYPE_COPY:         "COPY",
	duckdb.STATEMENT_TYPE_ANALYZE:      "ANALYZE",
	duckdb.STATEMENT_TYPE_VARIABLE_SET: "VARIABLE_SET",
	duckdb.STATEMENT_TYPE_CREATE_FUNC:  "CREATE_FUNC",
	duckdb.STATEMENT_TYPE_DROP:         "DROP",
	duckdb.STATEMENT_TYPE_EXPORT:       "EXPORT",
	duckdb.STATEMENT_TYPE_PRAGMA:       "PRAGMA",
	duckdb.STATEMENT_TYPE_VACUUM:       "VACUUM",
	duckdb.STATEMENT_TYPE_CALL:         "CALL",
	duckdb.STATEMENT_TYPE_SET:          "SET",
	duckdb.STATEMENT_TYPE_LOAD:         "LOAD",
	duckdb.STATEMENT_TYPE_RELATION:     "RELATION",
	duckdb.STATEMENT_TYPE_EXTENSION:    "EXTENSION",
	duckdb.STATEMENT_TYPE_LOGICAL_PLAN: "LOGICAL_PLAN",
	duckdb.STATEMENT_TYPE_ATTACH:       "ATTACH",
	duckdb.STATEMENT_TYPE_DETACH:       "DETACH",
	duckdb.STATEMENT_TYPE_MULTI:        "MULTI",
	stmtMergeInto:                      "MERGE",
	stmtCopyDatabase:                   "COPY_DATABASE",
	stmtUpdateExtensions:               "UPDATE_EXTENSIONS",
}

func stmtTypeName(t duckdb.StmtType) string {
	if n, ok := stmtTypeNames[t]; ok {
		return n
	}
	return "UNKNOWN"
}

// Statement types whose logical plan lists the tables they read.
var planned = map[duckdb.StmtType]bool{
	duckdb.STATEMENT_TYPE_SELECT: true,
	duckdb.STATEMENT_TYPE_INSERT: true,
	duckdb.STATEMENT_TYPE_UPDATE: true,
	duckdb.STATEMENT_TYPE_DELETE: true,
	duckdb.STATEMENT_TYPE_CREATE: true,
	stmtMergeInto:                true,
}

// Statement types whose writes the tokenizer extracts.
var writes = map[duckdb.StmtType]bool{
	duckdb.STATEMENT_TYPE_INSERT:      true,
	duckdb.STATEMENT_TYPE_UPDATE:      true,
	duckdb.STATEMENT_TYPE_DELETE:      true,
	duckdb.STATEMENT_TYPE_CREATE:      true,
	duckdb.STATEMENT_TYPE_CREATE_FUNC: true,
	duckdb.STATEMENT_TYPE_DROP:        true,
	duckdb.STATEMENT_TYPE_ALTER:       true,
	duckdb.STATEMENT_TYPE_COPY:        true,
	stmtMergeInto:                     true,
}

// inspect resolves what a prepared statement reads and writes. Reads come from
// DuckDB's own unoptimized logical plan (views, aliases and USING already
// resolved). DuckDB does not expose write targets, so those come from a small
// tokenizer; when either side cannot be determined, Resolved is false and the
// policy should fail closed.
func (e *Engine) inspect(ctx context.Context, c *duckdb.Conn, typ duckdb.StmtType, query string, args []driver.NamedValue, database string) (Inspection, error) {
	insp := Inspection{StatementType: stmtTypeName(typ), Database: database, Resolved: true}

	if typ == duckdb.STATEMENT_TYPE_EXPLAIN {
		// Both forms require authorization for the inner statement. Keep
		// plain EXPLAIN SELECT distinct so policy can recognize plan requests.
		inner, analyze, ok := stripExplain(query)
		if !ok {
			return insp, ErrForbidden
		}
		ds, err := prepareSingle(ctx, c, inner)
		if err != nil {
			return insp, &QueryError{err}
		}
		innerType, err := ds.(*duckdb.Stmt).StatementType()
		ds.Close()
		if err != nil {
			return insp, &QueryError{err}
		}
		if alwaysDenied[innerType] || (innerType != duckdb.STATEMENT_TYPE_SELECT && !writes[innerType]) {
			return insp, ErrForbidden
		}
		sub, err := e.inspect(ctx, c, innerType, inner, args, database)
		if err != nil {
			return insp, err
		}
		if !analyze && innerType == duckdb.STATEMENT_TYPE_SELECT {
			sub.StatementType = insp.StatementType
		}
		return sub, nil
	}

	if typ == duckdb.STATEMENT_TYPE_SELECT &&
		strings.Contains(strings.ToUpper(query), "PRAGMA") {
		// DuckDB prepares read PRAGMAs as SELECT, but EXPLAIN cannot
		// plan the original PRAGMA syntax. Keep them unresolved for policy.
		toks, ok := tokenize(normalizeSQLWhitespace(query))
		if ok && (&cursor{toks: toks}).accept("PRAGMA") {
			insp.Tables, insp.Targets, insp.Functions, insp.Databases = []string{}, []string{}, []string{}, []string{}
			insp.Resolved = false
			return insp, nil
		}
	}

	var targets, reads [][]string
	if writes[typ] {
		var verb string
		var ok bool
		verb, targets, reads, ok = writeTargets(query)
		if !ok || !verbMatches(verb, typ) || len(targets) == 0 ||
			// TODO: Enable COPY TO once DuckDB exposes the exact export input.
			(typ == duckdb.STATEMENT_TYPE_COPY && len(reads) > 0) {
			return insp, ErrForbidden
		}
	}

	if planned[typ] {
		tables, funcs, chunks, err := planSources(ctx, c, query, args)
		if errors.Is(err, ErrForbidden) {
			return insp, err
		}
		if err != nil {
			// A planning failure can abort the transaction. Query must
			// stop before executing the statement prepared in that snapshot.
			insp.Tables, insp.Targets, insp.Functions, insp.Databases = []string{}, []string{}, []string{}, []string{}
			insp.Resolved = false
			return insp, &QueryError{err}
		} else {
			insp.planTables, insp.planFuncs, insp.planned = slices.Clone(tables), slices.Clone(funcs), true
			insp.Tables = tables
			insp.Functions = funcs
			if typ == duckdb.STATEMENT_TYPE_SELECT {
				e.inspectSequences(ctx, c, query, &insp)
			}
			e.resolveCatalogScans(ctx, c, typ, query, database, &insp)
			describes := 0
			switch {
			case typ == duckdb.STATEMENT_TYPE_SELECT && mayShow(query):
				if describes, err = e.inspectShows(ctx, c, query, args, database, &insp); err != nil {
					return Inspection{StatementType: insp.StatementType, Database: database}, err
				}
			case typ != duckdb.STATEMENT_TYPE_SELECT && showKeyword(query):
				// A write reading DESCRIBE output (INSERT ... FROM (DESCRIBE
				// t), CREATE TABLE AS ...) would copy metadata the plan does
				// not attribute; DuckDB only parses SELECT to JSON, so fail
				// closed.
				insp.Resolved = false
			}
			// More bind-time results than DESCRIBEs in the statement: a view
			// or table macro wraps one, describing a table nobody named.
			if chunks > describes {
				insp.Resolved = false
			}
		}
	}

	if !planned[typ] && !writes[typ] {
		// No way to tell what this statement type touches (CALL, VACUUM,
		// COPY DATABASE, future types...): leave it to the policy, fail closed.
		insp.Resolved = false
	}
	if writes[typ] {
		var altered [3]string
		var alteredDisplay string
		if typ == duckdb.STATEMENT_TYPE_ALTER && len(targets) > 0 {
			tokens, valid := tokenize(query)
			cur := cursor{toks: tokens}
			if valid && cur.accept("ALTER") && cur.accept("TABLE") {
				relation, err := e.sourceRelation(ctx, c, targets[0], database, e.schemas[database], false)
				if err != nil {
					insp.Resolved = false
				} else {
					alteredDisplay = e.physicalDisplay(ctx, c, relation.display, insp.Tables)
					altered, _ = tableDisplayParts(alteredDisplay)
				}
			}
		}
		for i, t := range targets {
			if altered != ([3]string{}) {
				if i == 0 {
					insp.Targets = append(insp.Targets, alteredDisplay)
				} else {
					insp.Targets = append(insp.Targets, e.policyName([3]string{altered[0], altered[1], t[len(t)-1]}))
				}
				continue
			}
			if len(t) == 2 && t[0] == secretMark {
				insp.Targets = append(insp.Targets, e.qualify(t, database))
				continue
			}
			parts := e.qualifyParts(t, database)
			if len(parts) == 3 && parts[2] != schemaMark {
				name := [3]string{parts[0], parts[1], parts[2]}
				if !e.IsRemote(formatCatalogName(name)) && physicalTable(c, NewTableName(name[0], name[1], name[2])) {
					insp.Targets = append(insp.Targets, e.physicalDisplay(ctx, c, name, insp.Tables))
					continue
				}
			}
			insp.Targets = append(insp.Targets, e.qualify(t, database))
		}
		for _, t := range reads {
			insp.Tables = append(insp.Tables, e.qualify(t, database))
		}
	}

	insp.Tables = uniq(insp.Tables)
	insp.Targets = uniq(insp.Targets)
	insp.Functions = uniq(insp.Functions)
	dbs := []string{}
	for _, n := range append(slices.Clone(insp.Tables), insp.Targets...) {
		if strings.HasPrefix(n, "secret:") {
			continue
		}
		if table, err := tableDisplayParts(n); err == nil {
			dbs = append(dbs, table[0])
		} else {
			dbs = append(dbs, strings.SplitN(n, ".", 2)[0])
		}
	}
	insp.Databases = uniq(dbs)
	return insp, nil
}

func verbMatches(verb string, typ duckdb.StmtType) bool {
	switch verb {
	case "INSERT":
		return typ == duckdb.STATEMENT_TYPE_INSERT
	case "UPDATE":
		return typ == duckdb.STATEMENT_TYPE_UPDATE
	case "DELETE", "TRUNCATE":
		return typ == duckdb.STATEMENT_TYPE_DELETE
	case "CREATE":
		return typ == duckdb.STATEMENT_TYPE_CREATE || typ == duckdb.STATEMENT_TYPE_CREATE_FUNC
	case "DROP":
		return typ == duckdb.STATEMENT_TYPE_DROP
	case "ALTER", "COMMENT":
		return typ == duckdb.STATEMENT_TYPE_ALTER
	case "COPY":
		return typ == duckdb.STATEMENT_TYPE_COPY
	case "MERGE":
		return typ == stmtMergeInto
	}
	return false
}

func restartTx(ctx context.Context, c *duckdb.Conn, beginSQL string) error {
	if _, err := c.ExecContext(ctx, "ROLLBACK", nil); err != nil {
		return err
	}
	_, err := c.ExecContext(ctx, beginSQL, nil)
	return err
}

func uniq(s []string) []string {
	if len(s) == 0 {
		return []string{}
	}
	slices.Sort(s)
	return slices.Compact(s)
}

// qualify turns a 1-3 part name into catalog.schema.name.
func (e *Engine) qualify(parts []string, database string) string {
	if len(parts) == 2 && parts[0] == secretMark {
		return "secret:" + parts[1]
	}
	parts = e.qualifyParts(parts, database)
	if len(parts) != 3 {
		return strings.Join(parts, ".")
	}
	if parts[2] == schemaMark {
		return strings.Join(parts[:2], ".") + ".*"
	}
	// Keep legacy bare Unicode names for unbound local targets. Existing
	// tables use the plan spelling, including its quotes around these names.
	if !e.IsRemote(formatCatalogName([3]string(parts))) {
		raw := strings.Join(parts, ".")
		if tokens, ok := tokenize(raw); ok && len(tokens) == 5 &&
			tokens[0].kind == tokWord && tokens[0].text == parts[0] &&
			tokens[2].kind == tokWord && tokens[2].text == parts[1] &&
			tokens[4].kind == tokWord && tokens[4].text == parts[2] {
			return raw
		}
	}
	return e.policyName([3]string(parts))
}

func (e *Engine) qualifyParts(parts []string, database string) []string {
	switch len(parts) {
	case 1:
		return []string{database, e.schemas[database], parts[0]}
	case 2:
		if parts[1] == schemaMark {
			return []string{database, parts[0], schemaMark}
		}
		// DuckDB reads x.t as catalog x (its default schema) when x is an
		// attached catalog, else as schema x of the current catalog; when
		// both exist it refuses the statement as ambiguous.
		if name, ok := e.catalogs[strings.ToLower(parts[0])]; ok {
			sch := e.schemas[name]
			if sch == "" {
				sch = "main"
			}
			return []string{name, sch, parts[1]}
		}
		return []string{database, parts[0], parts[1]}
	default:
		if len(parts) > 0 {
			if name, ok := e.catalogs[strings.ToLower(parts[0])]; ok {
				parts = slices.Clone(parts)
				parts[0] = name
			}
		}
	}
	return parts
}

// physicalDisplay takes the spelling of an existing physical target from
// DuckDB. The input is already fully qualified and confirmed as a table.
func (e *Engine) physicalDisplay(ctx context.Context, c *duckdb.Conn, name [3]string, reads []string) string {
	key := NewTableName(name[0], name[1], name[2])
	for _, table := range reads {
		if bound, err := ParseTableName(table); err == nil && bound == key {
			return table
		}
	}
	if !e.IsRemote(formatCatalogName(name)) {
		tables, _, _, err := planSources(ctx, c, "SELECT * FROM "+quoteCatalogName(name)+" LIMIT 0", nil)
		if err == nil && len(tables) == 1 {
			if bound, err := ParseTableName(tables[0]); err == nil && bound == key {
				return tables[0]
			}
		}
	}
	return e.policyName(name)
}

// policyName keeps DuckDB spellings and uses an ASCII-folded spelling for
// remote schema and table names, which lake scan plans do not expose.
func (e *Engine) policyName(name [3]string) string {
	if e.IsRemote(formatCatalogName(name)) {
		name[1], name[2] = foldIdentifier(name[1]), foldIdentifier(name[2])
	}
	return formatCatalogName(name)
}

type planNode struct {
	Name      string          `json:"name"`
	Children  []planNode      `json:"children"`
	ExtraInfo json.RawMessage `json:"extra_info"`
}

// Leaf operators of a logical plan that are not table functions.
var plainLeaves = map[string]bool{
	"DUMMY_SCAN": true, "EMPTY_RESULT": true, "CHUNK_GET": true, "COLUMN_DATA_GET": true,
	"CTE_SCAN": true, "CTE_REF": true, "DELIM_GET": true, "EXPRESSION_GET": true,
}

// planSources returns the tables (from scan nodes carrying a Table) and the
// table functions (other leaf scans, e.g. read_csv, range) of the statement's
// unoptimized logical plan.
//
// chunks counts CHUNK_GET leaves: results DuckDB materialized while binding.
// Only DESCRIBE/SHOW produce them, whether written in the statement or
// hidden in a view or table macro.
func planSources(ctx context.Context, c *duckdb.Conn, query string, args []driver.NamedValue) (tables, funcs []string, chunks int, err error) {
	ds, err := prepareSingle(ctx, c, "EXPLAIN (FORMAT JSON) "+query)
	if err != nil {
		return nil, nil, 0, err
	}
	defer ds.Close()
	rows, err := ds.(*duckdb.Stmt).QueryContext(ctx, args)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()

	dest := make([]driver.Value, 2)
	for {
		if err := rows.Next(dest); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil, 0, errors.New("no logical plan in EXPLAIN output")
			}
			return nil, nil, 0, err
		}
		if k, _ := dest[0].(string); k != "logical_plan" {
			continue
		}
		plan, _ := dest[1].(string)
		var roots []planNode
		if err := json.Unmarshal([]byte(plan), &roots); err != nil {
			return nil, nil, 0, err
		}
		invalidTable := false
		var walk func([]planNode)
		walk = func(ns []planNode) {
			for _, n := range ns {
				var info struct {
					Table string `json:"Table"`
				}
				switch {
				case json.Unmarshal(n.ExtraInfo, &info) == nil && info.Table != "":
					_, err := parsePlanTable(info.Table)
					if err != nil {
						invalidTable = true
					} else {
						tables = append(tables, info.Table)
					}
				case n.Name == "CHUNK_GET":
					chunks++
				case len(n.Children) == 0 && !plainLeaves[n.Name]:
					function := strings.ToLower(n.Name)
					if table := internalAuditTable(function); table != "" {
						tables = append(tables, table)
					} else {
						funcs = append(funcs, function)
					}
				}
				walk(n.Children)
			}
		}
		walk(roots)
		if invalidTable {
			return nil, nil, 0, ErrForbidden
		}
		return tables, funcs, chunks, nil
	}
}

// NamedSources contains only identifiers written in a statement. It is
// independent of how those identifiers bind or what their views expand to.
type NamedSources struct {
	Tables, Targets [][]string
	Functions       []string
}

func namedSources(ctx context.Context, c *duckdb.Conn, query string) NamedSources {
	if inner, _, ok := stripExplain(query); ok {
		query = inner
	}
	if tables, funcs, err := astSources(ctx, c, query); err == nil {
		return NamedSources{Tables: tables, Functions: uniq(funcs)}
	}
	if _, targets, reads, ok := writeTargets(query); ok {
		return NamedSources{Tables: reads, Targets: targets}
	}
	return NamedSources{}
}
