//go:build agent

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

// fakeHooks records what the server hands the agent's session manager.
type fakeHooks struct {
	mu        sync.Mutex
	proposals []agentapi.DocProposal
	sessions  []string
	charts    [][]byte
	captions  []string
	err       error
}

func (h *fakeHooks) ProposeDoc(_ context.Context, sessionID string, p agentapi.DocProposal) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return "", h.err
	}
	h.proposals = append(h.proposals, p)
	h.sessions = append(h.sessions, sessionID)
	return fmt.Sprintf("proposal%d", len(h.proposals)), nil
}

func (h *fakeHooks) SendChart(_ context.Context, sessionID string, png []byte, caption string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return h.err
	}
	h.charts = append(h.charts, png)
	h.captions = append(h.captions, caption)
	h.sessions = append(h.sessions, sessionID)
	return nil
}

func (h *fakeHooks) last() agentapi.DocProposal {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.proposals) == 0 {
		return agentapi.DocProposal{}
	}
	return h.proposals[len(h.proposals)-1]
}

func (h *fakeHooks) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.proposals)
}

// Subjects the agent tests map through identities: an admin (to show the
// session stays read-only), an analyst and a poet (who may write docs).
const (
	agentAdmin   = "ana@example.com"
	agentAnalyst = "bob@example.com"
	agentPoet    = "carla@example.com"
)

type agentEnv struct {
	s        *Server
	public   *httptest.Server
	internal *httptest.Server
	hooks    *fakeHooks
	audit    string
	aw       *audit.Writer
}

// newAgentEnv starts a server with an engine, semantic documents, the docs
// policy, identities for the agent subjects and fake agent hooks, serving
// both the public handler and the agent's internal one.
func newAgentEnv(t *testing.T, setup ...func(*Server)) *agentEnv {
	t.Helper()
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	hooks := &fakeHooks{}
	public, aw := newServerWithAudit(t, auditPath, func(s *Server) {
		users, err := config.LoadUsers("../../examples/users.yaml")
		if err != nil {
			t.Fatal(err)
		}
		users.Identities = []config.Identity{
			{Match: agentAdmin, Roles: []string{"admin"}},
			{Match: agentAnalyst, Roles: []string{"analyst"}},
			{Match: agentPoet, Roles: []string{"poet"}},
		}
		s.SetAuth(auth.New(users, time.Minute))
		pol, err := policy.LoadQueries(context.Background(),
			[]string{"../../examples/policy.rego", "../../examples/roles.json"},
			policy.Queries{Allow: "data.curral.allow", Docs: "data.curral.docs_allow"})
		if err != nil {
			t.Fatal(err)
		}
		s.SetPolicy(pol)
		store, err := docs.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s.Docs = store
		s.AgentHooks = hooks
		s.AgentDocsWrite.Store(true)
	}, func(s *Server) {
		for _, f := range setup {
			f(s)
		}
	})
	internal := httptest.NewServer(lastServer.AgentHandler())
	t.Cleanup(internal.Close)
	return &agentEnv{s: lastServer, public: public, internal: internal, hooks: hooks, audit: auditPath, aw: aw}
}

func (e *agentEnv) token(subject string) string {
	return e.s.IssueToken(agentapi.Session{ID: "session-" + subject, Subject: subject, Channel: agentapi.ChannelTelegram})
}

func (e *agentEnv) events(t *testing.T) []audit.Event {
	t.Helper()
	e.aw.Close()
	return readAudit(t, e.audit)
}

func bearerReq(t *testing.T, ts *httptest.Server, token, method, path, contentType, body string, hdr ...string) result {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return result{status: resp.StatusCode, body: string(b), header: resp.Header}
}

// Agent tokens work on the internal listener only, and nothing else works
// there: not Basic, not API keys, not a revoked token.
func TestAgentTokenListeners(t *testing.T) {
	e := newAgentEnv(t)
	tok := e.token(agentAnalyst)
	q := `{"sql":"SELECT * FROM orders"}`
	if r := bearerReq(t, e.public, tok, "POST", "/v1/query", "", q); r.status != 401 {
		t.Fatalf("agent token on the public listener: %d %s", r.status, r.body)
	}
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/query", "", q); r.status != 200 || r.header.Get(effectiveSubjectHeader) != agentAnalyst {
		t.Fatalf("agent token on the internal listener: %d %s", r.status, r.body)
	}
	req, _ := http.NewRequest("POST", e.internal.URL+"/v1/query", strings.NewReader(q))
	req.SetBasicAuth("analyst", "analyst-pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("basic on the internal listener: %d", resp.StatusCode)
	}
	key := "curral_XICI32AYJPBF3NO24LOFD75YEEGCMVJ6ZSRLZ2G2NDHF77VSRRVA" // examples/users.yaml
	if r := bearerReq(t, e.public, key, "POST", "/v1/query", "", `{"sql":"SELECT 1"}`); r.status != 200 {
		t.Fatalf("api key on the public listener: %d %s", r.status, r.body)
	}
	for name, cred := range map[string]string{"api key": key, "none": "", "forged": auth.AgentTokenPrefix + "AAAA"} {
		if r := bearerReq(t, e.internal, cred, "POST", "/v1/query", "", q); r.status != 401 {
			t.Fatalf("%s on the internal listener: %d %s", name, r.status, r.body)
		}
	}
	// POST /mcp is served on the internal listener without --mcp, and
	// refuses other credentials there too.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	if r := bearerReq(t, e.internal, tok, "POST", "/mcp", "application/json", initBody); r.status != 200 || !strings.Contains(r.body, "protocolVersion") {
		t.Fatalf("mcp on the internal listener: %d %s", r.status, r.body)
	}
	if r := bearerReq(t, e.internal, key, "POST", "/mcp", "application/json", initBody); r.status != 401 {
		t.Fatalf("api key on internal mcp: %d", r.status)
	}
	if r := bearerReq(t, e.public, tok, "POST", "/mcp", "application/json", initBody); r.status != 404 && r.status != 405 {
		t.Fatalf("public mcp is off: %d", r.status)
	}
	// An execution context cannot be stacked on an agent session.
	as := contextHeader(map[string]any{"subject": agentAdmin})
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/query", "", q, executionContextHeader, as); r.status != 403 {
		t.Fatalf("agent token with an execution context: %d %s", r.status, r.body)
	}
	e.s.RevokeToken(tok)
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/query", "", q); r.status != 401 {
		t.Fatalf("revoked token: %d", r.status)
	}
	// Failures on the internal listener lock nobody out of the public one.
	for range 20 {
		bearerReq(t, e.internal, "bad", "GET", "/v1/schema", "", "")
	}
	if r := do(t, e.public, "analyst", q); r.status != 200 {
		t.Fatalf("public listener after internal failures: %d %s", r.status, r.body)
	}
}

