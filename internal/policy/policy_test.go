package policy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func load(t testing.TB) *Policy {
	t.Helper()
	p, err := Load(context.Background(), "data.curral.allow",
		[]string{"../../examples/policy.rego", "../../examples/roles.json"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func input(roles []string, typ string, tables, targets []string, resolved bool, funcs ...string) map[string]any {
	if funcs == nil {
		funcs = []string{}
	}
	return map[string]any{
		"user": "u", "roles": roles, "statement_type": typ,
		"tables": tables, "targets": targets, "functions": funcs, "resolved": resolved,
	}
}

func TestExamplePolicy(t *testing.T) {
	p := load(t)
	none := []string{}
	cases := []struct {
		name string
		in   map[string]any
		want bool
	}{
		{"admin anything", input([]string{"admin"}, "DROP", none, []string{"sales.main.orders"}, false), true},
		{"analyst select", input([]string{"analyst"}, "SELECT", []string{"sales.main.orders", "logs.main.events"}, none, true), true},
		{"analyst constant select", input([]string{"analyst"}, "SELECT", none, none, true), true},
		{"analyst denied table", input([]string{"analyst"}, "SELECT", []string{"sales.main.salaries"}, none, true), false},
		{"analyst denied quoted table", input([]string{"analyst"}, "SELECT", []string{`sales.main."SALARIES"`}, none, true), false},
		{"write role cannot override a deny", input([]string{"analyst", "etl"}, "INSERT", none, []string{"sales.MAIN.SALARIES"}, true), false},
		{"analyst unknown db", input([]string{"analyst"}, "SELECT", []string{"lake.ns.t"}, none, true), false},
		{"analyst unresolved", input([]string{"analyst"}, "SELECT", []string{"sales.main.orders"}, none, false), false},
		{"analyst insert", input([]string{"analyst"}, "INSERT", none, []string{"sales.main.orders"}, true), false},
		{"etl insert", input([]string{"etl"}, "INSERT", []string{"logs.main.events"}, []string{"sales.main.orders"}, true), true},
		{"etl insert other db", input([]string{"etl"}, "INSERT", none, []string{"logs.main.events"}, true), false},
		{"etl create", input([]string{"etl"}, "CREATE", none, []string{"sales.main.x"}, true), false},
		{"no roles", input([]string{}, "SELECT", none, none, true), false},
		{"unknown role", input([]string{"ghost"}, "SELECT", none, none, true), false},
		{"analyst allowed function", input([]string{"analyst"}, "SELECT", none, none, true, "range"), true},
		{"analyst file function", input([]string{"analyst"}, "SELECT", none, none, true, "read_parquet"), false},
		{"etl insert from file", input([]string{"etl"}, "INSERT", none, []string{"sales.main.orders"}, true, "read_csv"), false},
	}
	for _, c := range cases {
		got, err := p.Allow(context.Background(), c.in)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestPolicyHash(t *testing.T) {
	a, b := load(t), load(t)
	if len(a.SHA256) != 64 || a.SHA256 != b.SHA256 {
		t.Fatalf("hash %q vs %q", a.SHA256, b.SHA256)
	}
	c, err := Load(context.Background(), "data.curral.allow", []string{"../../examples/policy.rego", "../../examples/roles.r2.json"})
	if err != nil {
		t.Fatal(err)
	}
	if c.SHA256 == a.SHA256 {
		t.Fatal("different data files must hash differently")
	}
}

func TestLimits(t *testing.T) {
	ctx := context.Background()
	p, err := Load(ctx, "data.curral.allow", []string{"../../examples/policy.rego", "../../examples/roles.json"}, "data.curral.limits")
	if err != nil {
		t.Fatal(err)
	}
	l, err := p.Limits(ctx, input([]string{"analyst"}, "SELECT", nil, nil, true))
	if err != nil || l.Timeout != 30*time.Second || l.MaxRows != 10000 || l.MaxConcurrency != 2 {
		t.Fatalf("analyst limits = %+v, %v", l, err)
	}
	// Multi-role users keep the strictest limits of their roles (never silently dropped).
	for _, roles := range [][]string{{"analyst", "poet"}, {"analyst", "etl"}} {
		ml, err := p.Limits(ctx, input(roles, "SELECT", nil, nil, true))
		if err != nil || ml.Timeout != 30*time.Second || ml.MaxRows != 10000 || ml.MaxConcurrency != 2 {
			t.Fatalf("%v limits = %+v, %v", roles, ml, err)
		}
	}
	for _, roles := range [][]string{{"admin"}, {"admin", "analyst"}, {"etl"}} {
		if l, err := p.Limits(ctx, input(roles, "SELECT", nil, nil, true)); err != nil || l != (Limits{}) {
			t.Fatalf("%v limits = %+v, %v", roles, l, err)
		}
	}
	// Without a limits query nothing is limited.
	if l, _ := load(t).Limits(ctx, input([]string{"analyst"}, "SELECT", nil, nil, true)); l != (Limits{}) {
		t.Fatalf("limits without query = %+v", l)
	}

	dir := t.TempDir()
	write := func(body string) string {
		f := filepath.Join(dir, "l.rego")
		os.WriteFile(f, []byte("package curral\nimport rego.v1\nallow := true\n"+body), 0o600)
		return f
	}
	for body, want := range map[string]Limits{
		`limits := {"timeout": 1.5}`:                                            {Timeout: 1500 * time.Millisecond},
		`limits := {"max_rows": 7}`:                                             {MaxRows: 7},
		`limits := {"timeout": "2m", "max_rows": 1}`:                            {Timeout: 2 * time.Minute, MaxRows: 1},
		`limits := {"max_concurrency": 2, "concurrency_group": "role:analyst"}`: {MaxConcurrency: 2, ConcurrencyGroup: "role:analyst"},
	} {
		p, err := Load(ctx, "data.curral.allow", []string{write(body)}, "data.curral.limits")
		if err != nil {
			t.Fatal(err)
		}
		if l, err := p.Limits(ctx, map[string]any{}); err != nil || l != want {
			t.Errorf("%s: %+v %v", body, l, err)
		}
	}
	for _, body := range []string{`limits := "x"`, `limits := {"timeout": "soon"}`, `limits := {"rows": 1}`, `limits := {"max_rows": -1}`,
		`limits := {"max_concurrency": -1}`, `limits := {"concurrency_group": ""}`, `limits := {"max_concurrency": "2"}`} {
		p, _ := Load(ctx, "data.curral.allow", []string{write(body)}, "data.curral.limits")
		if _, err := p.Limits(ctx, map[string]any{}); err == nil {
			t.Errorf("%s: expected error", body)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	if _, err := Load(context.Background(), "data.curral.allow", nil); err == nil {
		t.Fatal("expected error without files")
	}
	if _, err := Load(context.Background(), "data.curral.allow", []string{"missing.rego"}); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func BenchmarkAllow(b *testing.B) {
	p := load(b)
	in := input([]string{"analyst"}, "SELECT", []string{"sales.main.orders", "logs.main.events"}, []string{}, true)
	for b.Loop() {
		if ok, _ := p.Allow(context.Background(), in); !ok {
			b.Fatal("denied")
		}
	}
}

func TestMasks(t *testing.T) {
	ctx := context.Background()
	f := filepath.Join(t.TempDir(), "m.rego")
	os.WriteFile(f, []byte(`package curral
import rego.v1
allow := true
masks := {
	"lake.s.pii": {
		"cpf": "last:2",
		"nome": "redact",
		"dn": "null",
		"email": {"sql": "'x@' || 'y'"},
		"uid": "hash",
		"contact": "email",
		"code": "first:3",
		"empty_prefix": "first:0",
	},
} if not "pii_reader" in input.roles
`), 0o600)
	p, err := LoadQueries(ctx, []string{f}, Queries{Allow: "data.curral.allow", Masks: "data.curral.masks"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := p.Masks(ctx, map[string]any{"roles": []string{"analyst"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"cpf":          `'***' || right(CAST("cpf" AS VARCHAR), 2)`,
		"nome":         "'***'",
		"dn":           `CASE WHEN false THEN "dn" END`,
		"email":        "'x@' || 'y'",
		"uid":          `CASE WHEN "uid" IS NULL THEN NULL ELSE sha256(` + MaskSaltPlaceholder + ` || ':' || CAST("uid" AS VARCHAR)) END`,
		"contact":      `CASE WHEN "contact" IS NULL THEN NULL WHEN strpos(CAST("contact" AS VARCHAR), '@') > 1 THEN left(CAST("contact" AS VARCHAR), 1) || '***@' || split_part(CAST("contact" AS VARCHAR), '@', 2) ELSE '***' END`,
		"code":         `CASE WHEN "code" IS NULL THEN NULL ELSE left(CAST("code" AS VARCHAR), 3) || '***' END`,
		"empty_prefix": `CASE WHEN "empty_prefix" IS NULL THEN NULL ELSE left(CAST("empty_prefix" AS VARCHAR), 0) || '***' END`,
	}
	for col, w := range want {
		if m["lake.s.pii"][col] != w {
			t.Errorf("%s = %q, want %q", col, m["lake.s.pii"][col], w)
		}
	}
	if m, err := p.Masks(ctx, map[string]any{"roles": []string{"pii_reader"}}); err != nil || m != nil {
		t.Fatalf("reader: %v %v", m, err)
	}
	for _, body := range []string{
		`masks := {"pii": {"c": "null"}}`, `masks := {"a.b.c": {"c": "bogus"}}`, `masks := {"a.b.c": {"c": "last:x"}}`,
		`masks := {"a.b.c": {"c": "first:-1"}}`, `masks := {"a.b.c": {"c": "first:x"}}`,
		`masks := {"a.b.c": {"c": {"sql": ""}}}`, `masks := {"a.b.c": {"c": {"sql": "1", "x": 2}}}`, `masks := {"a.b.c": "x"}`,
	} {
		os.WriteFile(f, []byte("package curral\nimport rego.v1\nallow := true\n"+body), 0o600)
		p, err := LoadQueries(ctx, []string{f}, Queries{Allow: "data.curral.allow", Masks: "data.curral.masks"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Masks(ctx, map[string]any{}); err == nil {
			t.Errorf("%s accepted", body)
		}
	}
}

func TestDocsAllow(t *testing.T) {
	ctx := context.Background()
	files := []string{"../../examples/policy.rego", "../../examples/roles.json"}
	p, err := LoadQueries(ctx, files, Queries{Allow: "data.curral.allow", Docs: "data.curral.docs_allow"})
	if err != nil {
		t.Fatal(err)
	}
	for roles, want := range map[string]bool{"poet": true, "admin": true, "analyst": false, "": false} {
		in := map[string]any{"action": "create", "user": "u", "roles": []string{roles}}
		if got, err := p.AllowDocs(ctx, in); err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", roles, got, err, want)
		}
	}
	// Without a docs query, every write is denied.
	if got, _ := load(t).AllowDocs(ctx, map[string]any{"roles": []string{"admin"}}); got {
		t.Error("docs write allowed without a docs query")
	}
}

func TestDefaultDocsRules(t *testing.T) {
	ctx := context.Background()
	loadWith := func(query, body string, extra ...string) *Policy {
		t.Helper()
		f := filepath.Join(t.TempDir(), "p.rego")
		if err := os.WriteFile(f, []byte("package curral\nallow := true\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := LoadQueries(ctx, append(extra, f), Queries{Allow: "data.curral.allow", Docs: query})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := loadWith(DefaultDocsQuery, "")
	if !p.DefaultDocs {
		t.Fatal("built-in rules not in effect")
	}
	for _, tc := range []struct {
		role, action string
		author, want bool
	}{
		{"admin", "create", false, true},
		{"admin", "update", false, true},
		{"admin", "delete", false, true},
		{"docs_writer", "create", false, true},
		{"docs_writer", "update", true, true},
		{"docs_writer", "delete", true, true},
		{"docs_writer", "update", false, false},
		{"docs_writer", "delete", false, false},
		{"docs_writer", "other", true, false},
		{"analyst", "create", false, false},
		{"analyst", "update", true, false},
	} {
		in := map[string]any{"action": tc.action, "user": "u", "roles": []string{tc.role}}
		if tc.action != "create" {
			in["author_matches"] = tc.author
		}
		if got, err := p.AllowDocs(ctx, in); err != nil || got != tc.want {
			t.Errorf("%+v: got %v, %v", tc, got, err)
		}
	}

	// Anything the policy says about docs_allow replaces the built-in rules,
	// and so does another decision name, even one that is not defined.
	admin := map[string]any{"action": "create", "user": "u", "roles": []string{"admin"}}
	data := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(data, []byte(`{"curral": {"docs_allow": false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]*Policy{
		"default false": loadWith(DefaultDocsQuery, "default docs_allow := false"),
		"other role":    loadWith(DefaultDocsQuery, `docs_allow if "poet" in input.roles`),
		"data file":     loadWith(DefaultDocsQuery, "", data),
		"other query":   loadWith("data.curral.other", ""),
	} {
		if got, err := p.AllowDocs(ctx, admin); err != nil || got || p.DefaultDocs {
			t.Errorf("%s: got %v, %v, default %v", name, got, err, p.DefaultDocs)
		}
	}
}
