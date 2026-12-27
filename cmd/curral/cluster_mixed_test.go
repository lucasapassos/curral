package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
)

const (
	mixedBatchActive = `curral_gateway_active{class="batch"}`
	mixedBatchQueued = `curral_gateway_queued{class="batch"}`
	mixedQuery       = `{"sql":"SELECT 1 AS n","format":"ndjson"}`
	mixedDelegated   = `{"sql":"SELECT id FROM orders ORDER BY id LIMIT 1","format":"ndjson"}`
)

func TestClusterM3(t *testing.T) {
	if testing.Short() || os.Getenv("CURRAL_CLUSTER_MIXED_LOAD") != "1" {
		t.Skip("set CURRAL_CLUSTER_MIXED_LOAD=1 to exercise class admission and worker discovery")
	}
	t.Run("static admission", testClusterM3Admission)
	t.Run("dynamic inventory", testClusterM3Inventory)
}

func testClusterM3Admission(t *testing.T) {
	f := newClusterFixture(t)
	extraA, extraB := clusterNewKey(t), clusterNewKey(t)
	users, err := os.ReadFile(f.users)
	if err != nil {
		t.Fatal(err)
	}
	extra := fmt.Sprintf(`  - name: extra-a
    key_sha256: %s
    roles: [admin]
  - name: extra-b
    key_sha256: %s
    roles: [admin]
`, clusterKeyHash(extraA), clusterKeyHash(extraB))
	f.users = clusterWrite(t, f.dir, "mixed-users.yaml", strings.Replace(string(users), "identities:", extra+"identities:", 1))
	ports := clusterPorts(t, 4)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	a := f.mixedWorker(t, "a", "a", ports[0])
	b := f.mixedWorker(t, "b", "b", ports[1])
	readyA := clusterWorkerReady(t, a, private, "a")
	readyB := clusterWorkerReady(t, b, private, "b")
	g := f.mixedGateway(t, ports[2], ports[3],
		"--worker", "a="+a.url, "--worker", "b="+b.url,
		"--interactive-principal", "api_key:capped", "--interactive-principal", "basic:basic-admin",
		"--queue-per-class", "2", "--queue-per-identity", "1", "--queue-timeout", "6s",
		"--max-active-per-identity", "1")
	g.ready(t, public, "/readyz")
	metrics := "http://" + ports[3]
	streamID, stream := mixedPause(t, g, f.admin)
	query := func(key, body string, headers http.Header) clusterResponse {
		return clusterCall(t, public, g.url, http.MethodPost, "/v1/query", key, body, headers)
	}

	// Changing the delegated subject cannot get a second queue entry for the key.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := mixedAsync(public, clusterRequest(t, ctx, g.url, http.MethodPost, "/v1/query",
		f.uncapped, mixedDelegated, clusterIdentity("viewer")))
	mixedWaitMetrics(t, public, metrics, map[string]float64{mixedBatchActive: 1, mixedBatchQueued: 1})
	identityLimit := query(f.uncapped, mixedDelegated, clusterIdentity("partial"))
	mixedRefusal(t, identityLimit, http.StatusTooManyRequests)

	expiring := mixedAsync(public, clusterRequest(t, t.Context(), g.url, http.MethodPost, "/v1/query", extraA, mixedQuery, nil))
	mixedWaitMetrics(t, public, metrics, map[string]float64{mixedBatchQueued: 2})
	overload := query(extraB, mixedQuery, nil)
	mixedRefusal(t, overload, http.StatusServiceUnavailable)
	query("", mixedQuery, nil).expect(t, http.StatusUnauthorized)

	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("basic-admin:"+clusterE2EPassword))
	basicID := mixedExpectRow(t, query("", mixedQuery, http.Header{"Authorization": {basic}}), "{\"n\":1}\n")
	delegated := query(f.capped, mixedDelegated, clusterIdentity("viewer"))
	interactiveID := mixedExpectRow(t, delegated, "{\"id\":1}\n")
	if delegated.headers.Get("X-Curral-Effective-Subject") != "viewer" {
		t.Fatalf("wrong authenticated delegated subject: %v", delegated.headers)
	}

	cancel()
	if err := (<-canceled).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued client cancellation: %v", err)
	}
	mixedWaitMetrics(t, public, metrics, map[string]float64{
		`curral_gateway_requests_total{class="batch",status="499"}`: 1,
	})
	timedOut := mixedResult(t, expiring)
	mixedRefusal(t, timedOut, http.StatusServiceUnavailable)
	if !strings.Contains(string(timedOut.body), "gateway queue timeout") {
		t.Fatalf("queued request did not expire in the queue: %s", timedOut.body)
	}

	progressing := mixedAsync(public, clusterRequest(t, t.Context(), g.url, http.MethodPost, "/v1/query",
		f.uncapped, mixedDelegated, clusterIdentity("viewer")))
	mixedWaitMetrics(t, public, metrics, map[string]float64{mixedBatchActive: 1, mixedBatchQueued: 1})
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	progressID := mixedExpectRow(t, mixedResult(t, progressing), "{\"id\":1}\n")
	mixedWaitMetrics(t, public, metrics, map[string]float64{
		mixedBatchActive: 0, mixedBatchQueued: 0,
		`curral_gateway_active{class="interactive"}`: 0, `curral_gateway_queued{class="interactive"}`: 0,
		`curral_gateway_requests_total{class="batch",status="200"}`:                     1,
		`curral_gateway_requests_total{class="batch",status="429"}`:                     1,
		`curral_gateway_requests_total{class="batch",status="503"}`:                     2,
		`curral_gateway_requests_total{class="batch",status="499"}`:                     2,
		`curral_gateway_requests_total{class="interactive",status="200"}`:               2,
		`curral_gateway_duration_seconds_count{class="batch",stage="queue"}`:            6,
		`curral_gateway_duration_seconds_count{class="interactive",stage="first_byte"}`: 2,
		`curral_gateway_duration_seconds_count{class="interactive",stage="total"}`:      2,
	})

	dispatches := mixedAudit(t, g, a, b)
	for id, status := range map[string]int{
		streamID: 499, progressID: 200, basicID: 200, interactiveID: 200,
		identityLimit.headers.Get("X-Request-Id"): 429,
		overload.headers.Get("X-Request-Id"):      503,
		timedOut.headers.Get("X-Request-Id"):      503,
	} {
		if ev := dispatches[id]; ev.Status != status {
			t.Fatalf("request %s has dispatch status %d, want %d", id, ev.Status, status)
		}
	}
	streamEvent, progress := dispatches[streamID], dispatches[progressID]
	if len(dispatches) != 8 || progress.WorkloadClass != "batch" || progress.Actor != "uncapped" || progress.User != "viewer" ||
		progress.TimingMS["queue"] <= 0 ||
		streamEvent.WorkloadClass != "batch" || dispatches[interactiveID].Actor != "capped" || dispatches[basicID].AuthMethod != "basic" {
		t.Fatalf("unexpected static admission audit: %+v", dispatches)
	}
	for id, ev := range dispatches {
		if ev.Status == 499 && id != streamID && (ev.WorkerID != "" || ev.WorkloadClass != "batch" ||
			ev.User != "viewer" || ev.Actor != "uncapped") {
			t.Fatalf("queued cancellation executed or lost its original identity: %+v", ev)
		}
	}
	for _, id := range []string{basicID, interactiveID} {
		ev := dispatches[id]
		if ev.WorkloadClass != "interactive" || ev.WorkerInstance == streamEvent.WorkerInstance ||
			(ev.WorkerInstance != readyA.InstanceID && ev.WorkerInstance != readyB.InstanceID) {
			t.Fatalf("interactive request did not use reserved capacity: %+v", ev)
		}
	}
}

