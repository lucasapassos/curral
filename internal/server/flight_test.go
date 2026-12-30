//go:build duckdb_arrow

package server

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

func TestFlightMetadataPatternLimit(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	ctx := flightLogin(t, cl, "analyst")
	pattern := strings.Repeat("a", DefaultFlightLimits().PatternBytes+1)
	info, err := cl.GetTables(ctx, &flightsql.GetTablesOpts{TableNameFilterPattern: &pattern})
	_, _, err = fetch(ctx, cl, info, err)
	wantCode(t, err, codes.InvalidArgument)
	info, err = cl.GetDBSchemas(ctx, &flightsql.GetDBSchemasOpts{DbSchemaFilterPattern: &pattern})
	_, _, err = fetch(ctx, cl, info, err)
	wantCode(t, err, codes.InvalidArgument)
}

func TestFlightRecovery(t *testing.T) {
	f := &flightServer{s: &Server{Log: slog.New(slog.DiscardHandler)}}
	recovered := func() (err error) {
		defer f.recoverCall(context.Background(), "fixture", &err)
		panic("server-side fixture")
	}
	wantCode(t, recovered(), codes.Internal)
}

func TestFlightUnaryAuthenticatesBeforeDecoding(t *testing.T) {
	newServer(t)
	f := &flightServer{s: lastServer}
	desc := f.serviceDesc()
	for _, method := range desc.Methods {
		_, err := method.Handler(nil, context.Background(), func(any) error {
			t.Fatalf("%s decoded an unauthenticated request", method.MethodName)
			return nil
		}, nil)
		wantCode(t, err, codes.Unauthenticated)
	}
}

