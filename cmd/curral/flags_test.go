package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/rls"
	"github.com/lucasapassos/curral/internal/server"
)

func TestLoadIsolatedRowFilterTables(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	eng, err := engine.Open(t.Context(), &config.Catalog{
		Default:   "sales",
		Databases: []config.Database{{Name: "sales", Path: filepath.Join(dir, "sales.duckdb")}},
		InitSQL:   []string{"CREATE TABLE sales.main.orders(id INT)"},
	}, engine.Options{}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	path := filepath.Join(dir, "rls.yaml")
	for _, tc := range []struct {
		name, table, mode string
		wantError         bool
	}{
		{"existing", "orders", "strict", false},
		{"missing strict", "later", "strict", true},
		{"missing warn", "later", "warn", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "sales.main." + tc.table
			if err := os.WriteFile(path, []byte("tables: {"+name+": {isolate: true}}"), 0600); err != nil {
				t.Fatal(err)
			}
			rules, err := loadRowFilters(t.Context(), path, eng, tc.mode, nil, log, false, nil)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "does not exist") {
					t.Fatalf("missing table: %v", err)
				}
				return
			}
			if err != nil || !slices.Equal(rules.IsolatedTables(), []string{name}) {
				t.Fatalf("loaded rules: %v, %v", rules, err)
			}
		})
	}
}

