package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/policy"
)

func quotaTestClient(t *testing.T, cfg ClusterConfig) *quotaClient {
	t.Helper()
	c, err := newQuotaClient(cfg)
	if err != nil || c == nil {
		t.Fatal("quota client", err)
	}
	t.Cleanup(c.transport.CloseIdleConnections)
	return c
}

func TestQuotaCoordinatorConcurrentGateways(t *testing.T) {
	h, epoch := NewQuotaCoordinator("localhost")
	cfg, origin := poolTestWorker(t, h.ServeHTTP)
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, epoch
	clients := []*quotaClient{quotaTestClient(t, cfg), quotaTestClient(t, cfg)}
	s := &Server{MaxConcurrencyPerActor: 4}
	ctx := t.Context()
	var wg sync.WaitGroup
	held := make(chan *remoteQuotaLease, 20)
	for i := range cap(held) {
		wg.Go(func() {
			p := &auth.Principal{Method: auth.MethodAPIKey, Name: fmt.Sprint(i), Actor: "dashboard", ActorMaxConcurrency: 7}
			lease, err := clients[i%2].acquire(ctx, quotaAdmissionFor(s, p), policy.Limits{})
			if err == nil {
				held <- lease
			} else if !errors.Is(err, errConcurrency) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(held)
	if len(held) != 4 {
		t.Fatalf("actor held %d leases", len(held))
	}
	for l := range held {
		l.release()
	}
	a, b := clients[0], clients[1]
	group := policy.Limits{ConcurrencyGroup: "entry", MaxConcurrency: 1}
	inspected := policy.Limits{ConcurrencyGroup: "after", MaxConcurrency: 1}
	direct := quotaAdmission{User: "user:key", KeyLimit: 1}
	first, err := a.acquire(ctx, direct, group)
	if err != nil {
		t.Fatal(err)
	}
	if grant, err := first.inspect(ctx, inspected); !grant || err != nil {
		t.Fatal("inspection", err)
	}
	if grant, err := first.inspect(ctx, group); grant || !errors.Is(err, errQuotaUnavailable) {
		t.Fatal("replayed inspection")
	}
	for _, limits := range []policy.Limits{group, inspected} {
		limits.MaxConcurrency = 20
		if _, err := b.acquire(ctx, quotaAdmission{User: "other"}, limits); !errors.Is(err, errConcurrency) {
			t.Fatal("relaxed live group", err)
		}
	}
	if _, err := b.acquire(ctx, direct, policy.Limits{}); !errors.Is(err, errConcurrency) {
		t.Fatal("key bypass", err)
	}
	peer, err := b.acquire(ctx, quotaAdmission{User: "peer"}, policy.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if grant, err := peer.inspect(ctx, inspected); grant || err != nil {
		t.Fatal("inspection bypass", err)
	}
	peer.release()
	first.release()
	next, err := b.acquire(ctx, direct, inspected)
	if err != nil {
		t.Fatal(err)
	}
	first.release()
	if _, err := a.acquire(ctx, direct, group); !errors.Is(err, errConcurrency) {
		t.Fatal("duplicate release freed another lease")
	}
	next.release()
}

func TestQuotaCoordinatorPartitionAndRestart(t *testing.T) {
	first, epoch := NewQuotaCoordinator("localhost")
	second, fresh := NewQuotaCoordinator("localhost")
	if fresh == epoch || !quotaHex(fresh, 32) {
		t.Fatal("epoch reused or malformed")
	}
	var phase atomic.Int32
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		switch phase.Load() {
		case 1:
			panic(http.ErrAbortHandler)
		case 2:
			first.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		case 3:
			second.ServeHTTP(w, r)
		default:
			first.ServeHTTP(w, r)
		}
	})
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, epoch
	ctx := t.Context()
	a, b := quotaTestClient(t, cfg), quotaTestClient(t, cfg)
	if !a.ready(ctx) {
		t.Fatal("not ready")
	}
	cfg.Revision = strings.Repeat("c", 64)
	bad := quotaTestClient(t, cfg)
	user := quotaAdmission{User: "alice", Fallback: 1}
	empty := policy.Limits{}
	if bad.ready(ctx) {
		t.Fatal("accepted new revision")
	}
	if _, err := bad.acquire(ctx, user, empty); !errors.Is(err, errQuotaUnavailable) {
		t.Fatal("wrong revision admitted")
	}
	lease, err := a.acquire(ctx, user, empty)
	if err != nil {
		t.Fatal(err)
	}
	phase.Store(1)
	if a.ready(ctx) {
		t.Fatal("partitioned but ready")
	}
	if _, err := a.acquire(ctx, user, empty); !errors.Is(err, errQuotaUnavailable) {
		t.Fatal("partition admission", err)
	}
	if grant, err := lease.inspect(ctx, policy.Limits{MaxConcurrency: 2}); grant || !errors.Is(err, errQuotaUnavailable) {
		t.Fatal("partitioned inspection", err)
	}
	lease.release()
	phase.Store(0)
	if _, err := b.acquire(ctx, user, empty); !errors.Is(err, errConcurrency) {
		t.Fatal("partition released quota", err)
	}
	phase.Store(2)
	user.User = "bob"
	if _, err := a.acquire(ctx, user, empty); !errors.Is(err, errQuotaUnavailable) {
		t.Fatal("lost reply granted", err)
	}
	phase.Store(0)
	if _, err := b.acquire(ctx, user, empty); !errors.Is(err, errConcurrency) {
		t.Fatal("forgot ambiguous acquire", err)
	}
	phase.Store(3)
	if a.ready(ctx) {
		t.Fatal("old gateway ready")
	}
	if _, err := b.acquire(ctx, user, empty); !errors.Is(err, errQuotaUnavailable) {
		t.Fatal("accepted old epoch", err)
	}
	cfg.QuotaEpoch = fresh
	replacement := quotaTestClient(t, cfg)
	if !replacement.ready(ctx) {
		t.Fatal("stale clients pinned new ledger")
	}
	current, err := replacement.acquire(ctx, user, empty)
	if err != nil {
		t.Fatal(err)
	}
	current.release()
}

func TestQuotaCoordinatorWire(t *testing.T) {
	h, epoch := NewQuotaCoordinator("gateway.test")
	q := quotaRPC{Op: "ready", Epoch: epoch, Revision: strings.Repeat("a", 64), Nonce: quotaID()}
	raw, _ := json.Marshal(q)
	post := func(name string, verified bool, body []byte) int {
		req := httptest.NewRequest("POST", quotaRPCPath, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		cert := &x509.Certificate{DNSNames: []string{name}}
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
		if verified {
			req.TLS.VerifiedChains = [][]*x509.Certificate{{cert}}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if post("gateway.test", false, raw) != 403 || post("*.test", true, raw) != 403 || post("worker.test", true, raw) != 403 {
		t.Fatal("unverified or wrong peer")
	}
	for _, body := range [][]byte{
		bytes.Repeat([]byte(" "), quotaRPCBytes+1),
		append(bytes.Clone(raw), 'x'),
		bytes.Replace(raw, []byte(`"op"`), []byte(`"op":"ready","op"`), 1),
		bytes.Replace(raw, []byte(`"op"`), []byte(`"sql":"secret","op"`), 1),
		bytes.Replace(raw, []byte(`"op"`), []byte(`"Op"`), 1),
		bytes.Replace(raw, []byte(`"max":0`), []byte(`"max":-1`), 1),
	} {
		if post("gateway.test", true, body) != 400 {
			t.Fatal("malformed request accepted")
		}
	}
	if post("gateway.test", true, raw) != 200 {
		t.Fatal("valid probe refused")
	}
}

// Use two independent public gateways and the real relay/cancellation
// protocol. Only the worker is simulated. Its first reply has no proof
// of completion, and its cancellation acknowledgement is delayed.
func TestQuotaCoordinatorUnknownCompletion(t *testing.T) {
	h, epoch := NewQuotaCoordinator("localhost")
	pin := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("b", 32), 1}
	var offline atomic.Bool
	var executions atomic.Int32
	cancelling := make(chan struct{}, 1)
	ack := make(chan struct{})
	release := sync.OnceFunc(func() { close(ack) })
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case quotaRPCPath:
			if offline.Load() {
				w.WriteHeader(503)
				return
			}
			h.ServeHTTP(w, r)
		case "/readyz":
			writeJSON(w, 200, pin)
		case "/internal/v1/execute":
			var ticket clusterTicket
			if err := json.NewDecoder(r.Body).Decode(&ticket); err != nil {
				t.Error(err)
				return
			}
			if executions.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			w.Header().Set("Trailer", "X-Curral-Complete")
			writeJSON(w, 200, true)
			w.Header().Set("X-Curral-Complete", ticket.InstanceID+"/"+ticket.RequestID)
		case "/internal/v1/cancel":
			var ticket clusterTicket
			if err := json.NewDecoder(r.Body).Decode(&ticket); err != nil {
				t.Error(err)
				return
			}
			select {
			case cancelling <- struct{}{}:
			default:
			}
			<-ack
			writeJSON(w, 200, clusterCancelled{ticket.InstanceID, ticket.RequestID})
		default:
			t.Error("unexpected private request")
			w.WriteHeader(404)
		}
	})
	defer release()
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, epoch
	cfg.QueryTimeout = 10 * time.Second
	cfg.Admission.Pools = map[string]gateway.Class{"one": gateway.Batch, "two": gateway.Interactive}
	token, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Users = &config.Users{APIKeys: []config.APIKey{{Name: "dashboard", KeyHash: hash}}}
	path := filepath.Join(t.TempDir(), "route.rego")
	if err := os.WriteFile(path, []byte("package curral\nallow := true\npool := \"batch\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{Allow: "data.curral.allow", Pool: "data.curral.pool"})
	if err != nil {
		t.Fatal(err)
	}
	start := func() (*fakeGateway, *Server) {
		log, err := audit.Open(filepath.Join(t.TempDir(), "audit.jsonl"), 128, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { log.Close() })
		s := &Server{MaxBody: 4096, MaxConcurrencyPerUser: 1, Log: slog.Default(), Audit: log, AuditSQL: AuditSQLHash}
		s.SetAuth(auth.New(cfg.Users, time.Minute))
		s.SetPolicy(pol)
		handler, err := s.GatewayHandler(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return &fakeGateway{handler, token, log}, s
	}
	a, first := start()
	b, _ := start()
	call := func(g *fakeGateway) int {
		req := httptest.NewRequest("GET", "/v1/databases", nil)
		req.Header.Set("Authorization", "Bearer "+g.key)
		rec := httptest.NewRecorder()
		g.handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if !a.ready() || !b.ready() {
		t.Fatal("gateways not ready")
	}
	offline.Store(true)
	if b.ready() || call(b) != 503 || executions.Load() != 0 {
		t.Fatal("failed open while coordinator unavailable")
	}
	offline.Store(false)
	if status := call(a); status != 503 {
		t.Fatalf("lost completion: %d", status)
	}
	select {
	case <-cancelling:
	case <-time.After(3 * time.Second):
		t.Fatal("missing cancellation")
	}
	if status := call(b); status != 429 || executions.Load() != 1 {
		t.Fatalf("unconfirmed work bypassed quota: %d", status)
	}
	drained := first.DrainRequests()
	release()
	select {
	case <-drained:
	case <-time.After(4 * time.Second):
		t.Fatal("confirmed cancellation failed to drain")
	}
	if status := call(b); status != 200 {
		t.Fatalf("quota still held after drain: %d", status)
	}
	if executions.Load() != 2 {
		t.Fatal("unexpected replay")
	}
}

func TestQuotaCoordinatorConfig(t *testing.T) {
	cfg, origin := poolTestWorker(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected RPC") })
	if c, err := newQuotaClient(cfg); err != nil || c != nil {
		t.Fatal("changed default", err)
	}
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, strings.Repeat("a", 32)
	for _, change := range []func(*ClusterConfig){
		func(c *ClusterConfig) { c.QuotaEpoch = "" },
		func(c *ClusterConfig) { c.QuotaEpoch = strings.Repeat("A", 32) },
		func(c *ClusterConfig) { c.QuotaCoordinator = "" },
		func(c *ClusterConfig) { c.QuotaCoordinator = "http://localhost:8443" },
		func(c *ClusterConfig) { c.QuotaCoordinator = "https://127.0.0.1:8443" },
		func(c *ClusterConfig) { c.QuotaCoordinator = origin + "/path" },
		func(c *ClusterConfig) { c.Admission.MaxPerIdentity = 1 },
		func(c *ClusterConfig) { c.ClientTLS = nil },
	} {
		invalid := cfg
		change(&invalid)
		if _, err := newQuotaClient(invalid); err == nil {
			t.Error("accepted invalid coordination settings")
		}
	}
}

func TestQuotaCoordinatorCancelledAcquire(t *testing.T) {
	h, epoch := NewQuotaCoordinator("localhost")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			h.ServeHTTP(w, r)
			return
		}
		// Commit first, then disconnect the public caller before sending
		// the private reply. The gateway still needs the assigned lease ID.
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		cancel()
		w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, epoch
	client := quotaTestClient(t, cfg)
	user := quotaAdmission{User: "alice", Fallback: 1}
	for range 2 {
		if lease, err := client.acquire(ctx, user, policy.Limits{}); lease != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled acquire: lease=%v err=%v", lease != nil, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one acquire and one release, got %d RPCs", calls.Load())
	}
	next, err := client.acquire(t.Context(), user, policy.Limits{})
	if err != nil {
		t.Fatal("cancelled acquire stranded capacity", err)
	}
	next.release()
}

func TestQuotaCoordinatorRetryReleaseOutsideMembershipLock(t *testing.T) {
	pin := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("b", 32), 1}
	ticket := clusterTicket{pin.Version, pin.Revision, pin.WorkerID, pin.InstanceID, newRequestID(), time.Now().Add(time.Minute).UnixMilli()}
	cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			writeJSON(w, 200, pin)
			return
		}
		writeJSON(w, 200, clusterCancelled{pin.InstanceID, ticket.RequestID})
	})
	pool := poolTestRegister(t, cfg)
	node, slot, err := pool.acquire(t.Context(), gateway.Batch, "reader", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	slot = slot.WithRelease(func() {
		close(started)
		<-resume
	})
	pool.mu.Lock()
	node.pending = map[clusterTicket]*pendingCancel{ticket: {slot: slot}}
	pool.retryLocked(t.Context(), node)
	pool.mu.Unlock()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not release")
	}
	if !pool.mu.TryLock() {
		t.Fatal("membership lock held over quota release")
	}
	pending := node.pending[ticket]
	tracked := pending != nil && pending.retrying
	pool.mu.Unlock()
	if !tracked || len(pool.retrySlots) != 1 {
		t.Fatal("retry stopped tracking release")
	}
	unblock()
	poolTestWait(t, func() bool { return len(pool.retrySlots) == 0 })
	if pool.scheduler.InFlight(pin.WorkerID) != 0 || !pool.ready() {
		t.Fatal("confirmed retry left worker unavailable")
	}
}
