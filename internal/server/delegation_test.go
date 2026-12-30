package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

func contextHeader(fields map[string]any) string {
	b, _ := json.Marshal(fields)
	return base64.RawURLEncoding.EncodeToString(b)
}

type delegatedCall func(method, path string, headers map[string]string, body string) (int, http.Header, string)

func delegatedClient(t *testing.T, ts *httptest.Server, key string) delegatedCall {
	return func(method, path string, headers map[string]string, body string) (int, http.Header, string) {
		t.Helper()
		r, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}
}

func TestDelegationHTTP(t *testing.T) {
	ts := newServer(t)
	key, hash, _ := auth.NewAPIKey()
	subject := "portal:user:42"
	lastServer.SetAuth(auth.New(&config.Users{
		APIKeys: []config.APIKey{{Name: "portal", KeyHash: hash, Roles: []string{"admin"}, Delegation: true,
			Attributes: map[string]string{"tenant": "tenant-a"}}},
		Identities: []config.Identity{{Match: subject, Roles: []string{"analyst"}}},
	}, time.Minute))
	call := delegatedClient(t, ts, key)
	as := map[string]string{executionContextHeader: contextHeader(map[string]any{"subject": subject, "kind": "user"})}

	status, _, body := call("GET", "/v1/capabilities", nil, "")
	var capa map[string]any
	json.Unmarshal([]byte(body), &capa)
	if status != 200 || capa["execution_context_version"] != 1.0 || capa["delegation_required"] != true ||
		capa["subject"] != "portal" || capa["attributes"].(map[string]any)["tenant"] != "tenant-a" ||
		capa["docs"].(map[string]any)["enabled"] != false {
		t.Fatalf("capabilities %d %s", status, body)
	}
	status, h, body := call("POST", "/v1/query", as, `{"sql":"SELECT * FROM orders"}`)
	if status != 200 || h.Get(effectiveSubjectHeader) != subject {
		t.Fatalf("query %d %s", status, body)
	}
	for _, sql := range []string{"SELECT * FROM salaries", "DELETE FROM orders"} {
		b, _ := json.Marshal(map[string]any{"sql": sql})
		if status, _, body = call("POST", "/v1/query", as, string(b)); status != 403 {
			t.Fatalf("must not inherit the key's roles: %s: %d %s", sql, status, body)
		}
	}
	status, h, body = call("GET", "/v1/schema", as, "")
	if status != 200 || strings.Contains(body, `"name":"salaries"`) || h.Get(effectiveSubjectHeader) != subject {
		t.Fatalf("schema %d %s", status, body)
	}
	status, _, body = call("POST", "/v1/query", as, `{"sql":"SELECT * FROM orders","dry_run":true}`)
	if status != 200 || !strings.Contains(body, `"decision":"allow"`) {
		t.Fatalf("dry run %d %s", status, body)
	}
	if status, h, _ = call("GET", "/v1/databases", as, ""); status != 200 || h.Get(effectiveSubjectHeader) != subject {
		t.Fatalf("databases %d", status)
	}
	for name, headers := range map[string]map[string]string{
		"no identity":    nil,
		"not base64":     {executionContextHeader: "not-base64!"},
		"asserted roles": {executionContextHeader: contextHeader(map[string]any{"subject": subject, "roles": []string{"admin"}})},
		"no subject":     {executionContextHeader: contextHeader(map[string]any{"kind": "user"})},
		"both contexts":  {executionContextHeader: as[executionContextHeader], callerContextHeader: as[executionContextHeader]},
		"caller context": {callerContextHeader: as[executionContextHeader]},
	} {
		if status, _, body = call("POST", "/v1/query", headers, `{"sql":"SELECT * FROM orders"}`); status != 403 {
			t.Fatalf("%s: %d %s", name, status, body)
		}
	}
	if status, _, _ = call("GET", "/v1/capabilities", as, ""); status != 403 {
		t.Fatalf("capabilities must not take an identity: %d", status)
	}
}

