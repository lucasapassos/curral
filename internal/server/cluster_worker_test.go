package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestWorkerVerifiedGatewayOnly(t *testing.T) {
	h := &clusterWorker{cfg: ClusterConfig{GatewayName: "gateway.test"}}
	for _, tc := range []struct {
		name     string
		verified bool
		want     int
	}{
		{"", false, 403}, {"gateway.test", false, 403}, {"*.test", true, 403}, {"other.test", true, 403}, {"gateway.test", true, 200},
	} {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Header.Set("X-Forwarded-Client-Cert", "gateway.test")
		if tc.name != "" {
			cert := &x509.Certificate{DNSNames: []string{tc.name}}
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
			if tc.verified {
				r.TLS.VerifiedChains = [][]*x509.Certificate{{cert}}
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Fatalf("%+v got %d", tc, rec.Code)
		}
	}
}

func TestWorkerEnvelope(t *testing.T) {
	const good = `{"version":1,"revision":"r","worker_id":"w","instance_id":"i","request_id":"id","deadline_ms":123,"client_ip":"::1","op":"query","principal":{"method":"basic","name":"sam","issuer":"","actor":"","roles":[],"allowed_roles":[],"roles_before_ceiling":null,"attributes":{},"actor_max_concurrency":0,"identity":null,"caller":null},"args":{"sql":"select $1","format":"json","params":[9007199254740993,null],"database":"","dry_run":false,"max_rows":0}}`
	decode := func(data string) (queryRequest, bool) {
		var c clusterCall
		if !workerEnvelope([]byte(data), &c, false) {
			return queryRequest{}, false
		}
		return workerQuery(c.Args)
	}
	q, ok := decode(good)
	if !ok {
		t.Fatal("valid call refused")
	}
	params, err := convertParams(q.Params)
	if err != nil || params[0] != int64(9007199254740993) || params[1] != nil {
		t.Fatal(params, err)
	}
	for _, pair := range [][2]string{
		{`"version":1`, `"version":1,"version":1`}, {`"actor":""`, `"actor":"","unknown":true`},
		{`"issuer":"",`, ""}, {`"roles":[]`, `"roles":[null]`}, {`"attributes":{}`, `"attributes":{"k":null}`},
		{`"identity":null`, `"identity":{"a":1,"\u0061":2}`}, {`"sql"`, `"SQL"`}, {`"json"`, `"JSON"`},
		{`"dry_run":false`, `"dry_run":null`}, {`"max_rows":0`, `"max_rows":-1`},
		{`9007199254740993`, `{}`}, {`"client_ip":"::1"`, `"client_ip":"spoofed"`},
	} {
		if _, ok := decode(strings.Replace(good, pair[0], pair[1], 1)); ok {
			t.Errorf("accepted %s", pair[1])
		}
	}
	if _, ok := decode(good + " {}"); ok {
		t.Fatal("trailing input accepted")
	}
}

func TestWorkerDelegatedCeiling(t *testing.T) {
	roles := []string{"east", "reader"}
	users := &config.Users{Identities: []config.Identity{{Match: "sam", Roles: roles}}, APIKeys: []config.APIKey{{Name: "service", Delegation: true, Attributes: map[string]string{"tenant": "one"}}}}
	h := &clusterWorker{cfg: ClusterConfig{Users: users}, auth: auth.New(users, 0)}
	for _, tc := range []struct{ allowed, effective, before []string }{
		{nil, roles, nil}, {roles, roles, nil}, {[]string{"reader"}, []string{"reader"}, roles}, {[]string{"other"}, []string{}, roles},
	} {
		users.APIKeys[0].AllowedRoles = tc.allowed
		w := clusterPrincipal{Name: "sam", Actor: "service", Method: auth.MethodAPIKey, Attributes: map[string]string{"tenant": "one"}, AllowedRoles: tc.allowed, Roles: tc.effective, RolesBeforeCeiling: tc.before, Identity: json.RawMessage(`{"subject":"sam"}`), Caller: json.RawMessage("null")}
		p := h.principal(w)
		if p == nil || !slices.Equal(p.Roles, tc.effective) || (p.RolesBeforeCeiling == nil) != (tc.before == nil) {
			t.Fatalf("ceiling %+v got %+v", tc, p)
		}
		for _, forge := range []func(*clusterPrincipal){
			func(w *clusterPrincipal) { w.Roles = []string{"admin"} },
			func(w *clusterPrincipal) { w.RolesBeforeCeiling = []string{} },
			func(w *clusterPrincipal) { w.RolesBeforeCeiling = []string{"reader", "east"} },
			func(w *clusterPrincipal) { w.Attributes = nil },
			func(w *clusterPrincipal) { w.Identity = json.RawMessage(`{"subject":"other"}`) },
			func(w *clusterPrincipal) { w.Identity = json.RawMessage(`{"subject":"sam","actor":"service"}`) },
			func(w *clusterPrincipal) { w.Caller = w.Identity },
			func(w *clusterPrincipal) { w.Identity = json.RawMessage("null"); w.Actor = ""; w.Name = "service" },
		} {
			bad := w
			forge(&bad)
			if h.principal(bad) != nil {
				t.Fatalf("accepted forged principal %+v", bad)
			}
		}
		if tc.before != nil {
			w.RolesBeforeCeiling = nil
			if h.principal(w) != nil {
				t.Fatal("accepted missing pre-ceiling roles")
			}
		}
	}
}

func TestWorkerCancelWaitsForCleanup(t *testing.T) {
	var slots workerSlots
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticket := clusterTicket{RequestID: "running", DeadlineMS: time.Now().Add(time.Minute).UnixMilli()}
	release, status := slots.admit(ctx, ticket, 2, cancel)
	if status != 200 {
		t.Fatal(status)
	}
	result := make(chan bool, 1)
	go func() { result <- slots.stop(t.Context(), ticket) }()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("execution not cancelled")
	}
	select {
	case <-result:
		t.Fatal("confirmed before cleanup")
	default:
	}
	other := ticket
	other.RequestID = "other"
	finish, status := slots.admit(t.Context(), other, 2, func() {})
	if status != 200 {
		t.Fatal(status)
	}
	other.RequestID = "third"
	if _, status := slots.admit(t.Context(), other, 2, func() {}); status != http.StatusServiceUnavailable {
		t.Fatal(status)
	}
	release()
	if !<-result {
		t.Fatal("missing confirmation")
	}
	finish()
	if len(slots.active) != 0 {
		t.Fatal("leaked slot")
	}
}