// A session runs as its subject with the identity-mapped roles, read-only
// even when those roles may write, and is audited with the actor "agent".
func TestAgentQueryAsSubject(t *testing.T) {
	e := newAgentEnv(t)
	analyst, admin := e.token(agentAnalyst), e.token(agentAdmin)
	if r := bearerReq(t, e.internal, analyst, "POST", "/v1/query", "", `{"sql":"SELECT * FROM salaries"}`); r.status != 403 {
		t.Fatalf("analyst roles: %d %s", r.status, r.body)
	}
	if r := bearerReq(t, e.internal, admin, "POST", "/v1/query", "", `{"sql":"SELECT * FROM salaries"}`); r.status != 200 {
		t.Fatalf("admin roles: %d %s", r.status, r.body)
	}
	for _, sql := range []string{"DELETE FROM orders", "CREATE TABLE sales.main.x AS SELECT 1"} {
		b, _ := json.Marshal(map[string]any{"sql": sql})
		if r := bearerReq(t, e.internal, admin, "POST", "/v1/query", "", string(b)); r.status != 403 {
			t.Fatalf("agent sessions are read-only: %s: %d %s", sql, r.status, r.body)
		}
	}
	if r := do(t, e.public, "", `{"sql":"SELECT count(*) AS n FROM orders"}`); r.status != 401 {
		t.Fatalf("sanity: %d", r.status)
	}
	if r := bearerReq(t, e.internal, admin, "POST", "/v1/query", "", `{"sql":"SELECT count(*) AS n FROM orders"}`); !strings.Contains(r.body, `"n":2`) {
		t.Fatalf("rows deleted? %s", r.body)
	}
	r := bearerReq(t, e.internal, analyst, "GET", "/v1/capabilities", "", "")
	if r.status != 200 || !strings.Contains(r.body, `"subject":"`+agentAnalyst+`"`) || !strings.Contains(r.body, `"delegation_required":false`) {
		t.Fatalf("capabilities %d %s", r.status, r.body)
	}
	var found bool
	for _, ev := range e.events(t) {
		if ev.Event == "query" && ev.User == agentAnalyst {
			id, _ := ev.Identity.(map[string]any)
			if ev.Actor != "agent" || ev.AuthMethod != auth.MethodAgent || id["channel"] != "telegram" || id["kind"] != "user" ||
				len(ev.Roles) != 1 || ev.Roles[0] != "analyst" {
				t.Fatalf("audit %+v", ev)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("no audited query for the subject")
	}
}

// Roles come from the identities in effect: a reload changes them for live
// tokens.
func TestAgentRolesFollowReload(t *testing.T) {
	e := newAgentEnv(t)
	tok := e.token(agentAnalyst)
	if !e.s.Known(agentAnalyst) || e.s.Known("nobody@example.com") {
		t.Fatal("Known")
	}
	e.s.SetAuth(auth.New(&config.Users{}, 0))
	if e.s.Known(agentAnalyst) {
		t.Fatal("Known after reload")
	}
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/query", "", `{"sql":"SELECT * FROM orders"}`); r.status != 403 {
		t.Fatalf("no roles after reload: %d %s", r.status, r.body)
	}
}

func TestAgentAuthorizationFingerprint(t *testing.T) {
	e := newAgentEnv(t)
	s := e.s
	first := s.AuthorizationFingerprint(agentAnalyst)
	if first == "" || s.AuthorizationFingerprint("nobody@example.com") != "" {
		t.Fatal("fingerprints must distinguish subjects without roles")
	}
	file := filepath.Join(t.TempDir(), "filters.yaml")
	if err := os.WriteFile(file, []byte("tables:\n  sales.main.orders:\n    rules:\n      - roles: [analyst]\n        where: id = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := rls.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	s.SetRowFilters(rules)
	filtered := s.AuthorizationFingerprint(agentAnalyst)
	if filtered == first {
		t.Fatal("effective row filter did not change the fingerprint")
	}
	s.SetPolicy(&policy.Policy{SHA256: "changed"})
	updated := s.AuthorizationFingerprint(agentAnalyst)
	if updated == filtered || updated != s.AuthorizationFingerprint(agentAnalyst) {
		t.Fatal("policy fingerprints must change with the policy and be stable otherwise")
	}
	s.SetAuth(auth.New(&config.Users{Identities: []config.Identity{
		{Match: agentAnalyst, Roles: []string{"analyst", "reviewer"}},
	}}, 0))
	if got := s.AuthorizationFingerprint(agentAnalyst); got == "" || got == updated {
		t.Fatal("the fingerprint ignored a role change for an otherwise authorized subject")
	}
	s.SetAuth(auth.New(&config.Users{}, 0))
	if s.AuthorizationFingerprint(agentAnalyst) != "" {
		t.Fatal("revoked subject still has an authorization fingerprint")
	}
}

func TestAgentProposalBinderErrorsFollowReadPolicy(t *testing.T) {
	e := newAgentEnv(t, func(s *Server) { s.DocsValidateSQL = DocsSQLStrict })
	tok := e.token(agentAnalyst)
	submit := func(sql string) result {
		t.Helper()
		body := fmt.Sprintf(`{"header":{"title":"Example"},"context":{"body":"A query example.","sqls":[{"sql":%q}]}}`, sql)
		return bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", body)
	}
	for _, sql := range []string{"SELECT name FROM salaries", "SELECT missing FROM salaries"} {
		if got := submit(sql); got.status != 202 || strings.Contains(got.body, "Binder Error") {
			t.Fatalf("restricted example returned %d %s", got.status, got.body)
		}
	}
	got := submit("SELECT missing FROM orders")
	if got.status != 400 || !strings.Contains(got.body, "context.sqls[0].sql") || e.hooks.count() != 2 {
		t.Fatalf("readable example returned %d %s, %d proposals", got.status, got.body, e.hooks.count())
	}
	approver := agentapi.Session{ID: "approval", Subject: agentAdmin, Channel: agentapi.ChannelTelegram}
	if _, err := e.s.ApplyDoc(context.Background(), approver, e.hooks.last()); err == nil ||
		!strings.Contains(err.Error(), "context.sqls[0].sql") {
		t.Fatalf("approval did not reject the invalid example at validation: %v", err)
	}
}

// Every document write of an agent session becomes a proposal: checked,
// handed to the hooks, answered 202 and never saved.
func TestAgentDocProposal(t *testing.T) {
	e := newAgentEnv(t)
	stored, tag, err := e.s.Docs.Create(docs.Doc{Header: docs.Header{Title: "Customers"},
		Context: docs.Context{Tables: []string{"sales.main.orders"}, Body: "One row per order."}}, "poet", nil)
	if err != nil {
		t.Fatal(err)
	}
	tok := e.token(agentAnalyst) // the policy would not let analyst write: proposals do not ask it
	call := func(method, path, body string, hdr ...string) result {
		t.Helper()
		return bearerReq(t, e.internal, tok, method, path, "application/json", body, hdr...)
	}

	r := call("POST", "/v1/docs", sampleDoc)
	if r.status != 202 || !strings.Contains(r.body, `"saved":false`) || !strings.Contains(r.body, "approv") {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	p := e.hooks.last()
	var body docs.Doc
	if p.Action != "create" || p.ID != "" || p.Current != nil || json.Unmarshal(p.Body, &body) != nil ||
		body.Header.Title != "Monthly revenue" || e.hooks.sessions[0] != "session-"+agentAnalyst {
		t.Fatalf("create proposal %+v", p)
	}
	if _, err := docs.Decode(p.Body); err != nil {
		t.Fatalf("proposal body is not a writable document: %v", err)
	}

	if r := call("PUT", "/v1/docs/"+stored.ID, sampleDoc); r.status != 202 || !strings.Contains(r.body, stored.ID) {
		t.Fatalf("update: %d %s", r.status, r.body)
	}
	var cur docs.Doc
	if p = e.hooks.last(); p.Action != "update" || p.ID != stored.ID || json.Unmarshal(p.Current, &cur) != nil || cur.Header.Title != "Customers" {
		t.Fatalf("update proposal %+v", p)
	}
	if r := call("PATCH", "/v1/docs/"+stored.ID, `{"header":{"description":"Order facts"}}`); r.status != 202 {
		t.Fatalf("patch: %d %s", r.status, r.body)
	}
	if p = e.hooks.last(); p.Action != "update" || json.Unmarshal(p.Body, &body) != nil ||
		body.Header.Title != "Customers" || body.Header.Description != "Order facts" {
		t.Fatalf("patch proposal (merged) %+v %s", p, p.Body)
	}
	if r := call("DELETE", "/v1/docs/"+stored.ID, ""); r.status != 202 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	if p = e.hooks.last(); p.Action != "delete" || p.Body != nil || p.Current == nil {
		t.Fatalf("delete proposal %+v", p)
	}

	n := e.hooks.count()
	for name, c := range map[string]result{
		"invalid body":  call("POST", "/v1/docs", `{"header":{}}`),
		"unknown field": call("POST", "/v1/docs", `{"nope":1}`),
		"missing doc":   call("PUT", "/v1/docs/0123456789abcdef", sampleDoc),
		"stale":         call("PUT", "/v1/docs/"+stored.ID, sampleDoc, "If-Match", `"stale"`),
		"bad id":        call("DELETE", "/v1/docs/NOPE", ""),
	} {
		if c.status < 400 || c.status >= 500 {
			t.Fatalf("%s: %d %s", name, c.status, c.body)
		}
	}
	if r := call("PUT", "/v1/docs/"+stored.ID, sampleDoc, "If-Match", tag); r.status != 202 {
		t.Fatalf("current If-Match: %d %s", r.status, r.body)
	}
	if e.hooks.count() != n+1 {
		t.Fatalf("refused writes reached the hooks: %d", e.hooks.count()-n)
	}

	// Nothing was written.
	if e.s.Docs.Len() != 1 {
		t.Fatalf("store has %d documents", e.s.Docs.Len())
	}
	if got, gotTag, _ := e.s.Docs.Get(stored.ID); got.Header.Title != "Customers" || gotTag != tag {
		t.Fatalf("stored document changed: %+v", got)
	}

	e.hooks.err = errors.New("chat down")
	if r := call("POST", "/v1/docs", sampleDoc); r.status != 503 || !strings.Contains(r.body, "nothing was saved") {
		t.Fatalf("hook failure: %d %s", r.status, r.body)
	}
	e.hooks.err = nil

	var proposed, written int
	for _, ev := range e.events(t) {
		switch {
		case strings.HasPrefix(ev.Event, "doc_propose_") && ev.Decision == "propose":
			if ev.Actor != "agent" || ev.User != agentAnalyst || ev.Status != 202 {
				t.Fatalf("proposal audit %+v", ev)
			}
			proposed++
		case ev.Event == "doc_create" || ev.Event == "doc_update" || ev.Event == "doc_delete":
			written++
		}
	}
	if proposed != 5 || written != 0 {
		t.Fatalf("audited %d proposals, %d writes", proposed, written)
	}
}

// Without hooks or with agent document writes off, an agent session's
// writes are refused outright.
func TestAgentDocProposalRefused(t *testing.T) {
	for name, setup := range map[string]func(*Server){
		"no hooks":       func(s *Server) { s.AgentHooks = nil },
		"writes are off": func(s *Server) { s.AgentDocsWrite.Store(false) },
	} {
		e := newAgentEnv(t, setup)
		r := bearerReq(t, e.internal, e.token(agentPoet), "POST", "/v1/docs", "application/json", sampleDoc)
		if r.status != 403 || e.hooks.count() != 0 || e.s.Docs.Len() != 0 {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
	}
}

// ApplyDoc writes as the approver under the docs policy, and refuses a
// document changed since the proposal or a server with agent writes off.
func TestApplyDoc(t *testing.T) {
	e := newAgentEnv(t)
	be := e.s.AgentBackend("http://127.0.0.1:1234/")
	if be.InternalURL() != "http://127.0.0.1:1234" {
		t.Fatalf("InternalURL %q", be.InternalURL())
	}
	ctx := context.Background()
	poet := agentapi.Session{ID: "s-poet", Subject: agentPoet, Channel: agentapi.ChannelSlack}
	analyst := agentapi.Session{ID: "s-analyst", Subject: agentAnalyst, Channel: agentapi.ChannelSlack}

	// Proposed by one session, approved by others.
	tok := e.token(agentAnalyst)
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc); r.status != 202 {
		t.Fatalf("propose: %d %s", r.status, r.body)
	}
	create := e.hooks.last()
	// The policy's refusal concerns this approver alone: not final.
	if _, err := be.ApplyDoc(ctx, analyst, create); err == nil || !strings.Contains(err.Error(), "not allowed") || errors.Is(err, agentapi.ErrFinal) {
		t.Fatalf("the policy refuses analyst: %v", err)
	}
	summary, err := be.ApplyDoc(ctx, poet, create)
	if err != nil || !strings.Contains(summary, "Monthly revenue") || !strings.HasPrefix(summary, "created document ") {
		t.Fatalf("apply create: %q %v", summary, err)
	}
	list := e.s.Docs.List(docs.Filter{})
	if len(list) != 1 || list[0].Header.Author != agentPoet {
		t.Fatalf("stored %+v", list)
	}
	id := list[0].ID

	// An update proposed against the current version applies; a second
	// one shown the old version is refused.
	if r := bearerReq(t, e.internal, tok, "PATCH", "/v1/docs/"+id, "application/json", `{"header":{"title":"Revenue v2"}}`); r.status != 202 {
		t.Fatalf("propose patch: %d %s", r.status, r.body)
	}
	update := e.hooks.last()
	if r := bearerReq(t, e.internal, tok, "DELETE", "/v1/docs/"+id, "", ""); r.status != 202 {
		t.Fatalf("propose delete: %d %s", r.status, r.body)
	}
	del := e.hooks.last()
	if summary, err = be.ApplyDoc(ctx, poet, update); err != nil || !strings.Contains(summary, "Revenue v2") {
		t.Fatalf("apply update: %q %v", summary, err)
	}
	if got, _, _ := e.s.Docs.Get(id); got.Header.UpdatedBy != agentPoet || got.Header.Title != "Revenue v2" {
		t.Fatalf("updated %+v", got.Header)
	}
	if _, err := be.ApplyDoc(ctx, poet, del); err == nil || !strings.Contains(err.Error(), "changed since") || !errors.Is(err, agentapi.ErrFinal) {
		t.Fatalf("stale delete: %v", err)
	}

	// Writes from the chat turned off.
	e.s.AgentDocsWrite.Store(false)
	if r := bearerReq(t, e.internal, tok, "DELETE", "/v1/docs/"+id, "", ""); r.status != 403 {
		t.Fatalf("propose with writes off: %d %s", r.status, r.body)
	}
	if _, err := be.ApplyDoc(ctx, poet, create); err == nil || !strings.Contains(err.Error(), "turned off") || !errors.Is(err, agentapi.ErrFinal) {
		t.Fatalf("apply with writes off: %v", err)
	}
	e.s.AgentDocsWrite.Store(true)
	if r := bearerReq(t, e.internal, tok, "DELETE", "/v1/docs/"+id, "", ""); r.status != 202 {
		t.Fatalf("propose delete again: %d %s", r.status, r.body)
	}
	if summary, err = be.ApplyDoc(ctx, poet, e.hooks.last()); err != nil || summary != "deleted document "+id {
		t.Fatalf("apply delete: %q %v", summary, err)
	}
	if e.s.Docs.Len() != 0 {
		t.Fatal("not deleted")
	}

	var writes int
	for _, ev := range e.events(t) {
		if ev.Event == "doc_create" || ev.Event == "doc_update" || ev.Event == "doc_delete" {
			id, _ := ev.Identity.(map[string]any)
			if ev.Actor != "agent" || id["channel"] != "slack" {
				t.Fatalf("write audit %+v", ev)
			}
			if ev.Decision == "allow" {
				if ev.User != agentPoet {
					t.Fatalf("allowed write by %q", ev.User)
				}
				writes++
			}
		}
	}
	if writes != 3 {
		t.Fatalf("audited %d writes", writes)
	}
}

// A docs policy can tell approved agent writes apart by input.actor.
func TestApplyDocPolicySeesAgent(t *testing.T) {
	e := newAgentEnv(t, func(s *Server) {
		s.SetPolicy(loadRego(t, `docs_allow if {
  input.actor.name == "agent"
  input.identity.channel == "telegram"
  input.user == "carla@example.com"
}`))
	})
	tok := e.token(agentPoet)
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc); r.status != 202 {
		t.Fatalf("propose: %d %s", r.status, r.body)
	}
	p := e.hooks.last()
	if _, err := e.s.ApplyDoc(context.Background(), agentapi.Session{ID: "x", Subject: agentPoet, Channel: agentapi.ChannelSlack}, p); err == nil {
		t.Fatal("policy should refuse the slack channel")
	}
	if _, err := e.s.ApplyDoc(context.Background(), agentapi.Session{ID: "x", Subject: agentPoet, Channel: agentapi.ChannelTelegram}, p); err != nil {
		t.Fatal(err)
	}
	// The same subject without the agent is refused: the rule is tied to it.
	if r := docReq(t, e.public, "POST", "poet", "/v1/docs", sampleDoc); r.status != 403 {
		t.Fatalf("basic poet: %d %s", r.status, r.body)
	}
}

func TestAgentChart(t *testing.T) {
	e := newAgentEnv(t)
	tok := e.token(agentAnalyst)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 64)...)
	post := func(token, contentType, query string, body []byte) result {
		t.Helper()
		return bearerReq(t, e.internal, token, "POST", "/agent/chart"+query, contentType, string(body))
	}
	if r := post(tok, "image/png", "?caption=Monthly+revenue", png); r.status != 204 {
		t.Fatalf("chart: %d %s", r.status, r.body)
	}
	if len(e.hooks.charts) != 1 || !bytes.Equal(e.hooks.charts[0], png) || e.hooks.captions[0] != "Monthly revenue" ||
		e.hooks.sessions[0] != "session-"+agentAnalyst {
		t.Fatalf("hook got %+v", e.hooks)
	}
	for name, c := range map[string]struct {
		status int
		r      result
	}{
		"not png type":   {415, post(tok, "application/json", "", png)},
		"no type":        {415, post(tok, "", "", png)},
		"not png bytes":  {400, post(tok, "image/png", "", []byte("GIF89a......"))},
		"long caption":   {400, post(tok, "image/png", "?caption="+strings.Repeat("x", 1025), png)},
		"too large":      {413, post(tok, "image/png", "", append(png, make([]byte, 5<<20)...))},
		"no token":       {401, post("", "image/png", "", png)},
		"revoked/forged": {401, post(auth.AgentTokenPrefix+"x", "image/png", "", png)},
	} {
		if c.r.status != c.status {
			t.Fatalf("%s: %d %s", name, c.r.status, c.r.body)
		}
	}
	if r := bearerReq(t, e.public, tok, "POST", "/agent/chart", "image/png", string(png)); r.status != 404 && r.status != 401 {
		t.Fatalf("chart on the public listener: %d", r.status)
	}
	e.hooks.err = errors.New("chat down")
	if r := post(tok, "image/png", "", png); r.status != 502 {
		t.Fatalf("hook failure: %d %s", r.status, r.body)
	}
	if len(e.hooks.charts) != 1 {
		t.Fatalf("refused charts reached the hook: %d", len(e.hooks.charts))
	}
}

// Through MCP on the internal listener, curral_save_doc proposes too: the
// 202 reaches the model as a result saying nothing was saved.
func TestAgentMCPSaveDocProposes(t *testing.T) {
	e := newAgentEnv(t)
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "curral_save_doc", "arguments": map[string]any{"doc": json.RawMessage(sampleDoc)}}})
	r := bearerReq(t, e.internal, e.token(agentPoet), "POST", "/mcp", "application/json", string(b))
	if r.status != 200 || strings.Contains(r.body, `"isError":true`) || !strings.Contains(r.body, "pending_approval") {
		t.Fatalf("mcp save: %d %s", r.status, r.body)
	}
	if e.hooks.count() != 1 || e.s.Docs.Len() != 0 {
		t.Fatalf("proposals %d, documents %d", e.hooks.count(), e.s.Docs.Len())
	}
}

