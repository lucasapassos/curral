package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/policy"
)

type fakeGateway struct {
	handler http.Handler
	key     string
	audit   *audit.Writer
}

func TestGatewayVerifiedWorkerSAN(t *testing.T) {
	tr, err := gatewayTransport(&tls.Config{RootCAs: x509.NewCertPool(), Certificates: []tls.Certificate{{}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name               string
		verified, accepted bool
	}{
		{"worker.test", false, false}, {"*.test", true, false}, {"other.test", true, false}, {"worker.test", true, true},
	} {
		cert := &x509.Certificate{DNSNames: []string{tc.name}}
		state := tls.ConnectionState{ServerName: "worker.test", PeerCertificates: []*x509.Certificate{cert}}
		if tc.verified {
			state.VerifiedChains = [][]*x509.Certificate{{cert}}
		}
		if (tr.TLSClientConfig.VerifyConnection(state) == nil) != tc.accepted {
			t.Errorf("unexpected SAN decision for %+v", tc)
		}
	}
}

func newFakeGateway(t *testing.T, capacity int, execute http.HandlerFunc) *fakeGateway {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	pair := []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	ready := clusterReady{Version: 1, WorkerID: "worker", InstanceID: strings.Repeat("b", 32), Revision: strings.Repeat("a", 64), Capacity: capacity}
	worker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			writeJSON(w, 200, ready)
			return
		}
		execute(w, r)
	}))
	worker.TLS = &tls.Config{Certificates: pair, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	worker.StartTLS()
	t.Cleanup(worker.Close)
	token, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	users := &config.Users{APIKeys: []config.APIKey{{Name: "actor", KeyHash: hash, Delegation: true, AllowedRoles: []string{"other"}, Attributes: map[string]string{"tenant": "west"}}}, Identities: []config.Identity{{Match: "alice", Roles: []string{"reader"}}}}
	log, err := audit.Open(filepath.Join(t.TempDir(), "audit.jsonl"), 128, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	s := &Server{MaxBody: 4096, Log: slog.Default(), Audit: log, AuditSQL: AuditSQLHash}
	s.SetAuth(auth.New(users, time.Minute))
	s.SetPolicy(&policy.Policy{SHA256: "example"})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	h, err := s.GatewayHandler(ctx, ClusterConfig{Users: users, QueryTimeout: 5 * time.Second, Revision: ready.Revision, Workers: map[string]string{"worker": strings.Replace(worker.URL, "127.0.0.1", "localhost", 1)}, ClientTLS: &tls.Config{RootCAs: roots, Certificates: pair}})
	if err != nil {
		t.Fatal(err)
	}
	return &fakeGateway{h, token, log}
}

func (g *fakeGateway) request(ctx context.Context) *http.Request {
	r := httptest.NewRequestWithContext(ctx, "POST", "/v1/query?format=csv", strings.NewReader(`{"sql":"SELECT $1","params":[9007199254740993,null]}`))
	r.Header.Set("Authorization", "Bearer "+g.key)
	r.Header.Set(executionContextHeader, contextHeader(map[string]any{"subject": "alice"}))
	r.Header.Set("Cookie", "private")
	r.Header.Set("X-Request-Id", "forged")
	r.Header.Set("X-Forwarded-For", "10.1.2.3")
	r.Header.Set("X-Curral-Actor", "forged")
	return r
}

func (g *fakeGateway) ready() bool {
	w := httptest.NewRecorder()
	g.handler.ServeHTTP(w, httptest.NewRequest("GET", "/readyz", nil))
	return w.Code == 200
}

func TestGatewayIdentityAndTrailers(t *testing.T) {
	calls := make(chan clusterCall, 1)
	g := newFakeGateway(t, 1, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/execute" || r.Method != "POST" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("unexpected private request")
			w.WriteHeader(500)
			return
		}
		for _, name := range []string{"Authorization", "Cookie", executionContextHeader, "X-Forwarded-For", "X-Curral-Actor", "X-Request-Id"} {
			if r.Header.Get(name) != "" {
				t.Errorf("forwarded %s", name)
			}
		}
		var c clusterCall
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
			return
		}
		calls <- c
		w.Header().Set("Trailer", "X-Curral-Complete, X-Curral-Row-Count, X-Curral-Error")
		w.Header().Set("Set-Cookie", "private")
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("X-Curral-Max-Rows", "1")
		io.WriteString(w, "n\n1\n")
		w.Header().Set("X-Curral-Complete", c.InstanceID+"/"+c.RequestID)
		w.Header().Set("X-Curral-Row-Count", "1")
		w.Header().Set("X-Curral-Error", "row limit reached")
	})
	rec := httptest.NewRecorder()
	g.handler.ServeHTTP(rec, g.request(t.Context()))
	resp := rec.Result()
	defer resp.Body.Close()
	if resp.StatusCode != 200 || rec.Body.String() != "n\n1\n" || resp.Header.Get(effectiveSubjectHeader) != "alice" || resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("X-Curral-Max-Rows") != "1" || resp.Trailer.Get("X-Curral-Complete") != "" || resp.Trailer.Get("X-Curral-Row-Count") != "1" || resp.Trailer.Get("X-Curral-Error") != "row limit reached" {
		t.Fatalf("public response %d %v %v", resp.StatusCode, resp.Header, resp.Trailer)
	}
	c := <-calls
	p := c.Principal
	if c.RequestID == "forged" || c.RequestID != resp.Header.Get("X-Request-Id") || c.ClientIP != "192.0.2.1" || c.WorkerID != "worker" || c.Op != "query" || !strings.Contains(string(c.Args), `"params":[9007199254740993,null]`) || !strings.Contains(string(c.Args), `"format":"csv"`) {
		t.Fatalf("bad dispatch %+v", c)
	}
	if p.Name != "alice" || p.Actor != "actor" || p.Roles == nil || len(p.Roles) != 0 || !slices.Equal(p.RolesBeforeCeiling, []string{"reader"}) || p.Attributes["tenant"] != "west" || string(p.Identity) != `{"subject":"alice"}` || string(p.Caller) != "null" {
		t.Fatalf("bad principal %+v", p)
	}
}

