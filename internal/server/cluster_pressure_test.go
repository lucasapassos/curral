package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/telemetry"
)

func TestPressureWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		profile := gateway.WorkerResources{Threads: 1, MemoryMiB: 128, TempMiB: 4}
		header := make(http.Header)
		s := telemetry.Sample{At: time.Now().Add(-time.Second), CPUPerMille: 899, MemoryBytes: 84, MemoryLimitBytes: 100, SpillBytes: (3 << 20) - 1}
		setPressureHeader(header, s)
		start := time.Now().Add(-time.Second)
		p := parsePressure(header, start, profile)
		if !p.fresh(time.Now()) || p.hot() || p.available != 16 || p.spillBytes != s.SpillBytes {
			t.Fatalf("unexpected pressure: %+v", p)
		}
		time.Sleep(3 * time.Second)
		if p.fresh(time.Now()) {
			t.Fatal("ignored probe transit or worker age")
		}
		setPressureHeader(header, s)
		for _, value := range []string{"1:0:900:84:100:0", "1:0:0:85:100:0", "1:0:0:101:100:0", "1:0:0:0:100:3145728"} {
			header.Set(pressureHeader, value)
			if p := parsePressure(header, start, profile); p == nil || !p.hot() {
				t.Errorf("expected pressure for %s", value)
			}
		}
		for _, value := range []string{"", "2:0:0:0:1:0", "1:0:0:0:1", "1:0:0:0:1:0:0", "1:3001:0:0:1:0", "1:0:1001:0:1:0", "1:0:0:1:0:0", "1:0:0:-1:1:0", "1:0:0:0:1:00", "1:0:0:0:1:18446744073709551616", strings.Repeat("1", 97)} {
			header.Set(pressureHeader, value)
			if parsePressure(header, start, profile) != nil {
				t.Errorf("accepted %s", value)
			}
		}
		header.Del(pressureHeader)
		setPressureHeader(header, s)
		if len(header) != 0 {
			t.Fatal("published expired sample")
		}
		s.At = time.Now()
		setPressureHeader(header, s)
		header.Add(pressureHeader, header.Get(pressureHeader))
		if parsePressure(header, start, profile) != nil {
			t.Fatal("accepted duplicate headers")
		}
	})
}

func TestPressureFollowsReadyPin(t *testing.T) {
	var phase atomic.Int32
	cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		pin := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("1", 32), 1}
		switch phase.Load() {
		case 1:
			w.Header().Set(pressureHeader, "invalid")
		case 2:
			pin.InstanceID = strings.Repeat("2", 32)
			fallthrough
		default:
			setPressureHeader(w.Header(), telemetry.Sample{At: time.Now(), CPUPerMille: 920, MemoryBytes: 50, MemoryLimitBytes: 100})
		}
		writeJSON(w, 200, pin)
	})
	cfg.Admission.Pools = map[string]gateway.Class{"one": gateway.Batch, "two": gateway.Interactive}
	cfg.WorkerResources = map[string]gateway.WorkerResources{"one": {Threads: 1, MemoryMiB: 100, TempMiB: 100}, "two": {Threads: 1, MemoryMiB: 100, TempMiB: 100}}
	p := poolTestRegister(t, cfg)
	m := newGatewayMetrics(p, nil)
	check := func(ready, fresh bool) {
		t.Helper()
		hot, valid := p.grantPressure()("one")
		if p.ready() != ready || valid != fresh || hot != fresh {
			t.Fatalf("ready=%v valid=%v hot=%v", p.ready(), valid, hot)
		}
		rec := httptest.NewRecorder()
		m.handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		body := rec.Body.String()
		if strings.Contains(body, `curral_gateway_worker_cpu_ratio{worker="one"} 0.92`) != fresh ||
			strings.Contains(body, `curral_gateway_worker_pressure_valid{worker="one"} 1`) != fresh ||
			!strings.Contains(body, `curral_gateway_worker_pressure_valid{worker="two"} 0`) {
			t.Fatal("stale or missing metrics")
		}
	}
	check(true, true)
	for _, step := range []int32{1, 0, 2, 0} {
		phase.Store(step)
		if err := p.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		check(step != 2, step == 0)
	}
	p.quarantine(p.nodes["one"])
	check(false, false)
}

func TestAdaptiveDispatch(t *testing.T) {
	for _, mode := range []string{"adaptive", "adaptive-shadow"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newRoutingHistory(t.Context(), mode)
				h.resources = map[string]gateway.WorkerResources{"a": {Threads: 2, MemoryMiB: 256, TempMiB: 256}, "b": {Threads: 1, MemoryMiB: 128, TempMiB: 128}, "i": {Threads: 1, MemoryMiB: 128, TempMiB: 128}}
				p := &gatewayPool{revision: "rev", pools: map[string]gateway.Class{"a": gateway.Batch, "b": gateway.Batch, "i": gateway.Interactive}, nodes: map[string]*gatewayNode{}, resources: h.resources}
				var err error
				p.scheduler, err = gateway.NewScheduler(gateway.Admission{Pools: p.pools})
				if err != nil {
					t.Fatal(err)
				}
				defer p.scheduler.Close()
				for id := range p.pools {
					p.nodes[id] = &gatewayNode{lastOK: time.Now(), pin: clusterReady{WorkerID: id, InstanceID: "boot-" + id, Capacity: 1}, pressure: &workerPressure{until: time.Now().Add(pressureTTL)}}
				}
				p.nodes["a"].pressure.cpu = .95
				if err := p.publishLocked(); err != nil {
					t.Fatal(err)
				}
				q := queryRequest{SQL: "select 1"}
				_, trial := h.prepare(t.Context(), p, gateway.Batch, clusterPrincipal{}, q)
				for range 3 {
					trial.completed(p.nodes["a"], 120*time.Millisecond, 100)
				}
				dispatch := func(want, pressure string) {
					t.Helper()
					ctx, trial := h.prepare(t.Context(), p, gateway.Batch, clusterPrincipal{}, q)
					n, slot, err := p.acquire(ctx, gateway.Batch, "owner", time.Now())
					if err != nil {
						t.Fatal(err)
					}
					defer slot.Release()
					trial.dispatched(p, n)
					if trial.hint == nil || trial.hint.PressureDecision != pressure || slot.WorkerID != want {
						t.Fatalf("hint=%+v worker=%s", trial.hint, slot.WorkerID)
					}
				}
				if mode == "adaptive" {
					dispatch("b", "avoided")
				} else {
					dispatch("a", "avoided")
				}
				time.Sleep(pressureTTL)
				if mode == "adaptive" {
					dispatch("a", "unavailable")
				} else {
					dispatch("b", "unavailable")
				}
				rec := httptest.NewRecorder()
				newGatewayMetrics(p, h).handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
				if !strings.Contains(rec.Body.String(), `curral_gateway_routing_adaptive_total{class="batch",decision="`) || !strings.Contains(rec.Body.String(), `pressure="avoided"} 1`) {
					t.Fatal("missing adaptive metrics")
				}
			})
		})
	}
}