func (f clusterFixture) mixedWorker(t *testing.T, label, id, address string) *clusterProcess {
	t.Helper()
	return f.start(t, "worker", label, address, f.catalog, f.filters, f.workerCert,
		"--worker-id", id, "--gateway-name", "gateway.test", "--max-concurrency", "1", "--query-timeout", "60s")
}

func (f clusterFixture) mixedGateway(t *testing.T, address, metrics string, flags ...string) *clusterProcess {
	t.Helper()
	options := []string{"--metrics-listen", metrics, "--query-timeout", "60s",
		"--interactive-slots", "1", "--batch-slots", "1"}
	return f.start(t, "gateway", "mixed-gateway", address, f.catalog, f.filters, f.gatewayCert, append(options, flags...)...)
}

func mixedPause(t *testing.T, gateway *clusterProcess, credential string) (string, io.ReadCloser) {
	t.Helper()
	dialer := &net.Dialer{}
	transport := &http.Transport{DisableCompression: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 55 * time.Second}
	body := fmt.Sprintf(`{"sql":%q,"format":"ndjson","max_rows":%d}`, clusterMixedSQL, clusterMixedRows)
	resp, err := client.Do(clusterRequest(t, t.Context(), gateway.url, http.MethodPost, "/v1/query", credential, body, nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	id := resp.Header.Get("X-Request-Id")
	if resp.StatusCode != http.StatusOK || id == "" {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("paused stream HTTP %d, request ID %q: %s", resp.StatusCode, id, data)
	}
	first, err := bufio.NewReader(resp.Body).ReadSlice('\n')
	if err != nil {
		t.Fatalf("paused stream first row: %v", err)
	}
	var row struct{ Payload string }
	clusterDecode(t, first, &row)
	if row.Payload != strings.Repeat("x", 512) {
		t.Fatal("paused stream returned an unexpected row")
	}
	return id, resp.Body
}

type mixedResponse struct {
	response clusterResponse
	err      error
}

func mixedAsync(client *http.Client, req *http.Request) <-chan mixedResponse {
	done := make(chan mixedResponse, 1)
	go func() {
		resp, err := client.Do(req)
		if err != nil {
			done <- mixedResponse{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		done <- mixedResponse{
			response: clusterResponse{status: resp.StatusCode, headers: resp.Header, trailer: resp.Trailer, body: body},
			err:      err,
		}
	}()
	return done
}

func mixedResult(t *testing.T, result <-chan mixedResponse) clusterResponse {
	t.Helper()
	got := <-result
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.response
}

func mixedRefusal(t *testing.T, res clusterResponse, status int) {
	t.Helper()
	res.expect(t, status)
	if res.headers.Get("Retry-After") != "1" {
		t.Fatalf("HTTP %d without Retry-After: 1: %v", status, res.headers)
	}
}

func mixedExpectRow(t *testing.T, res clusterResponse, row string) string {
	t.Helper()
	res.expect(t, http.StatusOK)
	if string(res.body) != row || res.trailer.Get("X-Curral-Row-Count") != "1" || res.trailer.Get("X-Curral-Error") != "" {
		t.Fatalf("want row %q, got %q with trailers %v", row, res.body, res.trailer)
	}
	return res.headers.Get("X-Request-Id")
}

func mixedMetrics(t *testing.T, client *http.Client, endpoint string) map[string]float64 {
	t.Helper()
	res := clusterCall(t, client, endpoint, http.MethodGet, "/metrics", "", "", nil)
	if res.status != http.StatusOK {
		t.Fatalf("metrics HTTP %d: %s", res.status, res.body)
	}
	values := make(map[string]float64)
	for line := range strings.SplitSeq(string(res.body), "\n") {
		if !strings.HasPrefix(line, "curral_gateway_") {
			continue
		}
		name, value, _ := strings.Cut(line, " ")
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatalf("invalid metric %q: %v", line, err)
		}
		values[name] = n
	}
	return values
}

func mixedMetricsMatch(values, want map[string]float64) bool {
	for name, expected := range want {
		if actual, ok := values[name]; !ok || actual != expected {
			return false
		}
	}
	return true
}

func mixedWaitMetrics(t *testing.T, client *http.Client, endpoint string, want map[string]float64) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		values := mixedMetrics(t, client, endpoint)
		if mixedMetricsMatch(values, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics did not reach %v, last scrape %v", want, values)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func mixedAudit(t *testing.T, gateway *clusterProcess, workers ...*clusterProcess) map[string]audit.Event {
	t.Helper()
	// Stop the gateway first to finish any pending cancellation and flush audit.
	gateway.stop()
	dispatches := make(map[string]audit.Event)
	for _, ev := range clusterAudit(t, gateway.auditPath) {
		if ev.Event != "dispatch" {
			continue
		}
		if _, duplicate := dispatches[ev.RequestID]; ev.RequestID == "" || duplicate || ev.SQL != "" ||
			!clusterHex(ev.SQLSHA256, 32) || !clusterHex(ev.ClusterRevision, 32) {
			t.Fatalf("invalid dispatch: %+v", ev)
		}
		dispatches[ev.RequestID] = ev
	}
	queries := make(map[string]audit.Event)
	for _, worker := range workers {
		worker.stop()
		for _, ev := range clusterAudit(t, worker.auditPath) {
			if ev.Event != "query" {
				continue
			}
			dispatch, ok := dispatches[ev.RequestID]
			if _, duplicate := queries[ev.RequestID]; duplicate || !ok || ev.WorkerID != dispatch.WorkerID ||
				ev.WorkerInstance != dispatch.WorkerInstance || !clusterHex(ev.WorkerInstance, 16) ||
				ev.ClusterRevision != dispatch.ClusterRevision || ev.SQL != "" || ev.SQLSHA256 != dispatch.SQLSHA256 ||
				ev.User != dispatch.User || ev.Actor != dispatch.Actor {
				t.Fatalf("worker execution and dispatch disagree: query %+v, dispatch %+v", ev, dispatch)
			}
			queries[ev.RequestID] = ev
		}
	}
	for id, ev := range dispatches {
		query, executed := queries[id]
		_, queueTiming := ev.TimingMS["queue"]
		if !queueTiming || executed != (ev.WorkerID != "") || (ev.WorkerID == "") != (ev.WorkerInstance == "") ||
			(executed && (ev.Status == 429 || ev.Status == 503)) ||
			(ev.Status == 200 && (!executed || query.Status != 200 || query.Rows != 1 || query.Error != "" ||
				ev.TimingMS["first_byte"] <= 0 || ev.TimingMS["total"] < ev.TimingMS["first_byte"])) ||
			(executed && ev.Status == 499 && (query.Error == "" || query.Rows >= clusterMixedRows)) {
			t.Fatalf("unexpected dispatch or execution: dispatch %+v, query %+v", ev, query)
		}
	}
	return dispatches
}
