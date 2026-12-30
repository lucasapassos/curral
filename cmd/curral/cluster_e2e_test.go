package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
)

const (
	clusterE2EChild    = "CURRAL_CLUSTER_E2E_CHILD"
	clusterE2EPassword = "local-fixture-password"
)

// Re-enter main in a fresh process using the test build's CLI and build tags.
func TestClusterCLIProcess(t *testing.T) {
	if os.Getenv(clusterE2EChild) != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"curral"}, os.Args[i+1:]...)
			main()
			return
		}
	}
	t.Fatal("missing child CLI arguments")
}

func TestClusterCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("starts local Curral processes")
	}
	f := newClusterFixture(t)
	ports := clusterPorts(t, 6)
	workerA := f.start(t, "worker", "a", ports[0], f.catalog, f.filters, f.workerCert,
		"--worker-id", "a", "--gateway-name", "gateway.test", "--max-concurrency", "1")
	workerB := f.start(t, "worker", "b", ports[1], f.catalog, f.filters, f.workerCert,
		"--worker-id", "b", "--gateway-name", "gateway.test", "--max-concurrency", "1")
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	public := clusterHTTPClient(t, nil, nil)
	readyA := clusterWorkerReady(t, workerA, private, "a")
	readyB := clusterWorkerReady(t, workerB, private, "b")
	if readyA.Revision != readyB.Revision || readyA.InstanceID == readyB.InstanceID {
		t.Fatalf("workers must share a revision and have distinct instances: %+v %+v", readyA, readyB)
	}
	gateway := f.start(t, "gateway", "gateway", ports[2], f.catalog, f.filters, f.gatewayCert,
		"--worker", "a="+workerA.url, "--worker", "b="+workerB.url)
	standalone := f.start(t, "serve", "standalone", ports[3], f.catalog, f.filters, clusterCert{},
		"--max-concurrency", "1")
	gateway.ready(t, public, "/readyz")
	standalone.ready(t, public, "/healthz")
	query := func(t *testing.T, credential, data string) clusterResponse {
		t.Helper()
		return clusterCall(t, public, gateway.url, http.MethodPost, "/v1/query", credential, data, nil)
	}
	compare := func(t *testing.T, method, path, credential, data string, headers http.Header, status int) clusterResponse {
		t.Helper()
		want := clusterCall(t, public, standalone.url, method, path, credential, data, headers)
		want.expect(t, status)
		got := clusterCall(t, public, gateway.url, method, path, credential, data, headers)
		got.expect(t, status)
		if got.headers.Get("Content-Type") != want.headers.Get("Content-Type") {
			t.Fatalf("%s content type differs from standalone: gateway %q, standalone %q",
				path, got.headers.Get("Content-Type"), want.headers.Get("Content-Type"))
		}
		if status == http.StatusOK && got.headers.Get("Content-Type") == "application/vnd.apache.arrow.stream" {
			checkClusterArrow(t, "gateway", got)
			checkClusterArrow(t, "standalone", want)
		} else if !clusterSameBody(got.body, want.body, got.headers.Get("Content-Type")) {
			t.Fatalf("%s differs from standalone: gateway type %q body %.300q, standalone type %q body %.300q",
				path, got.headers.Get("Content-Type"), got.body, want.headers.Get("Content-Type"), want.body)
		}
		return got
	}

	t.Run("formats and parameters", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, format, accept, contentType string
		}{
			{"default", "/v1/query", "", "", "application/json"},
			{"accept", "/v1/query", "", "application/x-ndjson", "application/x-ndjson"},
			{"URL overrides accept", "/v1/query?format=csv", "", "application/json", "text/csv"},
			{"body overrides URL", "/v1/query?format=csv", "ndjson", "application/json", "application/x-ndjson"},
			{"Arrow", "/v1/query", "arrow", "", "application/vnd.apache.arrow.stream"},
			{"Parquet", "/v1/query", "parquet", "", "application/vnd.apache.parquet"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := fmt.Sprintf(`{"sql":"SELECT $1::BIGINT AS exact, $2::INTEGER AS nil_value","params":[9007199254740993,null],"format":%q,"database":"sales"}`, tc.format)
				status := http.StatusOK
				if !engine.ArrowAvailable && (tc.format == "arrow" || tc.format == "parquet") {
					status = http.StatusNotImplemented
				}
				res := compare(t, http.MethodPost, tc.path, f.admin, body, http.Header{"Accept": {tc.accept}}, status)
				if status != http.StatusOK {
					return
				}
				contentType := res.headers.Get("Content-Type")
				if !strings.HasPrefix(contentType, tc.contentType) || (tc.format == "arrow" && contentType != tc.contentType) {
					t.Fatalf("content type %q, want %s", res.headers.Get("Content-Type"), tc.contentType)
				}
				if tc.format != "arrow" && tc.format != "parquet" && !bytes.Contains(res.body, []byte("9007199254740993")) {
					t.Fatalf("parameter lost precision: %s", res.body)
				}
				switch tc.contentType {
				case "text/csv":
					if string(res.body) != "exact,nil_value\n9007199254740993,\n" {
						t.Fatalf("CSV values: %q", res.body)
					}
				case "application/json", "application/x-ndjson":
					if !bytes.Contains(res.body, []byte(`"nil_value":null`)) {
						t.Fatalf("NULL parameter: %s", res.body)
					}
				}
			})
		}
		for _, body := range []string{
			`{"sql":"SELECT $1","params":[{"bad":1}]}`,
			`{"sql":"SELECT $1","params":[[1]]}`,
			`{"sql":"SELECT 1","max_rows":-1}`,
		} {
			query(t, f.admin, body).expect(t, http.StatusBadRequest)
		}
		res := compare(t, http.MethodPost, "/v1/query", f.admin,
			`{"sql":"SELECT id FROM secret_records","database":"vault"}`, nil, http.StatusOK)
		if !bytes.Contains(res.body, []byte(`"id":99`)) {
			t.Fatalf("explicit database returned unexpected rows: %s", res.body)
		}
	})

	t.Run("authentication and public surface", func(t *testing.T) {
		res := query(t, "", `{"sql":"SELECT 1"}`)
		res.expect(t, http.StatusUnauthorized)
		if res.headers.Get("WWW-Authenticate") == "" {
			t.Fatal("authentication challenge missing")
		}
		basic := base64.StdEncoding.EncodeToString([]byte("basic-admin:" + clusterE2EPassword))
		compare(t, http.MethodPost, "/v1/query", "", `{"sql":"SELECT 1 AS n"}`,
			http.Header{"Authorization": {"Basic " + basic}}, http.StatusOK)
		for _, path := range []string{"/internal/v1/execute", "/internal/v1/cancel", "/v1/docs", "/mcp"} {
			clusterCall(t, public, gateway.url, http.MethodPost, path, f.admin, "{}", nil).expect(t, http.StatusNotFound)
		}
		res = clusterCall(t, public, gateway.url, http.MethodGet, "/v1/capabilities", f.capped, "", nil)
		res.expect(t, http.StatusOK)
		var capabilities struct {
			DelegationRequired bool                   `json:"delegation_required"`
			Docs               struct{ Enabled bool } `json:"docs"`
		}
		clusterDecode(t, res.body, &capabilities)
		if !capabilities.DelegationRequired || capabilities.Docs.Enabled {
			t.Fatalf("unexpected capabilities: %s", res.body)
		}
	})

	t.Run("delegation and metadata", func(t *testing.T) {
		const salesQuery = `{"sql":"SELECT id,private_value FROM orders ORDER BY id","format":"ndjson"}`
		for _, tc := range []struct {
			name, credential, subject, want string
		}{
			{"uncapped", f.uncapped, "partial", "{\"id\":1,\"private_value\":null}\n"},
			{"unchanged", f.capped, "viewer", "{\"id\":1,\"private_value\":\"north-secret\"}\n{\"id\":2,\"private_value\":\"south-secret\"}\n"},
			{"partial ceiling", f.capped, "partial", "{\"id\":1,\"private_value\":null}\n"},
			{"full ceiling", f.capped, "full", "{\"id\":1,\"private_value\":null}\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				headers := clusterIdentity(tc.subject)
				headers.Set("X-Curral-Actor", "admin")
				headers.Set("X-Curral-Roles", "admin")
				headers.Set("X-Request-Id", "client-controlled")
				res := compare(t, http.MethodPost, "/v1/query", tc.credential, salesQuery, headers, http.StatusOK)
				if string(res.body) != tc.want || res.headers.Get("X-Curral-Effective-Subject") != tc.subject ||
					res.headers.Get("X-Request-Id") == "client-controlled" {
					t.Fatalf("wrong effective identity or result: %v %q", res.headers, res.body)
				}
			})
		}
		identity := clusterIdentity("partial")
		for _, headers := range []http.Header{
			nil,
			{"X-Curral-Execution-Context": {identity.Get("X-Curral-Execution-Context"), identity.Get("X-Curral-Execution-Context")}},
			{"X-Curral-Execution-Context": {base64.RawURLEncoding.EncodeToString([]byte(`{"subject":"partial","kind":"user","roles":["admin"]}`))}},
		} {
			compare(t, http.MethodPost, "/v1/query", f.capped, salesQuery, headers, http.StatusForbidden)
		}
		res := compare(t, http.MethodGet, "/v1/schema?database=sales&schema=main&table=orders", f.capped, "", identity, http.StatusOK)
		for _, fragment := range []string{`"name":"orders"`, `"row_filtered":true`, `"masked":true`} {
			if !bytes.Contains(res.body, []byte(fragment)) {
				t.Errorf("schema missing %s: %s", fragment, res.body)
			}
		}
		res = compare(t, http.MethodGet, "/v1/databases", f.capped, "", identity, http.StatusOK)
		if !bytes.Contains(res.body, []byte(`"name":"sales"`)) || bytes.Contains(res.body, []byte("vault")) {
			t.Fatalf("database visibility: %s", res.body)
		}
		compare(t, http.MethodPost, "/v1/query", f.capped,
			`{"sql":"SELECT id FROM secret_records","database":"vault"}`, identity, http.StatusForbidden)
		const marker = "fixture-invalid-integer"
		res = compare(t, http.MethodPost, "/v1/query", f.capped,
			fmt.Sprintf(`{"sql":"SELECT CAST($1 AS INTEGER) FROM orders","params":[%q]}`, marker), identity, http.StatusBadRequest)
		if bytes.Contains(res.body, []byte(marker)) || !bytes.Contains(res.body, []byte("protected query failed")) {
			t.Fatalf("protected query exposed diagnostics: %s", res.body)
		}
		for _, tc := range []struct{ sql, decision string }{
			{"SELECT id,private_value FROM orders", "allow"},
			{"SELECT id FROM vault.main.secret_records", "deny"},
		} {
			res := compare(t, http.MethodPost, "/v1/query", f.capped,
				fmt.Sprintf(`{"sql":%q,"dry_run":true}`, tc.sql), identity, http.StatusOK)
			var dry struct {
				DryRun       bool   `json:"dry_run"`
				Decision     string `json:"decision"`
				PolicySHA256 string `json:"policy_sha256"`
			}
			clusterDecode(t, res.body, &dry)
			if !dry.DryRun || dry.Decision != tc.decision || !clusterHex(dry.PolicySHA256, 32) {
				t.Fatalf("dry run: %s", res.body)
			}
		}
	})

	t.Run("read only even for admin", func(t *testing.T) {
		export := filepath.Join(f.dir, "unexpected.csv")
		for _, statement := range []struct {
			sql  string
			code int
		}{
			{"CREATE TABLE injected (id INTEGER)", http.StatusForbidden},
			{"COPY (SELECT id FROM orders) TO '" + strings.ReplaceAll(export, "'", "''") + "'", http.StatusForbidden},
			{"SELECT id FROM dynamic_view", http.StatusForbidden},
			{"SELECT * FROM duckdb_tables()", http.StatusForbidden},
			{"SELECT 1; SELECT 2", http.StatusBadRequest},
		} {
			t.Run(statement.sql, func(t *testing.T) {
				query(t, f.admin, fmt.Sprintf(`{"sql":%q}`, statement.sql)).expect(t, statement.code)
			})
		}
		if _, err := os.Stat(export); !os.IsNotExist(err) {
			t.Fatalf("COPY changed the filesystem: %v", err)
		}
		f.verifySnapshots(t)
	})

	t.Run("private mTLS, revision and deadline", func(t *testing.T) {
		f.checkPrivate(t, workerA, readyA, private)
		// The divergent worker uses the same snapshots, policy and users.
		changed := f.start(t, "worker", "changed", ports[4], f.catalog, f.changedFilters, f.workerCert,
			"--worker-id", "changed", "--gateway-name", "gateway.test", "--max-concurrency", "1")
		other := clusterWorkerReady(t, changed, private, "changed")
		if other.Revision == readyA.Revision {
			t.Fatal("changing only the file-based RLS left the cluster revision unchanged")
		}
		mismatch := f.start(t, "gateway", "mismatch", ports[5], f.catalog, f.filters, f.gatewayCert,
			"--worker", "changed="+changed.url)
		mismatch.rejectStartup(t)
	})

	t.Run("worker distribution and correlated hash audit", func(t *testing.T) {
		requests := make(map[string]clusterAuditExpectation)
		for range 6 {
			res := query(t, f.admin, `{"sql":"SELECT 1 AS n"}`)
			res.expect(t, http.StatusOK)
			id := res.headers.Get("X-Request-Id")
			if _, seen := requests[id]; seen {
				t.Fatalf("gateway reused request ID %q", id)
			}
			requests[id] = clusterAuditExpectation{user: "admin", sql: "SELECT 1 AS n"}
		}
		const delegatedSQL = "SELECT id, private_value FROM orders"
		res := clusterCall(t, public, gateway.url, http.MethodPost, "/v1/query", f.capped,
			fmt.Sprintf(`{"sql":%q}`, delegatedSQL), clusterIdentity("partial"))
		res.expect(t, http.StatusOK)
		id := res.headers.Get("X-Request-Id")
		if _, seen := requests[id]; seen {
			t.Fatalf("gateway reused request ID %q", id)
		}
		requests[id] = clusterAuditExpectation{user: "partial", actor: "capped", sql: delegatedSQL}
		checkClusterAudit(t, gateway, map[string]string{"a": workerA.auditPath, "b": workerB.auditPath}, readyA.Revision, requests)
	})

	t.Run("stream trailers through gzip", func(t *testing.T) {
		f.checkStream(t, public, gateway.url)
	})

	t.Run("mixed load admission", func(t *testing.T) {
		// Run with CURRAL_CLUSTER_MIXED_LOAD=1 go test ./cmd/curral -run '^TestClusterCLI$/^mixed_load_admission$'.
		// This uses real TCP backpressure. The bounded response must exceed
		// the aggregate buffering across both loopback connections.
		if os.Getenv("CURRAL_CLUSTER_MIXED_LOAD") != "1" {
			t.Skip("set CURRAL_CLUSTER_MIXED_LOAD=1 to exercise admission under TCP backpressure")
		}
		f.checkMixedLoad(t, public, gateway, workerA, workerB)
	})

	t.Run("Python client", func(t *testing.T) {
		if os.Getenv("CURRAL_CLUSTER_PYTHON") != "1" {
			t.Skip("set CURRAL_CLUSTER_PYTHON=1 to exercise the bundled client")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "python3", "../../deploy/cluster/smoke.py", gateway.url, standalone.url)
		cmd.Env = append(os.Environ(), "CURRAL_CLUSTER_KEY="+f.capped, "PYTHONDONTWRITEBYTECODE=1", "no_proxy=127.0.0.1,localhost")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Python smoke: %v\n%s", err, out)
		}
	})
}

