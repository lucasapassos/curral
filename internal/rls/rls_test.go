package rls

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rls.yaml")
	os.WriteFile(p, []byte(body), 0o600)
	return p
}

func TestFilter(t *testing.T) {
	r, err := Load(write(t, `
tables:
  lake.analytics.Customers:
    rules:
      - roles: [north]
        where: "region = 'north'"
      - roles: [south]
        where: "region = 'south'"
      - users: ["ana@gmail.com", "*@corp.com"]
        where: "state = 'CA'"
`))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		table, user string
		roles       []string
		want        string
		ok          bool
	}{
		{"lake.analytics.customers", "x", []string{"north"}, "(region = 'north')", true},
		{"LAKE.analytics.customers", "x", []string{"north", "south"}, "(region = 'north') OR (region = 'south')", true},
		{"lake.analytics.customers", "ANA@gmail.com", nil, "(state = 'CA')", true},
		{"lake.analytics.customers", "bob@corp.com", []string{"south"}, "(region = 'south') OR (state = 'CA')", true},
		{"lake.analytics.customers", "bob@corp.com.evil", []string{"other"}, "", false}, // no rule: not limited
		{"lake.analytics.other", "x", []string{"north"}, "", false},
	}
	for _, c := range cases {
		got, ok := r.Filter(c.table, Subject{Name: c.user, Roles: c.roles})
		if got != c.want || ok != c.ok {
			t.Errorf("%s %s %v: got %q %v", c.table, c.user, c.roles, got, ok)
		}
	}
	var nilR *Rules
	if _, ok := nilR.Filter("a.b.c", Subject{Name: "x"}); ok {
		t.Error("nil rules filter")
	}
}

func TestLoadErrors(t *testing.T) {
	for name, body := range map[string]string{
		"nonboolean isolate": "tables: {a.b.c: {isolate: yes}}",
		"quoted isolate":     "tables: {a.b.c: {isolate: 'true'}}",
		"null isolate":       "tables: {a.b.c: {isolate: null}}",
		"isolate sequence":   "tables: {a.b.c: {isolate: [true]}}",
		"duplicate isolate":  "tables: {a.b.c: {isolate: true, isolate: false}}",
		"unqualified":        "tables: {t: {rules: [{roles: [a], where: x}]}}",
		"no where":           "tables: {a.b.c: {rules: [{roles: [a]}]}}",
		"nobody":             "tables: {a.b.c: {rules: [{where: x}]}}",
		"bad user":           "tables: {a.b.c: {rules: [{users: ['a*b'], where: x}]}}",
		"unknown field":      "tables: {a.b.c: {rules: [{roles: [a], where: x, oops: 1}]}}",
		"duplicate":          "tables: {a.b.c: {rules: []}, A.B.C: {rules: []}}",
	} {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestQuotedProtectionKeys(t *testing.T) {
	r, err := Load(write(t, `
tables:
  sales.main.with space:
    rules: [{roles: [reader], where: "false"}]
  'sales.main."dot.name"':
    rules: [{roles: [reader], where: "false"}]
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{`"SALES".main."With Space"`, `sales.main."dot.name"`} {
		if got, ok := r.Filter(name, Subject{Name: "ana", Roles: []string{"reader"}}); !ok || got != "(false)" {
			t.Errorf("%s: got %q, %v", name, got, ok)
		}
	}
	_, err = Load(write(t, `
tables:
  sales.main.with space:
    rules: []
  'sales.main."With Space"':
    rules: []
`))
	if err == nil {
		t.Fatal("equivalent table keys were accepted twice")
	}
}

func TestIssuerScopedFiltersFailClosedForCollidingNames(t *testing.T) {
	rules, err := Load(write(t, `
tables:
  lake.main.scoped:
    rules:
      - users: ["*@example.com"]
        issuer: https://one.example
        where: "tenant_id = 1"
      - users: [ana@example.com]
        issuer: https://two.example
        where: "tenant_id = 2"
  lake.main.legacy:
    rules:
      - users: [ana@example.com]
        where: "tenant_id = 1"
      - roles: [viewer]
        where: "tenant_id = 2"
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		table, issuer, want string
		multi               bool
	}{
		{"scoped", "https://one.example", "(tenant_id = 1)", true},
		{"scoped", "https://two.example", "(tenant_id = 2)", true},
		{"scoped", "https://third.example", "FALSE", true},
		{"scoped", "", "FALSE", true},
		{"legacy", "https://one.example", "(tenant_id = 1) OR (tenant_id = 2)", false},
		{"legacy", "", "(tenant_id = 1) OR (tenant_id = 2)", true},
		{"legacy", "https://two.example", "FALSE", true},
	} {
		subject := Subject{Name: "ana@example.com", Issuer: tc.issuer, Roles: []string{"viewer"}, MultipleIssuers: tc.multi}
		table := "lake.main." + tc.table
		if got, ok := rules.Filter(table, subject); !ok || got != tc.want {
			t.Errorf("%+v: got %q, %v", tc, got, ok)
		}
		if got := rules.TablesFor(subject); len(got) != 2 {
			t.Errorf("%+v: protected tables = %v", tc, got)
		}
	}
}

func TestAmbiguousUserExpression(t *testing.T) {
	for expr, want := range map[string]bool{
		"getvariable('CURRAL_USER') <> owner":                                                       true,
		"system.main.GETVARIABLE ('curral_user') = owner AND getvariable('curral_issuer') = issuer": false,
		"getvariable('curral_' || 'user') = owner":                                                  true,
		"getvariable('curral_roles') != []":                                                         false,
		`"getvariable"('curral_user') = owner AND "getvariable('curral_issuer')" = hint`:            true,
		"getvariable('curral_user') = owner AND 'getvariable(''curral_issuer'')' = hint":            true,
	} {
		if got := AmbiguousUserExpression(expr); got != want {
			t.Errorf("%s: got %t want %t", expr, got, want)
		}
	}
}

func TestIsolationWithoutRules(t *testing.T) {
	r, err := Load(write(t, "tables: {a.b.c: {isolate: true}, a.b.d: {isolate: false}}"))
	if err != nil {
		t.Fatal(err)
	}
	if names := r.IsolatedTables(); len(names) != 1 || names[0] != "a.b.c" {
		t.Fatalf("isolated tables: %v", names)
	}
	if _, ok := r.Filter("a.b.c", Subject{Name: "ana"}); ok {
		t.Fatal("isolate without rules limits a caller")
	}
}
