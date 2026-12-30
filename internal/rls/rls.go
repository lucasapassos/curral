// Package rls loads row-level security rules: per table, which rows the
// users matching a rule may see.
package rls

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
)

// File is the content of the --row-filters file.
//
//	tables:
//	  lake.analytics.customers:
//	    rules:
//	      - roles: [analyst_north]
//	        where: "region = 'north'"
//	      - users: ["ana@gmail.com", "*@corp.com"]
//	        where: "region IN (SELECT region FROM ctl.main.acl WHERE usr = getvariable('curral_user'))"
type File struct {
	Tables map[string]struct {
		Rules   []Rule    `yaml:"rules"`
		Isolate yaml.Node `yaml:"isolate"`
	} `yaml:"tables"`
}

// Rule limits the rows of one table for the users it matches: anyone with
// one of Roles, or whose name matches one of Users (exact or *@domain).
type Rule struct {
	Roles  []string `yaml:"roles"`
	Users  []string `yaml:"users"`
	Issuer string   `yaml:"issuer,omitempty"` // scopes Users only
	Where  string   `yaml:"where"`
}

// Subject is the authenticated identity and roles used to select filters.
type Subject struct {
	Name            string
	Issuer          string
	Roles           []string
	MultipleIssuers bool
}

// Rules is a loaded, validated rule set.
type Rules struct {
	tables map[engine.TableName]table
}

type table struct {
	name        string
	rules       []Rule
	isolate     bool
	unavailable bool
}