type clusterFixture struct {
	dir, catalog, users, policy, filters, changedFilters string
	admin, capped, uncapped                              string
	ca                                                   string
	roots                                                *x509.CertPool
	workerCert, gatewayCert, wrongClientCert             clusterCert
	snapshots                                            map[string][32]byte
}

func newClusterFixture(t *testing.T) clusterFixture {
	t.Helper()
	f := clusterFixture{dir: t.TempDir(), snapshots: make(map[string][32]byte)}
	f.ca, f.roots, f.workerCert, f.gatewayCert, f.wrongClientCert = clusterCertificates(t, f.dir)
	sales := f.seed(t, "sales",
		`CREATE TABLE orders AS SELECT * FROM (VALUES (1,'north-secret'), (2,'south-secret')) t(id,private_value)`,
		`CREATE VIEW dynamic_view AS SELECT * FROM query('SELECT 99 AS id')`,
		`CREATE TABLE stream_rows AS SELECT i AS id, repeat('x',512) AS payload FROM range(8192) AS t(i)`)
	vault := f.seed(t, "vault", `CREATE TABLE secret_records AS SELECT 99 AS id`)
	f.catalog = clusterWrite(t, f.dir, "catalog.yaml", fmt.Sprintf(`databases:
  - name: sales
    path: %q
    options: {READ_ONLY: true}
  - name: vault
    path: %q
    options: {READ_ONLY: true}
default: sales
`, sales, vault))

	f.admin = clusterNewKey(t)
	f.capped = clusterNewKey(t)
	f.uncapped = clusterNewKey(t)
	hash, err := auth.Hash(clusterE2EPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.users = clusterWrite(t, f.dir, "users.yaml", fmt.Sprintf(`users:
  - name: basic-admin
    password_hash: %q
    roles: [admin]
api_keys:
  - name: admin
    key_sha256: %s
    roles: [admin]
  - name: capped
    key_sha256: %s
    roles: [admin]
    delegation: true
    allowed_roles: [viewer]
  - name: uncapped
    key_sha256: %s
    roles: [admin]
    delegation: true
identities:
  - match: partial
    roles: [restricted, viewer]
  - match: viewer
    roles: [viewer]
  - match: full
    roles: [restricted]
`, hash, clusterKeyHash(f.admin), clusterKeyHash(f.capped), clusterKeyHash(f.uncapped)))
	f.policy = clusterWrite(t, f.dir, "policy.rego", `package curral

import rego.v1

default allow := false

allow if "admin" in input.roles

allow if {
    input.actor.name in {"capped", "uncapped"}
    input.identity.kind == "user"
    input.statement_type == "SELECT"
    input.resolved
    input.tables == ["sales.main.orders"]
    "viewer" in input.roles
}

allow if {
    input.actor.name == "capped"
    input.user == "full"
    input.identity.kind == "user"
    input.statement_type == "SELECT"
    input.resolved
    input.tables == ["sales.main.orders"]
    count(input.roles) == 0
}

masks := {"sales.main.orders": {"private_value": "null"}} if {
    input.identity.kind == "user"
    input.user in {"partial", "full"}
}
`)
	const filters = `tables:
  sales.main.orders:
    isolate: true
    rules:
      - roles: [restricted]
        where: "NOT list_contains(getvariable('curral_roles'), 'restricted') OR id = %d"
`
	f.filters = clusterWrite(t, f.dir, "filters.yaml", fmt.Sprintf(filters, 1))
	f.changedFilters = clusterWrite(t, f.dir, "changed-filters.yaml", fmt.Sprintf(filters, 2))
	return f
}

func clusterNewKey(t *testing.T) string {
	t.Helper()
	key, _, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func clusterKeyHash(key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func (f clusterFixture) seed(t *testing.T, name string, statements ...string) string {
	t.Helper()
	path := filepath.Join(f.dir, name+".duckdb")
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range statements {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f.snapshots[path] = clusterDigest(t, path)
	return path
}

func clusterDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func (f clusterFixture) verifySnapshots(t *testing.T) {
	t.Helper()
	for path, want := range f.snapshots {
		if got := clusterDigest(t, path); got != want {
			t.Errorf("snapshot changed: %s", path)
		}
	}
}

type clusterCert struct {
	cert, key string
	pair      tls.Certificate
}

func clusterCertificates(t *testing.T, dir string) (string, *x509.CertPool, clusterCert, clusterCert, clusterCert) {
	t.Helper()
	key := func() *ecdsa.PrivateKey {
		t.Helper()
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	sign := func(template, parent *x509.Certificate, subject, issuer *ecdsa.PrivateKey) []byte {
		t.Helper()
		cert, err := x509.CreateCertificate(rand.Reader, template, parent, &subject.PublicKey, issuer)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Curral E2E CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caKey := key()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sign(ca, ca, caKey, caKey)})
	caFile := clusterWrite(t, dir, "ca.pem", string(caPEM))
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("cannot parse generated CA")
	}
	leaf := func(serial int64, name, commonName, dns string, usage x509.ExtKeyUsage) clusterCert {
		t.Helper()
		cert := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: commonName},
			DNSNames: []string{dns}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		}
		k := key()
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sign(cert, ca, k, caKey)})
		keyDER, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		return clusterCert{
			cert: clusterWrite(t, dir, name+".pem", string(certPEM)),
			key:  clusterWrite(t, dir, name+"-key.pem", string(keyPEM)),
			pair: pair,
		}
	}
	return caFile, roots,
		leaf(2, "worker", "worker.test", "localhost", x509.ExtKeyUsageServerAuth),
		leaf(3, "gateway", "client.test", "gateway.test", x509.ExtKeyUsageClientAuth),
		leaf(4, "wrong-client", "gateway.test", "other.test", x509.ExtKeyUsageClientAuth)
}