// ApplyDoc marks with agentapi.Final what no approver could get past, and
// returns a plain error for what another approver or a retry could.
func TestApplyDocFinalErrors(t *testing.T) {
	e := newAgentEnv(t)
	ctx := context.Background()
	poet := agentapi.Session{ID: "s-poet", Subject: agentPoet, Channel: agentapi.ChannelSlack}
	stored, _, err := e.s.Docs.Create(docs.Doc{Header: docs.Header{Title: "Customers"},
		Context: docs.Context{Tables: []string{"sales.main.orders"}, Body: "One row per order."}}, "poet", nil)
	if err != nil {
		t.Fatal(err)
	}
	current, _ := json.Marshal(stored)
	other, _ := json.Marshal(docs.Doc{ID: stored.ID, Header: docs.Header{Title: "Something else"}})
	create := agentapi.DocProposal{Action: "create", Body: json.RawMessage(sampleDoc)}

	final := map[string]agentapi.DocProposal{
		"unknown action":  {Action: "rename", ID: stored.ID},
		"invalid id":      {Action: "delete", ID: "NOPE", Current: current},
		"invalid current": {Action: "delete", ID: stored.ID, Current: json.RawMessage(`[1]`)},
		"gone":            {Action: "delete", ID: "0123456789abcdef", Current: current},
		"changed":         {Action: "delete", ID: stored.ID, Current: other},
		"invalid body":    {Action: "create", Body: json.RawMessage(`{"header":{}}`)},
		"unknown field":   {Action: "update", ID: stored.ID, Body: json.RawMessage(`{"nope":1}`), Current: current},
	}
	for name, p := range final {
		if _, err := e.s.ApplyDoc(ctx, poet, p); err == nil || !errors.Is(err, agentapi.ErrFinal) {
			t.Errorf("%s: %v, want a final error", name, err)
		}
	}

	open := map[string]agentapi.Session{
		"policy refuses": {ID: "s-analyst", Subject: agentAnalyst, Channel: agentapi.ChannelSlack},
		"no identity":    {ID: "s-bad", Subject: " bad", Channel: agentapi.ChannelSlack},
		"no session id":  {Subject: agentPoet, Channel: agentapi.ChannelSlack},
	}
	for name, approver := range open {
		if _, err := e.s.ApplyDoc(ctx, approver, create); err == nil || errors.Is(err, agentapi.ErrFinal) {
			t.Errorf("%s: %v, want an error that leaves the proposal open", name, err)
		}
	}
	// A docs policy that cannot be evaluated (500) is not final either.
	e.s.SetPolicy(loadRego(t, "docs_allow if to_number(input.user) > 0"))
	if _, err := e.s.ApplyDoc(ctx, poet, create); err == nil || errors.Is(err, agentapi.ErrFinal) {
		t.Errorf("policy error: %v, want an error that leaves the proposal open", err)
	}

	// Documents off on the server.
	e.s.Docs = nil
	if _, err := e.s.ApplyDoc(ctx, poet, create); err == nil || !errors.Is(err, agentapi.ErrFinal) {
		t.Errorf("documents off: %v, want a final error", err)
	}
}

