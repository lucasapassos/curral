package docs

import (
	"fmt"
	"slices"
	"strings"
)

// Catalog resolves the table and schema names a writer gives to the objects
// of the catalog, so documents are saved with fully qualified names and
// readers (and scopes) match them exactly. Names are compared ignoring
// case; the catalog's own spelling is kept.
type Catalog struct {
	tables  map[string][]string // the tables a name fits, by each suffix
	schemas map[string][]string // the schemas a name fits, likewise
}

// NewCatalog indexes qualified table names and their schemas.
func NewCatalog(tables []string) *Catalog {
	return NewCatalogWithSchemas(tables, tableSchemas(tables))
}

// NewCatalogWithSchemas indexes table and schema names separately. Callers
// with catalog metadata pass the schema names directly, so a dot in a
// table name does not become part of its schema.
func NewCatalogWithSchemas(tables, schemas []string) *Catalog {
	c := &Catalog{tables: map[string][]string{}, schemas: map[string][]string{}}
	for _, names := range []struct {
		index  map[string][]string
		values []string
	}{{c.tables, tables}, {c.schemas, schemas}} {
		seen := map[string]bool{}
		for _, name := range names.values {
			if key := strings.ToLower(name); !seen[key] {
				seen[key] = true
				indexAs(names.index, name)
			}
		}
	}
	return c
}

func tableSchemas(tables []string) []string {
	var schemas []string
	for _, table := range tables {
		if i := strings.LastIndex(table, "."); i > 0 {
			schemas = append(schemas, table[:i])
		}
	}
	return schemas
}

// indexAs records name under each of its suffixes, lowercase, keeping the
// original spelling as the value: "sales.main.orders" is found by
// "orders", "main.orders" and itself.
func indexAs(m map[string][]string, name string) {
	for _, k := range suffixes(strings.ToLower(name)) {
		m[k] = append(m[k], name)
	}
}

// suffixes are the dot-separated endings of name, the whole name first.
func suffixes(name string) []string {
	parts := strings.Split(name, ".")
	out := make([]string, len(parts))
	for i := range parts {
		out[i] = strings.Join(parts[i:], ".")
	}
	return out
}

// resolve names the one object name fits, or says why it fits none. The
// candidates of an ambiguous name are not listed: the writer learns that
// the name exists in several places, not where.
func resolve(idx map[string][]string, kind, name string) (string, error) {
	objs := idx[strings.ToLower(strings.TrimSpace(name))]
	switch len(objs) {
	case 0:
		return "", fmt.Errorf("%q is not a %s in the catalog", name, kind)
	case 1:
		return objs[0], nil
	}
	return "", fmt.Errorf("%q fits several %ss; qualify it", name, kind)
}

// Normalize rewrites the tables and schemas d names to their qualified
// catalog names, dropping duplicates. A name that fits nothing or several
// objects is an error (the write is refused) when strict; otherwise it is
// kept as written and returned, for the caller to log.
func (c *Catalog) Normalize(d *Doc, strict bool) (unresolved []string, err error) {
	var problems []string
	fix := func(idx map[string][]string, field, kind string, names []string) []string {
		var out []string
		for i, n := range names {
			q, err := resolve(idx, kind, n)
			if err != nil {
				problems = append(problems, fmt.Sprintf("context.%s[%d]: %v", field, i, err))
				unresolved = append(unresolved, n)
				q = n
			}
			if !slices.ContainsFunc(out, func(s string) bool { return strings.EqualFold(s, q) }) {
				out = append(out, q)
			}
		}
		return out
	}
	tables := fix(c.tables, "tables", "table", d.Context.Tables)
	schemas := fix(c.schemas, "schemas", "schema", d.Context.Schemas)
	if strict && len(problems) > 0 {
		return nil, invalid("%s", strings.Join(problems, "; "))
	}
	d.Context.Tables, d.Context.Schemas = tables, schemas
	return unresolved, nil
}