func clusterWrite(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func clusterPorts(t *testing.T, n int) []string {
	t.Helper()
	// Hold all sockets until the full set is allocated to prevent reuse
	// within this test. The CLI needs to bind them itself.
	addrs := make([]string, 0, n)
	for range n {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		addrs = append(addrs, l.Addr().String())
	}
	return addrs
}

type clusterProcess struct {
	url, auditPath, logPath string
	exited                  chan struct{}
	waitErr                 error
	stop                    func()
}

func (f clusterFixture) start(t *testing.T, verb, label, address, catalog, filters string, cert clusterCert, extra ...string) *clusterProcess {
	t.Helper()
	p := &clusterProcess{
		url: "http://" + address, auditPath: filepath.Join(f.dir, label+".jsonl"),
		logPath: filepath.Join(f.dir, label+".log"), exited: make(chan struct{}),
	}
	args := []string{"-test.run=^TestClusterCLIProcess$", "--", verb,
		"--listen", address, "--catalog", catalog, "--users", f.users, "--policy", f.policy,
		"--policy-masks-query", "data.curral.masks", "--row-filters", filters,
		"--audit-log", p.auditPath, "--query-timeout", "10s",
	}
	if !slices.ContainsFunc(extra, func(arg string) bool {
		return arg == "--worker-resources" || strings.HasPrefix(arg, "--worker-resources=")
	}) {
		args = append(args, "--threads", "2")
	}
	if verb == "quota-coordinator" {
		args = []string{"-test.run=^TestClusterCLIProcess$", "--", verb, "--listen", address}
	}
	if verb == "serve" {
		args = append(args, "--audit-sql", "hash", "--schema-cache-ttl", "0")
	} else {
		args = append(args, "--cluster-ca", f.ca, "--cluster-cert", cert.cert, "--cluster-key", cert.key)
	}
	if verb == "worker" {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatal(err)
		}
		p.url = "https://localhost:" + port
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(p.logPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	cmd := exec.CommandContext(ctx, binary, append(args, extra...)...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "CURRAL_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, clusterE2EChild+"=1", "GOMAXPROCS=2")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	err = cmd.Start()
	logFile.Close()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	p.stop = func() {
		defer cancel()
		select {
		case <-p.exited:
		default:
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-p.exited:
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				<-p.exited
			}
		}
	}
	t.Cleanup(func() {
		p.stop()
		if t.Failed() {
			log, _ := os.ReadFile(p.logPath)
			t.Logf("%s logs:\n%s", label, log)
		}
	})
	return p
}

func (p *clusterProcess) ready(t *testing.T, client *http.Client, path string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	var last string
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			data, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && readErr == nil {
				return data
			}
			last = fmt.Sprintf("HTTP %d %.256s (%v)", resp.StatusCode, data, readErr)
		} else {
			last = err.Error()
		}
		select {
		case <-p.exited:
			t.Fatalf("%s exited before readiness: %v", p.url, p.waitErr)
		case <-ctx.Done():
			t.Fatalf("%s%s did not become ready: %s", p.url, path, last)
		case <-tick.C:
		}
	}
}