// The policy, row filters and masks all see the structured identity and the
// delegating key as input.actor.
func TestDelegatedRowFiltersAndMasks(t *testing.T) {
	ts := newServer(t)
	s := lastServer
	key, hash, _ := auth.NewAPIKey()
	var ids []config.Identity
	for _, kind := range []string{"user", "page", "guest"} {
		ids = append(ids, config.Identity{Match: "portal:" + kind + ":7", Roles: []string{"live"}})
	}
	s.SetAuth(auth.New(&config.Users{APIKeys: []config.APIKey{{Name: "portal", KeyHash: hash, Delegation: true,
		Attributes: map[string]string{"organization_id": "org-a"}}}, Identities: ids}, 0))
	dir := t.TempDir()
	pf := filepath.Join(dir, "policy.rego")
	os.WriteFile(pf, []byte(`package curral
import rego.v1
default allow := false
allow if {
 input.actor.name == "portal"
 input.identity.organization.id == input.actor.attributes.organization_id
 startswith(input.user, "portal:")
 input.statement_type == "SELECT"
 input.resolved
 every t in input.tables { t == "sales.main.orders" }
}
masks := {"sales.main.orders":{"amount":"null"}} if input.identity.kind != "user"
row_filters := {"sales.main.orders":"id > 0"} if input.identity.kind in {"user","guest","page"}
`), 0600)
	pol, err := policy.LoadQueries(context.Background(), []string{pf}, policy.Queries{Allow: "data.curral.allow", Masks: "data.curral.masks", Filters: "data.curral.row_filters"})
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicy(pol)
	rf := filepath.Join(dir, "rls.yaml")
	os.WriteFile(rf, []byte(`tables:
  sales.main.orders:
    rules:
      - roles: [live]
        where: "id = CASE WHEN json_extract_string(getvariable('curral_identity'), '$.kind') = 'user' THEN 1 ELSE 2 END"
`), 0600)
	rules, err := rls.Load(rf)
	if err != nil {
		t.Fatal(err)
	}
	s.SetRowFilters(rules)
	call := delegatedClient(t, ts, key)
	body := `{"sql":"WITH dataset AS (SELECT id,amount FROM sales.main.orders) SELECT count(*) n,sum(amount) total FROM (SELECT * FROM dataset) q"}`
	for _, kind := range []string{"user", "page", "guest"} {
		identity := map[string]any{"subject": "portal:" + kind + ":7", "kind": kind, "organization": map[string]any{"id": "org-a"}}
		if root := os.Getenv("CURRAL_CONTRACT_CLIENT"); root != "" {
			// Optional cross-repository check: a delegating client's own
			// contract test runs against this server.
			raw, _ := json.Marshal(identity)
			cmd := exec.Command("node", root)
			cmd.Env = append(os.Environ(), "CURRAL_TEST_URL="+ts.URL, "CURRAL_TEST_KEY="+key, "CURRAL_TEST_IDENTITY="+string(raw))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("contract client %s: %v: %s", kind, err, out)
			}
		}
		status, _, got := call("POST", "/v1/query", map[string]string{executionContextHeader: contextHeader(identity)}, body)
		want := `"total":null`
		if kind == "user" {
			want = `"total":"10.5"`
		}
		if status != 200 || !strings.Contains(got, `"n":1`) || !strings.Contains(got, want) {
			t.Fatalf("%s: %d %s, want %s", kind, status, got, want)
		}
	}
	other := map[string]any{"subject": "portal:user:7", "kind": "user", "organization": map[string]any{"id": "org-b"}}
	if status, _, got := call("POST", "/v1/query", map[string]string{executionContextHeader: contextHeader(other)}, body); status != 403 {
		t.Fatalf("other organization: %d %s", status, got)
	}
}

