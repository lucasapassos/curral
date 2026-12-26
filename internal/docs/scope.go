package docs

import (
	"slices"
	"strings"
	"time"
)

// Scope is what a reader may see of a catalog: every table in it and the
// ones the reader may query, fully qualified as database.schema.table. It
// decides which documents the reader is shown.
type Scope struct {
	*Catalog
	visibleTables, visibleSchemas map[string]bool
	replaced                      map[string]time.Time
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

// NewScopeWithDroppedTables keeps dropped names in the ambiguity index, so a
// short name that meant a dropped table does not start to mean another one.
func NewScopeWithDroppedTables(all, visible, allSchemas, visibleSchemas, dropped []string) *Scope {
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
	for _, name := range dropped {
		if !exists[strings.ToLower(name)] {
			names = append(names, name)
		}
	}
	return NewScopeWithSchemas(names, visible, allSchemas, visibleSchemas)
}

// SetReplaced names the tables, in lower case, that took the name of another
// one, and when. A document last saved before that is about the old table and
// does not count as naming the new one.
func (s *Scope) SetReplaced(replaced map[string]time.Time) { s.replaced = replaced }

func (s *Scope) tableReadable(d Doc, name string) bool {
	if !readable(s.tables, s.visibleTables, name) {
		return false
	}
	for _, o := range s.tables[strings.ToLower(strings.TrimSpace(name))] {
		if at, ok := s.replaced[strings.ToLower(o)]; ok && !d.Header.UpdatedAt.After(at) {
			return false
		}
	}
	return true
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
		return slices.ContainsFunc(d.Context.Tables, func(n string) bool { return s.tableReadable(d, n) })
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
		if s.tableReadable(d, t) {
			accessible = append(accessible, t)
		} else {
			inaccessible = append(inaccessible, t)
		}
	}
	return accessible, inaccessible
}
