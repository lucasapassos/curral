package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"strings"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

type tableStage struct {
	name, admitted TableName
	filter, output string
}

func stageName() TableName {
	return NewTableName("temp", "main", "curral_stage_"+strings.ToLower(rand.Text()))
}

func (s *tableStage) create(ctx context.Context, c *duckdb.Conn) error {
	exec := func(sql string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, sql, nil)
		return safeProtectedError(ctx, "stage", err)
	}
	if s.filter != "" {
		if err := exec("CREATE TEMP TABLE " + s.admitted.sql() + " AS " + s.filter); err != nil {
			return err
		}
	}
	if err := exec("CREATE TEMP TABLE " + s.name.sql() + " AS " + s.output); err != nil {
		return err
	}
	if s.filter != "" {
		return exec("DROP TABLE " + s.admitted.sql())
	}
	return nil
}

func (e *Engine) isolatedSubquery(ctx context.Context, c *duckdb.Conn, rw *rewrite, table TableName,
	p Protection, ref map[string]any, calls map[functionRef]bool, columns *stageColumns,
	schemaOnly bool,
) (any, bool, error) {
	if e.IsRemote(table.String()) {
		return nil, true, errProtected("isolation requires a local DuckDB table")
	}
	stage := rw.stages[table]
	if stage == nil {
		var err error
		stage, err = e.planStage(ctx, c, table, p, calls, columns, schemaOnly)
		if err != nil {
			return nil, true, err
		}
		if rw.stages == nil {
			rw.stages = make(map[TableName]*tableStage)
			rw.stageNames = make(map[TableName]bool)
		}
		rw.stages[table] = stage
		rw.stageNames[stage.name] = true
	}
	// Keep the normal subquery interface, including hiding the temp table's
	// implicit rowid. No caller-authored reference is rebound to a stage.
	stmts, err := parseSQL(ctx, c, "SELECT * FROM "+stage.name.sql())
	if err != nil {
		return nil, true, safeProtectedError(ctx, "stage", err)
	}
	if len(stmts) != 1 {
		return nil, true, errProtected("cannot verify isolated reference")
	}
	return subqueryRef(ref, ref["column_name_alias"], stmts[0]), true, nil
}

func (e *Engine) planStage(ctx context.Context, c *duckdb.Conn, table TableName, p Protection,
	calls map[functionRef]bool, columns *stageColumns, schemaOnly bool,
) (*tableStage, error) {
	stage := &tableStage{name: stageName()}
	build := func(source TableName, p Protection, alias string) (string, error) {
		stmt, err := parseSQL(ctx, c, protectionSQL(source.String(), p))
		if err != nil {
			return "", safeProtectedError(ctx, "stage", err)
		}
		if len(stmt) != 1 {
			return "", errProtected("cannot verify isolation rule")
		}
		if err := e.bindRule(ctx, c, stmt[0], source, calls, map[TableName]bool{}); err != nil {
			return "", err
		}
		if alias != "" {
			admitted, err := parseSQL(ctx, c, "SELECT * FROM "+source.sql())
			if err != nil {
				return "", safeProtectedError(ctx, "stage", err)
			}
			if len(admitted) != 1 {
				return "", errProtected("cannot verify admitted rows")
			}
			// The intermediate table has a new implicit rowid. Expose
			// only its stored columns to the mask to prevent rebinding.
			body, _ := stmt[0].(map[string]any)["node"].(map[string]any)
			ref := body["from_table"].(map[string]any)
			ref["alias"] = alias
			body["from_table"] = subqueryRef(ref, nil, admitted[0])
		}
		doc, err := json.Marshal(map[string]any{"error": false, "statements": stmt})
		if err != nil {
			return "", safeProtectedError(ctx, "stage", err)
		}
		sql, final, err := renderVerifiedSQL(ctx, c, string(doc))
		if err != nil {
			return "", safeProtectedError(ctx, "stage", err)
		}
		if err := checkRoundTrip(string(doc), final); err != nil {
			return "", err
		}
		if err := rejectDirectDynamicSQL(sql); err != nil {
			return "", err
		}
		if schemaOnly {
			sql += " LIMIT 0"
		}
		return sql, nil
	}

	source, alias := table, ""
	if p.Filter != "" && len(p.Masks) != 0 {
		// Only trusted expressions run in these statements. Separate the
		// masks from the filter so even optimizer rewrites cannot make them
		// consume rejected rows.
		filter, err := build(table, Protection{Filter: p.Filter}, "")
		if err != nil {
			return nil, err
		}
		stage.admitted, stage.filter = stageName(), filter
		source, alias, p.Filter = stage.admitted, table[2], ""
	}
	output, err := build(source, p, alias)
	if err != nil {
		return nil, err
	}
	if columns != nil {
		projection, err := stageProjection(ctx, c, table, columns)
		if err != nil {
			return nil, err
		}
		if len(projection) > 0 {
			output = "SELECT " + strings.Join(projection, ", ") + " FROM (" + output + ")"
		}
	}
	stage.output = output
	return stage, nil
}

