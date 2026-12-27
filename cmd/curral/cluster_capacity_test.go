package main

import (
	"encoding/base64"
	"net/http"
	"testing"
)

func TestClusterCapacityCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("starts local Curral processes")
	}
	f, _, _, _ := m4Fixture(t)
	ports := clusterPorts(t, 6)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	const (
		resourceA = "--worker-resources=a=1:128:1024"
		resourceB = "--worker-resources=b=2:256:2048"
	)
	flags := func(first, second string) []string {
		return []string{
			"--pool-worker=interactive=a", "--pool-worker=batch=b", "--policy-pool-query=data.curral.pool",
			first, second,
		}
	}
	startGateway := func(label, listen string, a, b *clusterProcess) *clusterProcess {
		t.Helper()
		return f.start(t, "gateway", label, listen, f.catalog, f.filters, f.gatewayCert,
			append(flags(resourceA, resourceB), "--worker=a="+a.url, "--worker=b="+b.url,
				"--routing-mode=capacity", "--metrics-listen="+ports[5])...)
	}

	// Worker a disagrees only about the memory assigned to its peer.
	divergentA := f.m4Worker(t, "divergent-a", "a", ports[0], flags(resourceA, "--worker-resources=b=2:192:2048"))
	b := f.m4Worker(t, "b", "b", ports[1], flags(resourceB, resourceA))
	divergentReady := clusterWorkerReady(t, divergentA, private, "a")
	bReady := clusterWorkerReady(t, b, private, "b")
	if divergentReady.Revision == bReady.Revision {
		t.Fatalf("different resource maps produced the same revision: %s", bReady.Revision)
	}
	startGateway("divergent-gateway", ports[2], divergentA, b).rejectStartup(t)
	divergentA.stop()

	a := f.m4Worker(t, "a", "a", ports[3], flags(resourceA, resourceB))
	aReady := clusterWorkerReady(t, a, private, "a")
	if aReady.Revision != bReady.Revision || aReady.InstanceID == bReady.InstanceID {
		t.Fatalf("workers must share a revision and have distinct instances: a %+v, b %+v", aReady, bReady)
	}
	g := startGateway("capacity-gateway", ports[4], a, b)
	g.ready(t, public, "/readyz")
	wantMetrics := map[string]float64{
		`curral_gateway_worker_ready{worker="a"}`:           1,
		`curral_gateway_worker_ready{worker="b"}`:           1,
		`curral_gateway_pool_capacity{class="interactive"}`: 1,
		`curral_gateway_pool_capacity{class="batch"}`:       1,
	}
	if got := mixedMetrics(t, public, "http://"+ports[5]); !mixedMetricsMatch(got, wantMetrics) {
		t.Fatalf("want both workers registered with one slot in each pool: want %v, got %v", wantMetrics, got)
	}

	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("basic-admin:"+clusterE2EPassword))
	interactive := mixedExpectRow(t, clusterCall(t, public, g.url, http.MethodPost, "/v1/query", "", mixedQuery,
		http.Header{"Authorization": {basic}}), "{\"n\":1}\n")
	batch := mixedExpectRow(t, clusterCall(t, public, g.url, http.MethodPost, "/v1/query", f.admin, mixedQuery, nil), "{\"n\":1}\n")
	executions := checkM4Audit(t, g, map[string]*clusterProcess{"a": a, "b": b}, aReady.Revision,
		map[string]m4AuditExpectation{
			interactive: {http.StatusOK, m4Interactive, "basic-admin", "", true},
			batch:       {http.StatusOK, m4Batch, "admin", "", true},
		})
	if executions[interactive].WorkerInstance != aReady.InstanceID || executions[batch].WorkerInstance != bReady.InstanceID {
		t.Fatalf("gateway did not dispatch to the registered instances: %+v", executions)
	}
}
