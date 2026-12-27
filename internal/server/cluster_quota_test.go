package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestClusterQuotaOuterCaps(t *testing.T) {
	var g clusterQuotaLedger
	s := &Server{MaxConcurrencyPerUser: 1, MaxConcurrencyPerActor: 3}
	alice := &auth.Principal{Method: auth.MethodAPIKey, Actor: "service", Name: "alice", ActorMaxConcurrency: 2}
	bob := *alice
	bob.Name = "bob"
	other := policy.Limits{ConcurrencyGroup: "other", MaxConcurrency: 20}
	a, ok := g.acquire(s, alice, policy.Limits{ConcurrencyGroup: "team", MaxConcurrency: 1})
	if !ok || !a.reconcile(other) {
		t.Fatal("first subject refused")
	}
	if _, ok := g.acquire(s, alice, other); ok {
		t.Fatal("policy raised user cap")
	}
	if _, ok := g.acquire(s, &bob, policy.Limits{ConcurrencyGroup: "team", MaxConcurrency: 10}); ok {
		t.Fatal("dropped admission group")
	}
	b, ok := g.acquire(s, &bob, other)
	if !ok {
		t.Fatal("second subject refused")
	}
	third := bob
	third.Name = "third"
	if _, ok := g.acquire(s, &third, policy.Limits{}); ok {
		t.Fatal("key cap bypassed")
	}
	a.release()
	a.release()
	if a.reconcile(other) {
		t.Fatal("revived released lease")
	}
	b.release()
	if len(g.active) != 0 {
		t.Fatal("leaked charges")
	}

	key := &auth.Principal{Name: "direct", Method: auth.MethodAPIKey, ActorMaxConcurrency: 1}
	s.MaxConcurrencyPerUser = 10
	lease, ok := g.acquire(s, key, other)
	if !ok {
		t.Fatal("key refused")
	}
	defer lease.release()
	if _, ok := g.acquire(s, key, policy.Limits{}); ok {
		t.Fatal("group bypassed direct key cap")
	}
}

func TestClusterQuotaTighten(t *testing.T) {
	var g clusterQuotaLedger
	s := &Server{}
	p := &auth.Principal{Name: "alice"}
	a, ok := g.acquire(s, p, policy.Limits{})
	if !ok {
		t.Fatal("initial admission failed")
	}
	b, ok := g.acquire(s, p, policy.Limits{})
	if !ok {
		t.Fatal("second admission failed")
	}
	limit := policy.Limits{MaxConcurrency: 1}
	if a.reconcile(limit) {
		t.Fatal("ignored other active user request")
	}
	b.release()
	if !a.reconcile(limit) || !a.reconcile(policy.Limits{MaxConcurrency: 10}) {
		t.Fatal("counted lease twice")
	}
	if _, ok := g.acquire(s, p, policy.Limits{}); ok {
		t.Fatal("relaxed live statement limit")
	}
	a.release()
	if len(g.active) != 0 {
		t.Fatal("leaked user quota")
	}
}

func TestClusterQuotaConcurrentSubjects(t *testing.T) {
	var g clusterQuotaLedger
	s := &Server{MaxConcurrencyPerActor: 4}
	leases := make(chan *clusterQuotaLease, 32)
	var wg sync.WaitGroup
	for i := range cap(leases) {
		wg.Go(func() {
			p := &auth.Principal{Actor: "one", Name: strings.Repeat("a", i+1), ActorMaxConcurrency: 9}
			if lease, ok := g.acquire(s, p, policy.Limits{}); ok {
				leases <- lease
			}
		})
	}
	wg.Wait()
	close(leases)
	if len(leases) != 4 {
		t.Fatalf("admitted %d", len(leases))
	}
	for lease := range leases {
		wg.Go(lease.release)
		wg.Go(lease.release)
	}
	wg.Wait()
	if len(g.active) != 0 {
		t.Fatal("leaked actor quota")
	}
}