// A shared key may say who it calls for; that changes nothing but the audit
// trail, and makes the request read-only.
func TestCallerContext(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	store, err := docs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts, aw := newServerWithAudit(t, auditPath, func(s *Server) { s.Docs = store })
	key, hash, _ := auth.NewAPIKey()
	lastServer.SetAuth(auth.New(&config.Users{APIKeys: []config.APIKey{{Name: "shared", KeyHash: hash, Roles: []string{"analyst", "poet"}}}}, 0))
	call := delegatedClient(t, ts, key)
	caller := map[string]string{callerContextHeader: contextHeader(map[string]any{"subject": "portal:user:42"})}
	status, h, body := call("POST", "/v1/query", caller, `{"sql":"SELECT * FROM orders"}`)
	if status != 200 || h.Get(effectiveSubjectHeader) != "shared" {
		t.Fatalf("%d %s", status, body)
	}
	if status, _, _ = call("POST", "/v1/query", caller, `{"sql":"DELETE FROM orders"}`); status != 403 {
		t.Fatalf("caller context must be read-only: %d", status)
	}
	if status, _, _ = call("POST", "/v1/docs", caller, sampleDoc); status != 403 {
		t.Fatalf("caller context never writes documents: %d", status)
	}
	if status, _, _ = call("GET", "/v1/docs", map[string]string{callerContextHeader: "not*base64"}, ""); status != 403 {
		t.Fatalf("malformed caller context: %d", status)
	}
	if status, _, _ = call("POST", "/v1/query", map[string]string{executionContextHeader: caller[callerContextHeader]}, `{"sql":"SELECT 1"}`); status != 403 {
		t.Fatalf("a shared key cannot delegate: %d", status)
	}
	// The audit log is written in the background: close it before reading.
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, ev := range readAudit(t, auditPath) {
		if ev.Event == "query" && ev.User == "shared" && ev.Caller != nil {
			found = strings.Contains(string(must(json.Marshal(ev.Caller))), "portal:user:42")
		}
	}
	if !found {
		t.Fatal("caller context missing from the audit log")
	}
}

func must[T any](v T, _ error) T { return v }

func TestDelegatedDocs(t *testing.T) {
	key, hash, _ := auth.NewAPIKey()
	ts, _ := newDocsServer(t, t.TempDir(), filepath.Join(t.TempDir(), "audit.log"), func(s *Server) {
		s.SetAuth(auth.New(&config.Users{APIKeys: []config.APIKey{{Name: "portal", KeyHash: hash, Roles: []string{"admin", "poet"}, Delegation: true}},
			Identities: []config.Identity{{Match: "portal:user:42", Roles: []string{"poet"}}}}, 0))
	})
	call := delegatedClient(t, ts, key)
	as := map[string]string{executionContextHeader: contextHeader(map[string]any{"subject": "portal:user:42"})}
	if status, h, body := call("GET", "/v1/docs", as, ""); status != 200 || h.Get(effectiveSubjectHeader) != "portal:user:42" {
		t.Fatalf("list %d %s", status, body)
	}
	// Without an engine the catalog is empty: the annotation can still be
	// asked for.
	if status, _, body := call("GET", "/v1/docs?access=true", as, ""); status != 200 {
		t.Fatalf("list with access %d %s", status, body)
	}
	status, _, body := call("GET", "/v1/capabilities", nil, "")
	var capa map[string]any
	json.Unmarshal([]byte(body), &capa)
	if d := capa["docs"].(map[string]any); status != 200 || d["enabled"] != true || d["scope"] != "all" || d["delegated_writes"] != false {
		t.Fatalf("capabilities %d %s", status, body)
	}
	for _, headers := range []map[string]string{as, nil} {
		if status, _, body := call("POST", "/v1/docs", headers, `{}`); status != 403 {
			t.Fatalf("writes are not delegated without docs_write: %d %s", status, body)
		}
	}
}

