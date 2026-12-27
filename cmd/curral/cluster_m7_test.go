package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
)

const (
	m7Table = "sales.main.orders"
	m7Job   = `{"job":"orders"}`
	m7Query = `{"sql":"SELECT CAST(COUNT(*) AS VARCHAR) AS rows_count, CAST(COUNT(amount) AS VARCHAR) AS values_count, CAST(SUM(amount) AS VARCHAR) AS total FROM sales.main.orders","format":"ndjson"}`
)

type m7Aggregate struct {
	RowsCount   string          `json:"rows_count"`
	ValuesCount string          `json:"values_count"`
	Total       json.RawMessage `json:"total"`
}

func (a m7Aggregate) equal(b m7Aggregate) bool {
	return a.RowsCount == b.RowsCount && a.ValuesCount == b.ValuesCount && string(a.Total) == string(b.Total)
}

func TestClusterM7PartitionJobs(t *testing.T) {
	if testing.Short() || os.Getenv("CURRAL_CLUSTER_MIXED_LOAD") != "1" {
		t.Skip("set CURRAL_CLUSTER_MIXED_LOAD=1 to exercise partition jobs")
	}

	f, partner, jobFile := m7Fixture(t)
	ports := clusterPorts(t, 6)
	public := clusterHTTPClient(t, nil, nil)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	flags := append(m4Flags(), "--pool-worker", "batch=c",
		"--max-concurrency-per-user", "4", "--max-concurrency-per-actor", "4")
	a := f.m4Worker(t, "a", "a", ports[0], flags)
	b := f.m4Worker(t, "b", "b", ports[1], flags)
	c := f.m4Worker(t, "c", "c", ports[2], flags)
	for id, process := range map[string]*clusterProcess{"a": a, "b": b, "c": c} {
		clusterWorkerReady(t, process, private, id)
	}
	flags = append(flags, "--worker", "a="+a.url, "--worker", "b="+b.url, "--worker", "c="+c.url)

	shared := f.start(t, "gateway", "m7-shared", ports[3], f.catalog, f.filters, f.gatewayCert,
		"--worker", "a="+a.url, "--partition-jobs", jobFile)
	select {
	case <-shared.exited:
		log, err := os.ReadFile(shared.logPath)
		if err != nil || shared.waitErr == nil || !strings.Contains(string(log), "--partition-jobs requires dedicated pools") {
			t.Fatalf("expected the shared gateway to reject job configuration: exit=%v log=%s (%v)", shared.waitErr, log, err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("shared gateway did not reject job configuration")
	}

	disabled := f.start(t, "gateway", "m7-disabled", ports[3], f.catalog, f.filters, f.gatewayCert, flags...)
	disabled.ready(t, public, "/readyz")
	clusterCall(t, public, disabled.url, http.MethodPost, "/v1/jobs", f.admin, m7Job, nil).expect(t, http.StatusNotFound)
	disabled.stop()

	g := f.start(t, "gateway", "m7-gateway", ports[4], f.catalog, f.filters, f.gatewayCert,
		append(flags, "--partition-jobs", jobFile, "--metrics-listen", ports[5])...)
	g.ready(t, public, "/readyz")
	post := func(path, key, body string, headers http.Header) clusterResponse {
		t.Helper()
		return clusterCall(t, public, g.url, http.MethodPost, path, key, body, headers)
	}
	post("/v1/jobs", "", m7Job, nil).expect(t, http.StatusUnauthorized)
	for _, bad := range []string{`{"job":"orders","sql":"SELECT 42"}`, `{"job":"orders","job":"orders"}`, `{"Job":"orders"}`, `{"job":"orders","parallelism":99}`, m7Job + m7Job, strings.Repeat(" ", 1024) + m7Job} {
		post("/v1/jobs", partner, bad, clusterIdentity("viewer")).expect(t, http.StatusBadRequest)
	}
	post("/v1/jobs", partner, `{"job":"divergent"}`, clusterIdentity("viewer")).expect(t, http.StatusForbidden)
	denied := clusterIdentity("full")
	post("/v1/query", f.uncapped, m7Query, denied).expect(t, http.StatusForbidden)
	post("/v1/jobs", f.uncapped, m7Job, denied).expect(t, http.StatusForbidden)

	interactive := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString(
		[]byte("basic-admin:"+clusterE2EPassword))}}
	post("/v1/query", "", m7Query, interactive).expect(t, http.StatusOK)
	refusal := post("/v1/jobs", "", m7Job, interactive)
	refusal.expect(t, http.StatusForbidden)

	jobs := make(map[string]string)
	for _, tc := range []struct {
		user string
		want m7Aggregate
	}{
		{"viewer", m7Aggregate{"7", "5", json.RawMessage(`"18446744073709551625"`)}},
		{"partial", m7Aggregate{"4", "0", json.RawMessage(`null`)}},
	} {
		headers := clusterIdentity(tc.user)
		query := post("/v1/query", partner, m7Query, headers)
		query.expect(t, http.StatusOK)
		if query.trailer.Get("X-Curral-Row-Count") != "1" || query.trailer.Get("X-Curral-Error") != "" {
			t.Fatalf("%s aggregate query did not finish cleanly: %v", tc.user, query.trailer)
		}
		var local m7Aggregate
		clusterDecode(t, query.body, &local)
		if !local.equal(tc.want) {
			t.Fatalf("%s single query returned %s, want counts %s/%s and total %s",
				tc.user, query.body, tc.want.RowsCount, tc.want.ValuesCount, tc.want.Total)
		}

		job := post("/v1/jobs", partner, m7Job, headers)
		job.expect(t, http.StatusOK)
		var got struct {
			m7Aggregate
			JobID      string `json:"job_id"`
			Partitions int    `json:"partitions"`
		}
		clusterDecode(t, job.body, &got)
		if got.JobID != job.headers.Get("X-Request-Id") || got.Partitions != 3 || !got.m7Aggregate.equal(local) {
			t.Fatalf("%s job returned %s with request ID %q, single query returned %s",
				tc.user, job.body, job.headers.Get("X-Request-Id"), query.body)
		}
		if _, exists := jobs[got.JobID]; exists {
			t.Fatalf("job ID reused: %s", got.JobID)
		}
		jobs[got.JobID] = tc.user
	}

	b.stop()
	c.stop()
	mixedWaitMetrics(t, public, "http://"+ports[5], map[string]float64{
		`curral_gateway_pool_capacity{class="batch"}`:       0,
		`curral_gateway_pool_capacity{class="interactive"}`: 1,
	})
	failed := post("/v1/jobs", partner, m7Job, clusterIdentity("viewer"))
	if failed.status < 500 || failed.status >= 600 || failed.headers.Get("X-Request-Id") == "" {
		t.Fatalf("job with no batch workers returned HTTP %d: %s", failed.status, failed.body)
	}
	var body map[string]json.RawMessage
	clusterDecode(t, failed.body, &body)
	for _, field := range []string{"partitions", "rows_count", "values_count", "total"} {
		if _, present := body[field]; present {
			t.Fatalf("failed job returned an aggregate field %q: %s", field, failed.body)
		}
	}
	post("/v1/query", "", m7Query, interactive).expect(t, http.StatusOK)

	g.stop()
	checkM7Audit(t, g.auditPath, map[string]*clusterProcess{"b": b, "c": c}, jobs,
		refusal.headers.Get("X-Request-Id"), failed.headers.Get("X-Request-Id"), failed.status)
	f.verifySnapshots(t)
}

