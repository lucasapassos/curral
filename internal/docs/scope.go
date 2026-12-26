package docs

import (
	"slices"
	"strings"
)

// Scope is what a reader may see of a catalog: every table in it and the
// ones the reader may query, fully qualified as database.schema.table. It
// decides which documents the reader is shown.
type Scope struct {
	*Catalog
	visibleTables, visibleSchemas map[string]bool
}

// NewScope indexes the catalog (all) for a reader who may query visible.
// Names are compared ignoring case.
func NewScope(all, visible []string) *Scope {
	return NewScopeWithSchemas(all, visible, tableSchemas(all), tableSchemas(visible))
}

// NewScopeWithSchemas takes the schemas from catalog metadata.
func NewScopeWithSchemas(all, visible, allSchemas, visibleSchemas []string) *Scope {
	lowerSet := func(names []string) map[string]bool {
		set := make(map[string]bool, len(names))
		for _, name := range names {
			set[strings.ToLower(name)] = true
		}
		return set
	}
	return &Scope{
		Catalog:        NewCatalogWithSchemas(all, allSchemas),
		visibleTables:  lowerSet(visible),
		visibleSchemas: lowerSet(visibleSchemas),
	}
}

// NewScopeWithRetiredTables keeps dropped names in the ambiguity index, so a
// short name that meant a dropped table does not start to mean another one. A
// table created again under the same full name takes its documents back: jobs
// that rebuild a table with DROP and CREATE do so every day.
func NewScopeWithRetiredTables(all, visible, allSchemas, visibleSchemas, retired []string) *Scope {
	if allSchemas == nil {
		allSchemas = tableSchemas(all)
	}
	if visibleSchemas == nil {
		visibleSchemas = tableSchemas(visible)
	}
	exists := make(map[string]bool, len(all))
	for _, name := range all {
		exists[strings.ToLower(name)] = true
	}
	names := slices.Clone(all)
	for _, name := range retired {
		if !exists[strings.ToLower(name)] {
			names = append(names, name)
		}
	}
	return NewScopeWithSchemas(names, visible, allSchemas, visibleSchemas)
}

// Readable reports whether d may be shown to the reader: a document about
// no table or schema in particular always, one that names tables when it
// names a readable one, one that names only schemas when it names a schema
// with a readable table. A name matches a qualified name exactly or by its
// last parts, as in Filter, so a short name may fit several objects; it
// counts only when every object it fits is readable, so a name shared
// across databases never shows a document to someone who may read only
// one of them. A name fitting nothing in the catalog never counts.
func (s *Scope) Readable(d Doc) bool {
	if d.Unscoped() {
		return true
	}
	if len(d.Context.Tables) > 0 {
		return anyReadable(s.tables, s.visibleTables, d.Context.Tables)
	}
	return anyReadable(s.schemas, s.visibleSchemas, d.Context.Schemas)
}

// anyReadable reports whether some name in names fits only readable objects.
func anyReadable(idx map[string][]string, visible map[string]bool, names []string) bool {
	for _, n := range names {
		if readable(idx, visible, n) {
			return true
		}
	}
	return false
}

// readable reports whether name fits at least one object in idx and every
// object it fits is readable.
func readable(idx map[string][]string, visible map[string]bool, name string) bool {
	objs := idx[strings.ToLower(strings.TrimSpace(name))]
	if len(objs) == 0 {
		return false
	}
	for _, o := range objs {
		if !visible[strings.ToLower(o)] {
			return false
		}
	}
	return true
}

// Split sorts the tables d names into those the reader may query and the
// rest, by the rule of Readable (a name counts when every object it fits
// is readable; one fitting nothing in the catalog is not accessible). Both
// lists are non-nil, so a document about no table has two empty ones.
func (s *Scope) Split(d Doc) (accessible, inaccessible []string) {
	accessible, inaccessible = []string{}, []string{}
	for _, t := range d.Context.Tables {
		if readable(s.tables, s.visibleTables, t) {
			accessible = append(accessible, t)
		} else {
			inaccessible = append(inaccessible, t)
		}
	}
	return accessible, inaccessible
}
