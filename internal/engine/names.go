package engine

import (
	"context"
	"strings"
)

// NameSpelling is how the policy sees a table or schema that Names was asked
// about under another spelling.
type NameSpelling struct{ Written, Actual string }

// MisspelledNames compares names with the tables, views and schemas of the
// catalog. It returns those that mean one of them but are spelled in another
// way than input.tables and input.targets spell it (letter case or quotes),
// so that a policy comparing the text would not match. Names that mean
// nothing in the catalog are left out. Only names are listed: no table's
// metadata is loaded.
func (e *Engine) MisspelledNames(ctx context.Context, names []string) ([]NameSpelling, error) {
	var candidates []string
	for _, n := range names {
		db, _, dotted := strings.Cut(n, ".")
		if _, known := e.known[strings.ToLower(strings.Trim(db, `"`))]; dotted && known {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	conn, err := e.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	objs, err := e.schemaObjects(ctx, conn)
	if err != nil {
		return nil, err
	}
	// Folded, unquoted spelling -> the ones the policy sees.
	actual := map[string][]string{}
	add := func(plain, name string) {
		key := foldIdentifier(plain)
		for _, have := range actual[key] {
			if have == name {
				return
			}
		}
		actual[key] = append(actual[key], name)
	}
	for _, o := range objs {
		q := o.Qualified()
		add(o.Database+"."+o.Schema+"."+o.Name, q)
		if parts, err := tableDisplayParts(q); err == nil {
			schema := formatCatalogName([3]string{parts[0], parts[1], "t"})
			add(o.Database+"."+o.Schema, strings.TrimSuffix(schema, ".t"))
		}
	}
	var out []NameSpelling
	for _, n := range candidates {
		text := strings.TrimSuffix(n, ".") // a prefix, as in startswith
		plain := text
		if parts, err := tableDisplayParts(text); err == nil {
			plain = strings.Join(parts[:], ".")
		}
		spellings := actual[foldIdentifier(plain)]
		if len(spellings) == 0 {
			continue
		}
		matches := false
		for _, s := range spellings {
			matches = matches || s == text
		}
		if !matches {
			out = append(out, NameSpelling{Written: n, Actual: strings.Join(spellings, " or ")})
		}
	}
	return out, nil
}