// A delegating key marked docs_write writes documents as the identity it
// names, and only when the docs policy allows that identity (here, the
// poet role mapped to it). The author is the identity, not the key.
func TestDelegatedDocsWrite(t *testing.T) {
	key, hash, _ := auth.NewAPIKey()
	ts, _ := newDocsServer(t, t.TempDir(), filepath.Join(t.TempDir(), "audit.log"), func(s *Server) {
		s.SetAuth(auth.New(&config.Users{APIKeys: []config.APIKey{{Name: "portal", KeyHash: hash, Roles: []string{"admin", "poet"}, Delegation: true, DocsWrite: true}},
			Identities: []config.Identity{{Match: "portal:user:42", Roles: []string{"poet"}}}}, 0))
	})
	call := delegatedClient(t, ts, key)
	poet := map[string]string{executionContextHeader: contextHeader(map[string]any{"subject": "portal:user:42"})}
	reader := map[string]string{executionContextHeader: contextHeader(map[string]any{"subject": "portal:user:7"})}

	status, _, body := call("GET", "/v1/capabilities", nil, "")
	var capa map[string]any
	json.Unmarshal([]byte(body), &capa)
	if status != 200 || capa["docs"].(map[string]any)["delegated_writes"] != true {
		t.Fatalf("capabilities %d %s", status, body)
	}
	if status, _, body := call("POST", "/v1/docs", nil, sampleDoc); status != 403 {
		t.Fatalf("the key itself never writes: %d %s", status, body)
	}
	if status, _, body := call("POST", "/v1/docs", reader, sampleDoc); status != 403 {
		t.Fatalf("an identity the policy refuses: %d %s", status, body)
	}
	status, h, body := call("POST", "/v1/docs", poet, sampleDoc)
	var d docs.Doc
	json.Unmarshal([]byte(body), &d)
	if status != 201 || d.Header.Author != "portal:user:42" || h.Get(effectiveSubjectHeader) != "portal:user:42" {
		t.Fatalf("delegated create: %d %s", status, body)
	}
	if status, _, body := call("DELETE", "/v1/docs/"+d.ID, reader, ""); status != 403 {
		t.Fatalf("delegated delete by another identity: %d %s", status, body)
	}
	if status, _, body := call("DELETE", "/v1/docs/"+d.ID, poet, ""); status != 204 {
		t.Fatalf("delegated delete: %d %s", status, body)
	}
}

func TestDelegationAllowedRolesAndLineageAudit(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	ts, aw := newServerWithAudit(t, auditPath)
	s := lastServer
	key, hash, _ := auth.NewAPIKey()
	sharedKey, sharedHash, _ := auth.NewAPIKey()
	s.SetAuth(auth.New(&config.Users{
		APIKeys: []config.APIKey{
			{Name: "narrow-agent", KeyHash: hash, Delegation: true, AllowedRoles: []string{"analyst"}},
			{Name: "shared-bot", KeyHash: sharedHash, Roles: []string{"analyst"}},
		},
		Identities: []config.Identity{
			{Match: "alice@corp", Roles: []string{"admin", "analyst"}},
		},
	}, time.Minute))

	call := delegatedClient(t, ts, key)
	// Capabilities exposes allowed_roles when configured.
	status, _, body := call("GET", "/v1/capabilities", nil, "")
	var capa map[string]any
	_ = json.Unmarshal([]byte(body), &capa)
	if status != 200 || len(capa["allowed_roles"].([]any)) != 1 || capa["allowed_roles"].([]any)[0] != "analyst" {
		t.Fatalf("capabilities allowed_roles: %d %s", status, body)
	}
	asAlice := map[string]string{
		executionContextHeader: contextHeader(map[string]any{
			"subject":       "alice@corp",
			"kind":          "user",
			"agent":         "sql-assistant",
			"run_id":        "run-42",
			"parent_run_id": "run-01",
		}),
	}
	if status, _, body := call("POST", "/v1/query", asAlice, `{"sql":"SELECT * FROM orders"}`); status != 200 {
		t.Fatalf("orders should be allowed: %d %s", status, body)
	}
	if status, _, body := call("POST", "/v1/query", asAlice, `{"sql":"SELECT * FROM salaries"}`); status != 403 {
		t.Fatalf("salaries must be denied by allowed_roles ceiling: %d %s", status, body)
	}

	// Verify input.actor.allowed_roles is visible to Rego.
	prevPol := s.Policy()
	pf := filepath.Join(t.TempDir(), "actor.rego")
	os.WriteFile(pf, []byte(`package curral
import rego.v1
default allow := false
allow if {
	"analyst" in input.actor.allowed_roles
	input.statement_type == "SELECT"
}`), 0o600)
	pol, err := policy.Load(context.Background(), "data.curral.allow", []string{pf})
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicy(pol)
	if status, _, body := call("POST", "/v1/query", asAlice, `{"sql":"SELECT 1"}`); status != 200 {
		t.Fatalf("policy should see input.actor.allowed_roles: %d %s", status, body)
	}
	s.SetPolicy(prevPol)

	// Also verify lineage fields propagate on shared Caller-Context events.
	sharedCall := delegatedClient(t, ts, sharedKey)
	cc := map[string]string{
		callerContextHeader: contextHeader(map[string]any{
			"subject":       "bob@corp",
			"agent":         "batch-agent",
			"run_id":        "run-99",
			"parent_run_id": "run-10",
		}),
	}
	if status, _, body := sharedCall("POST", "/v1/query", cc, `{"sql":"SELECT 1"}`); status != 200 {
		t.Fatalf("caller context query: %d %s", status, body)
	}

	aw.Close()
	var gotDelegated, gotCaller bool
	for _, ev := range readAudit(t, auditPath) {
		if ev.Actor == "narrow-agent" && ev.Agent == "sql-assistant" && ev.RunID == "run-42" && ev.ParentRunID == "run-01" {
			gotDelegated = true
		}
		if ev.User == "shared-bot" && ev.Agent == "batch-agent" && ev.RunID == "run-99" && ev.ParentRunID == "run-10" {
			gotCaller = true
		}
	}
	if !gotDelegated || !gotCaller {
		t.Fatalf("missing lineage fields in audit log: delegated=%v caller=%v", gotDelegated, gotCaller)
	}
}

