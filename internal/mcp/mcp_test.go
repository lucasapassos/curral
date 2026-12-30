package mcp_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/mcp"
	"github.com/lucasapassos/curral/internal/metrics"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/server"
)

type testEnv struct {
	srv     *server.Server
	handler http.Handler
	docID   string
}

func newTestEnv(t *testing.T, withDocs bool) *testEnv {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CURRAL_DATA", dir)
	for file, stmts := range map[string][]string{
		"sales.duckdb": {
			"CREATE TABLE orders(id INT, amount DECIMAL(10,2))",
			"INSERT INTO orders VALUES (1, 10.50), (2, 20.00), (3, 30.00)",
			"CREATE TABLE salaries(name VARCHAR, value INT)",
			"INSERT INTO salaries VALUES ('alice', 100)",
		},
		"logs.duckdb": {
			"CREATE TABLE events(id INT)",
		},
	} {
		db, err := sql.Open("duckdb", filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range stmts {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		db.Close()
	}

	cat, err := config.LoadCatalog("../../examples/catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsers("../../examples/users.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pol, err := policy.Load(ctx, "data.curral.allow", []string{"../../examples/policy.rego", "../../examples/roles.json"})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	eng, err := engine.Open(ctx, cat, engine.Options{MaxConcurrency: 4, QueueTimeout: time.Second}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	s := &server.Server{
		Engine:  eng,
		Log:     log,
		MaxBody: 1 << 20,
		Version: "test-1.0",
	}
	s.SetAuth(auth.New(users, time.Minute))
	s.SetPolicy(pol)
	s.Metrics = metrics.New(metrics.Sources{
		Load:        eng.Load,
		PolicySHA:   func() string { return s.Policy().SHA256 },
		BuildLabels: map[string]string{"version": "test-1.0"},
	})

	var docID string
	if withDocs {
		store, err := docs.Open(filepath.Join(dir, "docs"))
		if err != nil {
			t.Fatal(err)
		}
		d, _, err := store.Create(docs.Doc{
			Header: docs.Header{
				Title:       "Orders Revenue Guide",
				Description: "How to calculate gross revenue from sales.main.orders.",
			},
			Context: docs.Context{
				Tables: []string{"sales.main.orders"},
				Body:   "Sum the amount column from sales.main.orders.",
			},
		}, "admin", nil)
		if err != nil {
			t.Fatal(err)
		}
		docID = d.ID
		s.Docs = store
	}

	h := mcp.NewHandler(s.Handler(), mcp.Options{
		Version:     "test-1.0",
		DocsEnabled: withDocs,
	})
	return &testEnv{srv: s, handler: h, docID: docID}
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type toolCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func postMCP(t *testing.T, h http.Handler, user string, headers map[string]string, body string) (*httptest.ResponseRecorder, rpcEnvelope) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.SetBasicAuth(user, user+"-pw")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var env rpcEnvelope
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
	}
	return rec, env
}

func decodeToolResult(t *testing.T, env rpcEnvelope) toolCallResult {
	t.Helper()
	if env.Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %+v", env.Error)
	}
	var res toolCallResult
	if err := json.Unmarshal(env.Result, &res); err != nil {
		t.Fatalf("decode tool result: %v (raw=%s)", err, env.Result)
	}
	if len(res.Content) == 0 {
		t.Fatalf("expected non-empty content in tool result")
	}
	return res
}

func TestMCPProtocolLifecycleAndTools(t *testing.T) {
	env := newTestEnv(t, true)

	// Method not allowed on GET.
	getRec := httptest.NewRecorder()
	env.handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status=%d want 405", getRec.Code)
	}

	// initialize
	rec, resp := postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if rec.Code != http.StatusOK || resp.Error != nil {
		t.Fatalf("initialize failed: code=%d err=%+v body=%s", rec.Code, resp.Error, rec.Body.String())
	}
	var initRes struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(resp.Result, &initRes); err != nil {
		t.Fatal(err)
	}
	if initRes.ProtocolVersion != mcp.ProtocolVersion || initRes.ServerInfo.Name != "curral" || initRes.ServerInfo.Version != "test-1.0" {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}
	if _, ok := initRes.Capabilities["tools"]; !ok {
		t.Fatalf("missing tools capability: %+v", initRes.Capabilities)
	}

	// notifications/initialized -> 202 Accepted, empty body.
	rec, _ = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notifications/initialized: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// ping
	rec, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if rec.Code != http.StatusOK || resp.Error != nil || string(resp.Result) != "{}" {
		t.Fatalf("ping: code=%d result=%s err=%+v", rec.Code, resp.Result, resp.Error)
	}

	// tools/list (with docs enabled -> 8 tools).
	rec, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if rec.Code != http.StatusOK || resp.Error != nil {
		t.Fatalf("tools/list: code=%d err=%+v", rec.Code, resp.Error)
	}
	var listRes struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tools) != 8 {
		t.Fatalf("expected 8 tools with docs enabled, got %d: %+v", len(listRes.Tools), listRes.Tools)
	}

	// curral_capabilities
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"curral_capabilities","arguments":{}}}`)
	res := decodeToolResult(t, resp)
	if res.IsError || !strings.Contains(res.Content[0].Text, `"subject":"analyst"`) {
		t.Fatalf("curral_capabilities: %+v", res)
	}

	// curral_schema
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"curral_schema","arguments":{"database":"sales"}}}`)
	res = decodeToolResult(t, resp)
	if res.IsError || !strings.Contains(res.Content[0].Text, `"orders"`) || strings.Contains(res.Content[0].Text, `"salaries"`) {
		t.Fatalf("curral_schema: %+v", res)
	}

	// curral_dry_run (allowed)
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"curral_dry_run","arguments":{"sql":"SELECT id, amount FROM orders"}}}`)
	res = decodeToolResult(t, resp)
	if res.IsError || !strings.Contains(res.Content[0].Text, `"decision":"allow"`) {
		t.Fatalf("curral_dry_run: %+v", res)
	}

	// curral_query (parameterized)
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT id, amount FROM orders WHERE id = $1","params":[2]}}}`)
	res = decodeToolResult(t, resp)
	if res.IsError || !strings.Contains(res.Content[0].Text, `"id":2`) || !strings.Contains(res.Content[0].Text, `"row_count":1`) {
		t.Fatalf("curral_query: %+v", res)
	}

	// curral_query truncated by max_rows -> includes warning prefix!
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT id FROM orders ORDER BY id","max_rows":1}}}`)
	res = decodeToolResult(t, resp)
	if !strings.Contains(res.Content[0].Text, "WARNING:") || !strings.Contains(res.Content[0].Text, "row limit reached") {
		t.Fatalf("expected truncation warning in curral_query, got: %+v", res)
	}

	// curral_query policy denial (403 -> isError: true)
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT * FROM salaries"}}}`)
	res = decodeToolResult(t, resp)
	if !res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 403") {
		t.Fatalf("expected HTTP 403 isError tool result, got: %+v", res)
	}

	// curral_search_docs
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"curral_search_docs","arguments":{"q":"gross revenue orders"}}}`)
	res = decodeToolResult(t, resp)
	if res.IsError || !strings.Contains(res.Content[0].Text, env.docID) {
		t.Fatalf("curral_search_docs: %+v", res)
	}

	// curral_get_doc
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"curral_get_doc","arguments":{"id":"`+env.docID+`"}}}`)
	res = decodeToolResult(t, resp)
	if res.IsError || !strings.Contains(res.Content[0].Text, "Orders Revenue Guide") {
		t.Fatalf("curral_get_doc: %+v", res)
	}

	// curral_get_doc path traversal rejection
	for _, badID := range []string{"../etc/passwd", "abc", "UPPERCASE123", "id/with/slash", "validid123?foo=bar"} {
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      12,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "curral_get_doc",
				"arguments": map[string]any{"id": badID},
			},
		})
		_, resp = postMCP(t, env.handler, "analyst", nil, string(b))
		res = decodeToolResult(t, resp)
		if !res.IsError || !strings.Contains(res.Content[0].Text, "invalid document id") {
			t.Fatalf("badID %q should be rejected, got: %+v", badID, res)
		}
	}
}