func TestClusterQuotaPrincipalCap(t *testing.T) {
	users := &config.Users{APIKeys: []config.APIKey{{Name: "service", Delegation: true, MaxConcurrency: 3}}, Identities: []config.Identity{{Match: "sam", Roles: []string{"reader"}}}}
	h := &clusterWorker{cfg: ClusterConfig{Users: users, Admission: gateway.Admission{Pools: map[string]gateway.Class{"one": gateway.Batch}}}, auth: auth.New(users, 0)}
	w := clusterPrincipal{Name: "sam", Method: auth.MethodAPIKey, Actor: "service", Roles: []string{"reader"}, Identity: json.RawMessage(`{"subject":"sam"}`), Caller: json.RawMessage("null"), ActorMaxConcurrency: 3}
	if p := h.principal(w); p == nil || p.ActorMaxConcurrency != 3 {
		t.Fatal("wrong reconstructed cap")
	}
	for _, cap := range []int64{-1, 0, 1, 4} {
		w.ActorMaxConcurrency = cap
		if h.principal(w) != nil {
			t.Fatalf("accepted forged cap %d", cap)
		}
	}
	w.ActorMaxConcurrency = 3
	h.cfg.Admission.Pools = nil
	if h.principal(w) != nil {
		t.Fatal("M3 accepted a capped principal")
	}
}

func TestClusterQuotaChallengeValidation(t *testing.T) {
	const good = `{"nonce":"0123456789abcdef0123456789abcdef","group":"sales","max":1}`
	encode := func(raw string) string { return base64.RawURLEncoding.EncodeToString([]byte(raw)) }
	parse := func(values ...string) bool {
		_, ok := parseQuotaChallenge(textproto.MIMEHeader{clusterQuotaHeader: values})
		return ok
	}
	if !parse(encode(good)) {
		t.Fatal("refused valid challenge")
	}
	if parse() || parse("!") || parse(encode(good), encode(good)) || parse(strings.Repeat("a", quotaHeaderLimit+1)) {
		t.Fatal("accepted malformed header")
	}
	for _, raw := range []string{
		good + "{}",
		strings.Replace(good, `"max":1`, `"max":-1`, 1),
		strings.Replace(good, `"max":1`, `"max":1,"max":2`, 1),
		strings.Replace(good, `"group"`, `"Group"`, 1),
		strings.Replace(good, `"sales"`, "null", 1),
		strings.Replace(good, "0123456789abcdef", "", 1),
	} {
		if parse(encode(raw)) {
			t.Fatalf("accepted %q", raw)
		}
	}
}

type quotaCancelWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w quotaCancelWriter) WriteHeader(status int) {
	w.ResponseRecorder.WriteHeader(status)
	w.cancel()
}

func TestClusterQuotaCancelledDuringChallenge(t *testing.T) {
	h := new(clusterWorker)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticket := clusterTicket{RequestID: "cancel", DeadlineMS: time.Now().Add(time.Minute).UnixMilli()}
	release, status := h.slots.admit(ctx, ticket, 1, cancel)
	if status != 200 {
		t.Fatal(status)
	}
	defer release()
	rec := httptest.NewRecorder()
	e := workerExecution{worker: h, ticket: ticket, writer: quotaCancelWriter{rec, cancel}}
	if err := e.approve(ctx, policy.Limits{MaxConcurrency: 1}); err == nil || rec.Code != http.StatusEarlyHints {
		t.Fatal("cancelled challenge approved or not emitted")
	}
	resp := rec.Result()
	defer resp.Body.Close()
	challenge, ok := parseQuotaChallenge(textproto.MIMEHeader(resp.Header))
	if !ok || h.slots.decide(quotaDecision{clusterTicket: ticket, Nonce: challenge.Nonce, Grant: true}) {
		t.Fatal("missing challenge or accepted late grant")
	}
}

func TestClusterQuotaOneDecision(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		var slots workerSlots
		ctx, cancel := context.WithCancel(t.Context())
		ticket := clusterTicket{RequestID: "request", DeadlineMS: time.Now().Add(time.Minute).UnixMilli()}
		release, status := slots.admit(ctx, ticket, 1, cancel)
		if status != 200 {
			cancel()
			t.Fatal(status)
		}
		d := quotaDecision{clusterTicket: ticket, Nonce: "unique", Grant: true}
		wait := &quotaWait{ctx: ctx, nonce: d.Nonce, result: make(chan bool, 1)}
		slots.active[ticket.RequestID].quota = wait
		for _, mutate := range []func(*quotaDecision){
			func(d *quotaDecision) { d.Nonce = "wrong" }, func(d *quotaDecision) { d.RequestID = "different" }, func(d *quotaDecision) { d.DeadlineMS++ },
		} {
			bad := d
			mutate(&bad)
			if slots.decide(bad) {
				t.Error("accepted mismatched decision")
			}
		}
		if cancelled {
			cancel()
		}
		if slots.decide(d) == cancelled || slots.decide(d) {
			t.Error("decision did not respect cancellation or reuse")
		}
		cancel()
		release()
		if slots.decide(d) {
			t.Error("accepted late decision")
		}
	}
}

