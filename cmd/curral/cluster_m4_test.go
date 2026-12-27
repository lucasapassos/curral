package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
)

const (
	m4Interactive       = "interactive"
	m4Batch             = "batch"
	m4InteractiveActive = `curral_gateway_active{class="interactive"}`
	m4ProtectedQuery    = `{"sql":"SELECT id, private_value FROM orders ORDER BY id","format":"ndjson"}`
	m4ProtectedRow      = "{\"id\":1,\"private_value\":null}\n"
	m4GroupQuery        = `{"sql":"SELECT id FROM stream_rows WHERE id = 0","format":"ndjson"}`
)

func TestClusterM4(t *testing.T) {
	if testing.Short() || os.Getenv("CURRAL_CLUSTER_MIXED_LOAD") != "1" {
		t.Skip("set CURRAL_CLUSTER_MIXED_LOAD=1 to exercise SQL pools and shared quotas")
	}
	t.Run("isolation and quotas", testClusterM4Isolation)
	t.Run("pool mapping revision mismatch", testClusterM4Revision)
}

func m4Flags() []string {
	return []string{
		"--pool-worker", "interactive=a", "--pool-worker", "batch=b",
		"--policy-pool-query", "data.curral.pool", "--policy-limits-query", "data.curral.limits",
		"--threads", "1", "--memory-limit", "128MiB", "--max-temp-size", "1GiB",
		"--max-concurrency-per-user", "1", "--max-concurrency-per-actor", "2",
		"--query-timeout", "60s",
	}
}

func (f clusterFixture) m4Worker(t *testing.T, label, id, address string, flags []string) *clusterProcess {
	t.Helper()
	return f.start(t, "worker", label, address, f.catalog, f.filters, f.workerCert,
		slices.Concat(flags, []string{"--worker-id", id, "--gateway-name", "gateway.test", "--max-concurrency", "1"})...)
}

func m4Fixture(t *testing.T) (clusterFixture, string, string, string) {
	t.Helper()
	f := newClusterFixture(t)
	partner, blocked, unassigned := clusterNewKey(t), clusterNewKey(t), clusterNewKey(t)
	users, err := os.ReadFile(f.users)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture puts uncapped immediately before the identities section.
	// Its key limit is stricter than the process-wide actor limit.
	extra := fmt.Sprintf(`    max_concurrency: 1
  - name: partner
    key_sha256: %s
    roles: [admin]
    delegation: true
    attributes: {workload: scheduled}
  - name: blocked
    key_sha256: %s
    roles: [admin]
  - name: unassigned
    key_sha256: %s
    roles: [admin]
identities:
  - match: group-batch
    roles: [viewer]
  - match: group-interactive
    roles: [viewer]
`, clusterKeyHash(partner), clusterKeyHash(blocked), clusterKeyHash(unassigned))
	f.users = clusterWrite(t, f.dir, "m4-users.yaml", strings.Replace(string(users), "identities:\n", extra, 1))
	basePolicy, err := os.ReadFile(f.policy)
	if err != nil {
		t.Fatal(err)
	}
	f.policy = clusterWrite(t, f.dir, "m4-policy.rego", string(basePolicy)+`
# Routing has an operation and authenticated identity before SQL inspection.
routable if {
    input.operation in {"query", "schema", "databases"}
    not input.sql
    not input.statement_type
}

pool := "interactive" if {
    routable
    input.auth_method == "basic"
    "admin" in input.roles
}

pool := "interactive" if {
    routable
    input.actor.name == "uncapped"
    "viewer" in input.roles
    input.user in {"partial", "group-interactive"}
}

pool := "interactive" if {
    routable
    input.actor.name == "partner"
    "viewer" in input.roles
    input.operation == "schema"
}

pool := "batch" if {
    routable
    input.actor.name == "partner"
    input.actor.attributes.workload == "scheduled"
    input.operation == "query"
    "viewer" in input.roles
}

pool := "batch" if {
    routable
    input.actor.name == "uncapped"
    input.user == "viewer"
    "viewer" in input.roles
}

pool := "batch" if {
    routable
    input.actor.name == "capped"
    "viewer" in input.roles
}

pool := "batch" if {
    routable
    input.user == "admin"
    input.auth_method == "api_key"
}

pool := "deny" if input.user == "blocked"

allow if {
    input.actor.name in {"partner", "uncapped"}
    input.identity.kind == "user"
    input.statement_type == "SELECT"
    input.resolved
    "viewer" in input.roles
    input.tables in {["sales.main.orders"], ["sales.main.stream_rows"]}
}

limits := {"max_concurrency": 1, "concurrency_group": "scheduled-streams"} if {
    input.statement_type == "SELECT"
    input.resolved
    input.tables == ["sales.main.stream_rows"]
    input.user in {"group-batch", "group-interactive"}
}
`)
	return f, partner, blocked, unassigned
}

