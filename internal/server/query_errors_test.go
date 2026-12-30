package server

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/mcp"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

const diagnosticMarker = "fixture_parameter_marker"

func installIsolatedOrders(t *testing.T, s *Server) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "row-rules.yaml")
	data := "tables: {sales.main.orders: {isolate: true, rules: [{roles: [analyst], where: 'id = 1'}]}}"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	rules, err := rls.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s.SetRowFilters(rules)
}

func TestProtectedHTTPAndMCPDiagnostics(t *testing.T) {
	for _, mode := range []string{AuditSQLRedacted, AuditSQLHash, AuditSQLFull} {
		t.Run(mode, func(t *testing.T) {
			auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
			logPath := filepath.Join(t.TempDir(), "server.log")
			logFile, err := os.Create(logPath)
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			ts, audit := newServerWithAudit(t, auditPath, func(s *Server) {
				s.Log = slog.New(slog.NewJSONHandler(logFile, nil))
				s.AuditSQL = mode
				s.MCPEnabled = true
				installIsolatedOrders(t, s)
			})
			defer audit.Close()
			const sql = "SELECT CAST(? AS INTEGER) FROM orders"
			args := fmt.Sprintf(`"sql":%q,"params":[%q]`, sql, diagnosticMarker)
			formats := []string{"json", "csv", "ndjson"}
			if engine.ArrowAvailable {
				formats = append(formats, "arrow", "parquet")
			}
			for _, format := range formats {
				got := do(t, ts, "analyst", fmt.Sprintf(`{%s,"format":%q}`, args, format))
				if got.status != 400 || got.header.Get("X-Request-Id") == "" ||
					!strings.Contains(got.body, "protected query failed") ||
					strings.Contains(fmt.Sprint(got.body, got.header, got.trailer), diagnosticMarker) {
					t.Fatalf("%s: %+v", format, got)
				}
			}
			dry := do(t, ts, "analyst", `{"sql":"SELECT missing FROM orders","dry_run":true}`)
			if dry.status != 400 || !strings.Contains(dry.body, "protected query failed") || dry.header.Get("X-Request-Id") == "" {
				t.Fatalf("dry run: %+v", dry)
			}
			rpc := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"curral_query","arguments":{%s}}}`, args)
			req, err := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(rpc))
			if err != nil {
				t.Fatal(err)
			}
			req.SetBasicAuth("analyst", "analyst-pw")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			checkMCP := func(out string) {
				t.Helper()
				if !strings.Contains(out, "protected query failed") || !strings.Contains(out, "(request ") || strings.Contains(out, diagnosticMarker) {
					t.Fatalf("MCP: %s", out)
				}
			}
			checkMCP(string(b))
			var stdio bytes.Buffer
			if err := mcp.RunStdio(t.Context(), strings.NewReader(rpc+"\n"), &stdio, mcp.ClientConfig{
				URL: ts.URL, User: "analyst", Password: "analyst-pw",
			}); err != nil {
				t.Fatal(err)
			}
			checkMCP(stdio.String())
			checkMCPArtifacts := func(path string) {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil || bytes.Contains(data, []byte(diagnosticMarker)) {
					t.Fatalf("protected diagnostics in %s: %v", path, err)
				}
			}
			audit.Close()
			checkMCPArtifacts(logPath)
			checkMCPArtifacts(auditPath)
			for _, event := range readAudit(t, auditPath) {
				if (event.Event == "query" || event.Event == "dry_run") && event.Status == 400 &&
					event.Error != "execute" && event.Error != "bind" {
					t.Fatalf("unsafe diagnostic in audit: %+v", event)
				}
			}
		})
	}
}

func TestUnprotectedDiagnosticsFollowAuditMode(t *testing.T) {
	for _, mode := range []string{AuditSQLRedacted, AuditSQLHash, AuditSQLFull} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.jsonl")
			logFile, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			ts, a := newServerWithAudit(t, path, func(s *Server) {
				s.Log = slog.New(slog.NewTextHandler(logFile, nil))
				s.AuditSQL = mode
			})
			got := do(t, ts, "analyst", fmt.Sprintf(`{"sql":"SELECT CAST(? AS INTEGER)","params":[%q]}`, diagnosticMarker))
			a.Close()
			if !strings.Contains(got.body, diagnosticMarker) {
				t.Fatalf("unprotected response lost details: %+v", got)
			}
			for _, ev := range readAudit(t, path) {
				if ev.Event != "query" {
					continue
				}
				if strings.Contains(ev.Error, diagnosticMarker) != (mode == AuditSQLFull) ||
					mode != AuditSQLFull && ev.Error != "duckdb conversion" {
					t.Fatalf("audit mode %s: %s", mode, ev.Error)
				}
			}
			log, err := os.ReadFile(logFile.Name())
			if err != nil || strings.Contains(string(log), diagnosticMarker) != (mode == AuditSQLFull) {
				t.Fatalf("operational diagnostic for %s: %s (%v)", mode, log, err)
			}
		})
	}
}

func TestIsolationFollowsAllProtectionSources(t *testing.T) {
	const table = "sales.main.orders"
	for _, tc := range []struct {
		name, rule, rego, filter string
		mask, ceiling, jwt       bool
	}{
		{name: "Rego filter", rego: `row_filters := {"sales.main.orders": "id = 1"}`, filter: "id = 1"},
		{name: "mask only", rego: `masks := {"sales.main.orders": {"amount": "null"}}`, mask: true},
		{name: "issuer-qualified YAML", rule: ", rules: [{users: [ana], issuer: 'https://issuer', where: 'id = 1'}]", filter: "id = 1", jwt: true},
		{name: "YAML before ceiling", rule: ", rules: [{roles: [baseline], where: 'id = 1'}]", filter: "id = 1", ceiling: true},
		{name: "Rego before ceiling", rego: `row_filters := {"sales.main.orders": "id = 1"} if "baseline" in input.roles`, filter: "id = 1", ceiling: true},
		{name: "no protection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ruleFile := filepath.Join(dir, "rules.yaml")
			if err := os.WriteFile(ruleFile, []byte("tables: {"+table+": {isolate: true"+tc.rule+"}}"), 0600); err != nil {
				t.Fatal(err)
			}
			rules, err := rls.Load(ruleFile)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "policy.rego")
			if err := os.WriteFile(path, []byte("package curral\nallow := true\n"+tc.rego), 0600); err != nil {
				t.Fatal(err)
			}
			pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{
				Allow: "data.curral.allow", Filters: "data.curral.row_filters", Masks: "data.curral.masks",
			})
			if err != nil {
				t.Fatal(err)
			}
			s := &Server{MultipleOIDCIssuers: true}
			s.SetRowFilters(rules)
			p := &auth.Principal{Name: "ana", Roles: []string{"analyst"}}
			if tc.jwt {
				p.Method, p.Issuer = auth.MethodJWT, "https://issuer"
			}
			if tc.ceiling {
				p.RolesBeforeCeiling = []string{"analyst", "baseline"}
			}
			var enforce map[string]engine.Protection
			prot, err := s.protections(t.Context(), pol, map[string]any{"roles": p.Roles},
				engine.Inspection{StatementType: "SELECT", Tables: []string{table}}, p, &enforce)
			if err != nil {
				t.Fatal(err)
			}
			pr, found := prot[table]
			want := tc.filter != "" || tc.mask
			if found != want || pr.Isolate != want || enforce[table].Isolate != want ||
				tc.filter != "" && !strings.Contains(pr.Filter, tc.filter) || (len(pr.Masks) != 0) != tc.mask {
				t.Fatalf("applied=%+v enforcement=%+v", prot, enforce)
			}
		})
	}
}

func TestAuditReloadRedactsQueryErrors(t *testing.T) {
	s := Server{AuditSQL: AuditSQLFull}
	err := fmt.Errorf("query failed with %s", diagnosticMarker)
	if !strings.Contains(s.queryLogError(err), diagnosticMarker) {
		t.Fatal("full mode omitted diagnostic")
	}
	s.SetAuditSQLMode(AuditSQLHash)
	if strings.Contains(s.queryLogError(err), diagnosticMarker) {
		t.Fatal("hash mode retained diagnostic after reload")
	}
}
