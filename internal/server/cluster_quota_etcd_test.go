package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestEtcdQuotaTokenAndReadiness(t *testing.T) {
	store := &quotaEtcdFixture{}
	cfg := quotaEtcdTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token.123" {
			w.WriteHeader(401)
			return
		}
		store.serve(w, r)
	})
	if _, err := InitializeQuotaEtcd(cfg); err == nil {
		t.Fatal("missing token accepted")
	}
	cfg.TokenFile = filepath.Join(t.TempDir(), "token")
	for _, bad := range []string{"", "\n", "token.123\r", "token.123\n\n", "token.123\r\nInjected: true", "a b", strings.Repeat("a", 4097)} {
		if err := os.WriteFile(cfg.TokenFile, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.connect(); err == nil || strings.Contains(err.Error(), "token.123") {
			t.Fatal("token validation or disclosure")
		}
	}
	if err := os.WriteFile(cfg.TokenFile, []byte("token.123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeQuotaEtcd(cfg); err != nil {
		t.Fatal(err)
	}
	h, _, err := NewEtcdQuotaCoordinator("localhost", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.(*quotaCoordinator).store.transport.CloseIdleConnections)
	probe := QuotaEtcdReadiness(h)
	check := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		probe.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != want || w.Body.Len() != 0 {
			t.Fatalf("%s %s got %d", method, path, w.Code)
		}
	}
	check("GET", "/readyz", 200)
	check("POST", "/readyz", 404)
	check("GET", "/readyz?debug", 404)
	check("POST", quotaRPCPath, 404)
	store.mu.Lock()
	writes := store.writes
	original := store.kv
	store.kv.Value = (&quotaCoordinator{epoch: quotaID()}).snapshot(1)
	store.mu.Unlock()
	if writes != 1 {
		t.Fatal("probe wrote state")
	}
	check("GET", "/readyz", 503)
	store.mu.Lock()
	store.kv = original
	store.kv.Lease = 1
	store.mu.Unlock()
	check("GET", "/readyz", 503)
	store.mu.Lock()
	store.kv = etcdKV{}
	store.mu.Unlock()
	check("GET", "/readyz", 503)
}

// Exercise the JSON gateway over verified mutual TLS, including omitted
// protobuf defaults and a commit whose response cannot be trusted.
type quotaEtcdFixture struct {
	mu        sync.Mutex
	kv        etcdKV
	writes    int
	ambiguous bool
}

