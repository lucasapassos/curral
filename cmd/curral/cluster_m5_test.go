package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/config"
)

func signedFixture(t *testing.T, dir, catalog string) (string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	key := clusterWrite(t, dir, "sign.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})))
	public := clusterWrite(t, dir, "verify.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})))
	path := filepath.Join(dir, "signed.json")
	args := []string{"--private-key", key, "--manifest", path, "--catalog", catalog}
	if err := runSnapshotManifest(args); err != nil {
		t.Fatal(err)
	}
	if err := runSnapshotManifest(args); err == nil {
		t.Fatal("overwrote existing file")
	}
	return path, public
}

func TestSignedSnapshot(t *testing.T) {
	dir := t.TempDir()
	db := clusterWrite(t, dir, "snap.duckdb", "01234567DUCKdata")
	catalog := clusterWrite(t, dir, "catalog.yaml", "databases:\n  - name: sales\n    path: "+db+"\n    options: {READ_ONLY: true}\ndefault: sales\n")
	path, pub := signedFixture(t, dir, catalog)
	cat, err := config.LoadCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	definitions, _, err := verifyClusterCatalog(t.Context(), cat)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSnapshotManifest(path, pub, cat.Default, definitions); err != nil {
		t.Fatal(err)
	}
	definitions[0]["snapshot_sha256"] = strings.Repeat("0", 64)
	if checkSnapshotManifest(path, pub, cat.Default, definitions) == nil {
		t.Fatal("accepted divergent snapshot")
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if err := runSnapshotManifest([]string{"--manifest", path, "--public-key", pub}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-6] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifySnapshotSignature(path, pub); err == nil {
		t.Fatal("accepted modified signature")
	}
}

func TestClusterM5Flags(t *testing.T) {
	for _, mode := range []string{"gateway", "worker"} {
		base := clusterPoolTestArgs(t, mode)
		epoch := "--quota-epoch=" + strings.Repeat("a", 32)
		url := "--quota-coordinator=https://localhost:9537"
		if _, err := parseClusterFlags(mode, append(base, url, epoch)); err != nil {
			t.Fatal(err)
		}
		for _, extra := range [][]string{{url}, {epoch}, {url, "--quota-epoch=abcd"}, {url, epoch, "--max-active-per-identity=1"}, {"--quota-coordinator=http://localhost:9000", epoch}, {"--snapshot-manifest=alone"}} {
			if _, err := parseClusterFlags(mode, append(base, extra...)); err == nil {
				t.Fatal("accepted", extra)
			}
		}
	}
}

func TestGatewayJournalFlags(t *testing.T) {
	url := "--quota-coordinator=https://localhost:9537"
	epoch := "--quota-epoch=" + strings.Repeat("a", 32)
	dir := filepath.Join(t.TempDir(), "journal")
	journal := "--gateway-journal=" + dir
	for _, mode := range []string{"gateway", "worker"} {
		base := clusterPoolTestArgs(t, mode)
		f, err := parseClusterFlags(mode, append(base, url, epoch, journal))
		if mode == "worker" {
			if err == nil {
				t.Fatal("worker accepted gateway journal")
			}
			continue
		}
		if err != nil || f.gatewayJournal != dir {
			t.Fatalf("gateway journal configuration failed: %v", err)
		}
		for _, args := range [][]string{{journal}, {url, epoch, journal, journal}, {url, epoch, "--gateway-journal=relative"}} {
			if _, err := parseClusterFlags(mode, append(base, args...)); err == nil {
				t.Fatal("accepted invalid journal configuration")
			}
		}
	}
}

// Two independent gateway processes must agree on both the outer key cap
// and the stricter group discovered by the workers after inspection.
func TestClusterM5(t *testing.T) {
	if testing.Short() || os.Getenv("CURRAL_CLUSTER_MIXED_LOAD") != "1" {
		t.Skip("set CURRAL_CLUSTER_MIXED_LOAD=1")
	}
	f, partner, _, _ := m4Fixture(t)
	ports := clusterPorts(t, 7)
	startCoordinator := func(name string) (*clusterProcess, string) {
		epochFile := filepath.Join(f.dir, name+".epoch")
		process := f.start(t, "quota-coordinator", name, ports[0], "", "", f.workerCert, "--gateway-name", "gateway.test", "--epoch-file", epochFile)
		until := time.Now().Add(10 * time.Second)
		for time.Now().Before(until) {
			data, err := os.ReadFile(epochFile)
			if err == nil {
				return process, strings.TrimSpace(string(data))
			}
			select {
			case <-process.exited:
				t.Fatal("coordinator exited")
			case <-time.After(25 * time.Millisecond):
			}
		}
		t.Fatal("missing coordinator epoch")
		return nil, ""
	}
	coordinator, epoch := startCoordinator("first")
	_, port, err := net.SplitHostPort(ports[0])
	if err != nil {
		t.Fatal(err)
	}
	flags := append(m4Flags(), "--quota-coordinator", "https://localhost:"+port, "--quota-epoch", epoch)
	a := f.m4Worker(t, "a", "a", ports[1], flags)
	b := f.m4Worker(t, "b", "b", ports[2], flags)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	clusterWorkerReady(t, a, private, "a")
	clusterWorkerReady(t, b, private, "b")
	path, key := signedFixture(t, f.dir, f.catalog)
	startGateway := func(label string, i int) *clusterProcess {
		g := f.start(t, "gateway", label, ports[i], f.catalog, f.filters, f.gatewayCert, append(flags, "--worker", "a="+a.url, "--worker", "b="+b.url, "--snapshot-manifest", path, "--snapshot-public-key", key, "--metrics-listen", ports[i+2])...)
		g.ready(t, public, "/readyz")
		return g
	}
	first, second := startGateway("gateway-one", 3), startGateway("gateway-two", 4)
	query := func(key, subject, sql string) clusterResponse {
		return clusterCall(t, public, second.url, http.MethodPost, "/v1/query", key, sql, clusterIdentity(subject))
	}
	waitRelease := func(key, subject, sql, row string) {
		until := time.Now().Add(5 * time.Second)
		for {
			r := query(key, subject, sql)
			if r.status != 429 || time.Now().After(until) {
				mixedExpectRow(t, r, row)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	_, stream := m4Pause(t, first, f.uncapped, "viewer")
	mixedWaitMetrics(t, public, "http://"+ports[5], map[string]float64{`curral_gateway_worker_active{worker="b"}`: 1, `curral_gateway_worker_ready{worker="a"}`: 1, "curral_gateway_inventory_generation": 1})
	mixedRefusal(t, query(f.uncapped, "partial", m4ProtectedQuery), 429)
	stream.Close()
	waitRelease(f.uncapped, "partial", m4ProtectedQuery, m4ProtectedRow)
	_, stream = m4Pause(t, first, f.uncapped, "group-interactive")
	mixedRefusal(t, query(partner, "group-batch", m4GroupQuery), 429)
	stream.Close()
	waitRelease(partner, "group-batch", m4GroupQuery, "{\"id\":0}\n")
	first.stop()
	waitRelease(partner, "partial", m4ProtectedQuery, m4ProtectedRow)
	coordinator.stop()
	unavailable := func() {
		clusterCall(t, public, second.url, http.MethodGet, "/readyz", "", "", nil).expect(t, 503)
		mixedRefusal(t, query(partner, "partial", m4ProtectedQuery), 503)
	}
	unavailable()
	_, newEpoch := startCoordinator("replacement")
	if newEpoch == epoch {
		t.Fatal("coordinator reused boot ID")
	}
	unavailable()
	second.stop()
	a.stop()
	b.stop()
	if len(clusterAudit(t, second.auditPath)) == 0 {
		t.Fatal("missing gateway audit")
	}
	f.verifySnapshots(t)
}
