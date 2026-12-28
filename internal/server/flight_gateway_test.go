//go:build duckdb_arrow

package server

import (
	"database/sql"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestGatewayFlightWorker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sales.duckdb")
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE orders AS SELECT 42::INTEGER AS id; CREATE TABLE salaries(id INTEGER)")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cat := &config.Catalog{Default: "sales", Databases: []config.Database{{Name: "sales", Path: path, Options: map[string]any{"READ_ONLY": true}}}}
	log := slog.New(slog.DiscardHandler)
	eng, err := engine.Open(t.Context(), cat, engine.Options{MaxConcurrency: 2, QueueTimeout: time.Second}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	rule := filepath.Join(dir, "policy.rego")
	if err := os.WriteFile(rule, []byte(`package curral
import rego.v1
pool := "batch"
default allow := false
allow if {
    input.user == "alice"
    "reader" in input.roles
    every name in input.tables { name == "sales.main.orders" }
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{rule}, policy.Queries{Allow: "data.curral.allow", Pool: "data.curral.pool"})
	if err != nil {
		t.Fatal(err)
	}
	token, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	users := &config.Users{APIKeys: []config.APIKey{{Name: "service", KeyHash: hash, Delegation: true, MaxConcurrency: 1}}, Identities: []config.Identity{{Match: "alice", Roles: []string{"reader"}}}}
	server := func(name string) *Server {
		aw, err := audit.Open(filepath.Join(dir, name+".jsonl"), 128, log)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { aw.Close() })
		s := &Server{Log: log, Audit: aw, AuditSQL: AuditSQLHash, MaxBody: 1 << 20, MaxRows: 5000}
		s.SetAuth(auth.New(users, time.Minute))
		s.SetPolicy(pol)
		return s
	}
	worker := server("worker")
	worker.Engine = eng
	wc := ClusterConfig{Users: users, Revision: strings.Repeat("a", 64), GatewayName: "localhost", WorkerID: "one", Capacity: 2, QueryTimeout: 10 * time.Second}
	wc.Admission = gateway.Admission{QueueTimeout: time.Second, QueuePerClass: 2, QueuePerIdentity: 1}
	wc.Admission.Pools = map[string]gateway.Class{"one": gateway.Batch, "two": gateway.Interactive}
	h, err := worker.WorkerHandler(t.Context(), wc)
	if err != nil {
		t.Fatal(err)
	}
	var hold, corrupt atomic.Bool
	waiting := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		if r.URL.Path != "/internal/v1/execute" {
			return
		}
		if corrupt.Swap(false) {
			w.Header().Set("X-Curral-Row-Count", "99")
		}
		if hold.Swap(false) {
			close(waiting)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	})
	cfg.Users, cfg.QueryTimeout, cfg.Admission = users, wc.QueryTimeout, wc.Admission
	edge := server("gateway")
	public, rpc, err := edge.GatewayWithFlight(t.Context(), cfg, nil, DefaultFlightLimits())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go rpc.Serve(ln)
	t.Cleanup(rpc.Stop)
	cl := flightClient(t, ln.Addr().String())
	subject := contextHeader(map[string]any{"subject": "alice"})
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+token, executionContextHeader, subject)
	opts, _ := flight.NewSessionOptionValues(map[string]any{"catalog": "sales"})
	var header metadata.MD
	set, err := cl.SetSessionOptions(ctx, &flight.SetSessionOptionsRequest{SessionOptions: opts}, grpc.Header(&header))
	if err != nil || len(set.Errors) != 0 || len(header.Get("set-cookie")) != 1 {
		t.Fatalf("catalog %v %v", set, err)
	}
	cookie, _, _ := strings.Cut(header.Get("set-cookie")[0], ";")
	ctx = metadata.AppendToOutgoingContext(ctx, "cookie", cookie)
	pattern := "%"
	info, err := cl.GetTables(ctx, &flightsql.GetTablesOpts{TableNameFilterPattern: &pattern, IncludeSchema: true})
	rows, _, err := fetch(ctx, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][2] != "orders" {
		t.Fatalf("tables %v %v", rows, err)
	}
	info, err = cl.GetDBSchemas(ctx, &flightsql.GetDBSchemasOpts{})
	rows, _, err = fetch(ctx, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "sales" {
		t.Fatalf("schemas %v %v", rows, err)
	}
	_, err = cl.Prepare(ctx, "SELECT * FROM salaries")
	wantCode(t, err, codes.PermissionDenied)
	ps, err := cl.Prepare(ctx, "SELECT id FROM orders WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close(ctx)
	b := array.NewRecordBuilder(memory.DefaultAllocator, ps.ParameterSchema())
	defer b.Release()
	b.Field(0).(*array.Int32Builder).Append(42)
	rec := b.NewRecordBatch()
	defer rec.Release()
	ps.SetParameters(rec)
	info, err = ps.Execute(ctx)
	rows, _, err = fetch(ctx, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "42" {
		t.Fatalf("bound %v %v", rows, err)
	}
	corrupt.Store(true)
	_, _, err = query(ctx, cl, "SELECT id FROM orders")
	wantCode(t, err, codes.Unavailable)
	info, err = cl.Execute(ctx, "SELECT * FROM range(10000)")
	if err != nil {
		t.Fatal(err)
	}
	var trailer metadata.MD
	truncated, err := cl.DoGet(ctx, info.Endpoint[0].Ticket, grpc.Trailer(&trailer))
	if err != nil {
		t.Fatal(err)
	}
	defer truncated.Release()
	var count int64
	for truncated.Next() {
		count += truncated.RecordBatch().NumRows()
	}
	if err := truncated.Err(); err != nil || count != 5000 || firstOf(trailer.Get("x-curral-error")) != engine.ErrMaxRows.Error() {
		t.Fatalf("truncated %d %v %v", count, trailer, err)
	}

	// The worker has flushed every batch, but has not sent its proof yet.
	// The client can read a batch while HTTP still sees the actor quota.
	hold.Store(true)
	rd, err := cl.DoGet(ctx, info.Endpoint[0].Ticket)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Release()
	if !rd.Next() {
		t.Fatalf("first batch %v", rd.Err())
	}
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never flushed")
	}
	httpCall := func() int {
		req := httptest.NewRequest("GET", "/v1/databases", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(executionContextHeader, subject)
		out := httptest.NewRecorder()
		public.ServeHTTP(out, req)
		return out.Code
	}
	if code := httpCall(); code != 429 {
		t.Fatalf("HTTP bypassed Flight quota: %d", code)
	}
	_, err = cl.CancelFlightInfo(ctx, &flight.CancelFlightInfoRequest{Info: info})
	if err != nil {
		t.Fatal(err)
	}
	for rd.Next() {
	}
	wantCode(t, rd.Err(), codes.Canceled)
	poolTestWait(t, func() bool { return httpCall() == 200 })

	// Every admitted operation has a paired dispatch and worker decision.
	// Preparation returned metadata without producing query rows.
	for _, s := range []*Server{edge, worker} {
		if err := s.Audit.Close(); err != nil {
			t.Fatal(err)
		}
	}
	dispatched := map[string]audit.Event{}
	var cancelled, invalid bool
	for _, ev := range readAudit(t, filepath.Join(dir, "gateway.jsonl")) {
		if ev.Event == "dispatch" && ev.WorkerID != "" {
			dispatched[ev.RequestID] = ev
			cancelled = cancelled || ev.Status == 499
			invalid = invalid || ev.Status == 503
		}
	}
	var prepared, bound int
	for _, ev := range readAudit(t, filepath.Join(dir, "worker.jsonl")) {
		d, ok := dispatched[ev.RequestID]
		if !ok || d.Actor != "service" || ev.User != "alice" || ev.Actor != d.Actor || ev.SQL != "" || d.SQL != "" || ev.SQLSHA256 != d.SQLSHA256 || ev.ParamsCount != d.ParamsCount {
			t.Fatalf("inconsistent audit: worker %+v dispatch %+v", ev, d)
		}
		if ev.Event == "prepare" && ev.Status == 200 && ev.Rows == 0 {
			prepared++
		}
		if ev.Event == "query" && ev.ParamsCount == 1 && d.Rows == 1 && ev.Rows == 1 {
			bound++
		}
	}
	if prepared != 1 || bound != 1 || !cancelled || !invalid {
		t.Fatalf("prepare=%d bound=%d canceled=%v invalid=%v", prepared, bound, cancelled, invalid)
	}
}
