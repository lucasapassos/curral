package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testClusterM3Inventory(t *testing.T) {
	f := newClusterFixture(t)
	ports := clusterPorts(t, 5)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	a := f.mixedWorker(t, "original-a", "a", ports[0])
	b := f.mixedWorker(t, "b", "b", ports[1])
	replacement := f.mixedWorker(t, "replacement-a", "a", ports[2])
	originalReady := clusterWorkerReady(t, a, private, "a")
	bReady := clusterWorkerReady(t, b, private, "b")
	replacementReady := clusterWorkerReady(t, replacement, private, "a")
	if originalReady.InstanceID == replacementReady.InstanceID || originalReady.Revision != replacementReady.Revision {
		t.Fatalf("replacement must have a new instance and the same revision: %+v %+v", originalReady, replacementReady)
	}

	file := filepath.Join(f.dir, "workers.json")
	write := func(generation uint64, workers ...string) {
		t.Helper()
		if workers == nil {
			workers = []string{}
		}
		data, err := json.Marshal(struct {
			Generation uint64   `json:"generation"`
			Workers    []string `json:"workers"`
		}{generation, workers})
		if err != nil {
			t.Fatal(err)
		}
		next := clusterWrite(t, f.dir, "workers.next", string(data))
		if err := os.Rename(next, file); err != nil {
			t.Fatal(err)
		}
	}
	write(1, "a="+a.url)
	g := f.mixedGateway(t, ports[3], ports[4], "--worker-file", file, "--interactive-principal", "api_key:admin")
	g.ready(t, public, "/readyz")
	metrics := "http://" + ports[4]
	state := func(ready, active, degraded float64) map[string]float64 {
		return map[string]float64{
			"curral_gateway_ready_workers":               ready,
			"curral_gateway_capacity":                    ready,
			"curral_gateway_degraded":                    degraded,
			`curral_gateway_active{class="interactive"}`: active,
		}
	}
	query := func() clusterResponse {
		return clusterCall(t, public, g.url, http.MethodPost, "/v1/query", f.admin, mixedQuery, nil)
	}

	streamID, stream := mixedPause(t, g, f.admin)
	write(2, "a="+a.url, "b="+b.url)
	mixedWaitMetrics(t, public, metrics, state(2, 1, 0))
	write(3, "b="+b.url)
	mixedWaitMetrics(t, public, metrics, state(1, 1, 1))
	survivor := mixedExpectRow(t, query(), "{\"n\":1}\n")

	// Publishing a new origin for a must leave it ineligible until the old
	// instance confirms cancellation. Omitting b makes this state observable.
	write(4, "a="+replacement.url)
	mixedWaitMetrics(t, public, metrics, state(0, 1, 1))
	clusterCall(t, public, g.url, http.MethodGet, "/healthz", "", "", nil).expect(t, http.StatusOK)
	clusterCall(t, public, g.url, http.MethodGet, "/readyz", "", "", nil).expect(t, http.StatusServiceUnavailable)
	refused := query()
	mixedRefusal(t, refused, http.StatusServiceUnavailable)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	mixedWaitMetrics(t, public, metrics, state(1, 0, 1))
	g.ready(t, public, "/readyz")
	newInstance := mixedExpectRow(t, query(), "{\"n\":1}\n")
	mixedWaitMetrics(t, public, metrics, state(1, 0, 1))

	// Membership polls every two seconds. Keep the stale file across two polls.
	write(2, "a="+a.url, "b="+b.url)
	want := state(1, 0, 1)
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		if got := mixedMetrics(t, public, metrics); !mixedMetricsMatch(got, want) {
			t.Fatalf("stale file changed pool membership: want %v, got %v", want, got)
		}
		time.Sleep(100 * time.Millisecond)
	}
	afterStale := mixedExpectRow(t, query(), "{\"n\":1}\n")
	write(5)
	mixedWaitMetrics(t, public, metrics, state(0, 0, 1))
	clusterCall(t, public, g.url, http.MethodGet, "/healthz", "", "", nil).expect(t, http.StatusOK)
	clusterCall(t, public, g.url, http.MethodGet, "/readyz", "", "", nil).expect(t, http.StatusServiceUnavailable)
	drained := query()
	mixedRefusal(t, drained, http.StatusServiceUnavailable)

	dispatches := mixedAudit(t, g, a, b, replacement)
	for id, instance := range map[string]string{
		streamID: originalReady.InstanceID, survivor: bReady.InstanceID,
		newInstance: replacementReady.InstanceID, afterStale: replacementReady.InstanceID,
		refused.headers.Get("X-Request-Id"): "", drained.headers.Get("X-Request-Id"): "",
	} {
		wantedStatus := http.StatusOK
		if id == streamID {
			wantedStatus = 499
		} else if instance == "" {
			wantedStatus = http.StatusServiceUnavailable
		}
		if ev := dispatches[id]; ev.WorkerInstance != instance || ev.Status != wantedStatus || ev.WorkloadClass != "interactive" {
			t.Fatalf("request %s did not use the expected instance and admission: %+v", id, ev)
		}
	}
	if len(dispatches) != 6 {
		t.Fatalf("unexpected dynamic dispatches: %+v", dispatches)
	}
}