// Only narrow a single physical source in a simple SELECT. Joins, views,
// stars, nested scopes, positional references and column aliases on the
// source use the full projection, which preserves their binding semantics.
type stageColumns struct {
	names     map[string]bool
	qualified []map[string]any
	alias     string
}

func stageColumnReferences(doc any) *stageColumns {
	root, _ := doc.(map[string]any)
	stmts, _ := root["statements"].([]any)
	if len(stmts) != 1 {
		return nil
	}
	stmt, _ := stmts[0].(map[string]any)
	node, _ := stmt["node"].(map[string]any)
	source, _ := node["from_table"].(map[string]any)
	cteMap, _ := node["cte_map"].(map[string]any)
	ctes, _ := cteMap["map"].([]any)
	aliases, _ := source["column_name_alias"].([]any)
	if node["type"] != "SELECT_NODE" || source["type"] != "BASE_TABLE" || len(ctes) != 0 || len(aliases) != 0 {
		return nil
	}
	name, _ := source["table_name"].(string)
	alias, _ := source["alias"].(string)
	columns := &stageColumns{names: make(map[string]bool), alias: alias}
	certain := true
	for _, key := range []string{"select_list", "where_clause", "group_expressions", "having", "qualify", "modifiers"} {
		_, err := walkSourceTree(node[key], nil, func(n map[string]any, _ []string) (any, bool, error) {
			switch n["type"] {
			case "STAR", "COLUMNS", "POSITIONAL_REFERENCE", "LAMBDA", "SUBQUERY", "SELECT_NODE":
				certain = false
			case "COLUMN_REF":
				names, _ := n["column_names"].([]any)
				if len(names) == 0 || len(names) > 4 {
					certain = false
					break
				}
				col, _ := names[len(names)-1].(string)
				col = foldIdentifier(col)
				if col == "" || col == foldIdentifier(name) || col == foldIdentifier(alias) {
					certain = false
				}
				columns.names[col] = true
				if len(names) > 1 {
					columns.qualified = append(columns.qualified, n)
				}
			}
			return n, !certain, nil
		})
		if err != nil || !certain {
			return nil
		}
	}
	if len(columns.names) == 0 {
		return nil
	}
	return columns
}

func stageProjection(ctx context.Context, c *duckdb.Conn, table TableName, refs *stageColumns) ([]string, error) {
	stmt, err := c.Prepare("SELECT * FROM " + table.sql() + " LIMIT 0")
	if err != nil {
		return nil, safeProtectedError(ctx, "stage", err)
	}
	defer stmt.Close()
	typed := stmt.(*duckdb.Stmt)
	count, err := typed.ColumnCount()
	if err != nil {
		return nil, safeProtectedError(ctx, "stage", err)
	}
	missing := maps.Clone(refs.names)
	physical := make(map[string]bool, count)
	var projection []string
	for i := range count {
		name, err := typed.ColumnName(i)
		if err != nil {
			return nil, safeProtectedError(ctx, "stage", err)
		}
		key := foldIdentifier(name)
		physical[key] = true
		if missing[key] {
			projection = append(projection, quoteIdent(name))
			delete(missing, key)
		}
	}
	for _, ref := range refs.qualified {
		parts := ref["column_names"].([]any)
		first, _ := parts[0].(string)
		if physical[foldIdentifier(first)] {
			// The qualifier might be a STRUCT column. Keep the full shape.
			return nil, nil
		}
		qualifier := table[4-len(parts):]
		if refs.alias != "" {
			qualifier = []string{foldIdentifier(refs.alias)}
		}
		if len(qualifier) != len(parts)-1 {
			return nil, nil
		}
		for i, part := range parts[:len(parts)-1] {
			name, _ := part.(string)
			if foldIdentifier(name) != qualifier[i] {
				return nil, nil
			}
		}
	}
	if len(missing) > 0 {
		return nil, nil
	}
	// The replacement subquery keeps the table name or alias, but has no
	// schema or catalog qualifier of its own.
	for _, ref := range refs.qualified {
		parts := ref["column_names"].([]any)
		ref["column_names"] = parts[len(parts)-2:]
	}
	if len(projection) == count {
		return nil, nil
	}
	return projection, nil
}