func TestConcurrencyPerActor(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	ts, aw := newServerWithAudit(t, auditPath)
	s := lastServer
	key, hash, _ := auth.NewAPIKey()
	sharedKey, sharedHash, _ := auth.NewAPIKey()
	users, err := config.LoadUsers("../../examples/users.yaml")
	if err != nil {
		t.Fatal(err)
	}
	users.APIKeys = append(users.APIKeys,
		config.APIKey{Name: "agent-gw", KeyHash: hash, Delegation: true, MaxConcurrency: 1},
		config.APIKey{Name: "shared-key", KeyHash: sharedHash, Roles: []string{"analyst"}, MaxConcurrency: 1},
	)
	users.Identities = append(users.Identities,
		config.Identity{Match: "u1", Roles: []string{"analyst"}},
		config.Identity{Match: "u2", Roles: []string{"analyst"}},
	)
	s.SetAuth(auth.New(users, time.Minute))
	s.MaxConcurrencyPerUser = 2
	s.MaxConcurrencyPerActor = 2 // key's max_concurrency: 1 is stricter

	hold := func(bearer, execCtx string) func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/v1/query",
				strings.NewReader(`{"sql":"SELECT count(*) FROM range(100000000000)"}`))
			req.Header.Set("Authorization", "Bearer "+bearer)
			if execCtx != "" {
				req.Header.Set(executionContextHeader, execCtx)
			}
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		deadline := time.Now().Add(5 * time.Second)
		for s.groups.running() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if s.groups.running() == 0 {
			t.Fatal("long query never started")
		}
		return func() {
			cancel()
			<-done
			for s.groups.running() != 0 {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}

	u1 := contextHeader(map[string]any{"subject": "u1"})
	u2 := contextHeader(map[string]any{"subject": "u2"})
	stop := hold(key, u1)
	call := delegatedClient(t, ts, key)
	if status, h, body := call("POST", "/v1/query", map[string]string{executionContextHeader: u2}, `{"sql":"SELECT 1"}`); status != 429 || h.Get("Retry-After") == "" || !strings.Contains(body, "actor:agent-gw") {
		t.Fatalf("second delegated subject must be throttled by actor limit: %d %v %s", status, h, body)
	}
	if status, _, body := call("GET", "/v1/schema", map[string]string{executionContextHeader: u2}, ""); status != 429 {
		t.Fatalf("listing must share actor slot: %d %s", status, body)
	}
	if r := do(t, ts, "admin", `{"sql":"SELECT 1"}`); r.status != 200 {
		t.Fatalf("human admin must not be blocked: %d %s", r.status, r.body)
	}
	stop()
	if status, _, body := call("POST", "/v1/query", map[string]string{executionContextHeader: u2}, `{"sql":"SELECT 1"}`); status != 200 {
		t.Fatalf("actor slot not released: %d %s", status, body)
	}

	// Non-delegated key max_concurrency cannot be raised by policy.
	pf := filepath.Join(t.TempDir(), "wide.rego")
	os.WriteFile(pf, []byte("package curral\nimport rego.v1\nallow := true\nlimits := {\"max_concurrency\": 5}"), 0o600)
	pol, err := policy.Load(context.Background(), "data.curral.allow", []string{pf}, "data.curral.limits")
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicy(pol)
	stop = hold(sharedKey, "")
	sharedCall := delegatedClient(t, ts, sharedKey)
	if status, _, body := sharedCall("POST", "/v1/query", nil, `{"sql":"SELECT 1"}`); status != 429 {
		t.Fatalf("non-delegated key max_concurrency must cap policy: %d %s", status, body)
	}
	stop()

	aw.Close()
	var throttled int
	for _, ev := range readAudit(t, auditPath) {
		if ev.DecidedBy == "concurrency" && ev.Status == 429 {
			throttled++
		}
	}
	if throttled < 2 {
		t.Fatalf("expected >= 2 throttled audit events, got %d", throttled)
	}
}