func TestFlightStatementRechecksReloadedUser(t *testing.T) {
	newServer(t)
	f := &flightServer{s: lastServer, sessions: auth.NewSessions(FlightSessionTTL)}
	header := "Basic " + base64.StdEncoding.EncodeToString([]byte("etl:etl-pw"))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", header))
	ctx, err := f.begin(ctx, "DoPut", func(metadata.MD) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	f.s.SetAuth(auth.New(&config.Users{}, 0))
	_, err = f.update(ctx, flightStatement{SQL: "INSERT INTO orders VALUES (8, 2.50)"})
	wantCode(t, err, codes.Unauthenticated)
}

func TestFlightHandshakeKeepsCredentialSnapshotAndExpiry(t *testing.T) {
	newServer(t)
	f := &flightServer{s: lastServer, sessions: auth.NewSessions(FlightSessionTTL)}
	a := f.s.currentConfig().auth
	p := a.Authenticate("analyst", "analyst-pw")
	header := "Basic " + base64.StdEncoding.EncodeToString([]byte("analyst:analyst-pw"))
	token, err := f.handshakeBearer(header, a, p)
	if err != nil || !strings.HasPrefix(token, "Bearer "+auth.SessionPrefix) {
		t.Fatalf("session token missing: %v", err)
	}
	// Repeat the handshake at a later Unix second, so a renewed expiry
	// would also change the token bytes.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", token))
	var repeated string
	_, err = f.begin(ctx, handshakeMethod, func(md metadata.MD) error {
		repeated = firstOf(md.Get("authorization"))
		return nil
	})
	if err != nil || repeated != token {
		t.Fatalf("bearer handshake changed the session token: %v", err)
	}

	f.s.SetAuth(auth.New(&config.Users{}, 0))
	_, err = f.handshakeBearer(header, a, p)
	wantCode(t, err, codes.Unauthenticated)
}

func TestFlightReaderReleasesQuerySlotAtExecutionDeadline(t *testing.T) {
	newServer(t)
	f := &flightServer{s: lastServer, sessions: auth.NewSessions(FlightSessionTTL)}
	installIsolatedOrders(t, f.s)
	path := filepath.Join(t.TempDir(), "flight-timeout.rego")
	if err := os.WriteFile(path, []byte(`package curral
allow := true
limits := {"timeout": "500ms"}`), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Load(context.Background(), "data.curral.allow", []string{path}, "data.curral.limits")
	if err != nil {
		t.Fatal(err)
	}
	f.s.SetPolicy(pol)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	header := "Basic " + base64.StdEncoding.EncodeToString([]byte("analyst:analyst-pw"))
	ctx := metadata.NewIncomingContext(parent, metadata.Pairs("authorization", header))
	ctx, err = f.begin(ctx, "DoGet", func(metadata.MD) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	// Delay briefly before each receive. Readers that make progress within
	// the execution deadline get all rows.
	_, chunks, err := f.query(ctx, "", flightStatement{SQL: "SELECT i FROM orders CROSS JOIN range(4096) AS t(i)"})
	if err != nil {
		t.Fatal(err)
	}
	var rows int64
	for {
		time.Sleep(20 * time.Millisecond)
		chunk, ok := <-chunks
		if !ok {
			break
		}
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		rows += chunk.Data.NumRows()
		chunk.Data.Release()
	}
	if rows != 4096 {
		t.Fatalf("slow reader received %d rows", rows)
	}

	_, chunks, err = f.query(ctx, "", flightStatement{SQL: "SELECT i FROM orders CROSS JOIN range(4096) AS t(i)"})
	if err != nil {
		t.Fatal(err)
	}
	until := time.After(3 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if running, _, _ := f.s.Engine.Load(); running == 0 {
			break
		}
		select {
		case <-tick.C:
		case <-until:
			t.Fatal("unread Flight result retained a query slot after the execution deadline")
		}
	}
	chunk := <-chunks
	wantCode(t, chunk.Err, codes.DeadlineExceeded)
}

// startFlight serves Flight SQL for a new test server and returns its
// address, with the server's HTTP API.
func startFlight(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	return startFlightWithLimits(t, DefaultFlightLimits())
}

func startFlightWithLimits(t *testing.T, limits FlightLimits) (string, *httptest.Server) {
	t.Helper()
	ts := newServer(t)
	g, err := lastServer.FlightWithLimits(nil, limits)
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	return lis.Addr().String(), ts
}

func TestFlightPreparedParameterLimits(t *testing.T) {
	limits := DefaultFlightLimits()
	limits.ParameterSets = 1
	limits.ParameterBytes = 4096
	addr, _ := startFlightWithLimits(t, limits)
	cl := flightClient(t, addr)
	etl := flightLogin(t, cl, "etl")

	up, err := cl.Prepare(etl, "INSERT INTO orders VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close(etl)
	bind := func(ids []int32, amounts []string) {
		b := array.NewRecordBuilder(memory.DefaultAllocator, up.ParameterSchema())
		defer b.Release()
		b.Field(0).(*array.Int32Builder).AppendValues(ids, nil)
		b.Field(1).(*array.StringBuilder).AppendValues(amounts, nil)
		batch := b.NewRecordBatch()
		defer batch.Release()
		up.SetParameters(batch)
	}
	bind([]int32{7, 8}, []string{"1.25", "2.50"})
	_, err = up.ExecuteUpdate(etl)
	wantCode(t, err, codes.ResourceExhausted)
	bind([]int32{7}, []string{strings.Repeat("0", int(limits.ParameterBytes))})
	_, err = up.ExecuteUpdate(etl)
	wantCode(t, err, codes.ResourceExhausted)

	rows, _, err := query(etl, cl, "SELECT count(*) FROM orders")
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatalf("rows after refused batches: %v %v", rows, err)
	}
}

func TestFlightPreparedParameterType(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	ctx := flightLogin(t, cl, "analyst")
	ps, err := cl.Prepare(ctx, "SELECT CAST($1 AS VARCHAR)")
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close(ctx)
	schema := arrow.NewSchema([]arrow.Field{{Name: "p", Type: arrow.ListOf(arrow.PrimitiveTypes.Int32)}}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	list := b.Field(0).(*array.ListBuilder)
	list.Append(true)
	list.ValueBuilder().(*array.Int32Builder).Append(1)
	batch := b.NewRecordBatch()
	defer batch.Release()
	ps.SetParameters(batch)
	_, err = ps.Execute(ctx)
	wantCode(t, err, codes.InvalidArgument)

	text := array.NewRecordBuilder(memory.DefaultAllocator, ps.ParameterSchema())
	defer text.Release()
	text.Field(0).(*array.StringBuilder).Append(string([]byte{0xff}))
	batch = text.NewRecordBatch()
	defer batch.Release()
	ps.SetParameters(batch)
	_, err = ps.Execute(ctx)
	wantCode(t, err, codes.InvalidArgument)
}

func flightClient(t *testing.T, addr string) *flightsql.Client {
	t.Helper()
	cl, err := flightsql.NewClient(addr, nil, nil, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

// flightLogin logs user in (password user-pw) and returns the context
// carrying the session token.
func flightLogin(t *testing.T, cl *flightsql.Client, user string) context.Context {
	t.Helper()
	ctx, err := cl.Client.AuthenticateBasicToken(context.Background(), user, user+"-pw")
	if err != nil {
		t.Fatalf("login %s: %v", user, err)
	}
	return ctx
}

// fetch reads every endpoint of info as rows of ValueStr cells.
func fetch(ctx context.Context, cl *flightsql.Client, info *flight.FlightInfo, err error) ([][]string, *arrow.Schema, error) {
	if err != nil {
		return nil, nil, err
	}
	var rows [][]string
	var schema *arrow.Schema
	for _, ep := range info.Endpoint {
		rd, err := cl.DoGet(ctx, ep.Ticket)
		if err != nil {
			return nil, nil, err
		}
		schema = rd.Schema()
		for rd.Next() {
			rec := rd.RecordBatch()
			for i := range int(rec.NumRows()) {
				row := make([]string, rec.NumCols())
				for j, col := range rec.Columns() {
					row[j] = col.ValueStr(i)
				}
				rows = append(rows, row)
			}
		}
		err = rd.Err()
		rd.Release()
		if err != nil {
			return nil, nil, err
		}
	}
	return rows, schema, nil
}

func query(ctx context.Context, cl *flightsql.Client, sql string) ([][]string, *arrow.Schema, error) {
	info, err := cl.Execute(ctx, sql)
	return fetch(ctx, cl, info, err)
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("got %v, want %v", err, code)
	}
}

func TestFlightQueries(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	analyst := flightLogin(t, cl, "analyst")

	rows, schema, err := query(analyst, cl, "SELECT id, amount FROM orders ORDER BY id")
	if err != nil || !slices.Equal(rows[0], []string{"1", "10.5"}) || len(rows) != 2 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if got := schema.Field(1).Type.String(); got != "decimal(10, 2)" {
		t.Fatalf("amount type %s", got)
	}

	// The policy and the engine decide as over HTTP.
	_, _, err = query(analyst, cl, "SELECT * FROM salaries")
	wantCode(t, err, codes.PermissionDenied)
	_, _, err = query(analyst, cl, "SELECT * FROM information_schema.tables")
	wantCode(t, err, codes.PermissionDenied)
	_, _, err = query(analyst, cl, "SELEC 1")
	wantCode(t, err, codes.InvalidArgument)
	_, err = cl.ExecuteUpdate(analyst, "DELETE FROM orders")
	wantCode(t, err, codes.PermissionDenied)

	etl := flightLogin(t, cl, "etl")
	if n, err := cl.ExecuteUpdate(etl, "INSERT INTO orders VALUES (3, 1), (4, 2)"); err != nil || n != 2 {
		t.Fatalf("insert: %d %v", n, err)
	}

	// The database header picks the catalog for unqualified names.
	logs := metadata.AppendToOutgoingContext(analyst, "database", "logs")
	if rows, _, err := query(logs, cl, "SELECT count(*) FROM events"); err != nil || rows[0][0] != "0" {
		t.Fatalf("logs: %v %v", rows, err)
	}
}

func TestFlightSessionCatalog(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	login := flightLogin(t, cl, "analyst")
	// The test keeps the cookie itself, as a client's cookie jar would. The
	// Arrow Go cookie middleware loses it on some calls: when a stream ends,
	// its context is cancelled, and the middleware then sometimes drops the
	// response headers instead of reading them.
	ctx := login
	set := func(catalog string) *flight.SetSessionOptionsResult {
		t.Helper()
		opts, _ := flight.NewSessionOptionValues(map[string]any{"catalog": catalog})
		var header metadata.MD
		res, err := cl.SetSessionOptions(ctx, &flight.SetSessionOptionsRequest{SessionOptions: opts}, grpc.Header(&header))
		if err != nil {
			t.Fatal(err)
		}
		if set := header.Get("set-cookie"); len(set) > 0 {
			pair, _, _ := strings.Cut(set[0], ";")
			ctx = metadata.AppendToOutgoingContext(login, "cookie", pair)
		}
		return res
	}
	// JDBC's setCatalog: unqualified names resolve in the picked database
	// on the calls that follow.
	if res := set("logs"); len(res.Errors) != 0 {
		t.Fatalf("set logs: %v", res.Errors)
	}
	if _, _, err := query(ctx, cl, "SELECT count(*) FROM events"); err != nil {
		t.Fatal(err)
	}
	if res := set("nope"); res.Errors["catalog"].GetValue() != flight.SetSessionOptionsResultErrorInvalidValue {
		t.Fatalf("set nope: %v", res.Errors)
	}
	set("sales")
	if _, _, err := query(ctx, cl, "SELECT count(*) FROM orders"); err != nil {
		t.Fatal(err)
	}
}

func TestFlightAuth(t *testing.T) {
	addr, ts := startFlight(t)
	cl := flightClient(t, addr)
	if _, err := cl.Client.AuthenticateBasicToken(context.Background(), "analyst", "wrong"); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong password: %v", err)
	}
	_, err := cl.Execute(context.Background(), "SELECT 1")
	wantCode(t, err, codes.Unauthenticated)

	// A password login trades the password for a session token.
	ctx, err := cl.Client.AuthenticateBasicToken(context.Background(), "analyst", "analyst-pw")
	if err != nil {
		t.Fatal(err)
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	if tok := md.Get("authorization"); len(tok) != 1 || !strings.HasPrefix(tok[0], "Bearer "+auth.SessionPrefix) {
		t.Fatalf("token %v", tok)
	}
	if _, _, err := query(ctx, cl, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	// Session tokens are for Flight SQL only.
	req, _ := http.NewRequest("POST", ts.URL+"/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
	req.Header.Set("Authorization", md.Get("authorization")[0])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("session token over HTTP: %d", resp.StatusCode)
	}
}

func TestFlightPreparedStatements(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	analyst := flightLogin(t, cl, "analyst")

	// Queries carry their result schema (JDBC drivers up to 19 tell
	// queries from updates by it) and their parameter types.
	ps, err := cl.Prepare(analyst, "SELECT id FROM orders WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	if up, ok := ps.IsUpdate(); !ok || up {
		t.Fatalf("is_update %v %v", up, ok)
	}
	if ds := ps.DatasetSchema(); ds == nil || ds.NumFields() != 1 || ds.Field(0).Type.ID() != arrow.INT32 {
		t.Fatalf("dataset schema %v", ds)
	}
	if p := ps.ParameterSchema(); p == nil || p.NumFields() != 1 || p.Field(0).Type.ID() != arrow.INT32 {
		t.Fatalf("parameter schema %v", p)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, ps.ParameterSchema())
	b.Field(0).(*array.Int32Builder).Append(2)
	ps.SetParameters(b.NewRecordBatch())
	info, err := ps.Execute(analyst)
	rows, _, err := fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatalf("bound query: %v %v", rows, err)
	}

	// A refused statement fails when prepared.
	_, err = cl.Prepare(analyst, "SELECT * FROM salaries")
	wantCode(t, err, codes.PermissionDenied)

	etl := flightLogin(t, cl, "etl")
	up, err := cl.Prepare(etl, "INSERT INTO orders VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if isUp, ok := up.IsUpdate(); !ok || !isUp || (up.DatasetSchema() != nil && up.DatasetSchema().NumFields() != 0) {
		t.Fatalf("update: is_update %v %v, dataset %v", isUp, ok, up.DatasetSchema())
	}
	// DECIMAL parameters travel as text, which DuckDB casts.
	if p := up.ParameterSchema(); p.NumFields() != 2 || p.Field(0).Type.ID() != arrow.INT32 || p.Field(1).Type.ID() != arrow.STRING {
		t.Fatalf("update params %v", p)
	}
	pb := array.NewRecordBuilder(memory.DefaultAllocator, up.ParameterSchema())
	pb.Field(0).(*array.Int32Builder).AppendValues([]int32{7, 8}, nil)
	pb.Field(1).(*array.StringBuilder).AppendValues([]string{"1.25", "2.50"}, nil)
	up.SetParameters(pb.NewRecordBatch())
	if n, err := up.ExecuteUpdate(etl); err != nil || n != 2 {
		t.Fatalf("executemany: %d %v", n, err)
	}
	rows, _, err = query(analyst, cl, "SELECT amount FROM orders WHERE id >= 7 ORDER BY id")
	if err != nil || len(rows) != 2 || rows[1][0] != "2.5" {
		t.Fatalf("inserted: %v %v", rows, err)
	}
}

func TestFlightMetadata(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	analyst := flightLogin(t, cl, "analyst")

	info, err := cl.GetTables(analyst, &flightsql.GetTablesOpts{IncludeSchema: true})
	rows, _, err := fetch(analyst, cl, info, err)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range rows {
		names = append(names, r[0]+"."+r[1]+"."+r[2])
	}
	// salaries is denied to analysts: it is not listed.
	if !slices.Equal(names, []string{"logs.main.events", "sales.main.orders"}) {
		t.Fatalf("tables %v", names)
	}

	pattern := "ord%"
	info, err = cl.GetTables(analyst, &flightsql.GetTablesOpts{TableNameFilterPattern: &pattern, IncludeSchema: true})
	if err != nil {
		t.Fatal(err)
	}
	rd, err := cl.DoGet(analyst, info.Endpoint[0].Ticket)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Release()
	if !rd.Next() || rd.RecordBatch().NumRows() != 1 || rd.RecordBatch().Column(2).ValueStr(0) != "orders" {
		t.Fatalf("pattern ord%%: %v", rd.RecordBatch())
	}
	ts, err := flight.DeserializeSchema(rd.RecordBatch().Column(4).(*array.Binary).Value(0), memory.DefaultAllocator)
	if err != nil {
		t.Fatal(err)
	}
	amount, _ := ts.FieldsByName("amount")
	md, _ := amount[0].Metadata.GetValue(flightsql.TypeNameKey)
	if len(amount) != 1 || amount[0].Type.String() != "decimal(10, 2)" || md != "DECIMAL(10,2)" {
		t.Fatalf("orders schema %v", ts)
	}

	info, err = cl.GetDBSchemas(analyst, &flightsql.GetDBSchemasOpts{})
	rows, _, err = fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 2 || rows[0][0] != "logs" || rows[1][1] != "main" {
		t.Fatalf("schemas %v %v", rows, err)
	}
	info, err = cl.GetCatalogs(analyst)
	rows, _, err = fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 2 {
		t.Fatalf("catalogs %v %v", rows, err)
	}

	// Catalogs with no readable tables are hidden from GetCatalogs and SetSessionOptions.
	pf := filepath.Join(t.TempDir(), "only_logs.rego")
	os.WriteFile(pf, []byte(`package curral
import rego.v1
default allow := false
allow if {
	"analyst" in input.roles
	input.resolved
	input.statement_type == "SELECT"
	every t in input.tables { startswith(t, "logs.") }
}
`), 0o600)
	pol, err := policy.Load(context.Background(), "data.curral.allow", []string{pf})
	if err != nil {
		t.Fatal(err)
	}
	lastServer.SetPolicy(pol)
	info, err = cl.GetCatalogs(analyst)
	rows, _, err = fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "logs" {
		t.Fatalf("restricted catalogs: %v %v", rows, err)
	}
	info, err = cl.GetDBSchemas(analyst, &flightsql.GetDBSchemasOpts{})
	rows, _, err = fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "logs" {
		t.Fatalf("restricted schemas: %v %v", rows, err)
	}
	for _, selector := range []struct {
		header string
		value  func(string) string
	}{
		{"database", func(db string) string { return db }},
		{"cookie", func(db string) string { return catalogCookie + "=" + base64.RawURLEncoding.EncodeToString([]byte(db)) }},
	} {
		var want string
		for _, db := range []string{"sales", "absent"} {
			ctx := metadata.AppendToOutgoingContext(analyst, selector.header, selector.value(db))
			_, _, err := query(ctx, cl, "SELECT 1")
			wantCode(t, err, codes.PermissionDenied)
			if got := status.Convert(err).Message(); want != "" && want != got {
				t.Fatalf("different %s refusals: %q and %q", selector.header, want, got)
			} else {
				want = got
			}
		}
	}
	var ticketRefusal string
	for _, db := range []string{"sales", "absent"} {
		fi, err := cl.Execute(metadata.AppendToOutgoingContext(analyst, "database", db), "SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = fetch(analyst, cl, fi, nil)
		wantCode(t, err, codes.PermissionDenied)
		if got := status.Convert(err).Message(); ticketRefusal != "" && ticketRefusal != got {
			t.Fatalf("different ticket refusals: %q and %q", ticketRefusal, got)
		} else {
			ticketRefusal = got
		}
	}

	opts, _ := flight.NewSessionOptionValues(map[string]any{"catalog": "sales"})
	res, err := cl.SetSessionOptions(analyst, &flight.SetSessionOptionsRequest{SessionOptions: opts})
	if err != nil || res.Errors["catalog"].GetValue() != flight.SetSessionOptionsResultErrorInvalidValue {
		t.Fatalf("hidden catalog must be rejected: %v %v", res, err)
	}
}

func TestFlightRowLimit(t *testing.T) {
	addr, _ := startFlight(t)
	f := filepath.Join(t.TempDir(), "p.rego")
	os.WriteFile(f, []byte("package curral\nimport rego.v1\nallow := true\nlimits := {\"max_rows\": 1500}\n"), 0o600)
	pol, err := policy.Load(context.Background(), "data.curral.allow", []string{f}, "data.curral.limits")
	if err != nil {
		t.Fatal(err)
	}
	lastServer.SetPolicy(pol)
	cl := flightClient(t, addr)
	ctx := flightLogin(t, cl, "analyst")
	// The result is cut at the limit and ends cleanly, as over HTTP.
	rows, _, err := query(ctx, cl, "SELECT * FROM range(100000)")
	if err != nil || len(rows) != 1500 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
}

func TestFlightCancel(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	analyst := flightLogin(t, cl, "analyst")
	etl := flightLogin(t, cl, "etl")

	otherAddr, _ := startFlight(t)
	other := flightClient(t, otherAddr)
	otherAnalyst := flightLogin(t, other, "analyst")

	// A slow query that cannot be constant-folded by DuckDB's optimizer.
	info, err := cl.Execute(analyst, "SELECT sum(hash(range)) FROM range(200000000)")
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, _, ferr := fetch(analyst, cl, info, nil)
		errCh <- ferr
	}()

	// Wait until DoGet registers the active query; verify another user cannot cancel it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, cerr := cl.CancelFlightInfo(etl, &flight.CancelFlightInfoRequest{Info: info})
		if status.Code(cerr) == codes.PermissionDenied {
			break
		}
		if cerr != nil {
			t.Fatalf("unexpected error from etl cancel: %v", cerr)
		}
		if res.GetStatus() != flight.CancelStatusNotCancellable {
			t.Fatalf("etl must not cancel analyst query, got status=%v", res.GetStatus())
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for query to become active")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The same user with a valid session on another listener cannot cancel it.
	remote, err := other.CancelFlightInfo(otherAnalyst, &flight.CancelFlightInfoRequest{Info: info})
	if err != nil || remote.GetStatus() != flight.CancelStatusNotCancellable {
		t.Fatalf("cross-listener cancel: %v %v", remote, err)
	}

	// Ensure the query is still running after etl's rejected cancel attempt.
	select {
	case ferr := <-errCh:
		t.Fatalf("query terminated prematurely after unauthorized cancel: %v", ferr)
	default:
	}

	// Owning user cancels the query.
	res, err := cl.CancelFlightInfo(analyst, &flight.CancelFlightInfoRequest{Info: info})
	if err != nil {
		t.Fatalf("analyst cancel: %v", err)
	}
	if res.GetStatus() != flight.CancelStatusCancelled {
		t.Fatalf("cancel status = %v, want %v", res.GetStatus(), flight.CancelStatusCancelled)
	}

	// The stream terminates with Canceled.
	select {
	case ferr := <-errCh:
		wantCode(t, ferr, codes.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled query to terminate")
	}

	// Canceling again after completion reports NotCancellable.
	res, err = cl.CancelFlightInfo(analyst, &flight.CancelFlightInfoRequest{Info: info})
	if err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	if res.GetStatus() != flight.CancelStatusNotCancellable {
		t.Fatalf("second cancel status = %v, want %v", res.GetStatus(), flight.CancelStatusNotCancellable)
	}
}

func TestFlightPrepareRejectsDirectDynamicSQL(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	analyst := flightLogin(t, cl, "analyst")

	_, err := cl.Prepare(analyst, "FROM query_table('orders')")
	wantCode(t, err, codes.PermissionDenied)
}

func TestFlightPreparedReauthorizes(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	analyst := flightLogin(t, cl, "analyst")

	// Prepare describes the statement before parameter binding.
	ps, err := cl.Prepare(analyst, "SELECT id, amount FROM orders WHERE id >= $1 ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	bind := func(v int32) {
		b := array.NewRecordBuilder(memory.DefaultAllocator, ps.ParameterSchema())
		b.Field(0).(*array.Int32Builder).Append(v)
		ps.SetParameters(b.NewRecordBatch())
		b.Release()
	}

	// The first binding returns both rows.
	bind(1)
	info, err := ps.Execute(analyst)
	rows, _, err := fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 2 {
		t.Fatalf("first exec: rows=%v err=%v", rows, err)
	}

	// Reusing the prepared handle with another binding returns only the matching row.
	bind(2)
	info, err = ps.Execute(analyst)
	rows, _, err = fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatalf("second binding: rows=%v err=%v", rows, err)
	}

	// Add a row filter after prepare and verify it applies when the statement runs.
	rlsFile := filepath.Join(t.TempDir(), "rls.yaml")
	if err := os.WriteFile(rlsFile, []byte("tables:\n  sales.main.orders:\n    rules:\n      - roles: [analyst]\n        where: \"id = 2\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := rls.Load(rlsFile)
	if err != nil {
		t.Fatal(err)
	}
	lastServer.SetRowFilters(rules)

	bind(1)
	info, err = ps.Execute(analyst)
	rows, _, err = fetch(analyst, cl, info, err)
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatalf("rls exec: rows=%v err=%v", rows, err)
	}

	// Reload the policy after prepare and verify it applies when the statement runs.
	pf := filepath.Join(t.TempDir(), "deny.rego")
	if err := os.WriteFile(pf, []byte("package curral\nimport rego.v1\ndefault allow := false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Load(context.Background(), "data.curral.allow", []string{pf})
	if err != nil {
		t.Fatal(err)
	}
	lastServer.SetPolicy(pol)

	bind(1)
	info, err = ps.Execute(analyst)
	_, _, err = fetch(analyst, cl, info, err)
	wantCode(t, err, codes.PermissionDenied)
}

func TestProtectedFlightDiagnostics(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	logFile, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	_, auditWriter := newServerWithAudit(t, auditPath, func(s *Server) {
		s.Log = slog.New(slog.NewJSONHandler(logFile, nil))
		installIsolatedOrders(t, s)
	})
	defer auditWriter.Close()
	s := lastServer
	g, err := s.FlightWithLimits(nil, DefaultFlightLimits())
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go g.Serve(lis)
	defer g.Stop()
	cl := flightClient(t, lis.Addr().String())
	ctx := flightLogin(t, cl, "analyst")
	const querySQL = "SELECT CAST(concat('fixture_parameter_marker', id::VARCHAR) AS INTEGER) FROM orders"
	info, err := cl.Execute(ctx, querySQL)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := cl.Client.DoGet(ctx, info.Endpoint[0].Ticket)
	if err != nil {
		t.Fatal(err)
	}
	header, err := stream.Header()
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	wantCode(t, err, codes.InvalidArgument)
	if status.Convert(err).Message() != "protected query failed" || len(header.Get("x-request-id")) == 0 ||
		strings.Contains(fmt.Sprint(header, stream.Trailer()), diagnosticMarker) {
		t.Fatalf("stream diagnostics %v %v %v", header, stream.Trailer(), err)
	}
	const markerTable = "missing_stage_sequence_fixture_parameter_marker"
	path := filepath.Join(t.TempDir(), "policy.rego")
	// A rule with an unresolved function fails during rewritten binding.
	bad := "package curral\nallow := true\nrow_filters := {\"sales.main.orders\": \"id = " + markerTable + "()\"}"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{Allow: "data.curral.allow", Filters: "data.curral.row_filters"})
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicy(pol)
	_, err = cl.Prepare(ctx, "SELECT id FROM orders")
	wantCode(t, err, codes.InvalidArgument)
	if status.Convert(err).Message() != "protected query failed" {
		t.Fatal(err)
	}
	auditWriter.Close()
	for _, path := range []string{auditPath, logFile.Name()} {
		b, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(b), diagnosticMarker) {
			t.Fatalf("unsafe Flight diagnostics in %s: %v", path, err)
		}
	}
}
