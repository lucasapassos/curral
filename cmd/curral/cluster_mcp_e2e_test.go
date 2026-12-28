package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// MCP tools must reach the same worker policy and admission path as HTTP.
// Keep this test enabled in builds without Arrow as well.
func TestClusterMCP(t *testing.T) {
	if testing.Short() {
		t.Skip("starts local Curral processes")
	}
	f := newClusterFixture(t)
	ports := clusterPorts(t, 2)
	worker := f.start(t, "worker", "a", ports[0], f.catalog, f.filters, f.workerCert,
		"--worker-id", "a", "--gateway-name", "gateway.test", "--max-concurrency", "2")
	worker.ready(t, clusterHTTPClient(t, f.roots, &f.gatewayCert.pair), "/readyz")
	gw := f.start(t, "gateway", "edge", ports[1], f.catalog, f.filters, f.gatewayCert,
		"--worker", "a="+worker.url, "--mcp", "--agent-slots=1", "--agent-principal=api_key:capped")
	client := clusterHTTPClient(t, nil, nil)
	gw.ready(t, client, "/readyz")
	post := func(key, body string, h http.Header) clusterResponse {
		t.Helper()
		return clusterCall(t, client, gw.url, http.MethodPost, "/mcp", key, body, h)
	}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	const list = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	for _, body := range []string{initialize, list} {
		post("", body, nil).expect(t, http.StatusUnauthorized)
	}
	post(f.admin, list, http.Header{"Sec-Fetch-Site": {"cross-site"}}).expect(t, http.StatusForbidden)
	init := post(f.admin, initialize, nil)
	init.expect(t, http.StatusOK)
	if !strings.Contains(string(init.body), "protocolVersion") || init.headers.Get("Mcp-Session-Id") != "" {
		t.Fatalf("unexpected initialization: %s", init.body)
	}
	res := post(f.capped, list, nil)
	res.expect(t, http.StatusOK)
	var inventory struct {
		Result struct{ Tools []struct{ Name string } }
	}
	clusterDecode(t, res.body, &inventory)
	var names []string
	for _, tool := range inventory.Result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"curral_capabilities", "curral_dry_run", "curral_query", "curral_schema"}) {
		t.Fatalf("gateway tool list: %v", names)
	}
	call := func(key, name, args string, headers http.Header, wantErr bool) string {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
		r := post(key, body, headers)
		r.expect(t, http.StatusOK)
		var rpc struct {
			Error  json.RawMessage
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		clusterDecode(t, r.body, &rpc)
		if len(rpc.Error) != 0 || rpc.Result.IsError != wantErr || len(rpc.Result.Content) != 1 {
			t.Fatalf("%s: %s", name, r.body)
		}
		return rpc.Result.Content[0].Text
	}
	if text := call(f.capped, "curral_capabilities", "{}", nil, false); !strings.Contains(text, "delegation_required") {
		t.Fatal(text)
	}
	identity := clusterIdentity("partial")
	schema := call(f.capped, "curral_schema", `{"table":"orders"}`, identity, false)
	if !strings.Contains(schema, "orders") || strings.Contains(schema, "secret_records") {
		t.Fatal(schema)
	}
	const query = `{"sql":"SELECT id,private_value FROM orders WHERE id >= $1 ORDER BY id","params":[1]}`
	if text := call(f.capped, "curral_query", query, nil, true); !strings.Contains(text, "HTTP 403") {
		t.Fatal(text)
	}
	if text := call(f.admin, "curral_query", `{"sql":"CREATE TABLE forbidden(i INTEGER)"}`, nil, true); !strings.Contains(text, "HTTP 403") {
		t.Fatal(text)
	}
	var dry struct{ Decision string }
	clusterDecode(t, []byte(call(f.capped, "curral_dry_run", query, identity, false)), &dry)
	if dry.Decision != "allow" {
		t.Fatalf("dry run: %+v", dry)
	}
	var result struct{ Data []map[string]any }
	clusterDecode(t, []byte(call(f.capped, "curral_query", query, identity, false)), &result)
	if len(result.Data) != 1 || result.Data[0]["id"] != float64(1) {
		t.Fatalf("unexpected rows: %v", result.Data)
	}
	if v, ok := result.Data[0]["private_value"]; !ok || v != nil {
		t.Fatal("column mask missing")
	}
	gw.stop()
	for _, ev := range clusterAudit(t, gw.auditPath) {
		if ev.Event == "dispatch" && ev.Actor == "capped" && ev.User == "partial" &&
			ev.WorkloadClass == "agent" && ev.WorkerID == "a" && ev.Status == 200 && ev.Rows == 1 {
			return
		}
	}
	t.Fatal("MCP read missing from agent workload audit")
}
