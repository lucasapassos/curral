package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
)

func clusterTestArgs(t *testing.T, mode string) []string {
	t.Helper()
	args := []string{"--catalog", "catalog.yaml", "--users", "users.yaml", "--policy", "policy.rego",
		"--listen", "127.0.0.1:8080", "--audit-log", "audit.jsonl",
		"--cluster-ca", "ca.pem", "--cluster-cert", "cert.pem", "--cluster-key", "key.pem"}
	if mode == "gateway" {
		return append(args, "--worker", "one=https://localhost:9000")
	}
	return append(args, "--worker-id", "one", "--gateway-name", "gateway.test", "--max-concurrency", "2")
}

func TestClusterModeFlags(t *testing.T) {
	for _, mode := range []string{"worker", "gateway"} {
		t.Run(mode, func(t *testing.T) {
			f, err := parseClusterFlags(mode, clusterTestArgs(t, mode))
			if err != nil {
				t.Fatal(err)
			}
			if f.flightListen != "" || f.mcpEnabled || f.auditSQL != "hash" || f.queueTimeout != 0 || f.queryTimeout <= 0 {
				t.Fatalf("invalid cluster defaults")
			}
			if mode == "gateway" && f.workerOrigins["one"] != "https://localhost:9000" {
				t.Fatalf("workers = %v", f.workerOrigins)
			}
			if mode == "worker" && (f.workerID != "one" || f.maxConcurrency != 2 || f.gatewayName != "gateway.test") {
				t.Fatalf("worker identity or capacity was not parsed")
			}
		})
	}
	for _, tc := range []struct {
		name, mode string
		args       []string
	}{
		{"external access", "worker", []string{"--external-access"}},
		{"allowed path", "worker", []string{"--allowed-path=/tmp"}},
		{"extension dir", "worker", []string{"--extension-dir=/tmp"}},
		{"queue", "worker", []string{"--queue-timeout=5s"}},
		{"Flight on worker", "worker", []string{"--flight-listen=127.0.0.1:31337"}},
		{"Flight limits on worker", "worker", []string{"--flight-max-streams=3"}},
		{"MCP on worker", "worker", []string{"--mcp"}},
		{"nonlocal plaintext Flight", "gateway", []string{"--flight-listen=:31337"}},
		{"bad Flight port", "gateway", []string{"--flight-listen=localhost:grpc"}},
		{"invalid Flight limits", "gateway", []string{"--flight-listen=[::1]:31337", "--flight-max-message-bytes=0"}},
		{"public TLS on worker", "worker", []string{"--tls-cert=cert.pem"}},
		{"bad worker name", "worker", []string{"--gateway-name=*.example.com"}},
		{"invalid capacity", "worker", []string{"--max-concurrency=0"}},
		{"worker id on gateway", "gateway", []string{"--worker-id=two"}},
		{"nonlocal plaintext", "gateway", []string{"--listen=0.0.0.0:9000"}},
		{"full audit", "gateway", []string{"--audit-sql=full"}},
		{"no audit", "gateway", []string{"--audit-log="}},
		{"no timeout", "gateway", []string{"--query-timeout=0"}},
		{"duplicate id", "gateway", []string{"--worker=one=https://localhost:9001"}},
		{"duplicate origin", "gateway", []string{"--worker=two=https://LOCALHOST:09000"}},
		{"worker plaintext", "gateway", []string{"--worker=two=http://localhost:9001"}},
		{"worker path", "gateway", []string{"--worker=two=https://localhost:9001/"}},
		{"worker IP", "gateway", []string{"--worker=two=https://127.0.0.1:9001"}},
		{"user quota", "gateway", []string{"--max-concurrency-per-user=1"}},
		{"actor quota", "worker", []string{"--max-concurrency-per-actor=1"}},
		{"limits policy", "worker", []string{"--policy-limits-query=data.curral.limits"}},
		{"unpinned mask salt", "gateway", []string{"--mask-salt=example"}},
		{"incorrect mask salt pin", "worker", []string{"--mask-salt=example", "--mask-salt-sha256=" + clusterSHA256([]byte("other"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseClusterFlags(tc.mode, append(clusterTestArgs(t, tc.mode), tc.args...)); err == nil {
				t.Fatal("accepted invalid cluster options")
			}
		})
	}
}

func TestClusterAPIKeyQuota(t *testing.T) {
	users := &config.Users{APIKeys: []config.APIKey{{Name: "service", MaxConcurrency: 1}}}
	if validateClusterUsers(users, false) == nil {
		t.Fatal("accepted an API key quota")
	}
	if err := validateClusterUsers(users, true); err != nil {
		t.Fatal(err)
	}
}

func TestClusterCatalogRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		db   config.Database
	}{
		{"remote", config.Database{Path: "s3://bucket/file.duckdb", Options: map[string]any{"READ_ONLY": true}}},
		{"memory", config.Database{Path: ":memory:", Options: map[string]any{"READ_ONLY": true}}},
		{"missing read only", config.Database{Path: "file.duckdb"}},
		{"write", config.Database{Path: "file.duckdb", Options: map[string]any{"READ_ONLY": false}}},
		{"string read only", config.Database{Path: "file.duckdb", Options: map[string]any{"READ_ONLY": "true"}}},
		{"non-DuckDB", config.Database{Path: "file.duckdb", Options: map[string]any{"READ_ONLY": true, "TYPE": "sqlite"}}},
		{"unknown option", config.Database{Path: "file.duckdb", Options: map[string]any{"READ_ONLY": true, "SECRET": "private"}}},
		{"duplicate option", config.Database{Path: "file.duckdb", Options: map[string]any{"READ_ONLY": true, "read_only": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if checkClusterAttachment(tc.db) == nil {
				t.Fatal("accepted an unsupported cluster attachment")
			}
		})
	}
	for _, cat := range []*config.Catalog{
		{InitSQL: []string{"SELECT 1"}},
		{Extensions: []string{"httpfs"}},
		{Settings: map[string]any{"threads": 2}},
		{Secrets: []config.Secret{{Name: "service"}}},
	} {
		if _, _, err := verifyClusterCatalog(t.Context(), cat); err == nil {
			t.Fatal("accepted unsupported catalog settings")
		}
	}
}

func TestClusterSnapshotManifest(t *testing.T) {
	// A header and payload suffice for the CLI's file digest check.
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot")
	data := []byte("01234567DUCKdata")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cat := &config.Catalog{Databases: []config.Database{{
		Name: "sales", Path: path, Options: map[string]any{"READ_ONLY": true},
	}}}
	manifest, snapshots, err := verifyClusterCatalog(t.Context(), cat)
	if err != nil {
		t.Fatal(err)
	}
	if manifest[0]["snapshot_sha256"] != clusterSHA256(data) || manifest[0]["path"] != nil || manifest[0]["schema"] != "main" {
		t.Fatalf("unexpected snapshot metadata: %v", manifest[0])
	}
	if err := verifyClusterAuditPath(path, nil, snapshots); err == nil {
		t.Fatal("accepted a snapshot as audit output")
	}
	if err := verifyClusterAuditPath(path+".wal", nil, snapshots); err == nil {
		t.Fatal("accepted a snapshot WAL path as audit output")
	}
	if err := os.WriteFile(path+".wal", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifyClusterCatalog(t.Context(), cat); err == nil {
		t.Fatal("accepted a snapshot with a WAL")
	}
	if _, _, err := hashClusterFile(context.Background(), path+".wal", true); err == nil {
		t.Fatal("accepted a file without a DuckDB header")
	}
}

func TestClusterRevisionInputs(t *testing.T) {
	gateway, err := parseClusterFlags("gateway", append(clusterTestArgs(t, "gateway"),
		"--flight-listen=127.0.0.1:31337", "--flight-max-streams=3", "--mcp"))
	if err != nil {
		t.Fatal(err)
	}
	workerArgs := append(clusterTestArgs(t, "worker"), "--audit-log=worker.jsonl", "--listen=127.0.0.1:8100",
		"--worker-id=two", "--max-concurrency=8", "--cluster-cert=worker.pem", "--cluster-key=worker.key")
	worker, err := parseClusterFlags("worker", workerArgs)
	if err != nil {
		t.Fatal(err)
	}
	catalog := []map[string]any{{"name": "sales", "snapshot_sha256": "snapshot-a", "read_only": true}}
	users := &config.Users{Users: []config.User{{Name: "u", Roles: []string{"a", "b"}}}}
	modules := []map[string]string{{"sha256": "module-a", "type": ".rego"}, {"sha256": "module-b", "type": ".json"}}
	revision := func(f *clusterFlags, filters string) string {
		t.Helper()
		value, err := clusterRevision(f, "build", catalog, "sales", users, modules, filters, nil)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	want := revision(gateway, "filter-a")
	if len(want) != 64 || want != strings.ToLower(want) || want != revision(worker, "filter-a") {
		t.Fatal("cluster revision depends on mode or node-specific settings")
	}
	if want == revision(worker, "filter-b") {
		t.Fatal("cluster revision ignored the RLS file")
	}
	worker.maskSaltSHA256 = clusterSHA256([]byte("salt"))
	withSalt := revision(worker, "filter-a")
	if want == withSalt {
		t.Fatal("cluster revision ignored the mask salt version")
	}
	catalog[0]["snapshot_sha256"] = "snapshot-b"
	withSnapshot := revision(worker, "filter-a")
	if withSalt == withSnapshot {
		t.Fatal("cluster revision ignored the snapshot digest")
	}
	slices.Reverse(users.Users[0].Roles)
	withRoles := revision(worker, "filter-a")
	if withSnapshot == withRoles {
		t.Fatal("cluster revision ignored role ordering")
	}
	slices.Reverse(modules)
	if withRoles == revision(worker, "filter-a") {
		t.Fatal("cluster revision ignored policy input ordering")
	}
}

func TestClusterStartupRejectsUnusableTLS(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, []byte("invalid PEM"), 0600); err != nil {
		t.Fatal(err)
	}
	args := append(clusterTestArgs(t, "worker"), "--cluster-ca="+ca, "--cluster-cert="+ca, "--cluster-key="+ca)
	if err := runCluster("worker", args); err == nil || !strings.Contains(err.Error(), "PEM CA") {
		t.Fatalf("unusable TLS should prevent startup, got %v", err)
	}
}