func TestWorkerCancelBeforeAdmission(t *testing.T) {
	var slots workerSlots
	ticket := clusterTicket{RequestID: "late", DeadlineMS: time.Now().Add(time.Minute).UnixMilli()}
	if !slots.stop(t.Context(), ticket) || !slots.stop(t.Context(), ticket) {
		t.Fatal("cancel not idempotent")
	}
	if _, status := slots.admit(t.Context(), ticket, 1, func() {}); status != 409 {
		t.Fatal(status)
	}
	for i := 1; i < workerCancelLimit; i++ {
		slots.cancelled[fmt.Sprint(i)] = ticket.DeadlineMS
	}
	ticket.RequestID = "overflow"
	if slots.stop(t.Context(), ticket) {
		t.Fatal("confirmed without storage")
	}
	slots.cancelled["1"] = 1
	if !slots.stop(t.Context(), ticket) {
		t.Fatal("expired record retained")
	}
	ticket.DeadlineMS = 1
	if _, status := slots.admit(t.Context(), ticket, 1, func() {}); status != 504 {
		t.Fatal(status)
	}
}

func TestWorkerResolvedReadsAndQuotas(t *testing.T) {
	h := &clusterWorker{}
	good := engine.Inspection{StatementType: "SELECT", Resolved: true, Functions: []string{"range"}}
	if !h.readable(good) {
		t.Fatal("range refused")
	}
	for _, change := range []func(*engine.Inspection){
		func(i *engine.Inspection) { i.StatementType = "COPY" },
		func(i *engine.Inspection) { i.Resolved = false },
		func(i *engine.Inspection) { i.Targets = []string{"db.main.seq"} },
		func(i *engine.Inspection) { i.Functions = []string{"duckdb_databases"} },
		func(i *engine.Inspection) { i.Functions = []string{"read_csv"} },
		func(i *engine.Inspection) { i.HiddenRemoteScans = 1 },
	} {
		bad := good
		change(&bad)
		if h.readable(bad) {
			t.Fatalf("allowed %+v", bad)
		}
	}
	e := &workerExecution{worker: h}
	if e.unsupported(policy.Limits{MaxRows: 1}) || !e.unsupported(policy.Limits{ConcurrencyGroup: "group"}) || !h.unsafeQuota.Load() || !e.unsupported(policy.Limits{MaxConcurrency: 1}) {
		t.Fatal("quota guard")
	}
}

