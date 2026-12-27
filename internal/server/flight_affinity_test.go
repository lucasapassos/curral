//go:build duckdb_arrow

package server

import (
	"bytes"
	"context"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
)

func TestFlightListenerAffinity(t *testing.T) {
	addrA, _ := startFlight(t)
	addrB, _ := startFlight(t)
	a, b := flightClient(t, addrA), flightClient(t, addrB)
	analystA, adminA := flightLogin(t, a, "analyst"), flightLogin(t, a, "admin")
	analystB := flightLogin(t, b, "analyst")
	info, err := a.Execute(analystA, "SELECT id FROM orders WHERE id = 1")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = fetch(analystA, b, info, nil)
	wantCode(t, err, codes.Unauthenticated)
	_, _, err = fetch(analystB, b, info, nil)
	wantCode(t, err, codes.PermissionDenied)
	_, _, err = fetch(adminA, a, info, nil)
	wantCode(t, err, codes.PermissionDenied)
	rows, _, err := fetch(analystA, a, info, nil)
	if err != nil || len(rows) != 1 || rows[0][0] != "1" {
		t.Fatalf("original ticket: %v %v", rows, err)
	}

	ps, err := a.Prepare(analystA, "SELECT id FROM orders WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close(analystA)
	altered := bytes.Clone(ps.Handle())
	altered[len(altered)-1] ^= 1
	_, err = flightsql.NewPreparedStatement(a, altered).Execute(analystA)
	wantCode(t, err, codes.PermissionDenied)
	foreign := flightsql.NewPreparedStatement(b, ps.Handle())
	_, err = foreign.Execute(analystB)
	wantCode(t, err, codes.PermissionDenied)
	builder := array.NewRecordBuilder(memory.DefaultAllocator, ps.ParameterSchema())
	defer builder.Release()
	builder.Field(0).(*array.Int32Builder).Append(2)
	batch := builder.NewRecordBatch()
	defer batch.Release()
	foreign.SetParameters(batch)
	_, err = foreign.Execute(analystB)
	wantCode(t, err, codes.PermissionDenied)
	wantCode(t, foreign.Close(analystB), codes.PermissionDenied)
	ps.SetParameters(batch)
	bound, err := ps.Execute(analystA)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = fetch(analystB, b, bound, nil)
	wantCode(t, err, codes.PermissionDenied)
	_, _, err = fetch(adminA, a, bound, nil)
	wantCode(t, err, codes.PermissionDenied)
	rows, _, err = fetch(analystA, a, bound, nil)
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatalf("original binding: %v %v", rows, err)
	}

	writerA, writerB := flightLogin(t, a, "etl"), flightLogin(t, b, "etl")
	update, err := a.Prepare(writerA, "INSERT INTO orders VALUES (3, 3)")
	if err != nil {
		t.Fatal(err)
	}
	defer update.Close(writerA)
	_, err = flightsql.NewPreparedStatement(b, update.Handle()).ExecuteUpdate(writerB)
	wantCode(t, err, codes.PermissionDenied)
	rows, _, err = query(analystB, b, "SELECT count(*) FROM orders")
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatalf("second listener: %v %v", rows, err)
	}
	if n, err := update.ExecuteUpdate(writerA); err != nil || n != 1 {
		t.Fatalf("original update: %d %v", n, err)
	}
}

func TestFlightHandleIdentity(t *testing.T) {
	addr, _ := startFlight(t)
	lastServer.OIDC = fixtureTokenAuth{
		"one": {Name: "sam", Method: auth.MethodJWT, Issuer: "https://one.example", Roles: []string{"analyst"}},
		"two": {Name: "sam", Method: auth.MethodJWT, Issuer: "https://two.example", Roles: []string{"analyst"}},
	}
	users := &config.Users{Identities: []config.Identity{{Match: "sam", Roles: []string{"analyst"}}}}
	bearer := func(token string) context.Context {
		return metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+token)
	}
	delegated := func(actor string) context.Context {
		key, hash, err := auth.NewAPIKey()
		if err != nil {
			t.Fatal(err)
		}
		users.APIKeys = append(users.APIKeys, config.APIKey{Name: actor, KeyHash: hash, Delegation: true})
		return metadata.AppendToOutgoingContext(bearer(key), executionContextHeader, contextHeader(map[string]any{"subject": "sam"}))
	}
	first, second := delegated("portal"), delegated("dashboard")
	lastServer.SetAuth(auth.New(users, 0))
	cl := flightClient(t, addr)
	for _, pair := range [][2]context.Context{{bearer("one"), bearer("two")}, {first, second}} {
		info, err := cl.Execute(pair[0], "SELECT id FROM orders")
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = fetch(pair[1], cl, info, nil)
		wantCode(t, err, codes.PermissionDenied)
		rows, _, err := fetch(pair[0], cl, info, nil)
		if err != nil || len(rows) != 2 {
			t.Fatalf("original identity: %v %v", rows, err)
		}
	}
}

func TestFlightCancelIdentityAndReplay(t *testing.T) {
	f := &flightServer{active: map[string]activeFlight{}}
	owner := &auth.Principal{Method: auth.MethodAPIKey, Actor: "portal", Name: "sam"}
	ctx := context.WithValue(t.Context(), flightCallKey{}, &flightCall{p: owner})
	handle := f.handle(ctx, statementHandle, flightStatement{ID: "id", SQL: "SELECT 1"})
	_, err := f.decodeStatement(ctx, preparedHandle, handle)
	wantCode(t, err, codes.PermissionDenied)
	key := activeKeyFor(statementHandle, handle)
	cancelled := 0
	for _, run := range []string{"first", "second"} {
		f.registerActive(key, flightOwnerOf(owner), run, func() { cancelled++ })
	}
	cancel := func(c context.Context, h []byte) (flight.CancelFlightInfoResult, error) {
		raw, err := flightsql.CreateStatementQueryTicket(h)
		if err != nil {
			t.Fatal(err)
		}
		info := &flight.FlightInfo{Endpoint: []*flight.FlightEndpoint{{Ticket: &flight.Ticket{Ticket: raw}}}}
		return f.CancelFlightInfo(c, &flight.CancelFlightInfoRequest{Info: info})
	}
	other := context.WithValue(t.Context(), flightCallKey{}, &flightCall{p: &auth.Principal{Method: auth.MethodAPIKey, Actor: "dashboard", Name: "sam"}})
	_, err = cancel(other, handle)
	wantCode(t, err, codes.PermissionDenied)
	altered := bytes.Clone(handle)
	altered[len(altered)-1] ^= 1
	if res, err := cancel(ctx, altered); err != nil || res.Status != flight.CancelStatusNotCancellable || cancelled != 0 {
		t.Fatalf("modified ticket: %v %v, cancelled %d", res.Status, err, cancelled)
	}
	if res, err := cancel(ctx, handle); err != nil || res.Status != flight.CancelStatusCancelled || cancelled != 2 {
		t.Fatalf("original ticket: %v %v, cancelled %d", res.Status, err, cancelled)
	}
}