func TestRoleCeilingKeepsRowFilters(t *testing.T) {
	ts := newServer(t)
	s := lastServer
	key, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	s.SetAuth(auth.New(&config.Users{
		APIKeys:    []config.APIKey{{Name: "limited", KeyHash: hash, Delegation: true, AllowedRoles: []string{"viewer"}}},
		Identities: []config.Identity{{Match: "alice", Roles: []string{"restricted", "viewer"}}},
	}, 0))
	call := delegatedClient(t, ts, key)
	headers := map[string]string{executionContextHeader: contextHeader(map[string]any{"subject": "alice", "kind": "user"})}
	dir := t.TempDir()
	rf := filepath.Join(dir, "filters.yaml")
	if err := os.WriteFile(rf, []byte(`tables:
  sales.main.orders:
    rules:
      - roles: [restricted]
        where: "NOT list_contains(getvariable('curral_roles'), 'restricted') OR id = 1"
`), 0600); err != nil {
		t.Fatal(err)
	}
	rules, err := rls.Load(rf)
	if err != nil {
		t.Fatal(err)
	}
	s.SetRowFilters(rules)
	pf := filepath.Join(dir, "policy.rego")
	if err := os.WriteFile(pf, []byte(`package curral
import rego.v1
allow if input.roles == ["viewer"]
row_filters := {"SALES.main.orders": "id = 1"} if "restricted" in input.roles
row_filters := {"sales.main.orders": "id <= 2"} if not "restricted" in input.roles
`), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{pf}, policy.Queries{Allow: "data.curral.allow", Filters: "data.curral.row_filters"})
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicy(pol)

	query := `{"sql":"SELECT id FROM orders ORDER BY id","format":"csv"}`
	for _, mode := range []string{"both", "policy only", "file only"} {
		if mode == "policy only" {
			s.SetRowFilters(nil)
		}
		if mode == "file only" {
			s.SetRowFilters(rules)
			pol, err := policy.Load(t.Context(), "data.curral.allow", []string{pf})
			if err != nil {
				t.Fatal(err)
			}
			s.SetPolicy(pol)
		}
		if status, _, body := call("POST", "/v1/query", headers, query); status != http.StatusOK || body != "id\n1\n" {
			t.Errorf("%s: got %d %q", mode, status, body)
		}
	}
}