func m7Fixture(t *testing.T) (clusterFixture, string, string) {
	t.Helper()
	f, partner, _, _ := m4Fixture(t)
	sales := f.seed(t, "m7-sales",
		`CREATE TABLE orders (id BIGINT, amount BIGINT, visible BOOLEAN)`,
		`INSERT INTO orders VALUES
		    (NULL, 9223372036854775807, true), (-1, -1, true),
		    (0, NULL, false), (99, 7, false),
		    (100, 9223372036854775807, true), (101, NULL, true), (102, 5, false)`)
	f.catalog = clusterWrite(t, f.dir, "m7-catalog.yaml", fmt.Sprintf(`databases:
  - name: sales
    path: %q
    options: {READ_ONLY: true}
default: sales
`, sales))
	f.filters = clusterWrite(t, f.dir, "m7-filters.yaml", `tables:
  sales.main.orders:
    isolate: true
    rules:
      - roles: [restricted]
        where: '"visible"'
`)
	policy, err := os.ReadFile(f.policy)
	if err != nil {
		t.Fatal(err)
	}
	f.policy = clusterWrite(t, f.dir, "m7-policy.rego", strings.Replace(string(policy), `"private_value": "null"`, `"amount": "null"`, 1)+`
masks := {"sales.main.orders": {"id": "null"}} if {
    input.user == "viewer"
    contains(input.sql, "< -11")
}
pool := "batch" if {
    routable
    input.actor.name == "uncapped"
    input.user == "full"
}
`)
	jobs := clusterWrite(t, f.dir, "m7-jobs.json", `{"jobs":[
		{"name":"orders","database":"sales","schema":"main","table":"orders","key":"id","value":"amount","cuts":[0,100],"parallelism":2},
		{"name":"divergent","database":"sales","schema":"main","table":"orders","key":"id","value":"amount","cuts":[-11],"parallelism":1}
	]}`)
	return f, partner, jobs
}

