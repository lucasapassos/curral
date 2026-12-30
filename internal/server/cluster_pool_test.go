package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

func poolTestWorker(t *testing.T, handler http.HandlerFunc) (ClusterConfig, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	pair := []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: pair, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	server.StartTLS()
	t.Cleanup(server.Close)
	origin := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	cfg := ClusterConfig{Revision: strings.Repeat("a", 64), ClientTLS: &tls.Config{RootCAs: roots, Certificates: pair}, Workers: map[string]string{"one": origin}}
	return cfg, origin
}

func poolTestRegister(t *testing.T, cfg ClusterConfig) *gatewayPool {
	t.Helper()
	p, err := registerGatewayPool(t.Context(), cfg, new(requestDrain))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.transport.CloseIdleConnections)
	t.Cleanup(p.scheduler.Close)
	return p
}

func poolTestWait(t *testing.T, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("pool state did not converge")
}

func TestPoolRegistrationAndDrain(t *testing.T) {
	var current atomic.Pointer[clusterReady]
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if pin := current.Load(); pin != nil {
			writeJSON(w, 200, pin)
			return
		}
		w.WriteHeader(503)
	})
	if _, err := registerGatewayPool(t.Context(), cfg, new(requestDrain)); err == nil {
		t.Fatal("static startup accepted missing worker")
	}
	cfg.Workers = nil
	cfg.WorkerInventory = func() (WorkerInventory, error) { return WorkerInventory{2, map[string]string{"one": origin}}, nil }
	cfg.Admission = gateway.Admission{InteractiveSlots: 1, QueueTimeout: 5 * time.Second, QueuePerClass: 2, QueuePerIdentity: 1}
	p := poolTestRegister(t, cfg)
	if p.ready() || !p.snapshot().Degraded {
		t.Fatal("missing worker eligible")
	}
	refresh := func(pin clusterReady) {
		t.Helper()
		current.Store(&pin)
		if err := p.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	first := clusterReady{Version: clusterVersion, Revision: cfg.Revision, WorkerID: "one", InstanceID: strings.Repeat("1", 32), Capacity: 1}
	bad := first
	bad.Revision = strings.Repeat("b", 64)
	refresh(bad)
	if p.ready() {
		t.Fatal("revision mismatch")
	}
	refresh(first)
	for _, invalid := range []WorkerInventory{
		{1, map[string]string{}}, {2, map[string]string{}}, {3, map[string]string{"two": origin, "one": origin}}, {4, map[string]string{"one": "http://localhost:9441"}},
	} {
		if p.install(invalid) == nil || !p.ready() {
			t.Fatal("invalid inventory replaced trusted state")
		}
	}
	n, slot, err := p.acquire(t.Context(), gateway.Interactive, "reader", time.Now())
	if err != nil || n.pin != first {
		t.Fatal("initial admission", err)
	}
	queued := make(chan error, 1)
	go func() {
		_, s, err := p.acquire(t.Context(), gateway.Interactive, "other", time.Now())
		s.Release()
		queued <- err
	}()
	poolTestWait(t, func() bool { return p.snapshot().Queued[gateway.Interactive] == 1 })
	if err := p.install(WorkerInventory{3, map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if err := <-queued; !errors.Is(err, gateway.ErrNoCapacity) {
		t.Fatal("queued admission survived drain", err)
	}
	if s := p.snapshot(); s.Capacity != 0 || !s.Degraded || s.Active[gateway.Interactive] != 1 {
		t.Fatalf("drain lost reservation %+v", s)
	}
	if err := p.install(WorkerInventory{4, map[string]string{"one": origin}}); err != nil {
		t.Fatal(err)
	}
	second := first
	second.InstanceID = strings.Repeat("2", 32)
	refresh(second)
	if p.ready() || p.nodes["one"] != n {
		t.Fatal("repinned during outstanding reservation")
	}
	slot.Release()
	bad = second
	bad.Capacity++
	refresh(bad)
	if p.ready() {
		t.Fatal("capacity mismatch")
	}
	refresh(second)
	if !p.ready() || p.nodes["one"].pin != second {
		t.Fatal("replacement not registered")
	}
	refresh(first)
	if p.ready() {
		t.Fatal("retired instance readmitted")
	}
	refresh(second)
	p.quarantine(p.nodes["one"])
	refresh(second)
	if p.ready() {
		t.Fatal("probe cleared protocol rejection")
	}
	third := second
	third.InstanceID = strings.Repeat("3", 32)
	refresh(third)
	if !p.ready() {
		t.Fatal("fresh instance not registered")
	}
	p.nodes["one"].lastOK = time.Now().Add(-gatewayLease)
	p.expires = time.Now()
	if p.ready() || p.snapshot().Capacity != 0 {
		t.Fatal("expired lease eligible")
	}
}

func TestPoolIgnoresLateProbe(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		writeJSON(w, 200, clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("1", 32), 1})
	})
	cfg.Workers = nil
	cfg.WorkerInventory = func() (WorkerInventory, error) { return WorkerInventory{1, map[string]string{}}, nil }
	p := poolTestRegister(t, cfg)
	if err := p.install(WorkerInventory{2, map[string]string{"one": origin}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.refresh(t.Context()) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("probe never started")
	}
	if err := p.install(WorkerInventory{3, map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err := <-done; err != nil || p.ready() || len(p.nodes) != 0 {
		t.Fatal("late probe changed membership", err)
	}
}

func TestPoolCancelRequiresEachPinnedProof(t *testing.T) {
	first := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("1", 32), 2}
	replacement := first
	replacement.InstanceID = strings.Repeat("2", 32)
	var changed atomic.Bool
	var attempts, phase atomic.Int32
	deadline := time.Now().Add(time.Minute).UnixMilli()
	cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			if changed.Load() {
				writeJSON(w, 200, replacement)
			} else {
				writeJSON(w, 200, first)
			}
			return
		}
		var ticket clusterTicket
		if r.URL.Path != "/internal/v1/cancel" || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&ticket) != nil ||
			ticket.InstanceID != first.InstanceID || ticket.DeadlineMS != deadline || ticket.Revision != first.Revision || ticket.WorkerID != first.WorkerID || ticket.Version != first.Version {
			t.Error("unexpected replay or cancellation", ticket)
			w.WriteHeader(400)
			return
		}
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch phase.Load() {
		case 0:
			w.WriteHeader(503)
			return
		case 1:
			if ticket.RequestID == "two" {
				fmt.Fprintf(w, `{"instance_id":%q,"request_id":"two","request_id":"two"}`, first.InstanceID)
				return
			}
		case 2:
			w.Header().Set("X-Curral-Internal-Reject", "1")
		case 3:
			writeJSON(w, 200, clusterCancelled{replacement.InstanceID, ticket.RequestID})
			return
		}
		writeJSON(w, 200, clusterCancelled{ticket.InstanceID, ticket.RequestID})
	})
	p := poolTestRegister(t, cfg)
	n := p.nodes["one"]
	var slots []gateway.Reservation
	for _, owner := range []string{"one", "two"} {
		_, s, err := p.acquire(t.Context(), gateway.Batch, owner, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		slots = append(slots, s)
	}
	for i, request := range []string{"one", "two"} {
		p.cancel(n, clusterTicket{first.Version, first.Revision, first.WorkerID, first.InstanceID, request, deadline}, slots[i])
	}
	poolTestWait(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return len(n.pending) == 2 })
	refresh := func(wantAttempts int32, wantActive int) {
		t.Helper()
		if err := p.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		poolTestWait(t, func() bool { return len(p.retrySlots) == 0 })
		if s := p.snapshot(); s.Active[gateway.Batch] != wantActive || attempts.Load() != wantAttempts || p.ready() != (wantActive == 0) {
			t.Fatalf("attempts %d, snapshot %+v", attempts.Load(), s)
		}
	}
	changed.Store(true)
	refresh(2, 2)
	changed.Store(false)
	phase.Store(1)
	refresh(4, 1)
	phase.Store(2)
	refresh(5, 1)
	phase.Store(3)
	refresh(6, 1)
	phase.Store(4)
	refresh(7, 0)
	refresh(7, 0)
	if p.scheduler.InFlight("one") != 0 || p.snapshot().Capacity != 2 {
		t.Fatal("slot recovery failed")
	}
}