func TestOIDCProviderConfigurationWarnings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.yaml")
	if err := os.WriteFile(path, []byte(`providers:
  - issuer: https://unchecked.example
    audience: curral
    user_claim: email
    require_email_verified: false
  - issuer: https://verified.example
    audience: curral
    user_claim: email
    require_email_verified: true
  - issuer: https://subjects.example
    audience: curral
  - issuer: https://default-email.example
    audience: curral
    user_claim: email
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURRAL_OIDC_HOSTED_DOMAIN", "example.com")
	f, err := parseFlags([]string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego", "--oidc-providers", path})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	providers, err := loadOIDCProviders(f.oidcProviders, f.oidcDomains, slog.New(slog.NewTextHandler(&out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if providers[0].EmailVerificationRequired() || !providers[1].EmailVerificationRequired() ||
		!providers[3].EmailVerificationRequired() || len(providers[0].HostedDomains) != 0 {
		t.Fatalf("providers file settings changed: %+v", providers)
	}
	got := out.String()
	for _, want := range []string{"--oidc-hosted-domain is ignored", "set hosted_domains", "unchecked.example", "set require_email_verified: true"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "verified.example") || strings.Contains(got, "subjects.example") || strings.Contains(got, "default-email.example") {
		t.Fatalf("unexpected issuer warning: %s", got)
	}
}

func TestWarnOIDCProviderChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.yaml")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("providers: [{issuer: 'https://example.com', audience: curral}]")
	active, err := config.LoadOIDCProviders(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	warnOIDCProviderChanges(path, active, log)
	if out.Len() != 0 {
		t.Fatalf("unexpected warning: %s", out.String())
	}
	write("providers: [{issuer: 'https://example.com', audience: other}]")
	warnOIDCProviderChanges(path, active, log)
	if !strings.Contains(out.String(), "restart required") {
		t.Fatalf("missing restart warning: %s", out.String())
	}
	out.Reset()
	write("providers: []")
	warnOIDCProviderChanges(path, active, log)
	if !strings.Contains(out.String(), "could not check OIDC providers file") {
		t.Fatalf("missing read or validation warning: %s", out.String())
	}
}

func TestOIDCMaxTokenBytesFlag(t *testing.T) {
	base := []string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego"}
	t.Setenv("CURRAL_OIDC_MAX_TOKEN_BYTES", "65536")
	if f, err := parseFlags(base); err != nil || f.oidcMaxTokenBytes != 65536 {
		t.Fatalf("environment limit: %+v, %v", f, err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--oidc-max-token-bytes", "0"})); err != nil || f.oidcMaxTokenBytes != 0 {
		t.Fatalf("disabled limit: %+v, %v", f, err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--oidc-max-token-bytes", "-1"})); err == nil {
		t.Fatal("negative limit accepted")
	}
	if err := os.Unsetenv("CURRAL_OIDC_MAX_TOKEN_BYTES"); err != nil {
		t.Fatal(err)
	}
	if f, err := parseFlags(base); err != nil || f.oidcMaxTokenBytes != 16*1024 {
		t.Fatalf("default limit: %+v, %v", f, err)
	}
}

func TestHTTPListenDefaultAndOverrides(t *testing.T) {
	base := []string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego"}
	t.Setenv("CURRAL_LISTEN", ":8080")
	if f, err := parseFlags(base); err != nil || f.listen != ":8080" || !f.listenExplicit {
		t.Fatalf("environment address: %+v, %v", f, err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--listen", "127.0.0.1:8080"})); err != nil ||
		f.listen != "127.0.0.1:8080" || !f.listenExplicit {
		t.Fatalf("explicit loopback address: %+v, %v", f, err)
	}
	if err := os.Unsetenv("CURRAL_LISTEN"); err != nil {
		t.Fatal(err)
	}
	if f, err := parseFlags(base); err != nil || f.listen != "127.0.0.1:8080" || f.listenExplicit {
		t.Fatalf("default address: %+v, %v", f, err)
	}
}

func TestWarnOIDCIdentityMappings(t *testing.T) {
	providers := []config.OIDCProvider{
		{Issuer: "https://mail.example", UserClaim: "email"},
		{Issuer: "https://work.example", UserClaim: "preferred_username"},
		{Issuer: "https://default.example"}, // omitted user_claim means sub
	}
	longMatch := strings.Repeat("a", 127) + "é" + strings.Repeat("b", 128)
	users := &config.Users{Identities: []config.Identity{
		{Match: "ana@example.com"},
		{Match: longMatch},
		{Match: "bruno@example.com"},
		{Match: "carla@example.com"},
		{Match: "davi@example.com"},
		{Match: "extra@example.com"},
		{Match: "typo@example.com", Issuer: "https://typo.example"},
		{Match: "*@work.example", Issuer: providers[1].Issuer},
		{Match: "*@default.example", Issuer: providers[2].Issuer},
		{Match: "*@mail.example", Issuer: providers[0].Issuer},
		{Match: "ana", Issuer: providers[1].Issuer},
	}}
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	for _, provider := range providers {
		warnOIDCIdentityMappings(users, []config.OIDCProvider{provider}, log)
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected warning in single-provider mode: %s", out.String())
	}
	warnOIDCIdentityMappings(users, providers, log)
	decoder := json.NewDecoder(&out)
	for _, want := range []struct {
		message string
		advice  string
		count   int
		matches []string
	}{
		{"without issuer", "set issuer", 6, []string{
			"ana@example.com", strings.Repeat("a", 127) + "…", "bruno@example.com", "carla@example.com", "davi@example.com",
		}},
		{"unknown issuer", "set issuer", 1, []string{"typo@example.com"}},
		{"need an email user claim", "user_claim: email", 2, []string{"*@work.example", "*@default.example"}},
	} {
		var got struct {
			Level   string   `json:"level"`
			Message string   `json:"msg"`
			Count   int      `json:"count"`
			Matches []string `json:"match_patterns"`
		}
		if err := decoder.Decode(&got); err != nil {
			t.Fatalf("missing warning for %s: %v", want.message, err)
		}
		if got.Level != "WARN" || !strings.Contains(got.Message, want.message) ||
			!strings.Contains(got.Message, want.advice) || got.Count != want.count || !slices.Equal(got.Matches, want.matches) {
			t.Errorf("warning for %s: %+v", want.message, got)
		}
	}
	if decoder.More() {
		t.Fatal("unexpected additional warning")
	}
}

func TestParseFlagsDocsScope(t *testing.T) {
	base := []string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego"}
	f, err := parseFlags(base)
	if err != nil || f.docsScope != server.DocsScopeAll {
		t.Fatalf("default: %+v %v", f, err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--docs-scope", "bogus"})); err == nil || !strings.Contains(err.Error(), "--docs-scope must be") {
		t.Fatalf("bogus scope: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--docs-scope", "schema"})); err == nil || !strings.Contains(err.Error(), "needs --docs-dir") {
		t.Fatalf("scope without docs: %v", err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--docs-scope", "schema", "--docs-dir", "docs"})); err != nil || f.docsScope != server.DocsScopeSchema {
		t.Fatalf("scope with docs: %+v %v", f, err)
	}
	if f, err := parseFlags(base); err != nil || f.docsNames != server.DocsNamesOff {
		t.Fatalf("default names: %+v %v", f, err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--docs-validate-names", "bogus"})); err == nil || !strings.Contains(err.Error(), "--docs-validate-names must be") {
		t.Fatalf("bogus names: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--docs-validate-names", "strict"})); err == nil || !strings.Contains(err.Error(), "needs --docs-dir") {
		t.Fatalf("names without docs: %v", err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--docs-validate-names", "warn", "--docs-dir", "docs"})); err != nil || f.docsNames != server.DocsNamesWarn {
		t.Fatalf("names with docs: %+v %v", f, err)
	}
	if _, err := parseFlags(nil); err == nil || !strings.Contains(err.Error(), "missing required flags: --catalog, --users, --policy") {
		t.Fatalf("no flags: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--tls-cert", "c.pem"})); err == nil || !strings.Contains(err.Error(), "go together") {
		t.Fatalf("tls cert alone: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--jev-threshold", "2"})); err == nil || !strings.Contains(err.Error(), "--jev-threshold must be") {
		t.Fatalf("jev threshold: %v", err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--row-filters-missing", "warn"})); err != nil || f.rowFiltersMissing != "warn" {
		t.Fatalf("row-filters-missing warn: %+v %v", f, err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--row-filters-missing", "bogus"})); err == nil || !strings.Contains(err.Error(), "--row-filters-missing must be") {
		t.Fatalf("row-filters-missing bogus: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--docs-validate-sql", "bogus"})); err == nil || !strings.Contains(err.Error(), "--docs-validate-sql must be") {
		t.Fatalf("docs-validate-sql bogus: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--docs-validate-sql", "strict"})); err == nil || !strings.Contains(err.Error(), "needs --docs-dir") {
		t.Fatalf("docs-validate-sql without docs: %v", err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--docs-validate-sql", "strict", "--docs-dir", "docs", "--mask-salt", "s3cr3t", "--mcp", "--policy-tests", "tests.yaml", "--oidc-providers", "oidc.yaml"})); err != nil ||
		f.docsSQL != server.DocsSQLStrict || f.maskSalt != "s3cr3t" || !f.mcpEnabled || f.policyTests != "tests.yaml" || f.oidcProviders != "oidc.yaml" {
		t.Fatalf("new flags: %+v %v", f, err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--oidc-providers", "oidc.yaml", "--oidc-issuer", "https://accounts.google.com"})); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("oidc-providers + oidc-issuer: %v", err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--max-concurrency-per-actor", "3"})); err != nil || f.perActorConc != 3 {
		t.Fatalf("max-concurrency-per-actor: %+v %v", f, err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--max-concurrency-per-actor", "-1"})); err == nil || !strings.Contains(err.Error(), "must be >= 0") {
		t.Fatalf("negative max-concurrency-per-actor: %v", err)
	}
	if _, err := parseFlags(slices.Concat(base, []string{"--max-concurrency-per-user", "-1"})); err == nil || !strings.Contains(err.Error(), "must be >= 0") {
		t.Fatalf("negative max-concurrency-per-user: %v", err)
	}
}

func TestReloadDisablesTablesWithBrokenProtections(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	eng, err := engine.Open(t.Context(), &config.Catalog{
		Default:   "sales",
		Databases: []config.Database{{Name: "sales", Path: filepath.Join(dir, "sales.duckdb")}},
		InitSQL:   []string{"CREATE TABLE sales.main.orders(id INT)", "CREATE TABLE sales.main.customers(id INT)"},
	}, engine.Options{}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	path := filepath.Join(dir, "rls.yaml")
	err = os.WriteFile(path, []byte(`tables:
  sales.main.orders:
    rules:
      - roles: [analyst]
        where: "removed_column > 0"
  sales.main.customers:
    rules:
      - roles: [analyst]
        where: "id > 0"
  sales.main.later:
    rules:
      - roles: [analyst]
        where: "id > 0"
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"strict", "warn"} {
		rules, err := loadRowFilters(t.Context(), path, eng, mode, nil, log, true, nil)
		if err != nil {
			t.Fatalf("table error prevented %s reload: %v", mode, err)
		}
		for name, want := range map[string]bool{
			"sales.main.orders": true, "sales.main.customers": false, "sales.main.later": mode == "strict",
		} {
			key, _ := engine.ParseTableName(name)
			if got := rules.Unavailable(key); got != want {
				t.Errorf("%s %s unavailable=%v, want %v", mode, name, got, want)
			}
		}
	}

	// A rule equal to the live one stays in force when it cannot be checked;
	// a changed one, or one that was already disabled, does not.
	live, err := rls.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	orders, _ := engine.ParseTableName("sales.main.orders")
	reload := func() bool {
		t.Helper()
		rules, err := loadRowFilters(t.Context(), path, eng, "strict", nil, log, true, live)
		if err != nil {
			t.Fatal(err)
		}
		return rules.Unavailable(orders)
	}
	if reload() {
		t.Error("an unchanged rule was disabled")
	}
	b, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), "removed_column > 0", "removed_column > 1", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if !reload() {
		t.Error("a changed rule that does not validate stayed in force")
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	live.MarkUnavailable("sales.main.orders")
	if !reload() {
		t.Error("a disabled table came back without validating")
	}
}

func TestHTTPTimeoutsAndSaltFileFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mask-salt")
	if err := os.WriteFile(path, []byte("test-salt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := parseFlags([]string{"--catalog", "cat.yml", "--users", "users.yml", "--policy", "policy.rego",
		"--mask-salt-file", path, "--http-progress-timeout", "45s"})
	if err != nil {
		t.Fatal(err)
	}
	if f.maskSalt != "test-salt" || f.httpIdleTimeout != 2*time.Minute || f.httpProgressTimeout != 45*time.Second {
		t.Fatal("secret file or HTTP timeout did not reach the configuration")
	}
}

func TestHTTPIdleConnectionCloses(t *testing.T) {
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = publicHTTPServer(&serveFlags{httpIdleTimeout: 80 * time.Millisecond, httpProgressTimeout: time.Second}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	ts.Start()
	defer ts.Close()
	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := r.ReadByte(); err != io.EOF {
		t.Fatalf("idle HTTP connection: %v", err)
	}
}