func (f *quotaEtcdFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	header := func() etcdHeader { return etcdHeader{Cluster: 7, Revision: f.kv.Mod, Term: 1, Member: 2} }
	switch r.URL.Path {
	case "/v3/kv/range":
		var req map[string][]byte
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req) != 1 || string(req["key"]) != "/quota" {
			w.WriteHeader(400)
			return
		}
		reply := etcdRange{Header: header()}
		if f.kv.Version > 0 {
			reply.Count = 1
			reply.KVs = []etcdKV{f.kv}
		}
		_ = json.NewEncoder(w).Encode(reply)
	case "/v3/kv/txn":
		f.writes++
		var req struct {
			Compare []map[string]string
			Success []struct {
				Put etcdKV `json:"request_put"`
			}
			Failure []struct {
				Read struct {
					Key   []byte
					Count bool `json:"count_only"`
				} `json:"request_range"`
			}
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Compare) != 1 || len(req.Success) != 1 || len(req.Failure) != 1 ||
			string(req.Success[0].Put.Key) != "/quota" || string(req.Failure[0].Read.Key) != "/quota" || !req.Failure[0].Read.Count {
			w.WriteHeader(400)
			return
		}
		cmp := req.Compare[0]
		if cmp["key"] != "L3F1b3Rh" || cmp["result"] != "EQUAL" {
			w.WriteHeader(400)
			return
		}
		init := cmp["target"] == "VERSION" && cmp["version"] == "0"
		if !(init && f.kv.Version == 0 || cmp["target"] == "MOD" && cmp["mod_revision"] == fmt.Sprint(f.kv.Mod) && f.kv.Version > 0) {
			_ = json.NewEncoder(w).Encode(map[string]any{"header": header(), "responses": []any{map[string]any{"response_range": map[string]string{"count": "1"}}}})
			return
		}
		f.kv.Mod++
		if init {
			f.kv.Created = f.kv.Mod
		}
		f.kv.Version++
		f.kv.Key = req.Success[0].Put.Key
		f.kv.Value = req.Success[0].Put.Value
		if f.ambiguous {
			_, _ = w.Write([]byte(`{"succeeded":true}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"header": header(), "succeeded": true, "responses": []any{map[string]any{"response_put": map[string]any{"header": header()}}}})
	default:
		w.WriteHeader(404)
	}
}

func quotaEtcdTestConfig(t *testing.T, h http.HandlerFunc) QuotaEtcdConfig {
	t.Helper()
	cfg, origin := poolTestWorker(t, h)
	pair := cfg.ClientTLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	return QuotaEtcdConfig{Endpoints: origin, Key: "/quota", CA: certPath, Cert: certPath, KeyFile: keyPath}
}

func TestEtcdQuotaInterruptedBodies(t *testing.T) {
	epoch := quotaID()
	store := &quotaEtcdFixture{kv: etcdKV{
		Key: []byte("/quota"), Created: 1, Mod: 1, Version: 1,
		Value: (&quotaCoordinator{epoch: epoch}).snapshot(1),
	}}
	var ranges atomic.Int32
	cfg := quotaEtcdTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/kv/txn" {
			// Commit normally, then close short of the declared body size.
			w.Header().Set("Content-Length", "4096")
		} else {
			ranges.Add(1)
		}
		store.serve(w, r)
	})
	e, err := cfg.connect()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.transport.CloseIdleConnections)
	tr := e.transport
	if tr.DialContext == nil || tr.TLSHandshakeTimeout <= 0 || tr.TLSHandshakeTimeout > etcdRangeTimeout || tr.MaxConnsPerHost != 1 {
		t.Fatal("unbounded etcd connection setup")
	}

	var calls atomic.Int32
	first := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v3/kv/range" {
			t.Error("transaction failed over")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "128")
		_, _ = w.Write([]byte(`{"header":`))
	}))
	first.TLS = &tls.Config{
		Certificates: tr.TLSClientConfig.Certificates, ClientCAs: tr.TLSClientConfig.RootCAs,
		ClientAuth: tls.RequireAndVerifyClientCert,
	}
	first.StartTLS()
	t.Cleanup(first.Close)
	e.origins = []string{strings.Replace(first.URL, "127.0.0.1", "localhost", 1), cfg.Endpoints}

	q := quotaRPC{Epoch: epoch, Revision: quotaDigest("rev"), Op: "acquire", Admission: quotaAdmission{User: quotaDigest("user")}}
	if id, status := e.apply(t.Context(), epoch, q); id != "" || status != http.StatusServiceUnavailable {
		t.Fatalf("ambiguous grant returned %q, status %d", id, status)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if calls.Load() != 1 || ranges.Load() != 1 || store.writes != 1 || store.kv.Version != 2 {
		t.Fatalf("expected one failed range, one successful range and one commit, got %d, %d, %d (version %d)", calls.Load(), ranges.Load(), store.writes, store.kv.Version)
	}
}

func TestEtcdQuotaReplicas(t *testing.T) {
	store := &quotaEtcdFixture{}
	cfg := quotaEtcdTestConfig(t, store.serve)
	if _, _, err := NewEtcdQuotaCoordinator("localhost", cfg); err == nil {
		t.Fatal("created missing state")
	}
	epoch, err := InitializeQuotaEtcd(cfg)
	if err != nil || !quotaHex(epoch, 32) {
		t.Fatal("init", err)
	}
	if id, err := InitializeQuotaEtcd(cfg); err == nil || id != "" {
		t.Fatal("overwrote ledger")
	}
	replica := func() *quotaClient {
		h, id, err := NewEtcdQuotaCoordinator("localhost", cfg)
		if err != nil || id != epoch {
			t.Fatal("load", err)
		}
		t.Cleanup(h.(*quotaCoordinator).store.transport.CloseIdleConnections)
		client, origin := poolTestWorker(t, h.ServeHTTP)
		client.QuotaCoordinator, client.QuotaEpoch = origin, epoch
		return quotaTestClient(t, client)
	}
	a, b := replica(), replica()
	ctx := t.Context()
	if !a.ready(ctx) {
		t.Fatal("pin revision")
	}
	var wg sync.WaitGroup
	winners := make(chan string, 2)
	for _, client := range []*quotaClient{a, b} {
		wg.Go(func() {
			id, err := client.rpc(ctx, quotaRPC{Op: "acquire", Admission: quotaAdmission{User: quotaID() + quotaID(), Actor: quotaDigest("actor"), KeyLimit: 1}, Group: quotaDigest("entry"), Max: 1})
			if err == nil {
				winners <- id
			} else if err != errConcurrency {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Fatalf("winners %d", len(winners))
	}
	winner := <-winners
	rpc := func(c *quotaClient, q quotaRPC, want error) string {
		t.Helper()
		id, err := c.rpc(ctx, q)
		if err != want {
			t.Fatalf("%s got %v want %v", q.Op, err, want)
		}
		return id
	}
	group := quotaDigest("inspect")
	rpc(b, quotaRPC{Op: "inspect", Lease: winner, Group: group, Max: 1}, nil)
	c := replica()
	other := quotaRPC{Op: "acquire", Admission: quotaAdmission{User: quotaDigest("other")}}
	blocked := other
	blocked.Admission.Actor = quotaDigest("actor")
	rpc(c, blocked, errConcurrency)
	for _, g := range []string{group, quotaDigest("entry")} {
		blocked = other
		blocked.Group = g
		rpc(c, blocked, errConcurrency)
	}
	peer := rpc(c, other, nil)
	inspect := quotaRPC{Op: "inspect", Lease: peer, Group: group, Max: 2}
	rpc(a, inspect, errConcurrency)
	release := quotaRPC{Op: "release", Lease: winner}
	c.revision = strings.Repeat("b", 64)
	rpc(c, release, errQuotaUnavailable)
	c.revision = a.revision
	c.epoch = quotaID()
	rpc(c, release, errQuotaUnavailable)
	rpc(a, blocked, errConcurrency)
	rpc(a, release, nil)
	rpc(b, release, nil)
	rpc(replica(), inspect, errQuotaUnavailable)
	store.mu.Lock()
	store.ambiguous = true
	before := store.writes
	store.mu.Unlock()
	lost := quotaRPC{Op: "acquire", Admission: quotaAdmission{User: quotaDigest("lost"), Fallback: 1}}
	rpc(a, lost, errQuotaUnavailable)
	store.mu.Lock()
	store.ambiguous = false
	delta := store.writes - before
	store.mu.Unlock()
	if delta != 1 {
		t.Fatal("ambiguous admission replayed")
	}
	rpc(b, lost, errConcurrency)
	store.mu.Lock()
	store.kv.Value[0] ^= 1
	store.mu.Unlock()
	if b.ready(ctx) {
		t.Fatal("ready with corrupt ledger")
	}
	rpc(a, other, errQuotaUnavailable)
	if _, _, err := NewEtcdQuotaCoordinator("localhost", cfg); err == nil {
		t.Fatal("restart accepted corruption")
	}
}

func TestEtcdQuotaValidation(t *testing.T) {
	f := &quotaEtcdFixture{}
	cfg := quotaEtcdTestConfig(t, f.serve)
	for _, origin := range []string{"http://localhost", "https://user:pass@localhost", "https://localhost/", "https://localhost?", "https://localhost#foo", "https://localhost:0", cfg.Endpoints + ",", strings.Repeat(cfg.Endpoints+",", 8) + cfg.Endpoints} {
		bad := cfg
		bad.Endpoints = origin
		if _, err := bad.connect(); err == nil {
			t.Error("accepted invalid origin")
		}
	}
	for _, key := range []string{"", "/", "relative", "//quota", "/a/../quota", "/quota/", "/quota\n"} {
		bad := cfg
		bad.Key = key
		if _, err := bad.connect(); err == nil {
			t.Error("accepted invalid key")
		}
	}
	for _, bad := range []QuotaEtcdConfig{
		{Endpoints: strings.ReplaceAll(cfg.Endpoints, "localhost", "127.0.0.1"), Key: cfg.Key, CA: cfg.CA, Cert: cfg.Cert, KeyFile: cfg.KeyFile},
		{Endpoints: cfg.Endpoints, Key: cfg.Key, CA: cfg.CA, Cert: cfg.Cert},
	} {
		if _, err := InitializeQuotaEtcd(bad); err == nil {
			t.Fatal("accepted invalid mTLS")
		}
	}
}

func TestQuotaSnapshotIntegrity(t *testing.T) {
	c := &quotaCoordinator{epoch: quotaID(), leases: make(map[string]*coordinatedLease)}
	q := quotaRPC{Epoch: c.epoch, Revision: quotaDigest("rev"), Op: "acquire", Admission: quotaAdmission{User: quotaDigest("user"), Fallback: 1}}
	id, status := c.apply(q)
	if status != 200 {
		t.Fatal(status)
	}
	data := c.snapshot(2)
	restored := restoreQuota(data, 2)
	if restored == nil || !bytes.Equal(restored.snapshot(2), data) || restoreQuota(data, 3) != nil || restoreQuota(data[:len(data)-1], 2) != nil {
		t.Fatal("version or checksum")
	}
	l := c.leases[id].lease
	l.held[l.user] = 0
	if restoreQuota(c.snapshot(2), 2) != nil {
		t.Fatal("lost fallback")
	}
	l.held[l.user] = 1
	c.leases[quotaID()] = c.leases[id]
	if restoreQuota(c.snapshot(2), 2) != nil {
		t.Fatal("over limit")
	}
	for range 3000 {
		c.leases[quotaID()] = c.leases[id]
	}
	if c.snapshot(2) != nil {
		t.Fatal("oversized state")
	}
}