func TestMCPDocsDisabledHidesDocTools(t *testing.T) {
	env := newTestEnv(t, false)
	_, resp := postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.Error != nil {
		t.Fatalf("tools/list error: %+v", resp.Error)
	}
	var listRes struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tools) != 4 {
		t.Fatalf("expected 4 tools with docs disabled, got %d: %+v", len(listRes.Tools), listRes.Tools)
	}
	_, resp = postMCP(t, env.handler, "analyst", nil, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"curral_search_docs","arguments":{"q":"orders"}}}`)
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("expected -32602 for disabled docs tool, got resp=%+v", resp)
	}
}

func TestMCPDelegatedExecution(t *testing.T) {
	env := newTestEnv(t, false)
	key, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	subject := "portal:user:42"
	env.srv.SetAuth(auth.New(&config.Users{
		APIKeys: []config.APIKey{{
			Name:       "portal",
			KeyHash:    hash,
			Roles:      []string{"admin"},
			Delegation: true,
		}},
		Identities: []config.Identity{{
			Match: subject,
			Roles: []string{"analyst"},
		}},
	}, time.Minute))

	ctxJSON, _ := json.Marshal(map[string]any{"subject": subject, "kind": "user"})
	execCtx := base64.RawURLEncoding.EncodeToString(ctxJSON)

	headers := map[string]string{
		"Authorization":              "Bearer " + key,
		"X-Curral-Execution-Context": execCtx,
	}

	// Allowed query propagates X-Curral-Effective-Subject on outer HTTP response.
	rec, resp := postMCP(t, env.handler, "", headers, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT id FROM orders ORDER BY id"}}}`)
	res := decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("delegated query failed: %+v", res)
	}
	if got := rec.Header().Get("X-Curral-Effective-Subject"); got != subject {
		t.Fatalf("X-Curral-Effective-Subject=%q want %q", got, subject)
	}

	// Denied table for delegated analyst (even though API key has admin role).
	_, resp = postMCP(t, env.handler, "", headers, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT * FROM salaries"}}}`)
	res = decodeToolResult(t, resp)
	if !res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 403") {
		t.Fatalf("delegated query on salaries must be denied, got: %+v", res)
	}
}

func TestRunStdioRefusesRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect reached the destination")
	}))
	defer target.Close()
	const message = "HTTP 307: server URL redirects"
	for _, tc := range []struct {
		name, request, redirectPath string
	}{
		{"tool call", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"curral_schema"}}`, "/v1/schema"},
		{"discovery", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "/v1/capabilities"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.redirectPath {
					w.Header().Set("Location", target.URL)
					w.WriteHeader(http.StatusTemporaryRedirect)
					io.WriteString(w, "redirect response body")
					return
				}
				io.WriteString(w, "{}")
			}))
			defer source.Close()
			var out bytes.Buffer
			err := mcp.RunStdio(context.Background(), strings.NewReader(tc.request), &out, mcp.ClientConfig{
				URL: source.URL, Token: "test-token", Insecure: true, Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			var resp rpcEnvelope
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "redirect response body") {
				t.Fatalf("unexpected redirect body in %s", &out)
			}
			if tc.redirectPath == "/v1/capabilities" {
				if resp.Error == nil || !strings.Contains(resp.Error.Message, message) || len(resp.Result) != 0 {
					t.Fatalf("expected a redirect request error, got %s", &out)
				}
				return
			}
			var result toolCallResult
			if err := json.Unmarshal(resp.Result, &result); err != nil {
				t.Fatal(err)
			}
			if !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, message) {
				t.Fatalf("expected a redirect tool error, got %s", &out)
			}
		})
	}
}

func TestRunStdioEndToEnd(t *testing.T) {
	env := newTestEnv(t, true)
	ts := httptest.NewServer(env.srv.Handler())
	defer ts.Close()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT id FROM orders WHERE id = $1","params":[1]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"curral_get_doc","arguments":{"id":"` + env.docID + `"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT * FROM salaries"}}}`,
		``,
	}, "\n")

	var out bytes.Buffer
	err := mcp.RunStdio(context.Background(), strings.NewReader(input), &out, mcp.ClientConfig{
		URL:      ts.URL,
		User:     "analyst",
		Password: "analyst-pw",
		Timeout:  5 * time.Second,
		Version:  "stdio-test",
	})
	if err != nil {
		t.Fatalf("RunStdio error: %v", err)
	}

	// Credentials must never leak to stdout.
	if strings.Contains(out.String(), "analyst-pw") {
		t.Fatalf("password leaked to stdio output")
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 6 responses (notifications/initialized produces no output).
	if len(lines) != 6 {
		t.Fatalf("expected 6 response lines, got %d:\n%s", len(lines), out.String())
	}

	// Check initialize response.
	var r1 rpcEnvelope
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil || r1.Error != nil || !strings.Contains(string(r1.Result), `"version":"stdio-test"`) {
		t.Fatalf("line 0 (initialize): %s", lines[0])
	}

	// Check ping response.
	var r2 rpcEnvelope
	if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil || string(r2.Result) != "{}" {
		t.Fatalf("line 1 (ping): %s", lines[1])
	}

	// Check tools/list auto-detected docs.enabled=true -> 8 tools.
	var r3 rpcEnvelope
	if err := json.Unmarshal([]byte(lines[2]), &r3); err != nil {
		t.Fatalf("line 2: %v", err)
	}
	var listRes struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	_ = json.Unmarshal(r3.Result, &listRes)
	if len(listRes.Tools) != 8 {
		t.Fatalf("expected 8 tools via stdio capability probe, got %d: %s", len(listRes.Tools), lines[2])
	}

	// Check curral_query result.
	var r4 rpcEnvelope
	_ = json.Unmarshal([]byte(lines[3]), &r4)
	qRes := decodeToolResult(t, r4)
	if qRes.IsError || !strings.Contains(qRes.Content[0].Text, `"id":1`) {
		t.Fatalf("line 3 (curral_query): %+v", qRes)
	}

	// Check curral_get_doc result.
	var r5 rpcEnvelope
	_ = json.Unmarshal([]byte(lines[4]), &r5)
	dRes := decodeToolResult(t, r5)
	if dRes.IsError || !strings.Contains(dRes.Content[0].Text, "Orders Revenue Guide") {
		t.Fatalf("line 4 (curral_get_doc): %+v", dRes)
	}

	// Check 403 policy denial via stdio.
	var r6 rpcEnvelope
	_ = json.Unmarshal([]byte(lines[5]), &r6)
	denyRes := decodeToolResult(t, r6)
	if !denyRes.IsError || !strings.Contains(denyRes.Content[0].Text, "HTTP 403") {
		t.Fatalf("line 5 (403 denial): %+v", denyRes)
	}
}

