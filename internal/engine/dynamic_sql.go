package engine

import (
	"fmt"
	"strings"
)

// SQL runners and scanners that take a relation name rather than a bound
// table reference. See the DuckDB 2.0 inventory in docs/security.md.
var dynamicSQL = []string{
	"query", "query_table", "duckdb_table_sample", "read_duckdb",
	"json_execute_serialized_sql", "json_serialize_plan",
	"mysql_query", "mysql_execute",
	"postgres_query", "postgres_execute",
	"sqlite_query", "sqlite_scan", "sqlite_attach",
	"quack_query", "quack_query_by_name",
	"ducklake_table_changes", "ducklake_table_insertions", "ducklake_table_deletions",
	"table_changes", "table_insertions", "table_deletions",
	"__internal_uc_plan_table_scan",
}

func rejectDirectDynamicSQL(query string) error {
	name, ambiguous := directDynamicSQL(query)
	if ambiguous {
		return fmt.Errorf("%w: cannot check the statement for dynamic SQL calls", ErrForbidden)
	}
	if name != "" {
		return fmt.Errorf("%w: direct calls to %s are not allowed", ErrForbidden, name)
	}
	return nil
}

// directDynamicSQL checks the original text before binding. A logical plan
// can omit these functions entirely after expanding them.
func directDynamicSQL(query string) (name string, ambiguous bool) {
	lower := strings.ToLower(query)
	mightRun := strings.Contains(lower, `u&"`) || strings.Contains(lower, "current_setting") ||
		strings.Contains(lower, "duckdb_settings") || strings.Contains(lower, "duckdb_secrets") ||
		strings.Contains(lower, "which_secret") || strings.Contains(lower, "nextval")
	for name := range catalogListing {
		mightRun = mightRun || strings.Contains(lower, name)
	}
	for _, name := range dynamicSQL {
		mightRun = mightRun || strings.Contains(lower, name)
	}
	if !mightRun {
		return "", false
	}
	toks, ok := tokenize(normalizeSQLWhitespace(query))
	if !ok {
		return "", true
	}
	// Exempt individual identifier tokens, not the contents of any clause.
	// A call in a default, CTE body, index expression, etc. is still a call.
	declared := dynamicSQLDeclarations(toks)
	for i, t := range toks {
		if t.kind == tokWord && t.up == "U" && i+2 < len(toks) &&
			toks[i+1].kind == tokOther && toks[i+1].text == "&" &&
			toks[i+2].kind == tokQuoted && t.end == toks[i+1].pos &&
			toks[i+1].end == toks[i+2].pos {
			return "", true
		}
		if t.kind == tokWord {
			switch t.up {
			case "CALL", "PRAGMA", "EXECUTE":
				c := cursor{toks: toks, i: i + 1}
				if parts, ok := c.name(); ok && isDynamicSQL(parts[len(parts)-1]) {
					return strings.ToLower(parts[len(parts)-1]), false
				}
			}
		}
		if (t.kind == tokWord || t.kind == tokQuoted) && hasPunct(toks, i+1, "(") && !declared[i] {
			name := foldIdentifier(t.text)
			if isDynamicSQL(name) || name == "current_setting" && !publicSetting(toks, i) {
				return name, false
			}
			if name == "nextval" && !(hasPunct(toks, i+3, ")") && toks[i+2].kind == tokString) {
				return computedNextval, false
			}
		}
	}
	return "", false
}

// A sequence named by an expression cannot be told to the policy.
const computedNextval = "nextval with anything but a quoted sequence name"

// current_setting can be folded away during binding. Only literal names of
// settings that carry public session preferences are admitted.
func publicSetting(toks []token, function int) bool {
	arg := function + 2
	if !hasPunct(toks, arg+1, ")") || toks[arg].kind != tokString {
		return false
	}
	switch foldIdentifier(toks[arg].text) {
	case "timezone", "calendar":
		return true
	}
	return false
}

func isDynamicSQL(name string) bool {
	if catalogListing[foldIdentifier(name)] {
		return true
	}
	switch foldIdentifier(name) {
	case "duckdb_settings", "duckdb_secrets", "which_secret":
		return true
	}
	for _, blocked := range dynamicSQL {
		if strings.EqualFold(name, blocked) {
			return true
		}
	}
	return false
}