func TestPoolStaticPinSurvivesRestart(t *testing.T) {
	initial := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("1", 32), 1}
	var changed atomic.Bool
	cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		pin := initial
		if changed.Load() {
			pin.InstanceID = strings.Repeat("2", 32)
		}
		writeJSON(w, 200, pin)
	})
	p := poolTestRegister(t, cfg)
	changed.Store(true)
	for range 2 {
		if err := p.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if p.ready() || p.nodes["one"].pin != initial {
			t.Fatal("static worker replaced without restart")
		}
	}
	changed.Store(false)
	if err := p.refresh(t.Context()); err != nil || !p.ready() {
		t.Fatal("original pin did not recover", err)
	}
}

func TestPoolReconcilesDrainedOriginBeforeReuse(t *testing.T) {
	original := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("1", 32), 1}
	replacement := original
	replacement.InstanceID = strings.Repeat("2", 32)
	var cancels atomic.Int32
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			writeJSON(w, 200, original)
			return
		}
		if r.URL.Path != "/internal/v1/cancel" {
			t.Error("execute replay")
			w.WriteHeader(400)
			return
		}
		if cancels.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		writeJSON(w, 200, clusterCancelled{original.InstanceID, "lost"})
	})
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			t.Error("old ticket sent to replacement")
			w.WriteHeader(400)
			return
		}
		writeJSON(w, 200, replacement)
	}))
	other.TLS = &tls.Config{Certificates: cfg.ClientTLS.Certificates, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cfg.ClientTLS.RootCAs}
	other.StartTLS()
	t.Cleanup(other.Close)
	next := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	cfg.Workers = nil
	cfg.WorkerInventory = func() (WorkerInventory, error) { return WorkerInventory{1, map[string]string{"one": origin}}, nil }
	p := poolTestRegister(t, cfg)
	n, slot, err := p.acquire(t.Context(), gateway.Batch, "owner", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.install(WorkerInventory{2, map[string]string{"one": next}}); err != nil {
		t.Fatal(err)
	}
	if p.ready() {
		t.Fatal("old origin eligible after drain")
	}
	p.cancel(n, clusterTicket{original.Version, original.Revision, original.WorkerID, original.InstanceID, "lost", time.Now().Add(time.Minute).UnixMilli()}, slot)
	poolTestWait(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return len(n.pending) == 1 })
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	poolTestWait(t, func() bool { return p.scheduler.InFlight("one") == 0 })
	if p.ready() || cancels.Load() != 2 {
		t.Fatal("drained origin became eligible or cancellation not confirmed")
	}
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	fresh, s, err := p.acquire(t.Context(), gateway.Batch, "owner", time.Now())
	defer s.Release()
	if err != nil || fresh == n || fresh.pin != replacement || fresh.origin != next {
		t.Fatal("replacement never admitted", err)
	}
}
