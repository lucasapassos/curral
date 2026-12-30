package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

func TestCapacityDemand(t *testing.T) {
	for _, test := range []struct {
		millis [3]int
		want   string
	}{
		{[3]int{26, 25, 20}, "light"},
		{[3]int{26, 25, 30}, "medium"},
		{[3]int{105, 100, 99}, "heavy"},
		{[3]int{99, 101, 98}, "medium"},
	} {
		var samples [3]routingSample
		for i, ms := range test.millis {
			samples[i].elapsed = time.Duration(ms) * time.Millisecond
		}
		if got := demandFor(samples); got != test.want {
			t.Errorf("samples %v: got %s, want %s", test.millis, got, test.want)
		}
	}
}

func TestCapacityHistory(t *testing.T) {
	for _, mode := range []string{"capacity-shadow", "capacity"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newRoutingHistory(t.Context(), mode)
				h.resources = map[string]gateway.WorkerResources{
					"a": {Threads: 1, MemoryMiB: 128, TempMiB: 128},
					"b": {Threads: 4, MemoryMiB: 512, TempMiB: 128},
					"i": {Threads: 8, MemoryMiB: 1024, TempMiB: 128},
				}
				p := &gatewayPool{revision: "rev", pools: map[string]gateway.Class{"a": gateway.Batch, "b": gateway.Batch, "i": gateway.Interactive}, nodes: map[string]*gatewayNode{}}
				s, err := gateway.NewScheduler(gateway.Admission{Pools: p.pools})
				if err != nil {
					t.Fatal(err)
				}
				p.scheduler = s
				for id := range p.pools {
					p.nodes[id] = &gatewayNode{lastOK: time.Now(), pin: clusterReady{WorkerID: id, InstanceID: "boot-" + id, Capacity: 1}}
				}
				if err := p.publishLocked(); err != nil {
					t.Fatal(err)
				}
				principal := clusterPrincipal{Name: "confidential"}
				query := queryRequest{SQL: "select 'private'"}
				_, trial := h.prepare(t.Context(), p, gateway.Batch, principal, query)
				if trial.hint != nil || trial.reason != "cold" {
					t.Fatal("expected cold rotation")
				}
				trial.dispatched(p, p.nodes["a"])
				for _, id := range []string{"a", "b", "b"} {
					trial.completed(p.nodes[id], 120*time.Millisecond, 100)
				}
				ctx, trial := h.prepare(t.Context(), p, gateway.Batch, principal, query)
				if trial.hint == nil || trial.hint.Demand != "heavy" || !trial.hint.Valid() {
					t.Fatal("missing learned preference")
				}
				n, slot, err := p.acquire(ctx, gateway.Batch, "owner", time.Now())
				if err != nil {
					t.Fatal(err)
				}
				defer slot.Release()
				trial.dispatched(p, n)
				want, decision := "a", "would_change"
				if mode == "capacity" {
					want, decision = "b", "changed"
				}
				if slot.WorkerID != want || trial.hint.Decision != decision {
					t.Fatalf("worker %s, decision %s", slot.WorkerID, trial.hint.Decision)
				}
				rec := httptest.NewRecorder()
				newGatewayMetrics(p, h).handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
				body := rec.Body.String()
				if strings.Contains(body, "private") || strings.Contains(body, "confidential") ||
					!strings.Contains(body, `curral_gateway_routing_capacity_total{class="batch",decision="`+decision+`",demand="heavy"} 1`) ||
					!strings.Contains(body, `curral_gateway_routing_capacity_total{class="batch",decision="cold",demand="unknown"} 1`) {
					t.Fatal("unsafe or missing capacity metrics")
				}
				// A lost probe followed by recovery must invalidate an old queued hint.
				p.nodes["a"].lastOK = time.Time{}
				if err := p.publishLocked(); err != nil {
					t.Fatal(err)
				}
				p.nodes["a"].lastOK = time.Now()
				if err := p.publishLocked(); err != nil {
					t.Fatal(err)
				}
				if trial.hint.Valid() {
					t.Fatal("revived a queued hint after recovery")
				}
				_, trial = h.prepare(t.Context(), p, gateway.Batch, principal, query)
				if trial.hint == nil || !trial.hint.Valid() {
					t.Fatal("missing fresh hint after recovery")
				}
				// Even the oldest contributing instance must still be valid.
				p.nodes["a"].retired.Store(true)
				if trial.hint.Valid() {
					t.Fatal("retired contributor remained valid")
				}
				p.nodes["a"] = &gatewayNode{lastOK: time.Now(), pin: clusterReady{WorkerID: "a", InstanceID: "new", Capacity: 1}}
				_, blocked := h.prepare(t.Context(), p, gateway.Batch, principal, query)
				if blocked.reason != "blocked" || blocked.hint != nil {
					t.Fatal("accepted stale contributor")
				}
				trial.completed(n, time.Second, 100)
				_, skew := h.prepare(t.Context(), p, gateway.Batch, principal, query)
				if skew.reason != "unstable" || skew.hint != nil {
					t.Fatal("accepted unstable history")
				}
			})
		})
	}
}