func checkM7Audit(t *testing.T, path string, workers map[string]*clusterProcess, jobs map[string]string, interactiveID, failedID string, failedStatus int) {
	t.Helper()
	jobEvents := make(map[string]bool)
	dispatches := make(map[string]audit.Event)
	partitions := make(map[string]map[int]bool)
	for _, ev := range clusterAudit(t, path) {
		switch ev.Event {
		case "job":
			user, success := jobs[ev.RequestID]
			if !success && ev.RequestID != failedID {
				continue
			}
			status := http.StatusOK
			if !success {
				user, status = "viewer", failedStatus
			}
			if jobEvents[ev.RequestID] || ev.Status != status || ev.User != user || ev.Actor != "partner" {
				t.Fatalf("unexpected job audit: %+v", ev)
			}
			jobEvents[ev.RequestID] = true
		case "dispatch":
			if ev.JobID == interactiveID || ev.RequestID == interactiveID && ev.WorkerID != "" {
				t.Fatalf("interactive job reached dispatch: %+v", ev)
			}
			if ev.JobID == failedID && ev.WorkerID != "" {
				t.Fatalf("job dispatched despite unavailable batch workers: %+v", ev)
			}
			user, success := jobs[ev.JobID]
			if !success {
				continue
			}
			if _, duplicate := dispatches[ev.RequestID]; duplicate || ev.RequestID == "" || ev.RequestID == ev.JobID ||
				ev.Partition < 1 || ev.Partition > 3 || ev.WorkloadClass != m4Batch || workers[ev.WorkerID] == nil ||
				ev.Status != http.StatusOK || ev.User != user || ev.Actor != "partner" {
				t.Fatalf("unexpected partition dispatch audit: %+v", ev)
			}
			if partitions[ev.JobID] == nil {
				partitions[ev.JobID] = make(map[int]bool)
			}
			if partitions[ev.JobID][ev.Partition] {
				t.Fatalf("duplicate partition for job %s: %+v", ev.JobID, ev)
			}
			partitions[ev.JobID][ev.Partition] = true
			dispatches[ev.RequestID] = ev
		}
	}
	if !jobEvents[failedID] {
		t.Fatalf("missing failed job audit for %s", failedID)
	}
	for id := range jobs {
		if !jobEvents[id] || len(partitions[id]) != 3 {
			t.Fatalf("missing job or partition audits for %s, got partitions %v", id, partitions[id])
		}
	}

	for id, worker := range workers {
		for _, ev := range clusterAudit(t, worker.auditPath) {
			d, ok := dispatches[ev.RequestID]
			if !ok || ev.Event != "query" {
				continue
			}
			if id != d.WorkerID || ev.WorkerID != id || ev.WorkerInstance != d.WorkerInstance ||
				ev.Status != d.Status || ev.User != d.User || ev.Actor != d.Actor {
				t.Fatalf("partition audit mismatch: worker %+v, dispatch %+v", ev, d)
			}
			if ev.User == "partial" && (!slices.Contains(ev.RowFilters, m7Table) ||
				!slices.Equal(ev.MaskedColumns[m7Table], []string{"amount"})) {
				t.Fatalf("protected partition audit is missing its filter or mask: %+v", ev)
			}
			delete(dispatches, ev.RequestID)
		}
	}
	if len(dispatches) != 0 {
		t.Fatalf("missing worker execution audits: %+v", dispatches)
	}
}
