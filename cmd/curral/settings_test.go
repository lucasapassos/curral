package main

import (
	"bytes"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
)

func writeSettingsFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "curral.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSettingsLayers(t *testing.T) {
	path := writeSettingsFile(t, `version: 1
catalog: catalog.yaml
auth: {users: users.yaml}
authorization: {policies: [policy.rego, roles.yaml]}
engine: {threads: 3, memoryLimit: 512MB}
server: {listen: "127.0.0.1:8089", mcp: true}
flight: {listen: "127.0.0.1:31337"}
limits: {queryTimeout: 2m}
`)
	t.Setenv("CURRAL_CONFIG", path)
	t.Setenv("CURRAL_THREADS", "5")
	t.Setenv("CURRAL_POLICY", "env.rego,env.yaml")
	f, err := parseFlags([]string{"--threads=7"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.mcpEnabled || f.flightListen != "127.0.0.1:31337" {
		t.Fatal("standalone MCP or Flight setting was lost")
	}
	if f.threads != 7 || !f.listenExplicit || f.catalog != filepath.Join(filepath.Dir(path), "catalog.yaml") || f.queryTimeout != 2*time.Minute || !slices.Equal(f.policies, []string{"env.rego", "env.yaml"}) {
		t.Fatal("incorrect override")
	}
	f, err = parseFlags([]string{"--policy", "cli.rego", "--policy", "cli.json"})
	if err != nil || f.threads != 5 || !slices.Equal(f.policies, []string{"cli.rego", "cli.json"}) {
		t.Fatal(err)
	}
	t.Setenv("CURRAL_JEV_KEY", "hidden-key")
	t.Setenv("CURRAL_MASK_SALT", "hidden-salt")
	var out bytes.Buffer
	if err := runConfigCommand([]string{"show", "--allowed-path", "https://example.com?token=hidden-token"}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "hidden-") || !strings.Contains(out.String(), "redacted") {
		t.Fatal("expected safe diagnostic output")
	}
}

func TestInvalidSettings(t *testing.T) {
	for _, body := range []string{
		"version: 2", "version: 1\n---\nversion: 1", "version: 1\nversion: 1", "version: 1\nmode: gateway",
		"version: 1\nserver: {listen: a, listen: b}", "version: 1\nengnie: {threads: 1}",
		"version: 1\nengine: {threads: '3'}", "version: 1\nengine.threads: 3",
		"version: 1\nengine: {threads: -2.5}", "version: 1\nengine: {threads: 3s}",
		"version: 1\nlimits: {queryTimeout: 30}", "version: 1\nauthorization: {policies: []}",
		"version: 1\naddons: {agent: {enabled: true}}", "version: 1\naddons: {documents: {config: unused.yaml}}",
		"version: 1\naddons: {agent: {enabled: yes}}", "version: 1\naddons: {documents: {enabled: true, config: missing.yaml}}",
		"version: 1\nauth: {users: &x foo}\ncatalog: *x", "version: 1\ngateway: {listen: x}",
	} {
		path := writeSettingsFile(t, body)
		if err := parseSettings(serviceFlags("serve"), "serve", []string{"--config", path}); err == nil {
			t.Errorf("accepted %q", body)
		}
	}
}

func TestSettingsAddons(t *testing.T) {
	path := writeSettingsFile(t, `version: 1
catalog: catalog.yaml
auth: {users: users.yaml}
authorization: {policies: [policy.rego]}
addons:
  documents: {enabled: true, config: addons/documents.yaml}
  agent: {enabled: false, config: missing.yaml}
`)
	sub := filepath.Join(filepath.Dir(path), "addons")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(sub, "documents.yaml")
	if err := os.WriteFile(doc, []byte("version: 1\ndir: store\nscope: schema\nmaxCount: 99\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := parseFlags([]string{"--config", path, "--docs-max-count=22"})
	if err != nil {
		t.Fatal(err)
	}
	if f.docsDir != filepath.Join(sub, "store") || f.agent != "" || f.docsScope != "schema" || f.docsLimits.MaxCount != 22 {
		t.Fatal("unexpected addon settings")
	}
	if err := os.WriteFile(doc, []byte("version: 1\ndir: x\nengine: {threads: 3}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseFlags([]string{"--config", path}); err == nil {
		t.Fatal("documents file set a server flag")
	}
	path = writeSettingsFile(t, "version: 1\naddons: {agent: {enabled: true, config: agent.yaml}}")
	fs := serviceFlags("serve")
	if err := parseSettings(fs, "serve", []string{"--config", path}); err != nil || fs.Lookup("agent").Value.String() != filepath.Join(filepath.Dir(path), "agent.yaml") {
		t.Fatal("agent path", err)
	}
}

func TestGatewayPublicSettings(t *testing.T) {
	disabled := writeSettingsFile(t, `version: 1
mode: gateway
gateway: {flight: {listen: ""}}
`)
	if f, err := parseClusterFlags("gateway", append(clusterTestArgs(t, "gateway"), "--config", disabled)); err != nil || f.flightListen != "" || f.mcpEnabled {
		t.Fatalf("expected disabled public features: %v", err)
	}
	path := writeSettingsFile(t, `version: 1
mode: gateway
gateway:
  mcp: true
  flight:
    listen: "[::1]:31337"
    maxPatternBytes: 512
    maxParameterBytes: 65536
    maxParameterSets: 2
    maxMessageBytes: 32768
    maxStreams: 8
`)
	args := append(clusterTestArgs(t, "gateway"), "--config", path)
	f, err := parseClusterFlags("gateway", args)
	if err != nil {
		t.Fatal(err)
	}
	l := f.flightLimits
	if !f.mcpEnabled || f.flightListen != "[::1]:31337" || l.PatternBytes != 512 ||
		l.ParameterBytes != 65536 || l.ParameterSets != 2 || l.MessageBytes != 32768 || l.Streams != 8 {
		t.Fatal("gateway public settings were not applied")
	}
	if !engine.ArrowAvailable {
		if err := runDiagnostics("check", args); err == nil || !strings.Contains(err.Error(), "duckdb_arrow") {
			t.Fatalf("check missed disabled Arrow support: %v", err)
		}
	}
	err = runDiagnostics("doctor", append(args, "--flight-listen=127.0.0.1:8080"))
	if err == nil || !strings.Contains(err.Error(), "--flight-listen conflicts with --listen") {
		t.Fatalf("doctor missed listener conflict: %v", err)
	}
	t.Setenv("CURRAL_MCP", "false")
	t.Setenv("CURRAL_FLIGHT_LISTEN", ":31337")
	t.Setenv("CURRAL_FLIGHT_MAX_STREAMS", "4")
	f, err = parseClusterFlags("gateway", append(args, "--tls-cert=public.pem", "--tls-key=public.key"))
	if err != nil || f.mcpEnabled || f.flightListen != ":31337" || f.flightLimits.Streams != 4 {
		t.Fatalf("public TLS and environment overrides: %v", err)
	}
	f, err = parseClusterFlags("gateway", append(args, "--flight-listen=", "--mcp"))
	if err != nil || !f.mcpEnabled || f.flightListen != "" {
		t.Fatalf("command line overrides: %v", err)
	}
	if _, err := parseClusterFlags("worker", clusterTestArgs(t, "worker")); err == nil {
		t.Fatal("worker accepted gateway environment")
	}
}

func TestWorkloadsYAML(t *testing.T) {
	path := writeSettingsFile(t, `version: 1
mode: gateway
gateway:
  workloads:
    dashboards: {principals: [basic:reader], slots: 2}
    etl: {principals: [api_key:loader], slots: 1}
    agents: {principals: [api_key:chat], slots: 1}
  queue: {perClass: 6, perIdentity: 2, timeout: 4s}
`)
	args := append(clusterTestArgs(t, "gateway"), "--config", path)
	f, err := parseClusterFlags("gateway", args)
	if err != nil {
		t.Fatal(err)
	}
	if f.admission.DashboardSlots != 2 || f.admission.ETLSlots != 1 || f.admission.AgentSlots != 1 || !f.admission.Workloads || !slices.Equal(f.agentPrincipals, []string{"api_key:chat"}) {
		t.Fatal("admission")
	}
	if _, err := parseClusterFlags("gateway", append(args, "--etl-principal=basic:reader")); err == nil {
		t.Fatal("accepted ambiguous workload")
	}
	if _, err := parseClusterFlags("worker", args); err == nil {
		t.Fatal("wrong mode")
	}
}

func TestDedicatedSettings(t *testing.T) {
	path := writeSettingsFile(t, `version: 1
mode: worker
gateway:
  pools:
    interactive: {workers: [a,b]}
    batch: {workers: [c]}
  routing: {policy: data.curral.pool}
`)
	fs := serviceFlags("worker")
	if err := parseSettings(fs, "worker", []string{"--config", path}); err != nil {
		t.Fatal(err)
	}
	if fs.Lookup("pool-worker").Value.String() != "batch=c,interactive=a,interactive=b" {
		t.Fatal("wrong pool bindings")
	}
}

func TestSettingsReference(t *testing.T) {
	// Keep website sources and editor schemas synchronized with registered options.
	var md bytes.Buffer
	md.WriteString("# Curral settings reference\n\nGenerated from the CLI. See the [configuration guide](settings.md) for profiles, precedence and complete examples. Each section lists the fields accepted by one process. A dash means unset or inapplicable. Lists replace earlier lists. Durations use units such as `ms`, `s`, `m` or `h`.\n\n")
	md.WriteString("Every service file takes `version: 1` and a `mode` matching the command. Set `--config` or `CURRAL_CONFIG` to select a file. The standalone agent reference sets `--agent` (`CURRAL_AGENT`). Keep `CURRAL_MASK_SALT` and `CURRAL_JEV_KEY` outside YAML. Coordinator initialization is a separate operation.\n")
	for _, mode := range append(slices.Clone(serviceModes), "documents") {
		fs := serviceFlags(mode)
		fields := settingFields(fs, mode)
		title := "curral " + mode
		if mode == "documents" {
			title = "documents.yaml"
		}
		fmt.Fprintf(&md, "\n## %s\n\n| YAML | Type | Default | Flag | Environment | Description |\n|---|---|---|---|---|---|\n", title)
		covered := map[string]bool{"agent": true}
		if mode == "serve" {
			for _, f := range settingFields(fs, "documents") {
				covered[f.name] = true
			}
		}
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			f := fields[key]
			name, env, def := "—", "—", "—"
			if f.name != "" {
				covered[f.name] = true
				name = "\x60--" + f.name + "\x60"
				env = "\x60" + settingEnv(f.name) + "\x60"
				if v := fs.Lookup(f.name).Value.String(); v != "" {
					def = "\x60" + v + "\x60"
				}
			} else if f.kind == "boolean" {
				def = "\x60false\x60"
			}
			desc := strings.NewReplacer("|", "\\|", "<", "&lt;", ">", "&gt;", "\n", " ", "; ", ". ").Replace(f.description(fs))
			fmt.Fprintf(&md, "| \x60%s\x60 | %s | %s | %s | %s | %s |\n", key, f.kind, def, name, env, desc)
		}
		if mode != "documents" {
			fs.VisitAll(func(f *flag.Flag) {
				if !excludedSetting(f.Name) && !covered[f.Name] {
					t.Errorf("missing YAML mapping for %s --%s", mode, f.Name)
				}
			})
		}
	}
	verify := func(name string, content []byte) {
		path := filepath.Join("..", "..", name)
		if os.Getenv("UPDATE_CURRAL_REFERENCE") == "1" {
			if err := os.WriteFile(path, content, 0644); err != nil {
				t.Fatal(err)
			}
			return
		}
		b, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(b, content) {
			t.Errorf("refresh %s with UPDATE_CURRAL_REFERENCE=1 go test ./cmd/curral -run TestSettingsReference", name)
		}
	}
	verify("docs/settings-reference.md", md.Bytes())
	for _, name := range []string{"curral", "documents"} {
		var buf bytes.Buffer
		if err := writeSchema(&buf, name == "documents"); err != nil {
			t.Fatal(err)
		}
		verify("schemas/"+name+".schema.json", buf.Bytes())
	}
}

func TestWorkloadOwnersAndDiagnostics(t *testing.T) {
	f := &clusterFlags{dashboardPrincipals: listFlag{"basic:reader"}, agentPrincipals: listFlag{"api_key:chat"}}
	users := &config.Users{Users: []config.User{{Name: "reader"}, {Name: "chat"}}}
	if f.checkWorkloadOwners(users) == nil {
		t.Fatal("API key matched a Basic account")
	}
	users.APIKeys = []config.APIKey{{Name: "chat"}}
	if err := f.checkWorkloadOwners(users); err != nil {
		t.Fatal(err)
	}
	fs := inspectionFlags("serve")
	if err := parseSettings(fs, "serve", []string{"--listen", ":8080", "--metrics-listen", ":8080"}); err != nil {
		t.Fatal(err)
	}
	if doctorFiles(fs) == nil {
		t.Fatal("duplicate listeners")
	}
}

func TestCoordinatorSettings(t *testing.T) {
	path := writeSettingsFile(t, `version: 1
mode: quota-coordinator
quota:
  listen: "127.0.0.1:9537"
  gatewayName: gateway.test
  epochFile: current
  etcd: {key: /ledger, keyFile: tls/key.pem}
cluster:
  tls: {ca: ca.pem, cert: node.pem, key: node.key}
`)
	if mode, err := diagnosticMode([]string{"--config=" + path}); err != nil || mode != "quota-coordinator" {
		t.Fatal(mode, err)
	}
	o := newCoordinatorOptions()
	if err := parseSettings(o.fs, "quota-coordinator", []string{"--config", path}); err != nil {
		t.Fatal(err)
	}
	if o.etcd.Key != "/ledger" || o.etcd.KeyFile != filepath.Join(filepath.Dir(path), "tls/key.pem") || *o.epochPath != filepath.Join(filepath.Dir(path), "current") {
		t.Fatal("unexpected etcd paths")
	}
	if err := runDiagnostics("check", []string{"--config", path, "--etcd-init"}); err == nil || !strings.Contains(err.Error(), "cannot initialize") {
		t.Fatal(err)
	}
}

func TestDoctorOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "new")
	if err := doctorOutput("gateway-journal", path); err != nil {
		t.Fatal(err)
	}
	if err := doctorOutput("audit-log", path); err != nil {
		t.Fatal(err)
	}
	if err := doctorOutput("temp-dir", path); err == nil {
		t.Fatal("missing temp directory passed")
	}
	if err := doctorOutput("audit-log", dir); err == nil {
		t.Fatal("directory accepted as audit file")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("output check left files", err)
	}
}
