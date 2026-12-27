package server

import (
	"encoding/binary"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

func TestGatewayRoutingDomain(t *testing.T) {
	p := clusterPrincipal{Name: "alice", Actor: "app", Method: "api_key"}
	q := queryRequest{SQL: "select 123, 'x', $1 from orders", Params: []any{1}, Format: "json"}
	key, ok := routingKey("rev", gateway.Batch, p, q)
	if !ok {
		t.Fatal("valid query skipped")
	}
	same := q
	same.SQL = "/*ignored*/ SELECT 45,'y',$1 FROM orders;"
	same.Params = []any{999}
	if got, ok := routingKey("rev", gateway.Batch, p, same); !ok || got != key {
		t.Fatal("shape must ignore parameter values and literals")
	}
	for _, sql := range []string{"", "select $$unsupported$$", "select 1; select 2", strings.Repeat("a", 8193)} {
		if _, ok := routingKey("rev", gateway.Batch, p, queryRequest{SQL: sql}); ok {
			t.Fatal("unexpected routing shape")
		}
	}
	for _, change := range []func(*clusterPrincipal, *queryRequest){
		func(a *clusterPrincipal, _ *queryRequest) { a.Name = "bob" },
		func(a *clusterPrincipal, _ *queryRequest) { a.Actor = "other" },
		func(a *clusterPrincipal, _ *queryRequest) { a.Issuer = "issuer" },
		func(a *clusterPrincipal, _ *queryRequest) { a.AllowedRoles = []string{"reader"} },
		func(a *clusterPrincipal, _ *queryRequest) { a.Attributes = map[string]string{"tenant": "east"} },
		func(a *clusterPrincipal, _ *queryRequest) { a.Identity = []byte(`{"tenant":"west"}`) },
		func(_ *clusterPrincipal, r *queryRequest) { r.Database = "sales" },
		func(_ *clusterPrincipal, r *queryRequest) { r.Format = "ndjson" },
		func(_ *clusterPrincipal, r *queryRequest) { r.SQL = "select 123, 'x', $1 from payments" },
		func(_ *clusterPrincipal, r *queryRequest) { r.MaxRows = 20 },
	} {
		a, r := p, q
		change(&a, &r)
		if got, ok := routingKey("rev", gateway.Batch, a, r); !ok || got == key {
			t.Fatal("shared history across domains")
		}
	}
	otherRev, _ := routingKey("new", gateway.Batch, p, q)
	otherClass, _ := routingKey("rev", gateway.Interactive, p, q)
	if otherRev == key || otherClass == key {
		t.Fatal("history crossed a snapshot or pool")
	}
}

func TestGatewayRoutingHistory(t *testing.T) {
	h := newRoutingHistory(t.Context(), "shadow")
	p := &gatewayPool{revision: "rev", pools: map[string]gateway.Class{"a": gateway.Batch, "b": gateway.Batch, "i": gateway.Interactive}, nodes: map[string]*gatewayNode{}}
	var err error
	p.scheduler, err = gateway.NewScheduler(gateway.Admission{Pools: p.pools})
	if err != nil {
		t.Fatal(err)
	}
	for id := range p.pools {
		p.nodes[id] = &gatewayNode{lastOK: time.Now(), pin: clusterReady{WorkerID: id, InstanceID: "boot-" + id, Capacity: 1}}
	}
	if err := p.publishLocked(); err != nil {
		t.Fatal(err)
	}
	prepare := func() *routingTrial {
		_, trial := h.prepare(t.Context(), p, gateway.Batch, clusterPrincipal{Name: "confidential"}, queryRequest{SQL: "select 'sensitive'"})
		return trial
	}
	a, b := p.nodes["a"], p.nodes["b"]
	trial := prepare()
	for range 3 {
		if prepare().hint != nil {
			t.Fatal("early hint")
		}
		trial.completed(a, 20*time.Millisecond, 1000)
	}
	for range 3 {
		trial.completed(b, 10*time.Millisecond, 1100)
	}
	trial = prepare()
	if trial.hint == nil || trial.hint.Apply || !trial.hint.Valid() || trial.hint.WorkerID != "b" || trial.simulateCost(p, a) != "would_change" || trial.simulateCost(p, b) != "keep" {
		t.Fatal("expected a bounded shadow comparison")
	}
	trial.hint.Decision = "would_change"
	trial.dispatched(p, a)
	rec := httptest.NewRecorder()
	newGatewayMetrics(p, h).handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	if strings.Contains(body, "sensitive") || strings.Contains(body, "confidential") || strings.Contains(body, "boot-b") || !strings.Contains(body, `curral_gateway_routing_cost_shadow_total{class="batch",decision="would_change"} 1`) {
		t.Fatal("unsafe or missing routing metrics")
	}
	trial.completed(b, time.Second, 1100)
	if trial.hint.Valid() || prepare().hint != nil {
		t.Fatal("queued hint survived new evidence of cost skew")
	}
	for range 3 {
		trial.completed(b, 10*time.Millisecond, 1100)
	}
	trial = prepare()
	if trial.hint == nil || !trial.hint.Valid() {
		t.Fatal("did not recover after stable window")
	}
	h.mu.Lock()
	h.evict()
	h.mu.Unlock()
	if trial.hint.Valid() {
		t.Fatal("queued hint survived eviction")
	}
	for range 3 {
		trial.completed(b, 10*time.Millisecond, 1100)
	}
	trial = prepare()
	b.retired.Store(true)
	if trial.hint.Valid() {
		t.Fatal("retired pin remained valid in queue")
	}
	p.nodes["b"] = &gatewayNode{lastOK: time.Now(), pin: clusterReady{WorkerID: "b", InstanceID: "restarted", Capacity: 1}}
	if next := prepare(); next.hint != nil || next.reason != "blocked" {
		t.Fatal("carried affinity across restart")
	}
	trial.completed(a, time.Second, 1000)
	if next := prepare(); next.reason != "unstable" || next.hint != nil {
		t.Fatal("duration skew ignored")
	}
	for range 3 {
		trial.completed(a, 10*time.Millisecond, 1000)
	}
	trial.completed(a, 10*time.Millisecond, 100000)
	if prepare().reason != "unstable" {
		t.Fatal("response size skew ignored")
	}
	h.mu.Lock()
	h.expire(time.Now().Add(historyTTL))
	h.mu.Unlock()
	if prepare().reason != "cold" {
		t.Fatal("expired history used")
	}
}

func TestGatewayRoutingProbeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoutingHistory(t.Context(), "affinity")
		n := &gatewayNode{lastOK: time.Now(), pin: clusterReady{WorkerID: "a", InstanceID: "boot"}}
		p := &gatewayPool{pools: map[string]gateway.Class{"a": gateway.Batch}, nodes: map[string]*gatewayNode{"a": n}}
		prepare := func() *routingTrial {
			_, trial := h.prepare(t.Context(), p, gateway.Batch, clusterPrincipal{}, queryRequest{SQL: "select 1"})
			return trial
		}
		for range 3 {
			prepare().completed(n, time.Millisecond, 10)
		}
		queued := prepare()
		if queued.hint == nil || !queued.hint.Valid() {
			t.Fatal("missing fresh hint")
		}
		time.Sleep(gatewayLease)
		if queued.hint.Valid() {
			t.Fatal("queued preference survived probe expiry")
		}
		n.lastOK = time.Now()
		if queued.hint.Valid() || prepare().hint == nil {
			t.Fatal("new probe should only allow fresh preferences")
		}
	})
}

func TestGatewayRoutingBounded(t *testing.T) {
	h := newRoutingHistory(t.Context(), "affinity")
	n := &gatewayNode{pin: clusterReady{WorkerID: "a", InstanceID: "boot"}}
	var wg sync.WaitGroup
	for shard := range 4 {
		wg.Go(func() {
			for i := range historySize/4 + 5 {
				trial := routingTrial{h: h, class: gateway.Batch}
				binary.BigEndian.PutUint64(trial.key[:], uint64(i*4+shard))
				trial.completed(n, time.Millisecond, 1)
			}
		})
	}
	wg.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.keys) != historySize || h.fifo.Len() != historySize {
		t.Fatal("unbounded routing history")
	}
}