func testClusterM4Isolation(t *testing.T) {
	f, partner, blocked, unassigned := m4Fixture(t)
	ports := clusterPorts(t, 4)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	a := f.m4Worker(t, "a", "a", ports[0], m4Flags())
	b := f.m4Worker(t, "b", "b", ports[1], m4Flags())
	readyA := clusterWorkerReady(t, a, private, "a")
	readyB := clusterWorkerReady(t, b, private, "b")
	if readyA.Revision != readyB.Revision {
		t.Fatalf("identical M4 settings produced different revisions: %+v and %+v", readyA, readyB)
	}
	g := f.start(t, "gateway", "m4-gateway", ports[2], f.catalog, f.filters, f.gatewayCert,
		append(m4Flags(), "--worker", "a="+a.url, "--worker", "b="+b.url, "--metrics-listen", ports[3])...)
	g.ready(t, public, "/readyz")
	metrics := "http://" + ports[3]
	waitActive := func(interactive, batch float64) {
		t.Helper()
		mixedWaitMetrics(t, public, metrics, map[string]float64{
			m4InteractiveActive: interactive, mixedBatchActive: batch,
		})
	}
	query := func(key, subject, body string) clusterResponse {
		t.Helper()
		var headers http.Header
		if subject != "" {
			headers = clusterIdentity(subject)
		}
		return clusterCall(t, public, g.url, http.MethodPost, "/v1/query", key, body, headers)
	}
	schema := func(subject string) clusterResponse {
		t.Helper()
		return clusterCall(t, public, g.url, http.MethodGet, "/v1/schema?table=orders", partner, "", clusterIdentity(subject))
	}
	wantAudit := make(map[string]m4AuditExpectation)
	watch := func(id string, want m4AuditExpectation) {
		t.Helper()
		if _, duplicate := wantAudit[id]; id == "" || duplicate {
			t.Fatalf("missing or duplicate request ID %q", id)
		}
		wantAudit[id] = want
	}
	refuse := func(res clusterResponse, want m4AuditExpectation) {
		t.Helper()
		mixedRefusal(t, res, want.status)
		watch(res.headers.Get("X-Request-Id"), want)
	}
	closeStream := func(stream io.ReadCloser) {
		t.Helper()
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		waitActive(0, 0)
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("basic-admin:"+clusterE2EPassword))
	interactiveQuery := func() clusterResponse {
		t.Helper()
		return clusterCall(t, public, g.url, http.MethodPost, "/v1/query", "", mixedQuery,
			http.Header{"Authorization": {basic}, "X-Curral-Workload-Class": {m4Batch}})
	}

	// Keep batch occupied while real interactive queries finish. A forged
	// class header on a Basic request cannot change the policy's choice.
	id, stream := m4Pause(t, g, f.uncapped, "viewer")
	watch(id, m4AuditExpectation{499, m4Batch, "viewer", "uncapped", true})
	waitActive(0, 1)
	for range 3 {
		id := mixedExpectRow(t, interactiveQuery(), "{\"n\":1}\n")
		watch(id, m4AuditExpectation{200, m4Interactive, "basic-admin", "", true})
	}
	waitActive(0, 1)
	refuse(query(f.admin, "", mixedQuery), m4AuditExpectation{503, m4Batch, "admin", "", false})

	// The target pool has capacity and the subject differs. The delegating
	// key's own cap still applies across both subjects and worker pools.
	refuse(query(f.uncapped, "partial", m4ProtectedQuery), m4AuditExpectation{429, m4Interactive, "partial", "uncapped", false})
	closeStream(stream)
	interactive := mixedExpectRow(t, query(f.uncapped, "partial", m4ProtectedQuery), m4ProtectedRow)
	watch(interactive, m4AuditExpectation{200, m4Interactive, "partial", "uncapped", true})
	waitActive(0, 0)

	// The same actor and subject use batch for SQL and interactive for
	// schema. A different subject can still use the actor's second slot.
	id, stream = m4Pause(t, g, partner, "partial")
	watch(id, m4AuditExpectation{499, m4Batch, "partial", "partner", true})
	waitActive(0, 1)
	refuse(schema("partial"), m4AuditExpectation{429, m4Interactive, "partial", "partner", false})
	res := schema("viewer")
	res.expect(t, http.StatusOK)
	watch(res.headers.Get("X-Request-Id"), m4AuditExpectation{200, m4Interactive, "viewer", "partner", true})
	closeStream(stream)
	res = schema("partial")
	res.expect(t, http.StatusOK)
	watch(res.headers.Get("X-Request-Id"), m4AuditExpectation{200, m4Interactive, "partial", "partner", true})
	batch := mixedExpectRow(t, query(partner, "partial", m4ProtectedQuery), m4ProtectedRow)
	watch(batch, m4AuditExpectation{200, m4Batch, "partial", "partner", true})
	waitActive(0, 0)

	// The group only exists for inspected stream_rows queries. While an
	// interactive stream owns it, a batch query against orders can finish.
	id, stream = m4Pause(t, g, f.uncapped, "group-interactive")
	watch(id, m4AuditExpectation{499, m4Interactive, "group-interactive", "uncapped", true})
	waitActive(1, 0)
	refuse(interactiveQuery(), m4AuditExpectation{503, m4Interactive, "basic-admin", "", false})
	groupRefusal := query(partner, "group-batch", m4GroupQuery)
	refuse(groupRefusal, m4AuditExpectation{429, m4Batch, "group-batch", "partner", true})
	waitActive(1, 0)
	id = mixedExpectRow(t, query(partner, "group-batch", mixedDelegated), "{\"id\":1}\n")
	watch(id, m4AuditExpectation{200, m4Batch, "group-batch", "partner", true})
	waitActive(1, 0)
	closeStream(stream)
	id = mixedExpectRow(t, query(partner, "group-batch", m4GroupQuery), "{\"id\":0}\n")
	watch(id, m4AuditExpectation{200, m4Batch, "group-batch", "partner", true})
	waitActive(0, 0)

	// The actor's role ceiling leaves partial with viewer and full with no
	// effective roles. The base SQL policy allows both subjects on orders.
	id = mixedExpectRow(t, query(f.capped, "partial", m4ProtectedQuery), m4ProtectedRow)
	watch(id, m4AuditExpectation{200, m4Batch, "partial", "capped", true})
	noRole := query(f.capped, "full", m4ProtectedQuery)
	noRole.expect(t, http.StatusForbidden)
	watch(noRole.headers.Get("X-Request-Id"), m4AuditExpectation{403, "", "full", "capped", false})

	// Both keys would pass SQL authorization. Refuse the unknown or missing
	// pool even for SQL that could not pass inspection.
	for _, tc := range []struct{ key, user string }{{blocked, "blocked"}, {unassigned, "unassigned"}} {
		for _, body := range []string{mixedQuery, `{"sql":"SELECT * FROM","format":"ndjson"}`} {
			res := query(tc.key, "", body)
			res.expect(t, http.StatusForbidden)
			watch(res.headers.Get("X-Request-Id"), m4AuditExpectation{403, "", tc.user, "", false})
		}
	}
	waitActive(0, 0)
	executions := checkM4Audit(t, g, map[string]*clusterProcess{"a": a, "b": b}, readyA.Revision, wantAudit)
	denial := executions[groupRefusal.headers.Get("X-Request-Id")]
	if denial.Status != http.StatusTooManyRequests || denial.Resolved == nil || !*denial.Resolved ||
		!slices.Equal(denial.Tables, []string{"sales.main.stream_rows"}) || denial.Rows != 0 {
		t.Fatalf("shared group denial must follow inspection and precede execution: %+v", denial)
	}
	for _, id := range []string{interactive, batch} {
		ev := executions[id]
		if !slices.Contains(ev.RowFilters, "sales.main.orders") ||
			!slices.Equal(ev.MaskedColumns["sales.main.orders"], []string{"private_value"}) {
			t.Fatalf("protected query %s lost its row filter or mask: %+v", id, ev)
		}
	}
	f.verifySnapshots(t)
}