// Load reads and validates the file (syntax only; callers check the
// predicates against the real tables).
func Load(path string) (*Rules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	r := &Rules{tables: map[engine.TableName]table{}}
	for name, t := range f.Tables {
		key, err := engine.ParseTableName(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if _, dup := r.tables[key]; dup {
			return nil, fmt.Errorf("%s: table %q listed twice", path, name)
		}
		var isolate bool
		if t.Isolate.Kind != 0 {
			if t.Isolate.Tag != "!!bool" || t.Isolate.Decode(&isolate) != nil {
				return nil, fmt.Errorf("%s: %s isolate must be a boolean", path, name)
			}
		}
		for i, rule := range t.Rules {
			if strings.TrimSpace(rule.Where) == "" {
				return nil, fmt.Errorf("%s: %s rule %d has no where", path, name, i+1)
			}
			if !config.StandaloneExpr(rule.Where) {
				return nil, fmt.Errorf("%s: %s rule %d: where must be a single SQL expression", path, name, i+1)
			}
			if len(rule.Roles) == 0 && len(rule.Users) == 0 {
				return nil, fmt.Errorf("%s: %s rule %d matches nobody (roles or users)", path, name, i+1)
			}
			if rule.Issuer != "" && len(rule.Users) == 0 {
				return nil, fmt.Errorf("%s: %s rule %d: issuer requires users", path, name, i+1)
			}
			for _, u := range rule.Users {
				m := u
				if d, ok := strings.CutPrefix(m, "*@"); ok {
					m = d
				}
				if m == "" || strings.Contains(m, "*") {
					return nil, fmt.Errorf("%s: %s rule %d: user %q must be exact or *@domain", path, name, i+1, u)
				}
			}
		}
		r.tables[key] = table{name: name, rules: t.Rules, isolate: isolate}
	}
	return r, nil
}

// MarkUnavailable disables access through a table whose protections failed
// validation. Call this only while building a new rules snapshot.
func (r *Rules) MarkUnavailable(tableName string) {
	key, err := engine.ParseTableName(tableName)
	if err != nil {
		return
	}
	t, ok := r.tables[key]
	if ok {
		t.unavailable = true
		r.tables[key] = t
	}
}

// SameRules reports whether other holds the same, validated rules for a table.
func (r *Rules) SameRules(other *Rules, tableName string) bool {
	key, err := engine.ParseTableName(tableName)
	if err != nil || r == nil || other == nil {
		return false
	}
	a, ok := r.tables[key]
	b, had := other.tables[key]
	return ok && had && !b.unavailable && a.isolate == b.isolate && reflect.DeepEqual(a.rules, b.rules)
}

// Unavailable reports whether this table failed protection validation.
func (r *Rules) Unavailable(key engine.TableName) bool {
	return r != nil && r.tables[key].unavailable
}

// Isolate reports whether protections for key require a separate stage.
func (r *Rules) Isolate(key engine.TableName) bool {
	return r != nil && r.tables[key].isolate
}

// IsolatedTables includes entries configured only for policy protections.
func (r *Rules) IsolatedTables() []string {
	if r == nil {
		return nil
	}
	var out []string
	for _, t := range r.tables {
		if t.isolate {
			out = append(out, t.name)
		}
	}
	slices.Sort(out)
	return out
}

// Each calls fn for every rule (for validation against the database).
func (r *Rules) Each(fn func(table string, rule Rule) error) error {
	if r == nil {
		return nil
	}
	for _, k := range slices.SortedFunc(maps.Keys(r.tables), func(a, b engine.TableName) int { return strings.Compare(a.String(), b.String()) }) {
		t := r.tables[k]
		for _, rule := range t.rules {
			if err := fn(t.name, rule); err != nil {
				return err
			}
		}
	}
	return nil
}

// Match quoted strings and identifiers as whole tokens. The verification
// parser runs on a DuckDB connection later in the execution path.
var variableTokens = regexp.MustCompile(`(?s)e'(?:''|\\.|[^'\\])*'|'(?:''|[^'])*'|"(?:""|[^"])*"|[a-z_][a-z0-9_]*|[^\s]`)

// AmbiguousUserExpression reports a potential read of curral_user without
// an explicit curral_issuer read. A computed variable name is conservatively
// treated as a possible user lookup.
func AmbiguousUserExpression(expr string) bool {
	folded := strings.ToLower(expr)
	ambiguous := strings.Contains(folded, "curral_user")
	if !strings.Contains(folded, "getvariable") {
		return ambiguous
	}
	tokens := variableTokens.FindAllString(folded, -1)
	for i := 0; i+1 < len(tokens); i++ {
		if (tokens[i] != "getvariable" && tokens[i] != `"getvariable"`) || tokens[i+1] != "(" {
			continue
		}
		if i+3 < len(tokens) && tokens[i+3] == ")" {
			name := tokens[i+2]
			if name == "'curral_issuer'" || name == "e'curral_issuer'" {
				return false
			}
			if strings.HasPrefix(name, "'") {
				continue
			}
		}
		ambiguous = true
	}
	return ambiguous
}

// Filter returns the predicate a user must read table with: the OR of every
// matching rule. ok is false when no rule matches: the user is not limited.
func (r *Rules) Filter(tableName string, subject Subject) (where string, ok bool) {
	if r == nil {
		return "", false
	}
	key, err := engine.ParseTableName(tableName)
	if err != nil {
		return "", false
	}
	t, found := r.tables[key]
	if !found {
		return "", false
	}
	return t.filter(subject)
}

func (t table) filter(subject Subject) (string, bool) {
	if t.unavailable {
		return "FALSE", true
	}
	var parts []string
	outsideIssuer := false
	for _, rule := range t.rules {
		matchedRole := slices.ContainsFunc(rule.Roles, func(role string) bool {
			return slices.Contains(subject.Roles, role)
		})
		matchedName := slices.ContainsFunc(rule.Users, func(name string) bool {
			return (config.Identity{Match: name}).Matches(subject.Name)
		})
		if matchedName && subject.Issuer != "" && subject.MultipleIssuers && rule.Issuer == "" {
			// Skipping an ambiguous rule could remove the table's only
			// restriction. Including it could broaden the OR of other rules.
			return "FALSE", true
		}
		if matchedName && rule.Issuer != "" && rule.Issuer != subject.Issuer {
			outsideIssuer = true
			matchedName = false
		}
		if matchedRole || matchedName {
			if subject.MultipleIssuers && subject.Issuer != "" && AmbiguousUserExpression(rule.Where) {
				return "FALSE", true
			}
			parts = append(parts, "("+rule.Where+")")
		}
	}
	if len(parts) == 0 && outsideIssuer {
		// A same-named principal outside the rule's issuer needs its own
		// matching rule before it can read any rows of this table.
		return "FALSE", true
	}
	return strings.Join(parts, " OR "), len(parts) != 0
}

// TablesFor lists the tables where some rule limits this subject.
func (r *Rules) TablesFor(subject Subject) []string {
	if r == nil {
		return nil
	}
	var out []string
	for _, k := range slices.SortedFunc(maps.Keys(r.tables), func(a, b engine.TableName) int { return strings.Compare(a.String(), b.String()) }) {
		t := r.tables[k]
		if _, ok := t.filter(subject); ok {
			out = append(out, t.name)
		}
	}
	return out
}

// Len is the number of tables with rules.
func (r *Rules) Len() int {
	if r == nil {
		return 0
	}
	return len(r.tables)
}