// Exercise the real 103 callback and authenticated POST over two HTTP/1.1
// connections. Only the engine's inspection and execution are simulated.
func TestClusterQuotaRelay(t *testing.T) {
	pin := clusterReady{Version: clusterVersion, Revision: strings.Repeat("a", 64), WorkerID: "one", InstanceID: strings.Repeat("b", 32), Capacity: 1}
	h := &clusterWorker{ready: pin, server: &Server{MaxBody: 4096}, cfg: ClusterConfig{GatewayName: "localhost", QueryTimeout: time.Minute, Admission: gateway.Admission{Pools: map[string]gateway.Class{"one": gateway.Batch}}}}
	var executions, attempts, decisions atomic.Int32
	limits := policy.Limits{ConcurrencyGroup: "private-group", MaxConcurrency: 1}
	cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			writeJSON(w, 200, pin)
		case "/internal/v1/execute":
			attempts.Add(1)
			var ticket clusterTicket
			if err := json.NewDecoder(r.Body).Decode(&ticket); err != nil {
				t.Error(err)
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			release, status := h.slots.admit(ctx, ticket, 1, cancel)
			if status != 200 {
				t.Error(status)
				return
			}
			defer release()
			w.Header().Add("Trailer", "X-Curral-Complete")
			e := workerExecution{worker: h, ticket: ticket, writer: w}
			err := e.approve(ctx, limits)
			if w.Header().Get(clusterQuotaHeader) != "" {
				t.Error("challenge on final response")
			}
			switch {
			case errors.Is(err, errConcurrency):
				w.Header().Set("Retry-After", "1")
				writeError(w, 429, err.Error())
			case err != nil:
				t.Error(err)
				w.WriteHeader(503)
			default:
				executions.Add(1)
				writeJSON(w, 200, true)
			}
			w.Header().Set("X-Curral-Complete", ticket.InstanceID+"/"+ticket.RequestID)
		case clusterQuotaPath:
			decisions.Add(1)
			h.ServeHTTP(w, r)
		default:
			h.ServeHTTP(w, r)
		}
	})
	pool := poolTestRegister(t, cfg)
	var ledger clusterQuotaLedger
	s := &Server{}
	blocker, ok := ledger.acquire(s, &auth.Principal{Name: "peer"}, limits)
	if !ok {
		t.Fatal("failed to fill group")
	}
	for _, want := range []int{429, 200} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		t.Cleanup(cancel)
		node, slot, err := pool.acquire(ctx, gateway.Batch, "reader", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		lease, ok := ledger.acquire(s, &auth.Principal{Name: "reader"}, policy.Limits{})
		if !ok {
			t.Fatal("admission refused before inspection")
		}
		ticket := clusterTicket{Version: pin.Version, WorkerID: pin.WorkerID, Revision: pin.Revision, InstanceID: pin.InstanceID, RequestID: newRequestID(), DeadlineMS: time.Now().Add(10 * time.Second).UnixMilli()}
		data, err := json.Marshal(ticket)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		code, abort := pool.relay(rec, withClusterQuota(ctx, lease), node, slot.WithRelease(lease.release), ticket, data, false, &audit.Event{})
		if code != want || rec.Code != want || abort || rec.Header().Get(clusterQuotaHeader) != "" || strings.Contains(rec.Body.String(), limits.ConcurrencyGroup) {
			t.Fatalf("relay %d %d %t %s", code, rec.Code, abort, rec.Body.String())
		}
		if want == 429 {
			if rec.Header().Get("Retry-After") != "1" || executions.Load() != 0 {
				t.Fatal("denial did not stop execution")
			}
			blocker.release()
		}
	}
	if attempts.Load() != 2 || decisions.Load() != 2 || executions.Load() != 1 || len(ledger.active) != 0 {
		t.Fatal("replay, skipped decision or leaked quota")
	}
}