// Under --docs-scope schema, a document about tables the approver cannot
// read is out of their reach only: another approver may still apply it.
func TestApplyDocScopeIsNotFinal(t *testing.T) {
	e := newAgentEnv(t, func(s *Server) { s.DocsScope = DocsScopeSchema })
	stored, _, err := e.s.Docs.Create(docs.Doc{Header: docs.Header{Title: "Pay"},
		Context: docs.Context{Tables: []string{"sales.main.salaries"}, Body: "Salaries."}}, "admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	tok := e.token(agentAdmin)
	if r := bearerReq(t, e.internal, tok, "PATCH", "/v1/docs/"+stored.ID, "application/json", `{"header":{"title":"Pay v2"}}`); r.status != 202 {
		t.Fatalf("propose: %d %s", r.status, r.body)
	}
	p := e.hooks.last()
	ctx := context.Background()
	poet := agentapi.Session{ID: "s-poet", Subject: agentPoet, Channel: agentapi.ChannelSlack}
	if _, err := e.s.ApplyDoc(ctx, poet, p); err == nil || errors.Is(err, agentapi.ErrFinal) {
		t.Fatalf("approver out of scope: %v, want an error that leaves the proposal open", err)
	}
	admin := agentapi.Session{ID: "s-admin", Subject: agentAdmin, Channel: agentapi.ChannelSlack}
	if summary, err := e.s.ApplyDoc(ctx, admin, p); err != nil || !strings.Contains(summary, "Pay v2") {
		t.Fatalf("approver in scope: %q %v", summary, err)
	}
}

// With the agent's document writes off, a write gets a clear 403 telling
// the model to stop proposing, never the 503 of a chat that could not be
// reached: whether the server's setting or the manager's says so.
func TestAgentDocsWriteOffTellsTheModel(t *testing.T) {
	e := newAgentEnv(t)
	tok := e.token(agentPoet)
	e.s.AgentDocsWrite.Store(false)
	r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc)
	if r.status != 403 || !strings.Contains(r.body, "turned off for this agent") || !strings.Contains(r.body, "Do not propose") {
		t.Fatalf("server setting off: %d %s", r.status, r.body)
	}
	// Turned back on by a reload: the same live token may propose again.
	e.s.AgentDocsWrite.Store(true)
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc); r.status != 202 {
		t.Fatalf("back on: %d %s", r.status, r.body)
	}
	// The manager applied a reload the server has not seen yet.
	e.hooks.mu.Lock()
	e.hooks.err = fmt.Errorf("agent: %w", agentapi.ErrDocsWriteOff)
	e.hooks.mu.Unlock()
	r = bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc)
	if r.status != 403 || !strings.Contains(r.body, "turned off for this agent") {
		t.Fatalf("manager setting off: %d %s", r.status, r.body)
	}
	// Through MCP the model reads the same refusal.
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "curral_save_doc", "arguments": map[string]any{"doc": json.RawMessage(sampleDoc)}}})
	if r := bearerReq(t, e.internal, tok, "POST", "/mcp", "application/json", string(b)); !strings.Contains(r.body, "turned off for this agent") {
		t.Fatalf("mcp: %d %s", r.status, r.body)
	}
}

