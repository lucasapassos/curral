package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

func TestPoolFenceReconcilesAfterConcurrentCancel(t *testing.T) {
	nonce := strings.Repeat("a", 64)
	rev := strings.Repeat("b", 64)
	first := clusterReady{clusterVersion, rev, "one", fencedInstance("one", rev, nonce), 1}
	second := first
	second.InstanceID = strings.Repeat("c", 32)
	type response struct {
		pin    clusterReady
		proofs []string
	}
	var current atomic.Pointer[response]
	current.Store(&response{pin: first})
	var attempts, releases atomic.Int32
	started, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			v := current.Load()
			if v == nil {
				w.WriteHeader(503)
				return
			}
			for _, value := range v.proofs {
				w.Header().Add(predecessorHeader, value)
			}
			writeJSON(w, 200, v.pin)
		case "/internal/v1/cancel":
			if attempts.Add(1) == 2 {
				close(started)
				select {
				case <-resume:
				case <-r.Context().Done():
				}
			}
			w.WriteHeader(503)
		default:
			t.Error("unexpected SQL replay")
			w.WriteHeader(400)
		}
	})
	defer unblock()
	cfg.Revision = rev
	cfg.Workers = nil
	cfg.WorkerInventory = func() (WorkerInventory, error) { return WorkerInventory{1, map[string]string{"one": origin}}, nil }
	p := poolTestRegister(t, cfg)
	n, slot, err := p.acquire(t.Context(), gateway.Batch, "reader", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ticket := clusterTicket{first.Version, rev, "one", first.InstanceID, "lost", time.Now().Add(-time.Minute).UnixMilli()}
	p.cancel(n, ticket, slot.WithRelease(func() { releases.Add(1) }))
	poolTestWait(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return len(n.pending) == 1 })
	refresh := func(v *response) {
		t.Helper()
		current.Store(v)
		if err := p.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	metrics := newGatewayMetrics(p, nil)
	check := func(pending, recovered string) {
		t.Helper()
		w := httptest.NewRecorder()
		metrics.handler.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		for _, want := range []string{"curral_gateway_uncertain_pending " + pending + "\n", "curral_gateway_uncertain_recovered_total " + recovered + "\n"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatal("missing metric", want)
			}
		}
	}
	check("1", "0")
	wrongWorker, wrongRevision := second, second
	wrongWorker.WorkerID = "two"
	wrongRevision.Revision = strings.Repeat("d", 64)
	if err := p.install(WorkerInventory{2, map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []*response{
		nil, {pin: second},
		{second, []string{first.InstanceID}},
		{second, []string{strings.Repeat("e", 64)}},
		{second, []string{nonce, nonce}},
		{wrongWorker, []string{nonce}},
		{wrongRevision, []string{nonce}},
	} {
		refresh(v)
		if p.ready() || p.scheduler.InFlight("one") != 1 || len(p.retrySlots) != 0 {
			t.Fatal("invalid evidence released reservation")
		}
	}
	if err := p.install(WorkerInventory{3, map[string]string{"one": origin}}); err != nil {
		t.Fatal(err)
	}
	refresh(&response{pin: first})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel retry did not start")
	}
	p.quarantine(n)
	refresh(&response{second, []string{nonce}})
	if releases.Load() != 0 || len(p.retrySlots) != 1 || p.ready() {
		t.Fatal("raced cancel retry")
	}
	unblock()
	poolTestWait(t, func() bool { return len(p.retrySlots) == 0 })
	// Even if readiness disappears the authenticated proof remains valid.
	refresh(nil)
	poolTestWait(t, func() bool { return len(p.retrySlots) == 0 })
	check("0", "1")
	if p.scheduler.InFlight("one") != 0 || attempts.Load() != 2 || releases.Load() != 1 {
		t.Fatal("reservation not reconciled exactly once")
	}
	refresh(&response{pin: first})
	if p.ready() {
		t.Fatal("old instance revived")
	}
	refresh(&response{pin: second})
	if !p.ready() || p.nodes["one"].pin != second {
		t.Fatal("successor not admitted")
	}
}