func m4Pause(t *testing.T, g *clusterProcess, key, subject string) (string, io.ReadCloser) {
	t.Helper()
	dialer := &net.Dialer{}
	transport := &http.Transport{DisableCompression: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 55 * time.Second}
	body := fmt.Sprintf(`{"sql":%q,"format":"ndjson","max_rows":%d}`, clusterMixedSQL, clusterMixedRows)
	resp, err := client.Do(clusterRequest(t, t.Context(), g.url, http.MethodPost, "/v1/query", key, body, clusterIdentity(subject)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	id := resp.Header.Get("X-Request-Id")
	if resp.StatusCode != http.StatusOK || id == "" {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("pause stream for %s: HTTP %d, request ID %q: %s", subject, resp.StatusCode, id, data)
	}
	first, err := bufio.NewReader(resp.Body).ReadSlice('\n')
	if err != nil {
		t.Fatalf("first row for %s: %v", subject, err)
	}
	var row struct{ Payload string }
	clusterDecode(t, first, &row)
	if row.Payload != strings.Repeat("x", 512) {
		t.Fatalf("unexpected first row for %s", subject)
	}
	return id, resp.Body
}

type m4AuditExpectation struct {
	status             int
	class, user, actor string
	dispatched         bool
}

func checkM4Audit(t *testing.T, g *clusterProcess, workers map[string]*clusterProcess, revision string, expected map[string]m4AuditExpectation) map[string]audit.Event {
	t.Helper()
	g.stop()
	dispatches := make(map[string]audit.Event)
	for _, ev := range clusterAudit(t, g.auditPath) {
		if ev.Event != "dispatch" {
			continue
		}
		want, ok := expected[ev.RequestID]
		_, duplicate := dispatches[ev.RequestID]
		if !ok || duplicate || ev.WorkloadClass != want.class || ev.Status != want.status ||
			ev.User != want.user || ev.Actor != want.actor || ev.ClusterRevision != revision || ev.SQL != "" {
			t.Fatalf("unexpected gateway audit for %s, want %+v: %+v", ev.RequestID, want, ev)
		}
		var workerID string
		if want.dispatched {
			workerID = "a"
			if want.class == m4Batch {
				workerID = "b"
			}
		}
		if ev.WorkerID != workerID || (want.dispatched && !clusterHex(ev.WorkerInstance, 16)) {
			t.Fatalf("wrong worker for %s, want %q: %+v", ev.RequestID, workerID, ev)
		}
		dispatches[ev.RequestID] = ev
	}
	if len(dispatches) != len(expected) {
		t.Fatalf("got %d gateway dispatch events, want %d: %+v", len(dispatches), len(expected), dispatches)
	}

	executions := make(map[string]audit.Event)
	for workerID, process := range workers {
		process.stop()
		for _, ev := range clusterAudit(t, process.auditPath) {
			if ev.Event != "query" && ev.Event != "schema" {
				continue
			}
			d, ok := dispatches[ev.RequestID]
			_, duplicate := executions[ev.RequestID]
			if !ok || duplicate || d.WorkerID != workerID || ev.WorkerID != workerID ||
				ev.WorkloadClass != d.WorkloadClass || ev.User != d.User || ev.Actor != d.Actor ||
				ev.WorkerInstance != d.WorkerInstance || ev.ClusterRevision != revision ||
				ev.SQL != "" || (ev.Event == "query" && (!clusterHex(ev.SQLSHA256, 32) || ev.SQLSHA256 != d.SQLSHA256)) ||
				(d.Status != 499 && ev.Status != d.Status) {
				t.Fatalf("worker %s audit and gateway dispatch disagree: worker %+v, gateway %+v", workerID, ev, d)
			}
			executions[ev.RequestID] = ev
		}
	}
	for id, want := range expected {
		if _, ok := executions[id]; ok != want.dispatched {
			t.Fatalf("request %s worker audit present = %t, want %t", id, ok, want.dispatched)
		}
	}
	return executions
}