// The policy tells a direct chat from a shared one by input.identity.direct,
// which the audit records too.
func TestAgentPolicySeesDirect(t *testing.T) {
	e := newAgentEnv(t, func(s *Server) {
		s.SetPolicy(loadRego(t, `default allow := false

allow if {
	input.actor.name == "agent"
	input.statement_type == "SELECT"
	input.resolved
	not shared_salaries
}

# Salaries are read in a direct chat only, never where others see the answer.
shared_salaries if {
	input.identity.direct == false
	"sales.main.salaries" in input.tables
}`))
	})
	direct := e.s.IssueToken(agentapi.Session{ID: "s-direct", Subject: agentAnalyst, Channel: agentapi.ChannelSlack, Direct: true})
	shared := e.s.IssueToken(agentapi.Session{ID: "s-shared", Subject: agentAnalyst, Channel: agentapi.ChannelSlack})
	q := func(tok, sql string) int {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"sql": sql})
		return bearerReq(t, e.internal, tok, "POST", "/v1/query", "", string(b)).status
	}
	if got := q(direct, "SELECT * FROM salaries"); got != 200 {
		t.Fatalf("direct chat: %d", got)
	}
	if got := q(shared, "SELECT * FROM salaries"); got != 403 {
		t.Fatalf("shared channel: %d", got)
	}
	if got := q(shared, "SELECT * FROM orders"); got != 200 {
		t.Fatalf("shared channel, other table: %d", got)
	}
	seen := map[bool]bool{}
	for _, ev := range e.events(t) {
		if ev.Event != "query" {
			continue
		}
		id, _ := ev.Identity.(map[string]any)
		d, ok := id["direct"].(bool)
		if !ok {
			t.Fatalf("audit identity without a boolean direct: %+v", ev.Identity)
		}
		seen[d] = true
	}
	if !seen[true] || !seen[false] {
		t.Fatalf("audited direct values %v", seen)
	}
}