func TestGatewayAuditFullPreventsDispatch(t *testing.T) {
	var calls atomic.Int32
	g := newFakeGateway(t, 1, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeError(w, 500, "unexpected dispatch")
	})
	for range 128 {
		slot, err := g.audit.Reserve(0)
		if err != nil {
			t.Fatal(err)
		}
		defer slot.Write(&audit.Event{Event: "fixture"})
	}
	for range 2 {
		rec := httptest.NewRecorder()
		g.handler.ServeHTTP(rec, g.request(t.Context()))
		// A second audit refusal also proves the first one released capacity.
		if rec.Code != 503 || !strings.Contains(rec.Body.String(), "audit unavailable") || calls.Load() != 0 {
			t.Fatalf("HTTP %d, body %q, worker calls %d", rec.Code, rec.Body.String(), calls.Load())
		}
	}
}

func TestGatewayRejectQuarantines(t *testing.T) {
	var calls atomic.Int32
	g := newFakeGateway(t, 2, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Curral-Internal-Reject", "1")
		writeError(w, 409, "private diagnostic")
	})
	for range 2 {
		rec := httptest.NewRecorder()
		g.handler.ServeHTTP(rec, g.request(t.Context()))
		if rec.Code != 503 || strings.Contains(rec.Body.String(), "diagnostic") || rec.Header().Get("X-Curral-Internal-Reject") != "" {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	if g.ready() || calls.Load() != 1 {
		t.Fatal("rejected worker still eligible")
	}
}

func TestGatewayCancellationHoldsSlot(t *testing.T) {
	started := make(chan clusterTicket, 1)
	cancelled := make(chan clusterTicket, 1)
	confirm := make(chan struct{})
	var calls atomic.Int32
	g := newFakeGateway(t, 1, func(w http.ResponseWriter, r *http.Request) {
		var ticket clusterTicket
		if err := json.NewDecoder(r.Body).Decode(&ticket); err != nil {
			t.Error(err)
			return
		}
		io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/internal/v1/cancel" {
			cancelled <- ticket
			select {
			case <-confirm:
			case <-r.Context().Done():
				return
			}
			writeJSON(w, 200, clusterCancelled{InstanceID: ticket.InstanceID, RequestID: ticket.RequestID})
			return
		}
		if calls.Add(1) == 1 {
			started <- ticket
			<-r.Context().Done()
			return
		}
		w.Header().Set("Trailer", "X-Curral-Complete")
		writeError(w, 403, "denied")
		w.Header().Set("X-Curral-Complete", ticket.InstanceID+"/"+ticket.RequestID)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); g.handler.ServeHTTP(httptest.NewRecorder(), g.request(ctx)) }()
	var first clusterTicket
	select {
	case first = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no dispatch")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("public handler did not stop")
	}
	select {
	case ticket := <-cancelled:
		if first != ticket {
			t.Fatal("cancellation ticket changed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing cancellation")
	}
	rec := httptest.NewRecorder()
	g.handler.ServeHTTP(rec, g.request(t.Context()))
	if !g.ready() || rec.Code != 503 || rec.Header().Get("Retry-After") != "1" || calls.Load() != 1 {
		t.Fatal("capacity released before confirmation or busy worker unavailable")
	}
	close(confirm)
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
		rec = httptest.NewRecorder()
		g.handler.ServeHTTP(rec, g.request(t.Context()))
		if rec.Code == 403 && calls.Load() == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("matching confirmation did not restore capacity")
}

func TestGatewayLostCompletionAbortsGzip(t *testing.T) {
	var calls, cancels atomic.Int32
	g := newFakeGateway(t, 2, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/cancel" {
			cancels.Add(1)
			writeJSON(w, 200, clusterCancelled{InstanceID: "replacement", RequestID: "wrong"})
			return
		}
		calls.Add(1)
		w.Header().Set("Trailer", "X-Curral-Complete, X-Curral-Row-Count")
		io.WriteString(w, "partial")
		w.Header().Set("X-Curral-Row-Count", "1")
	})
	rec := httptest.NewRecorder()
	req := g.request(t.Context())
	req.Header.Set("Accept-Encoding", "gzip")
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Fatal("expected stream abort")
			}
		}()
		g.handler.ServeHTTP(rec, req)
	}()
	for until := time.Now().Add(2 * time.Second); g.ready() && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	if g.ready() || calls.Load() != 1 || cancels.Load() != 1 || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("expected failed gzip stream, no replay and quarantine")
	}
}

func TestGatewayInvalidResultTrailers(t *testing.T) {
	for _, tc := range []struct{ count, message string }{
		{"", ""}, {"-1", ""}, {"1", "private error"},
	} {
		t.Run(tc.count+"/"+tc.message, func(t *testing.T) {
			g := newFakeGateway(t, 1, func(w http.ResponseWriter, r *http.Request) {
				var c clusterTicket
				if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Trailer", "X-Curral-Complete, X-Curral-Row-Count, X-Curral-Error")
				io.WriteString(w, "partial")
				w.Header().Set("X-Curral-Complete", c.InstanceID+"/"+c.RequestID)
				if tc.count != "" {
					w.Header().Set("X-Curral-Row-Count", tc.count)
				}
				if tc.message != "" {
					w.Header().Set("X-Curral-Error", tc.message)
				}
			})
			rec := httptest.NewRecorder()
			defer func() {
				if recover() != http.ErrAbortHandler || rec.Header().Get("X-Curral-Error") != "" {
					t.Fatal("invalid result ended cleanly or leaked worker error")
				}
			}()
			g.handler.ServeHTTP(rec, g.request(t.Context()))
		})
	}
}