func TestRunStdioDocsDisabled(t *testing.T) {
	env := newTestEnv(t, false)
	ts := httptest.NewServer(env.srv.Handler())
	defer ts.Close()

	input := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	var out bytes.Buffer
	if err := mcp.RunStdio(context.Background(), strings.NewReader(input), &out, mcp.ClientConfig{
		URL:      ts.URL,
		User:     "analyst",
		Password: "analyst-pw",
	}); err != nil {
		t.Fatalf("RunStdio: %v", err)
	}
	var r rpcEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil {
		t.Fatal(err)
	}
	var listRes struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	_ = json.Unmarshal(r.Result, &listRes)
	if len(listRes.Tools) != 4 {
		t.Fatalf("expected 4 tools when remote docs disabled, got %d: %s", len(listRes.Tools), out.String())
	}

	// Ensure EOF on empty reader returns nil cleanly.
	if err := mcp.RunStdio(context.Background(), io.LimitReader(strings.NewReader(""), 0), io.Discard, mcp.ClientConfig{URL: ts.URL}); err != nil {
		t.Fatalf("empty stdio returned error: %v", err)
	}
}

// curral_save_doc and curral_delete_doc map to POST, PUT and DELETE
// /v1/docs, so the docs policy decides exactly as over HTTP; if_match is
// forwarded as If-Match, in process and through the stdio bridge.
func TestMCPDocWriteTools(t *testing.T) {
	env := newTestEnv(t, true)
	pol, err := policy.LoadQueries(context.Background(), []string{"../../examples/policy.rego", "../../examples/roles.json"},
		policy.Queries{Allow: "data.curral.allow", Docs: "data.curral.docs_allow"})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.SetPolicy(pol)
	call := func(user, tool string, args map[string]any) toolCallResult {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args}})
		_, resp := postMCP(t, env.handler, user, nil, string(b))
		return decodeToolResult(t, resp)
	}
	doc := map[string]any{
		"header":  map[string]any{"title": "Monthly revenue"},
		"context": map[string]any{"tables": []string{"sales.main.orders"}, "body": "Sum amount per month."},
	}

	if res := call("analyst", "curral_save_doc", map[string]any{"doc": doc}); !res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 403") {
		t.Fatalf("analyst may not write: %+v", res)
	}
	res := call("poet", "curral_save_doc", map[string]any{"doc": doc})
	var created docs.Doc
	if res.IsError || json.Unmarshal([]byte(res.Content[0].Text), &created) != nil || created.Header.Author != "poet" {
		t.Fatalf("create: %+v", res)
	}
	doc["header"] = map[string]any{"title": "Monthly revenue (gross)"}
	if res := call("poet", "curral_save_doc", map[string]any{"id": created.ID, "doc": doc, "if_match": `"stale"`}); !res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 412") {
		t.Fatalf("stale if_match: %+v", res)
	}
	if res := call("poet", "curral_save_doc", map[string]any{"id": created.ID, "doc": doc}); res.IsError || !strings.Contains(res.Content[0].Text, "(gross)") {
		t.Fatalf("update: %+v", res)
	}
	for name, args := range map[string]map[string]any{
		"no doc":       {"id": created.ID},
		"doc a string": {"doc": "x"},
		"bad id":       {"id": "../x", "doc": doc},
		"bad if_match": {"doc": doc, "if_match": "a\nb"},
		"unknown arg":  {"doc": doc, "other": 1},
	} {
		if res := call("poet", "curral_save_doc", args); !res.IsError {
			t.Fatalf("%s accepted: %+v", name, res)
		}
	}
	if res := call("analyst", "curral_delete_doc", map[string]any{"id": created.ID}); !res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 403") {
		t.Fatalf("analyst may not delete: %+v", res)
	}

	// Through the stdio bridge: a stale If-Match is refused, then the
	// document is deleted.
	ts := httptest.NewServer(env.srv.Handler())
	defer ts.Close()
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"curral_delete_doc","arguments":{"id":"` + created.ID + `","if_match":"\"stale\""}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"curral_delete_doc","arguments":{"id":"` + created.ID + `"}}}` + "\n"
	var out bytes.Buffer
	if err := mcp.RunStdio(context.Background(), strings.NewReader(input), &out, mcp.ClientConfig{URL: ts.URL, User: "poet", Password: "poet-pw"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdio output: %s", out.String())
	}
	var r1, r2 rpcEnvelope
	json.Unmarshal([]byte(lines[0]), &r1)
	json.Unmarshal([]byte(lines[1]), &r2)
	if res := decodeToolResult(t, r1); !res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 412") {
		t.Fatalf("stdio stale delete: %+v", res)
	}
	if res := decodeToolResult(t, r2); res.IsError || !strings.Contains(res.Content[0].Text, "HTTP 204") {
		t.Fatalf("stdio delete: %+v", res)
	}
	if _, _, err := env.srv.Docs.Get(created.ID); err == nil {
		t.Fatal("document not deleted")
	}
}

func TestMCPResponseLimit(t *testing.T) {
	env := newTestEnv(t, false)
	h := mcp.NewHandler(env.srv.Handler(), mcp.Options{
		Version:      "test-1.0",
		DocsEnabled:  false,
		MaxRespBytes: 256,
	})
	_, resp := postMCP(t, h, "analyst", nil, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT range AS id, 'payload-padding-value' AS s FROM range(50)"}}}`)
	res := decodeToolResult(t, resp)
	if !res.IsError || !strings.Contains(res.Content[0].Text, "response exceeds 256-byte MCP limit") {
		t.Fatalf("expected response size error, got: %+v", res)
	}
}