// The audit log ties an applied write to its proposal and proposer, and
// tells apart chat accounts mapped to one subject; the chat user id stays
// out of what the policy sees.
func TestAgentAuditLinkage(t *testing.T) {
	e := newAgentEnv(t)
	proposer := agentapi.Session{ID: "s-analyst", Subject: agentAnalyst, Channel: agentapi.ChannelSlack, UserID: "U0ANALYST1"}
	approver := agentapi.Session{ID: "s-poet", Subject: agentPoet, Channel: agentapi.ChannelSlack, UserID: "U0POET0001"}
	tok := e.s.IssueToken(proposer)

	if r := bearerReq(t, e.internal, tok, "POST", "/v1/query", "", `{"sql":"SELECT * FROM orders"}`); r.status != 200 {
		t.Fatalf("query: %d %s", r.status, r.body)
	}
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc); r.status != 202 {
		t.Fatalf("propose: %d %s", r.status, r.body)
	}
	prop := e.hooks.last()
	prop.ProposalID, prop.Proposer = "proposal1", proposer // as the session manager sets them
	if _, err := e.s.ApplyDoc(context.Background(), approver, prop); err != nil {
		t.Fatal(err)
	}
	id := e.s.Docs.List(docs.Filter{})[0].ID
	if r := bearerReq(t, e.internal, tok, "DELETE", "/v1/docs/"+id, "", ""); r.status != 202 {
		t.Fatalf("propose delete: %d %s", r.status, r.body)
	}

	// Not shown to the policy, and not part of the identity.
	p := e.s.currentConfig().auth.AgentPrincipal(proposer, true)
	input := map[string]any{}
	policyIdentity(input, p)
	if _, ok := input["caller"]; ok {
		t.Fatalf("the policy sees the audit-only context: %v", input)
	}
	if ident, _ := input["identity"].(map[string]any); ident["chat_user_id"] != nil || len(ident) != 4 {
		t.Fatalf("identity = %v", ident)
	}

	caller := func(ev audit.Event) map[string]any { m, _ := ev.Caller.(map[string]any); return m }
	var query, proposed, written, deleteProposed bool
	for _, ev := range e.events(t) {
		c := caller(ev)
		switch ev.Event {
		case "query":
			query = c["chat_user_id"] == "U0ANALYST1" && len(c) == 1
		case "doc_propose_create":
			proposed = c["chat_user_id"] == "U0ANALYST1" && c["proposal_id"] == "proposal1"
		case "doc_create":
			written = ev.User == agentPoet && c["chat_user_id"] == "U0POET0001" && c["proposal_id"] == "proposal1" &&
				c["proposed_by"] == agentAnalyst && c["proposed_by_chat_user_id"] == "U0ANALYST1"
		case "doc_propose_delete":
			deleteProposed = ev.Doc == id && c["proposal_id"] == "proposal2"
		}
		if !query && ev.Event == "query" || !proposed && ev.Event == "doc_propose_create" || !written && ev.Event == "doc_create" ||
			!deleteProposed && ev.Event == "doc_propose_delete" {
			t.Errorf("audit %s: %+v (caller %v)", ev.Event, ev, c)
		}
	}
	if !query || !proposed || !written || !deleteProposed {
		t.Fatalf("missing events: query %v, proposed %v, written %v, delete proposed %v", query, proposed, written, deleteProposed)
	}
}

