package main

import (
	"encoding/base64"
	"net/http"
	"testing"
)

func testClusterM4Revision(t *testing.T) {
	f, _, _, _ := m4Fixture(t)
	ports := clusterPorts(t, 5)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)

	// The divergent worker has valid settings and the right ID and TLS
	// credentials. Its only disagreement is which worker serves each pool.
	divergentFlags := m4Flags()
	divergentFlags[1], divergentFlags[3] = "interactive=b", "batch=a"
	oldA := f.m4Worker(t, "divergent-a", "a", ports[0], divergentFlags)
	b := f.m4Worker(t, "b", "b", ports[1], m4Flags())
	oldReady := clusterWorkerReady(t, oldA, private, "a")
	bReady := clusterWorkerReady(t, b, private, "b")
	if oldReady.Revision == bReady.Revision {
		t.Fatalf("swapping pool bindings left the cluster revision unchanged: %s", oldReady.Revision)
	}
	g := f.start(t, "gateway", "divergent-gateway", ports[2], f.catalog, f.filters, f.gatewayCert,
		append(m4Flags(), "--worker", "a="+oldA.url, "--worker", "b="+b.url)...)
	g.rejectStartup(t)
	oldA.stop()

	a := f.m4Worker(t, "corrected-a", "a", ports[3], m4Flags())
	aReady := clusterWorkerReady(t, a, private, "a")
	if aReady.Revision != bReady.Revision || aReady.InstanceID == oldReady.InstanceID {
		t.Fatalf("corrected worker must agree with the cluster and have a new instance: old %+v, new %+v, peer %+v", oldReady, aReady, bReady)
	}
	g = f.start(t, "gateway", "corrected-gateway", ports[4], f.catalog, f.filters, f.gatewayCert,
		append(m4Flags(), "--worker", "a="+a.url, "--worker", "b="+b.url)...)
	g.ready(t, public, "/readyz")
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("basic-admin:"+clusterE2EPassword))
	interactive := mixedExpectRow(t, clusterCall(t, public, g.url, http.MethodPost, "/v1/query", "", mixedQuery,
		http.Header{"Authorization": {basic}}), "{\"n\":1}\n")
	batch := mixedExpectRow(t, clusterCall(t, public, g.url, http.MethodPost, "/v1/query", f.admin, mixedQuery, nil), "{\"n\":1}\n")
	executions := checkM4Audit(t, g, map[string]*clusterProcess{"a": a, "b": b}, aReady.Revision,
		map[string]m4AuditExpectation{
			interactive: {200, m4Interactive, "basic-admin", "", true},
			batch:       {200, m4Batch, "admin", "", true},
		})
	if executions[interactive].WorkerInstance != aReady.InstanceID || executions[batch].WorkerInstance != bReady.InstanceID {
		t.Fatalf("corrected gateway did not use the registered worker instances: %+v", executions)
	}
}