func TestRunStdioDelegation(t *testing.T) {
	env := newTestEnv(t, true)
	key, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	subject := "portal:user:42"
	env.srv.SetAuth(auth.New(&config.Users{
		APIKeys: []config.APIKey{{
			Name:       "portal",
			KeyHash:    hash,
			Roles:      []string{"admin"},
			Delegation: true,
		}},
		Identities: []config.Identity{{
			Match: subject,
			Roles: []string{"analyst"},
		}},
	}, time.Minute))
	ts := httptest.NewServer(env.srv.Handler())
	defer ts.Close()

	// Reject mutually exclusive contexts.
	if err := mcp.RunStdio(context.Background(), strings.NewReader(""), io.Discard, mcp.ClientConfig{
		URL:              ts.URL,
		Token:            key,
		ExecutionContext: "a",
		CallerContext:    "b",
	}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutual exclusion error, got: %v", err)
	}

	ctxJSON, _ := json.Marshal(map[string]any{"subject": subject, "kind": "user"})
	execCtx := base64.RawURLEncoding.EncodeToString(ctxJSON)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT id FROM orders ORDER BY id"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT * FROM salaries"}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := mcp.RunStdio(context.Background(), strings.NewReader(input), &out, mcp.ClientConfig{
		URL:              ts.URL,
		Token:            key,
		ExecutionContext: execCtx,
	}); err != nil {
		t.Fatalf("RunStdio delegation: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(lines), out.String())
	}
	var rList, rOK, rDeny rpcEnvelope
	_ = json.Unmarshal([]byte(lines[0]), &rList)
	_ = json.Unmarshal([]byte(lines[1]), &rOK)
	_ = json.Unmarshal([]byte(lines[2]), &rDeny)
	var listRes struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	_ = json.Unmarshal(rList.Result, &listRes)
	if len(listRes.Tools) != 8 {
		t.Fatalf("expected 8 tools (capabilities check must not carry execution context), got %d", len(listRes.Tools))
	}
	if okRes := decodeToolResult(t, rOK); okRes.IsError {
		t.Fatalf("delegated orders query failed: %+v", okRes)
	}
	if denyRes := decodeToolResult(t, rDeny); !denyRes.IsError || !strings.Contains(denyRes.Content[0].Text, "HTTP 403") {
		t.Fatalf("delegated salaries query must be denied: %+v", denyRes)
	}
}