func (p *clusterProcess) rejectStartup(t *testing.T) {
	t.Helper()
	select {
	case <-p.exited:
		log, err := os.ReadFile(p.logPath)
		if err != nil || p.waitErr == nil || !bytes.Contains(log, []byte("cluster agreement failed")) {
			t.Fatalf("expected a cluster agreement startup error: exit=%v log=%s (%v)", p.waitErr, log, err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("gateway did not reject the divergent worker at registration")
	}
}

func clusterHTTPClient(t *testing.T, roots *x509.CertPool, cert *tls.Certificate) *http.Client {
	t.Helper()
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	tr := &http.Transport{TLSClientConfig: cfg, DisableCompression: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{
		Transport: tr, Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type clusterReadiness struct {
	Version    int    `json:"version"`
	Revision   string `json:"revision"`
	WorkerID   string `json:"worker_id"`
	InstanceID string `json:"instance_id"`
	Capacity   int    `json:"capacity"`
}

func clusterWorkerReady(t *testing.T, p *clusterProcess, client *http.Client, id string) clusterReadiness {
	t.Helper()
	var ready clusterReadiness
	clusterDecode(t, p.ready(t, client, "/readyz"), &ready)
	if ready.Version != 1 || ready.WorkerID != id || ready.Capacity != 1 ||
		!clusterHex(ready.InstanceID, 16) || !clusterHex(ready.Revision, 32) {
		t.Fatalf("invalid worker readiness: %+v", ready)
	}
	return ready
}

type clusterResponse struct {
	status           int
	headers, trailer http.Header
	body             []byte
}

func clusterRequest(t *testing.T, ctx context.Context, base, method, path, credential, body string, headers http.Header) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header = headers.Clone()
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	if credential != "" {
		r.Header.Set("Authorization", "Bearer "+credential)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func clusterCall(t *testing.T, client *http.Client, base, method, path, credential, body string, headers http.Header) clusterResponse {
	t.Helper()
	req := clusterRequest(t, t.Context(), base, method, path, credential, body, headers)
	return clusterReadResponse(t, client, req)
}

func clusterReadResponse(t *testing.T, client *http.Client, req *http.Request) clusterResponse {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || len(b) >= 1<<20 {
		t.Fatalf("%s %s response exceeded bounds or failed: %v (HTTP %d)", req.Method, req.URL.Path, err, resp.StatusCode)
	}
	return clusterResponse{status: resp.StatusCode, headers: resp.Header, trailer: resp.Trailer, body: b}
}

func (r clusterResponse) expect(t *testing.T, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("HTTP %d, want %d: %.512q", r.status, status, r.body)
	}
	if r.headers.Get("X-Request-Id") == "" {
		t.Fatal("request ID missing")
	}
}

func clusterDecode(t *testing.T, body []byte, target any) {
	t.Helper()
	if err := json.Unmarshal(body, target); err != nil {
		t.Fatalf("decode %.512q: %v", body, err)
	}
}

func clusterSameBody(got, want []byte, contentType string) bool {
	if bytes.Equal(got, want) {
		return true
	}
	if !strings.HasPrefix(contentType, "application/json") {
		return false
	}
	decode := func(data []byte) (any, error) {
		var v any
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		err := decoder.Decode(&v)
		return v, err
	}
	left, leftErr := decode(got)
	right, rightErr := decode(want)
	return leftErr == nil && rightErr == nil && reflect.DeepEqual(left, right)
}

func checkClusterArrow(t *testing.T, name string, response clusterResponse) {
	t.Helper()
	_, privateTrailer := response.trailer["X-Curral-Complete"]
	if response.headers.Get("X-Curral-Statement-Type") != "SELECT" ||
		!reflect.DeepEqual(response.trailer.Values("X-Curral-Row-Count"), []string{"1"}) ||
		len(response.trailer.Values("X-Curral-Error")) != 0 || len(response.headers.Values("X-Curral-Complete")) != 0 ||
		privateTrailer {
		t.Fatalf("%s Arrow headers %v, trailers %v", name, response.headers, response.trailer)
	}
	source := bytes.NewReader(response.body)
	reader, err := ipc.NewReader(source)
	if err != nil {
		t.Fatalf("%s Arrow IPC reader: %v", name, err)
	}
	defer reader.Release()
	wantSchema := arrow.NewSchema([]arrow.Field{
		{Name: "exact", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "nil_value", Type: arrow.PrimitiveTypes.Int32, Nullable: true},
	}, nil)
	gotSchema := reader.Schema()
	if !gotSchema.Equal(wantSchema) || !gotSchema.Metadata().Equal(wantSchema.Metadata()) {
		t.Fatalf("%s Arrow schema: %v, want %v", name, gotSchema, wantSchema)
	}
	var rows int64
	var endMarker []byte
	for {
		offset := len(response.body) - source.Len()
		if !reader.Next() {
			endMarker = response.body[offset : len(response.body)-source.Len()]
			break
		}
		batch := reader.RecordBatch()
		exact := batch.Column(0).(*array.Int64)
		nullable := batch.Column(1).(*array.Int32)
		for i := range exact.Len() {
			if exact.IsNull(i) || exact.Value(i) != 9007199254740993 || !nullable.IsNull(i) {
				t.Fatalf("%s Arrow row %d: exact=%s, nil_value=%s", name, rows+int64(i), exact.ValueStr(i), nullable.ValueStr(i))
			}
			// The validity bitmap makes this slot logically null. A nonzero
			// physical value still reaches the client and may expose stale data.
			if nullable.Value(i) != 0 {
				t.Errorf("%s Arrow nil_value row %d exposes nonzero bytes in the NULL value slot", name, rows+int64(i))
			}
		}
		rows += batch.NumRows()
	}
	if reader.Err() != nil || source.Len() != 0 || rows != 1 {
		t.Fatalf("%s Arrow completion: decoded %d rows, %d trailing bytes, error %v", name, rows, source.Len(), reader.Err())
	}
	if !bytes.Equal(endMarker, []byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}) &&
		!bytes.Equal(endMarker, []byte{0, 0, 0, 0}) {
		t.Fatalf("%s Arrow IPC stream did not end with a complete end-of-stream marker", name)
	}
}

func clusterHex(s string, bytes int) bool {
	decoded, err := hex.DecodeString(s)
	return err == nil && len(decoded) == bytes && s == strings.ToLower(s)
}

func clusterIdentity(name string) http.Header {
	body := fmt.Sprintf(`{"subject":%q,"kind":"user"}`, name)
	return http.Header{"X-Curral-Execution-Context": {base64.RawURLEncoding.EncodeToString([]byte(body))}}
}

func (f clusterFixture) checkPrivate(t *testing.T, worker *clusterProcess, ready clusterReadiness, private *http.Client) {
	t.Helper()
	for name, cert := range map[string]*tls.Certificate{"missing client certificate": nil, "wrong SAN": &f.wrongClientCert.pair} {
		t.Run(name, func(t *testing.T) {
			client := clusterHTTPClient(t, f.roots, cert)
			resp, err := client.Get(worker.url + "/readyz")
			if err != nil {
				if e, ok := err.(net.Error); ok && e.Timeout() {
					t.Fatalf("mTLS rejection timed out: %v", err)
				}
				return // The listener can reject the handshake before HTTP.
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("worker accepted unauthorized readiness probe: HTTP %d", resp.StatusCode)
			}
		})
	}
	r := clusterCall(t, private, worker.url, http.MethodPost, "/v1/query", f.admin, `{"sql":"SELECT 1"}`, nil)
	if r.status != http.StatusNotFound {
		t.Fatalf("worker exposes the public query route: %d %s", r.status, r.body)
	}

	ticket := func() map[string]any {
		return map[string]any{
			"version": 1, "revision": ready.Revision, "worker_id": ready.WorkerID, "instance_id": ready.InstanceID,
			"request_id":  "private-" + strings.TrimPrefix(clusterNewKey(t), auth.APIKeyPrefix),
			"deadline_ms": time.Now().Add(7 * time.Second).UnixMilli(),
		}
	}
	principal := func() map[string]any {
		return map[string]any{
			"name": "partial", "method": "api_key", "issuer": "", "actor": "capped",
			"roles": []string{"viewer"}, "allowed_roles": []string{"viewer"}, "roles_before_ceiling": []string{"restricted", "viewer"},
			"attributes": map[string]string{}, "actor_max_concurrency": 0, "caller": nil,
			"identity": map[string]string{"subject": "partial", "kind": "user"},
		}
	}
	call := func(path string, payload map[string]any) clusterResponse {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return clusterCall(t, private, worker.url, http.MethodPost, path, "", string(body), nil)
	}
	execute := func(payload, user map[string]any) clusterResponse {
		t.Helper()
		payload["principal"] = user
		payload["client_ip"] = "127.0.0.1"
		payload["op"] = "query"
		payload["args"] = json.RawMessage(`{"sql":"SELECT id FROM orders","params":[],"database":"","format":"ndjson","dry_run":false,"max_rows":0}`)
		return call("/internal/v1/execute", payload)
	}
	valid := ticket()
	r = execute(valid, principal())
	if r.status != http.StatusOK || string(r.body) != "{\"id\":1}\n" ||
		r.trailer.Get("X-Curral-Complete") != ready.InstanceID+"/"+valid["request_id"].(string) {
		t.Fatalf("valid internal call: HTTP %d body %q trailers %v", r.status, r.body, r.trailer)
	}
	for _, tc := range []struct {
		name, field string
		value       any
		status      int
	}{
		{"revision mismatch", "revision", strings.Repeat("0", 64), http.StatusConflict},
		{"instance mismatch", "instance_id", strings.Repeat("0", 32), http.StatusConflict},
		{"expired", "deadline_ms", time.Now().Add(-time.Second).UnixMilli(), http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := ticket()
			payload[tc.field] = tc.value
			res := execute(payload, principal())
			if res.status != tc.status ||
				(tc.status == http.StatusConflict && res.headers.Get("X-Curral-Internal-Reject") != "1") {
				t.Fatalf("internal rejection: HTTP %d %s", res.status, res.body)
			}
		})
	}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"empty pre-ceiling roles", "roles_before_ceiling", []string{}},
		{"missing pre-ceiling roles", "roles_before_ceiling", nil},
		{"forged pre-ceiling roles", "roles_before_ceiling", []string{"viewer"}},
		{"forged effective roles", "roles", []string{"admin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := principal()
			if tc.value == nil {
				delete(user, tc.field)
			} else {
				user[tc.field] = tc.value
			}
			res := execute(ticket(), user)
			want := http.StatusForbidden
			if tc.value == nil {
				want = http.StatusBadRequest
			}
			if res.status != want || res.headers.Get("X-Curral-Internal-Reject") != "1" {
				t.Fatalf("malformed principal: HTTP %d %s", res.status, res.body)
			}
		})
	}
	t.Run("cancel ahead of execute", func(t *testing.T) {
		payload := ticket()
		for range 2 {
			cancelled := call("/internal/v1/cancel", payload)
			if cancelled.status != http.StatusOK {
				t.Fatalf("cancel: HTTP %d %s", cancelled.status, cancelled.body)
			}
			var got map[string]string
			clusterDecode(t, cancelled.body, &got)
			if got["request_id"] != payload["request_id"] || got["instance_id"] != ready.InstanceID {
				t.Fatalf("cancel confirmation: %s", cancelled.body)
			}
		}
		late := execute(payload, principal())
		if late.status != http.StatusConflict || late.headers.Get("X-Curral-Internal-Reject") != "1" {
			t.Fatalf("late execution was not rejected: HTTP %d %s", late.status, late.body)
		}
	})
}

func clusterAudit(t *testing.T, path string) []audit.Event {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var events []audit.Event
	for ln := range bytes.SplitSeq(data[:bytes.LastIndexByte(data, '\n')+1], []byte("\n")) {
		if len(ln) != 0 {
			var event audit.Event
			clusterDecode(t, ln, &event)
			events = append(events, event)
		}
	}
	return events
}

type clusterAuditExpectation struct {
	user, actor, sql string
}

func checkClusterAudit(t *testing.T, gateway *clusterProcess, workers map[string]string, revision string, requests map[string]clusterAuditExpectation) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		byRequest := make(map[string]audit.Event)
		counts := make(map[string]int)
		for worker, path := range workers {
			for _, ev := range clusterAudit(t, path) {
				want, exists := requests[ev.RequestID]
				if !exists || ev.Event != "query" {
					continue
				}
				if _, exists := byRequest[ev.RequestID]; exists {
					t.Fatalf("duplicate worker query audit for %s", ev.RequestID)
				}
				if ev.WorkerID != worker || ev.ClusterRevision != revision || ev.User != want.user || ev.Actor != want.actor ||
					ev.Status != 200 || ev.Rows != 1 || ev.SQL != "" || ev.SQLSHA256 != clusterKeyHash(want.sql) ||
					!clusterHex(ev.PolicySHA256, 32) {
					t.Fatalf("incorrect worker query audit: %+v", ev)
				}
				byRequest[ev.RequestID] = ev
				counts[worker]++
			}
		}
		dispatched := make(map[string]bool)
		for _, ev := range clusterAudit(t, gateway.auditPath) {
			worker, ok := byRequest[ev.RequestID]
			if !ok || ev.Event != "dispatch" {
				continue
			}
			if dispatched[ev.RequestID] || ev.WorkerID != worker.WorkerID || ev.ClusterRevision != revision ||
				ev.User != worker.User || ev.Actor != worker.Actor || ev.Status != 200 || ev.SQL != "" {
				t.Fatalf("incorrect gateway dispatch audit: %+v", ev)
			}
			dispatched[ev.RequestID] = true
		}
		if len(dispatched) == len(requests) {
			if len(counts) != len(workers) {
				t.Fatalf("query requests did not reach both workers: %v", counts)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit correlation timed out: %d worker events and %d dispatches for %d queries", len(byRequest), len(dispatched), len(requests))
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (f clusterFixture) checkStream(t *testing.T, client *http.Client, gateway string) {
	t.Helper()
	const maxRows = 4096
	for _, compression := range []string{"identity", "gzip"} {
		t.Run(compression, func(t *testing.T) {
			body := fmt.Sprintf(`{"sql":"SELECT id,payload FROM stream_rows ORDER BY id","format":"ndjson","max_rows":%d}`, maxRows)
			headers := http.Header{"Accept-Encoding": {compression}}
			resp, err := client.Do(clusterRequest(t, t.Context(), gateway, http.MethodPost, "/v1/query", f.admin, body, headers))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
				t.Fatalf("stream HTTP %d: %s", resp.StatusCode, b)
			}
			if resp.Header.Get("X-Curral-Max-Rows") != fmt.Sprint(maxRows) ||
				resp.Header.Get("X-Curral-Statement-Type") != "SELECT" ||
				resp.ContentLength != -1 || resp.Header.Get("X-Curral-Complete") != "" {
				t.Fatalf("stream headers: %v", resp.Header)
			}
			var input io.Reader = resp.Body
			if compression == "gzip" {
				if resp.Header.Get("Content-Encoding") != "gzip" {
					t.Fatalf("gzip header missing: %v", resp.Header)
				}
				reader, err := gzip.NewReader(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				input = reader
			}
			rows := bufio.NewScanner(input)
			count := 0
			for rows.Scan() {
				var row struct {
					ID      int    `json:"id"`
					Payload string `json:"payload"`
				}
				clusterDecode(t, rows.Bytes(), &row)
				if row.ID != count || row.Payload != strings.Repeat("x", 512) {
					t.Fatalf("corrupt or missing row at index %d; ID %d, payload length %d", count, row.ID, len(row.Payload))
				}
				count++
				if count%512 == 0 {
					time.Sleep(5 * time.Millisecond)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if count != maxRows || resp.Trailer.Get("X-Curral-Row-Count") != fmt.Sprint(maxRows) ||
				resp.Trailer.Get("X-Curral-Error") != "row limit reached" {
				t.Fatalf("stream ended after %d rows with trailers %v", count, resp.Trailer)
			}
			if _, leaked := resp.Trailer["X-Curral-Complete"]; leaked {
				t.Fatalf("private trailer leaked: %v", resp.Trailer)
			}
		})
	}
}

const (
	clusterMixedSQL  = "SELECT stream_rows.id, payload FROM range(8) CROSS JOIN stream_rows"
	clusterMixedRows = 8 * 8192
)

func (f clusterFixture) checkMixedLoad(t *testing.T, public *http.Client, gateway, workerA, workerB *clusterProcess) {
	t.Helper()
	// Bound the entire admission phase below the fixture's 10s query
	// deadline, so a slot cannot legitimately free up through expiry.
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DisableCompression: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	defer transport.CloseIdleConnections()
	slow := &http.Client{Transport: transport}
	open := func() (string, io.ReadCloser) {
		t.Helper()
		body := fmt.Sprintf(`{"sql":%q,"format":"ndjson","max_rows":%d}`, clusterMixedSQL, clusterMixedRows)
		req := clusterRequest(t, ctx, gateway.url, http.MethodPost, "/v1/query", f.admin, body, nil)
		resp, err := slow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		id := resp.Header.Get("X-Request-Id")
		if resp.StatusCode != http.StatusOK || id == "" {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			t.Fatalf("opening paused stream: HTTP %d, request ID %q, body %q", resp.StatusCode, id, body)
		}
		// One intact row proves the worker started streaming. Stop reading
		// here so the 32 MiB bounded result backs up across the relay.
		first, err := bufio.NewReader(resp.Body).ReadSlice('\n')
		if err != nil {
			t.Fatalf("read first row of %s: %v", id, err)
		}
		var row struct {
			Payload string `json:"payload"`
		}
		clusterDecode(t, first, &row)
		if row.Payload != strings.Repeat("x", 512) {
			t.Fatal("paused stream returned an unexpected row")
		}
		return id, resp.Body
	}
	wantDispatch := make(map[string]int)
	watch := func(id string, status int) {
		t.Helper()
		if id == "" || wantDispatch[id] != 0 {
			t.Fatalf("missing or reused request ID %q", id)
		}
		wantDispatch[id] = status
	}
	short := func() clusterResponse {
		t.Helper()
		req := clusterRequest(t, ctx, gateway.url, http.MethodPost, "/v1/query", f.admin, `{"sql":"SELECT 1 AS n","format":"ndjson"}`, nil)
		started := time.Now()
		res := clusterReadResponse(t, public, req)
		t.Logf("short probe HTTP %d in %s", res.status, time.Since(started))
		watch(res.headers.Get("X-Request-Id"), res.status)
		return res
	}
	checkShort := func(res clusterResponse) string {
		t.Helper()
		res.expect(t, http.StatusOK)
		if string(res.body) != "{\"n\":1}\n" || res.trailer.Get("X-Curral-Row-Count") != "1" {
			t.Fatalf("short query body %q, trailers %v", res.body, res.trailer)
		}
		return res.headers.Get("X-Request-Id")
	}
	checkBusy := func(res clusterResponse) {
		t.Helper()
		res.expect(t, http.StatusServiceUnavailable)
		if res.headers.Get("Retry-After") != "1" {
			t.Fatalf("busy response headers %v", res.headers)
		}
	}

	firstID, first := open()
	watch(firstID, 499)
	whileOneHeld := checkShort(short())
	secondID, second := open()
	watch(secondID, 499)
	checkBusy(short())

	if err := first.Close(); err != nil {
		t.Fatalf("disconnect first stream: %v", err)
	}
	// The gateway can still hold the reservation while it confirms worker
	// cleanup. Retry only rejected short probes until that slot returns.
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	recovered := short()
	for recovered.status == http.StatusServiceUnavailable {
		checkBusy(recovered)
		select {
		case <-ctx.Done():
			t.Fatal("cancelled stream's slot did not return while the other stream was paused")
		case <-tick.C:
		}
		recovered = short()
	}
	afterCancel := checkShort(recovered)
	if err := second.Close(); err != nil {
		t.Fatalf("disconnect second stream: %v", err)
	}

	paths := map[string]string{"a": workerA.auditPath, "b": workerB.auditPath}
	dispatches := checkClusterMixedAudit(t, gateway.auditPath, paths, wantDispatch)
	firstWorker := dispatches[firstID].WorkerID
	secondWorker := dispatches[secondID].WorkerID
	if firstWorker == secondWorker || dispatches[whileOneHeld].WorkerID != secondWorker ||
		dispatches[afterCancel].WorkerID != firstWorker {
		t.Fatalf("worker routing: first paused=%q, short while paused=%q, second paused=%q, short after cancel=%q",
			firstWorker, dispatches[whileOneHeld].WorkerID, secondWorker, dispatches[afterCancel].WorkerID)
	}
}

func checkClusterMixedAudit(t *testing.T, gatewayPath string, paths map[string]string, wantDispatch map[string]int) map[string]audit.Event {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	streamHash := clusterKeyHash(clusterMixedSQL)
	needed := 0
	for _, status := range wantDispatch {
		if status != http.StatusServiceUnavailable {
			needed++
		}
	}
	for {
		dispatches := make(map[string]audit.Event)
		for _, ev := range clusterAudit(t, gatewayPath) {
			want := wantDispatch[ev.RequestID]
			if ev.Event != "dispatch" || want == 0 {
				continue
			}
			if _, dup := dispatches[ev.RequestID]; dup || ev.Status != want || (want == 503) != (ev.WorkerID == "") {
				t.Fatalf("unexpected mixed-load dispatch: %+v", ev)
			}
			dispatches[ev.RequestID] = ev
		}
		queries := make(map[string]audit.Event)
		for worker, path := range paths {
			for _, ev := range clusterAudit(t, path) {
				if ev.Event != "query" {
					continue
				}
				want := wantDispatch[ev.RequestID]
				if want == 0 && ev.SQLSHA256 != streamHash {
					continue
				}
				if _, dup := queries[ev.RequestID]; dup || ev.WorkerID != worker {
					t.Fatalf("duplicate or misattributed mixed-load execution: %+v", ev)
				}
				switch want {
				case 499:
					// The worker keeps HTTP 200 in the audit status after
					// committing headers. A partial result with an error
					// records the interruption, paired with gateway 499.
					if ev.SQLSHA256 != streamHash || ev.Error == "" || ev.Rows >= clusterMixedRows {
						t.Fatalf("paused worker query did not end early: %+v", ev)
					}
				case http.StatusOK:
					if ev.Status != http.StatusOK || ev.Rows != 1 || ev.Error != "" {
						t.Fatalf("short worker query failed: %+v", ev)
					}
				default:
					t.Fatalf("worker executed an undispatched or duplicate query: %+v", ev)
				}
				queries[ev.RequestID] = ev
			}
		}
		if len(dispatches) == len(wantDispatch) && len(queries) == needed {
			for id, ev := range queries {
				if ev.WorkerID != dispatches[id].WorkerID {
					t.Fatalf("request %s executed on %q, dispatched to %q", id, ev.WorkerID, dispatches[id].WorkerID)
				}
			}
			return dispatches
		}
		select {
		case <-deadline.C:
			t.Fatalf("mixed-load audit incomplete: %d/%d dispatches, %d/%d executions", len(dispatches), len(wantDispatch), len(queries), needed)
		case <-tick.C:
		}
	}
}