// hasPunct checks the kind so quoted identifiers and strings cannot stand
// in for delimiters.
func hasPunct(toks []token, i int, punct string) bool {
	if i >= len(toks) {
		return false
	}
	t := toks[i]
	return t.kind == tokPunct && t.text == punct
}

func dynamicSQLDeclarations(toks []token) map[int]bool {
	marked := map[int]bool{}
	c := cursor{toks: toks}
	if c.accept("WITH") {
		c.accept("RECURSIVE")
		for {
			i := c.i
			if t := c.peek(); t.kind != tokWord && t.kind != tokQuoted {
				return marked
			}
			c.i++
			hasColumns := hasPunct(toks, c.i, "(")
			if hasColumns && !identifierList(&c) {
				return marked
			}
			if !c.accept("AS") {
				return marked
			}
			if c.accept("NOT") && !c.accept("MATERIALIZED") {
				return marked
			}
			c.accept("MATERIALIZED")
			end := closingParen(toks, c.i)
			if end < 0 {
				return marked
			}
			if hasColumns {
				marked[i] = true
			}
			c.i = end + 1
			if !hasPunct(toks, c.i, ",") {
				break
			}
			c.i++
		}
	}

	switch {
	case c.accept("INSERT"):
		if c.accept("OR") && !c.accept("REPLACE", "IGNORE") {
			break
		}
		if c.accept("INTO") {
			if _, ok := c.name(); ok {
				name := c.i - 1
				if identifierList(&c) {
					marked[name] = true
				}
			}
		}
	case c.accept("COPY"):
		if _, ok := c.name(); ok {
			name := c.i - 1
			if identifierList(&c) && c.accept("FROM") {
				marked[name] = true
			}
		}
	case c.accept("CREATE"):
		if c.accept("OR") && !c.accept("REPLACE") {
			break
		}
		c.accept("TEMP", "TEMPORARY")
		c.accept("PERSISTENT")
		c.accept("UNIQUE")
		table := c.accept("TABLE")
		index := !table && c.accept("INDEX")
		if !table && !index && !c.accept("VIEW", "MACRO", "FUNCTION") {
			break
		}
		if c.accept("IF") && !(c.accept("NOT") && c.accept("EXISTS")) {
			break
		}
		if _, ok := c.name(); !ok {
			break
		}
		if index {
			if !c.accept("ON") {
				break
			}
			if _, ok := c.name(); !ok {
				break
			}
		}
		end := closingParen(toks, c.i)
		if end < 0 {
			break
		}
		marked[c.i-1] = true
		if table {
			markReferences(toks, c.i+1, end, marked)
		}
	}
	return marked
}

func identifierList(c *cursor) bool {
	if !hasPunct(c.toks, c.i, "(") {
		return false
	}
	for {
		c.i++
		if t := c.peek(); t.kind != tokWord && t.kind != tokQuoted {
			return false
		}
		c.i++
		if !hasPunct(c.toks, c.i, ",") {
			break
		}
	}
	if !hasPunct(c.toks, c.i, ")") {
		return false
	}
	c.i++
	return true
}

func closingParen(toks []token, start int) int {
	if !hasPunct(toks, start, "(") {
		return -1
	}
	depth := 1
	for i := start + 1; i < len(toks); i++ {
		switch {
		case hasPunct(toks, i, "("):
			depth++
		case hasPunct(toks, i, ")"):
			depth--
			if depth == 0 {
				return i
			}
		case hasPunct(toks, i, ";"):
			return -1
		}
	}
	return -1
}

func markReferences(toks []token, start, end int, marked map[int]bool) {
	for i := start; i < end; i++ {
		if hasPunct(toks, i, "(") {
			i = closingParen(toks, i)
			if i < 0 {
				return
			}
			continue
		}
		c := cursor{toks: toks[:end], i: i}
		if c.accept("REFERENCES") {
			if _, ok := c.name(); ok {
				name := c.i - 1
				if identifierList(&c) {
					marked[name] = true
				}
			}
		}
	}
}
