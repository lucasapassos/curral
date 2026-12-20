//go:build !agent

package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/docs"
)

// forgedAgentToken has the shape of a built-in agent session token
// ("curral-agent." and 256 random bits): what a build with the agent tag
// would issue.
const forgedAgentToken = "curral-agent.q8Zx3oR1m2VbYc4Nt5Ld6Ke7Jf8Hg9Ps0Ua1Wi2Xo3E"

// Without the agent build tag an agent token is just a bearer token that is
// neither an API key nor a valid JWT: refused with 401 on every route of the
// public listener (the REST API, the documents, POST /mcp), and audited as a
// failed JWT, not as an agent session. The agent's own route does not
// exist.
func TestAgentTokenWithoutAgentBuild(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	ts, aw := newServerWithAudit(t, auditPath, func(s *Server) {
		s.MCPEnabled = true
		store, err := docs.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s.Docs = store
	})
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	doc := `{"header":{"title":"Orders"},"context":{"tables":["sales.main.orders"]}}`
	for _, c := range []struct{ method, path, contentType, body string }{
		{"POST", "/v1/query", "application/json", `{"sql":"SELECT 1"}`},
		{"GET", "/v1/schema", "", ""},
		{"GET", "/v1/capabilities", "", ""},
		{"GET", "/v1/docs", "", ""},
		{"POST", "/v1/docs", "application/json", doc},
		{"POST", "/mcp", "application/json", initBody},
	} {
		req, _ := http.NewRequest(c.method, ts.URL+c.path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+forgedAgentToken)
		if c.contentType != "" {
			req.Header.Set("Content-Type", c.contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s with an agent token: %d, want 401", c.method, c.path, resp.StatusCode)
		}
	}
	// POST /agent/chart is served by the agent's internal listener only,
	// which this build does not have.
	req, _ := http.NewRequest("POST", ts.URL+"/agent/chart", strings.NewReader("\x89PNG\r\n\x1a\n"))
	req.SetBasicAuth("analyst", "analyst-pw")
	req.Header.Set("Content-Type", "image/png")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /agent/chart: %d, want 404", resp.StatusCode)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	failures := 0
	for _, ev := range readAudit(t, auditPath) {
		if ev.Event != "auth_failure" {
			continue
		}
		failures++
		if ev.AuthMethod != "jwt" || ev.Status != http.StatusUnauthorized || strings.Contains(ev.Error, "agent") {
			t.Errorf("auth failure audited as %q (%s), want a failed jwt: %+v", ev.AuthMethod, ev.Error, ev)
		}
	}
	if failures == 0 {
		t.Error("no auth_failure event audited")
	}
}