func TestWorkerPrivateAdmissionAndDrain(t *testing.T) {
	h := &clusterWorker{
		server: &Server{MaxBody: 1024},
		cfg:    ClusterConfig{GatewayName: "gateway.test", Capacity: 1, QueryTimeout: time.Minute, Users: &config.Users{Users: []config.User{{Name: "sam"}}}},
		ready:  clusterReady{WorkerID: "worker", InstanceID: "one", Revision: "rev"},
	}
	send := func(op string, body any) *httptest.ResponseRecorder {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/internal/v1/"+op, strings.NewReader(string(data)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Basic forged")
		r.Header.Set(executionContextHeader, "forged")
		cert := &x509.Certificate{DNSNames: []string{"gateway.test"}}
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	ticket := clusterTicket{Version: clusterVersion, WorkerID: "worker", InstanceID: "one", Revision: "rev", DeadlineMS: time.Now().Add(30 * time.Second).UnixMilli(), RequestID: "busy"}
	release, status := h.slots.admit(t.Context(), ticket, 1, func() {})
	if status != 200 {
		t.Fatal(status)
	}
	ticket.RequestID = "new"
	call := clusterCall{clusterTicket: ticket, Op: "databases", Args: json.RawMessage("{}"), ClientIP: "127.0.0.1",
		Principal: clusterPrincipal{Name: "sam", Method: auth.MethodBasic, Roles: []string{}, AllowedRoles: []string{}, Attributes: map[string]string{}}}
	busy := send("execute", call).Result()
	if busy.StatusCode != 503 || busy.Header.Get("Retry-After") != "1" || busy.Trailer.Get("X-Curral-Complete") != "one/new" {
		t.Fatal(busy)
	}
	release()
	bad := call
	bad.Revision = "old"
	if rec := send("execute", bad); rec.Code != 409 || rec.Header().Get("X-Curral-Internal-Reject") != "1" {
		t.Fatal(rec)
	}
	if rec := send("cancel", ticket); rec.Code != 200 {
		t.Fatal(rec)
	}
	if rec := send("execute", call); rec.Code != 409 {
		t.Fatal(rec)
	}
	<-h.server.DrainRequests()
	if rec := send("cancel", ticket); rec.Code != 200 {
		t.Fatal(rec)
	}
}

func TestWorkerJWTAndCallerScope(t *testing.T) {
	h := &clusterWorker{cfg: ClusterConfig{Issuers: []string{"issuer"}, Users: &config.Users{APIKeys: []config.APIKey{{Name: "shared"}}}}}
	w := clusterPrincipal{Name: "sam", Method: auth.MethodJWT, Issuer: "issuer", Roles: []string{"reader"}, Identity: json.RawMessage("null"), Caller: json.RawMessage("null")}
	if h.principal(w) == nil {
		t.Fatal("configured JWT issuer refused")
	}
	w.Issuer = "other"
	if h.principal(w) != nil {
		t.Fatal("accepted unknown issuer")
	}
	w.Issuer = "issuer"
	w.Caller = json.RawMessage(`{"subject":"sam"}`)
	if h.principal(w) != nil {
		t.Fatal("accepted caller on JWT")
	}
	w.Name, w.Method, w.Issuer, w.Roles = "shared", auth.MethodAPIKey, "", nil
	if p := h.principal(w); p == nil || p.Name != "shared" || p.Caller == nil || p.Caller.Subject != "sam" || p.Identity != nil {
		t.Fatal("caller changed effective identity")
	}
}
