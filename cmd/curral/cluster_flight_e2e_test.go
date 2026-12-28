//go:build duckdb_arrow

package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestClusterFlightCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("starts local Curral processes")
	}
	f := newClusterFixture(t)
	ports := clusterPorts(t, 7)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	a := f.mixedWorker(t, "a", "a", ports[0])
	b := f.mixedWorker(t, "b", "b", ports[1])
	clusterWorkerReady(t, a, private, "a")
	clusterWorkerReady(t, b, private, "b")

	// A separate CA for both public listeners catches accidental use of
	// the private cluster credentials in either direction.
	_, roots, cert, _, _ := clusterCertificates(t, t.TempDir())
	public := clusterHTTPClient(t, roots, nil)
	start := func(label, httpAddr, flightAddr string, extra ...string) (*clusterProcess, *flightsql.Client) {
		t.Helper()
		flags := []string{
			"--worker=a=" + a.url, "--worker=b=" + b.url, "--query-timeout=60s",
			"--batch-slots=1", "--interactive-slots=1", "--interactive-principal=api_key:capped",
			"--max-active-per-identity=1", "--mcp",
			"--tls-cert=" + cert.cert, "--tls-key=" + cert.key, "--flight-listen=" + flightAddr,
		}
		g := f.start(t, "gateway", label, httpAddr, f.catalog, f.filters, f.gatewayCert, append(flags, extra...)...)
		g.url = "https://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)
		g.ready(t, public, "/readyz")
		creds := credentials.NewTLS(&tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12})
		client, err := flightsql.NewClient(flightAddr, nil, nil, grpc.WithTransportCredentials(creds))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		return g, client
	}
	g, first := start("first", ports[2], ports[3], "--metrics-listen="+ports[4])
	_, second := start("second", ports[5], ports[6])
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	login := func(client *flightsql.Client) context.Context {
		t.Helper()
		session, err := client.Client.AuthenticateBasicToken(ctx, "basic-admin", clusterE2EPassword, grpc.WaitForReady(true))
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	session := login(first)
	other := login(second)
	checkRows := func(t *testing.T, ctx context.Context, client *flightsql.Client, info *flight.FlightInfo, want [][]string) {
		t.Helper()
		rows, err := clusterFlightRows(ctx, client, info)
		if err != nil || !reflect.DeepEqual(rows, want) {
			t.Fatalf("Flight rows %q, error %v, want %q", rows, err, want)
		}
	}

	t.Run("listener affinity", func(t *testing.T) {
		const sql = "SELECT id FROM orders ORDER BY id"
		info, err := first.Execute(session, sql)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := second.Execute(session, sql); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("foreign session: %v", err)
		}
		if _, err := clusterFlightRows(other, second, info); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("foreign ticket with valid local session: %v", err)
		}
		checkRows(t, session, first, info, [][]string{{"1"}, {"2"}})
	})

	t.Run("delegated filters and masks", func(t *testing.T) {
		as := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+f.uncapped,
			"x-curral-execution-context", clusterIdentity("partial").Get("X-Curral-Execution-Context"))
		info, err := first.Execute(as, "SELECT id, private_value FROM orders ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		checkRows(t, as, first, info, [][]string{{"1", array.NullValueStr}})
	})

	const boundSQL = "SELECT private_value FROM orders WHERE id = $1"
	t.Run("bound parameter", func(t *testing.T) {
		ps, err := first.Prepare(session, boundSQL)
		if err != nil {
			t.Fatal(err)
		}
		defer ps.Close(session)
		schema := ps.ParameterSchema()
		if schema == nil || schema.NumFields() != 1 || schema.Field(0).Type.ID() != arrow.INT32 {
			t.Fatalf("expected one integer parameter, got %v", schema)
		}
		builder := array.NewRecordBuilder(memory.DefaultAllocator, schema)
		defer builder.Release()
		builder.Field(0).(*array.Int32Builder).Append(2)
		params := builder.NewRecordBatch()
		ps.SetParameters(params)
		params.Release()
		info, err := ps.Execute(session)
		if err != nil {
			t.Fatal(err)
		}
		checkRows(t, session, first, info, [][]string{{"south-secret"}})
	})

	t.Run("table metadata", func(t *testing.T) {
		pattern := "ord%"
		info, err := first.GetTables(session, &flightsql.GetTablesOpts{TableNameFilterPattern: &pattern})
		if err != nil {
			t.Fatal(err)
		}
		checkRows(t, session, first, info, [][]string{{"sales", "main", "orders", "TABLE"}})
	})

	t.Run("read only for admin", func(t *testing.T) {
		const ddl = "CREATE TABLE injected (id INTEGER)"
		if _, err := first.ExecuteUpdate(session, ddl); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("update RPC: %v", err)
		}
		if _, err := first.Prepare(session, ddl); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("prepare write: %v", err)
		}
		info, err := first.Execute(session, ddl)
		if err == nil {
			_, err = clusterFlightRows(session, first, info)
		}
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("write through query RPC: %v", err)
		}
	})

	t.Run("shared admission and cancellation", func(t *testing.T) {
		admin, stop := context.WithTimeout(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+f.admin), 25*time.Second)
		defer stop()
		info, err := first.Execute(admin, "SELECT sum(hash(i)) FROM range(10000000000) t(i)")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := clusterFlightRows(admin, first, info)
			done <- err
		}()
		metrics := "http://" + ports[4]
		mixedWaitMetrics(t, public, metrics, map[string]float64{mixedBatchActive: 1})
		query := func(key string) clusterResponse {
			return clusterCall(t, public, g.url, http.MethodPost, "/v1/query", key, mixedQuery, nil)
		}
		// Both identities use the single batch slot. The owner hits its own
		// limit first, while another identity sees batch capacity exhausted.
		mixedRefusal(t, query(f.admin), http.StatusTooManyRequests)
		mcp := func() string {
			t.Helper()
			const body = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"curral_query","arguments":{"sql":"SELECT 1 AS n"}}}`
			r := clusterCall(t, public, g.url, http.MethodPost, "/mcp", f.admin, body, nil)
			r.expect(t, http.StatusOK)
			return string(r.body)
		}
		if got := mcp(); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "HTTP 429") {
			t.Fatalf("MCP failed to enforce Flight admission: %s", got)
		}
		basic := clusterRequest(t, ctx, g.url, http.MethodPost, "/v1/query", "", mixedQuery, nil)
		basic.SetBasicAuth("basic-admin", clusterE2EPassword)
		mixedRefusal(t, clusterReadResponse(t, public, basic), http.StatusServiceUnavailable)
		res, err := first.CancelFlightInfo(admin, &flight.CancelFlightInfoRequest{Info: info})
		if err != nil || res.GetStatus() != flight.CancelStatusCancelled {
			t.Fatalf("cancel: %v, %v", res, err)
		}
		select {
		case err := <-done:
			if status.Code(err) != codes.Canceled {
				t.Fatalf("canceled stream: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Flight query still running after cancellation")
		}
		mixedWaitMetrics(t, public, metrics, map[string]float64{mixedBatchActive: 0})
		mixedExpectRow(t, query(f.admin), "{\"n\":1}\n")
		if got := mcp(); !strings.Contains(got, `\"n\":1`) || strings.Contains(got, `"isError":true`) {
			t.Fatalf("MCP did not recover after Flight cancellation: %s", got)
		}
	})
	// Flush the audits and prove the bound query ran once on a worker.
	g.stop()
	executions := 0
	for _, worker := range []*clusterProcess{a, b} {
		worker.stop()
		for _, ev := range clusterAudit(t, worker.auditPath) {
			if ev.Event == "query" && ev.SQLSHA256 == clusterKeyHash(boundSQL) {
				executions++
				if ev.User != "basic-admin" || ev.ParamsCount != 1 || ev.Rows != 1 || ev.Status != http.StatusOK || ev.SQL != "" {
					t.Errorf("unexpected worker audit for prepared query: %+v", ev)
				}
			}
		}
	}
	if executions != 1 {
		t.Errorf("got %d worker executions for prepared query, want 1", executions)
	}
	f.verifySnapshots(t)
}

func clusterFlightRows(ctx context.Context, client *flightsql.Client, info *flight.FlightInfo) ([][]string, error) {
	var rows [][]string
	for _, endpoint := range info.Endpoint {
		reader, err := client.DoGet(ctx, endpoint.Ticket)
		if err != nil {
			return nil, err
		}
		for reader.Next() {
			batch := reader.RecordBatch()
			for i := range int(batch.NumRows()) {
				row := make([]string, batch.NumCols())
				for j, col := range batch.Columns() {
					row[j] = col.ValueStr(i)
				}
				rows = append(rows, row)
			}
		}
		err = reader.Err()
		reader.Release()
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}