// The session manager's refusals reach the model as 4xx with their text:
// a proposal too large to review, too many waiting.
func TestAgentProposalRefusalsAreForTheModel(t *testing.T) {
	e := newAgentEnv(t)
	tok := e.token(agentAnalyst)
	for err, want := range map[error]int{
		agentapi.ErrProposalTooLarge:                            http.StatusRequestEntityTooLarge,
		agentapi.ErrTooManyProposals:                            http.StatusTooManyRequests,
		fmt.Errorf("wrapped: %w", agentapi.ErrProposalTooLarge): http.StatusRequestEntityTooLarge,
	} {
		e.hooks.err = err
		r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc)
		if r.status != want || !strings.Contains(r.body, strings.TrimPrefix(err.Error(), "wrapped: ")) {
			t.Errorf("%v: %d %s", err, r.status, r.body)
		}
	}
	e.hooks.err = nil
	for _, ev := range e.events(t) {
		if ev.Event == "doc_propose_create" && (ev.Decision != "deny" || ev.DecidedBy != "agent") {
			t.Errorf("refusal audit %+v", ev)
		}
	}
}

// CanApplyDoc asks the docs policy as the write would, writes nothing, and
// is audited once per check as doc_check_<action>; RejectDoc records the
// rejection, attributed to the person and tied to the proposal.
func TestCanApplyDocAndRejectDoc(t *testing.T) {
	e := newAgentEnv(t)
	ctx := context.Background()
	proposer := agentapi.Session{ID: "s-analyst", Subject: agentAnalyst, Channel: agentapi.ChannelSlack, UserID: "U0ANALYST1"}
	poet := agentapi.Session{ID: "s-poet", Subject: agentPoet, Channel: agentapi.ChannelSlack, UserID: "U0POET0001"}
	tok := e.s.IssueToken(proposer)
	if r := bearerReq(t, e.internal, tok, "POST", "/v1/docs", "application/json", sampleDoc); r.status != 202 {
		t.Fatalf("propose: %d %s", r.status, r.body)
	}
	create := e.hooks.last()
	create.ProposalID, create.Proposer = "proposal1", proposer

	// The poet may write documents; the analyst who proposed it may not.
	if ok, err := e.s.CanApplyDoc(ctx, poet, create); !ok || err != nil {
		t.Fatalf("poet: %v %v", ok, err)
	}
	if ok, err := e.s.CanApplyDoc(ctx, proposer, create); ok || err != nil {
		t.Fatalf("analyst: %v %v", ok, err)
	}
	if e.s.Docs.Len() != 0 {
		t.Fatal("a check wrote the document")
	}

	// An update and a delete checked: the stored document stays as it was.
	stored, _, err := e.s.Docs.Create(docs.Doc{Header: docs.Header{Title: "Customers"},
		Context: docs.Context{Tables: []string{"sales.main.orders"}, Body: "One row per order."}}, "poet", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, tagBefore, _ := e.s.Docs.Get(stored.ID)
	current, _ := json.Marshal(stored)
	update := agentapi.DocProposal{Action: "update", ID: stored.ID, Current: current,
		Body: json.RawMessage(`{"header":{"title":"Customers v2"},"context":{"body":"changed"}}`), ProposalID: "proposal2", Proposer: proposer}
	del := agentapi.DocProposal{Action: "delete", ID: stored.ID, Current: current, ProposalID: "proposal3", Proposer: proposer}
	for _, p := range []agentapi.DocProposal{update, del} {
		if ok, err := e.s.CanApplyDoc(ctx, poet, p); !ok || err != nil {
			t.Fatalf("poet %s: %v %v", p.Action, ok, err)
		}
	}
	if got, tag, err := e.s.Docs.Get(stored.ID); err != nil || tag != tagBefore || got.Header.Title != "Customers" {
		t.Fatalf("a check changed the document: %+v %v", got.Header, err)
	}

	// What no one could get past is final, as for ApplyDoc.
	other, _ := json.Marshal(docs.Doc{ID: stored.ID, Header: docs.Header{Title: "Something else"}})
	if _, err := e.s.CanApplyDoc(ctx, poet, agentapi.DocProposal{Action: "delete", ID: stored.ID, Current: other}); !errors.Is(err, agentapi.ErrFinal) {
		t.Fatalf("changed document: %v", err)
	}

	// The proposer rejects one, the poet (allowed by the policy) another.
	if err := e.s.RejectDoc(ctx, proposer, create); err != nil {
		t.Fatal(err)
	}
	if err := e.s.RejectDoc(ctx, poet, update); err != nil {
		t.Fatal(err)
	}

	// A docs policy that cannot be evaluated cannot decide: a plain error.
	e.s.SetPolicy(loadRego(t, "docs_allow if to_number(input.user) > 0"))
	if ok, err := e.s.CanApplyDoc(ctx, poet, create); ok || err == nil || errors.Is(err, agentapi.ErrFinal) {
		t.Fatalf("policy error: %v %v", ok, err)
	}

	caller := func(ev audit.Event) map[string]any { m, _ := ev.Caller.(map[string]any); return m }
	checks := map[string]int{}
	var rejects []audit.Event
	for _, ev := range e.events(t) {
		c := caller(ev)
		switch ev.Event {
		case "doc_create", "doc_update", "doc_delete":
			t.Errorf("a check or rejection was audited as a write: %+v", ev)
		case "doc_check_create", "doc_check_update", "doc_check_delete":
			checks[ev.Event+" "+ev.User+" "+ev.Decision]++
			if ev.Actor != "agent" || c["proposed_by"] != agentAnalyst || c["proposal_id"] == nil {
				t.Errorf("check event %+v (caller %v)", ev, c)
			}
		case "doc_reject_create", "doc_reject_update":
			rejects = append(rejects, ev)
		}
	}
	for _, want := range []string{
		"doc_check_create " + agentPoet + " allow", "doc_check_create " + agentAnalyst + " deny",
		"doc_check_update " + agentPoet + " allow", "doc_check_delete " + agentPoet + " allow",
		"doc_check_create " + agentPoet + " error",
	} {
		if checks[want] != 1 {
			t.Errorf("%q audited %d times; all: %v", want, checks[want], checks)
		}
	}
	if len(rejects) != 2 {
		t.Fatalf("rejections audited: %+v", rejects)
	}
	r0, r1 := rejects[0], rejects[1]
	if r0.Event != "doc_reject_create" || r0.User != agentAnalyst || r0.Decision != "reject" || r0.DecidedBy != "proposer" ||
		caller(r0)["proposal_id"] != "proposal1" || caller(r0)["chat_user_id"] != "U0ANALYST1" || r0.Actor != "agent" {
		t.Errorf("proposer's rejection %+v (caller %v)", r0, caller(r0))
	}
	if r1.Event != "doc_reject_update" || r1.User != agentPoet || r1.DecidedBy != "policy" || r1.Doc != stored.ID ||
		caller(r1)["proposal_id"] != "proposal2" || caller(r1)["chat_user_id"] != "U0POET0001" || caller(r1)["proposed_by_chat_user_id"] != "U0ANALYST1" {
		t.Errorf("curator's rejection %+v (caller %v)", r1, caller(r1))
	}
}

// Under --docs-scope schema, a person who cannot read the document's tables
// cannot reject it either (not found to them): false, no error.
func TestCanApplyDocScope(t *testing.T) {
	e := newAgentEnv(t, func(s *Server) { s.DocsScope = DocsScopeSchema })
	stored, _, err := e.s.Docs.Create(docs.Doc{Header: docs.Header{Title: "Pay"},
		Context: docs.Context{Tables: []string{"sales.main.salaries"}, Body: "Salaries."}}, "admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	current, _ := json.Marshal(stored)
	p := agentapi.DocProposal{Action: "delete", ID: stored.ID, Current: current}
	poet := agentapi.Session{ID: "s-poet", Subject: agentPoet, Channel: agentapi.ChannelSlack}
	if ok, err := e.s.CanApplyDoc(context.Background(), poet, p); ok || err != nil {
		t.Fatalf("out of scope: %v %v", ok, err)
	}
	admin := agentapi.Session{ID: "s-admin", Subject: agentAdmin, Channel: agentapi.ChannelSlack}
	if ok, err := e.s.CanApplyDoc(context.Background(), admin, p); !ok || err != nil {
		t.Fatalf("in scope: %v %v", ok, err)
	}
	if e.s.Docs.Len() != 1 {
		t.Fatal("a check deleted the document")
	}
}

func TestAgentProposalIgnoresSubmittedAuthorNamespace(t *testing.T) {
	e := newAgentEnv(t)
	namespace := docs.AuthorNamespace{Method: "jwt", Issuer: "https://owner.example"}
	d, _, err := e.s.Docs.CreateAs(docs.Doc{
		Header: docs.Header{Title: "Stored"}, Context: docs.Context{Body: "Original"},
	}, "poet", namespace, nil)
	if err != nil {
		t.Fatal(err)
	}
	token := e.token(agentAnalyst)
	spoof := `"author_namespace":{"auth_method":"jwt","issuer":"https://untrusted.example"}`
	body := strings.Replace(sampleDoc, `"header": {`, `"header": {`+spoof+",", 1)
	for _, req := range []struct{ method, path, body string }{
		{"POST", "/v1/docs", body},
		{"PUT", "/v1/docs/" + d.ID, body},
		{"PATCH", "/v1/docs/" + d.ID, `{"header":{"title":"Revised",` + spoof + `}}`},
	} {
		r := bearerReq(t, e.internal, token, req.method, req.path, "application/json", req.body)
		if r.status != http.StatusAccepted {
			t.Fatalf("%s: %d %s", req.method, r.status, r.body)
		}
		prop := e.hooks.last()
		if strings.Contains(string(prop.Body), "author_namespace") || strings.Contains(string(prop.Current), "https://untrusted.example") {
			t.Fatalf("%s proposal carries client authorship: %+v", req.method, prop)
		}
	}
	stored, _, err := e.s.Docs.Get(d.ID)
	if err != nil || stored.Header.AuthorNamespace != namespace {
		t.Fatalf("stored namespace: %+v, %v", stored.Header.AuthorNamespace, err)
	}
}

func TestAgentProtectedProposalDiagnostic(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	e := newAgentEnv(t, func(s *Server) {
		s.DocsValidateSQL = DocsSQLStrict
		s.Log = slog.New(slog.NewJSONHandler(logFile, nil))
		installIsolatedOrders(t, s)
	})
	path := filepath.Join(t.TempDir(), "policy.rego")
	rule := "package curral\nallow := true\ndocs_allow := true\nrow_filters := {\"sales.main.orders\": \"id = fixture_parameter_marker()\"}"
	if err := os.WriteFile(path, []byte(rule), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{
		Allow: "data.curral.allow", Docs: "data.curral.docs_allow", Filters: "data.curral.row_filters",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.SetPolicy(pol)
	body := `{"header":{"title":"Example"},"context":{"body":"An example.","sqls":[{"sql":"SELECT id FROM orders"}]}}`
	got := bearerReq(t, e.internal, e.token(agentAnalyst), "POST", "/v1/docs", "application/json", body)
	if got.status != 400 || got.header.Get("X-Request-Id") == "" || !strings.Contains(got.body, "protected query failed") ||
		strings.Contains(fmt.Sprint(got.body, got.header, got.trailer), diagnosticMarker) || e.hooks.count() != 0 {
		t.Fatalf("proposal: %+v, count %d", got, e.hooks.count())
	}
	for _, ev := range e.events(t) {
		if strings.Contains(ev.Error, diagnosticMarker) || ev.Status == 400 && ev.Error != "stage" {
			t.Fatalf("agent audit: %+v", ev)
		}
	}
	data, err := os.ReadFile(logPath)
	if err != nil || strings.Contains(string(data), diagnosticMarker) {
		t.Fatal("agent operational diagnostic leaked", err)
	}
}
