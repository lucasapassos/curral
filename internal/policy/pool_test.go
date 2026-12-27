package policy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPoolDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.rego")
	const module = `package curral
allow := true
pool := input.decision
default strict := "batch"
strict := "interactive" if to_number(input.user) > 0
choices := ["interactive", "batch"]
`
	if err := os.WriteFile(path, []byte(module), 0600); err != nil {
		t.Fatal(err)
	}
	loadPool := func(query string) (*Policy, error) {
		return LoadQueries(t.Context(), []string{path}, Queries{Allow: "data.curral.allow", Pool: query})
	}
	if _, err := loadPool("data.curral.pool["); err == nil {
		t.Fatal("accepted malformed pool query")
	}
	for _, query := range []string{"", "data.curral.missing", "data.curral.strict", "data.curral.choices[_]", "data.curral.pool; true"} {
		p, err := loadPool(query)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := p.Pool(t.Context(), map[string]any{"user": "invalid", "decision": "interactive"}); err == nil || got != "" {
			t.Errorf("query %q returned %q, %v", query, got, err)
		}
	}
	p, err := loadPool("data.curral.pool")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"interactive", "batch"} {
		if got, err := p.Pool(t.Context(), map[string]any{"decision": want}); err != nil || got != want {
			t.Errorf("want %q, got %q, %v", want, got, err)
		}
	}
	for _, bad := range []any{nil, true, 1, []string{"batch"}, map[string]any{"pool": "interactive"}, "", "BATCH", "batch ", "unknown"} {
		if got, err := p.Pool(t.Context(), map[string]any{"decision": bad}); err == nil || got != "" {
			t.Errorf("decision %#v returned %q, %v", bad, got, err)
		}
	}
}
