package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestGatewayPeerEligibility(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/query", nil)
	r.Header.Set("Authorization", "Bearer curral_example")
	key := clusterPrincipal{Method: auth.MethodAPIKey}
	q := queryRequest{SQL: " select 1; "}
	if !peerEligible(r, key, q) {
		t.Fatal("plain read excluded")
	}
	for _, bad := range []queryRequest{{SQL: "DELETE FROM t"}, {SQL: "SELECT 1; DROP TABLE t"}, {SQL: "SELECT 1", DryRun: true}} {
		if peerEligible(r, key, bad) {
			t.Fatal("unsafe query eligible")
		}
	}
	for _, p := range []clusterPrincipal{{Method: auth.MethodJWT}, {Method: auth.MethodBasic}, {Method: auth.MethodAPIKey, Actor: "other"}, {Method: auth.MethodAPIKey, Caller: json.RawMessage("{}")}} {
		if peerEligible(r, p, q) {
			t.Fatal("unsafe identity eligible")
		}
	}
	for _, h := range []string{callerContextHeader, executionContextHeader, "Authorization"} {
		req := r.Clone(t.Context())
		req.Header.Add(h, "extra")
		if peerEligible(req, key, q) {
			t.Fatalf("accepted %s", h)
		}
	}
}

// Independent gateway schedulers share a real quota coordinator. The fake
// worker keeps the source full until the peer tests have all completed.
func TestGatewayPeerOverflow(t *testing.T) {
	coordinator, epoch := NewQuotaCoordinator("localhost")
	pin := clusterReady{clusterVersion, strings.Repeat("a", 64), "one", strings.Repeat("b", 32), 1}
	entered, hold := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	var executions atomic.Int32
	busy, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	forwarded := make(chan clusterCall, 4)
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case quotaRPCPath:
			coordinator.ServeHTTP(w, r)
		case "/readyz":
			writeJSON(w, 200, pin)
		case "/internal/v1/execute":
			var call clusterCall
			if json.NewDecoder(r.Body).Decode(&call) != nil || r.Header.Get("Authorization") != "" {
				t.Error("invalid worker envelope")
				w.WriteHeader(400)
				return
			}
			switch executions.Add(1) {
			case 1:
				close(entered)
				<-hold
			case 3:
				close(busy)
				<-resume
			default:
				forwarded <- call
			}
			w.Header().Set("Trailer", "X-Curral-Complete, X-Curral-Row-Count, X-Curral-Error")
			w.Header().Set("Content-Type", "text/csv")
			_, _ = io.WriteString(w, "n\n1\n")
			w.Header().Set("X-Curral-Complete", call.InstanceID+"/"+call.RequestID)
			w.Header().Set("X-Curral-Row-Count", "1")
			w.Header().Set("X-Curral-Error", "row limit reached")
		default:
			t.Error("unexpected worker path")
			w.WriteHeader(404)
		}
	})
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, epoch
	cfg.QueryTimeout = 10 * time.Second
	cfg.Admission.Pools = map[string]gateway.Class{"one": gateway.Batch, "two": gateway.Interactive}
	cfg.PeerClientName = "localhost"
	cfg.Users = &config.Users{}
	newKey := func(name string) string {
		token, hash, err := auth.NewAPIKey()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Users.APIKeys = append(cfg.Users.APIKeys, config.APIKey{Name: name, KeyHash: hash, Attributes: map[string]string{"tenant": "west"}})
		return token
	}
	first, second, third := newKey("first"), newKey("second"), newKey("third")
	path := filepath.Join(t.TempDir(), "pool.rego")
	if err := os.WriteFile(path, []byte("package curral\nallow := true\npool := \"batch\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{Allow: "data.curral.allow", Pool: "data.curral.pool"})
	if err != nil {
		t.Fatal(err)
	}
	start := func(origin string) (http.Handler, *http.Server, http.Handler) {
		log, err := audit.Open(filepath.Join(t.TempDir(), "audit.jsonl"), 128, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { log.Close() })
		s := &Server{MaxBody: 4096, MaxConcurrencyPerUser: 1, Log: slog.Default(), Audit: log, AuditSQL: AuditSQLHash}
		s.SetAuth(auth.New(cfg.Users, time.Minute))
		s.SetPolicy(pol)
		var peer *http.Server
		var metrics http.Handler
		settings := cfg
		settings.PeerGateway = origin
		settings.RegisterPeerServer = func(ps *http.Server) { peer = ps }
		settings.RegisterGatewayMetrics = func(h http.Handler) { metrics = h }
		public, err := s.GatewayHandler(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		return public, peer, metrics
	}
	cfg.Admission.QueuePerClass, cfg.Admission.QueuePerIdentity, cfg.Admission.QueueTimeout = 2, 1, 5*time.Second
	_, receiver, received := start("https://localhost:1")
	cfg.Admission.QueuePerClass, cfg.Admission.QueuePerIdentity, cfg.Admission.QueueTimeout = 0, 0, 0
	// An invalid query burns its offer. Reusing it on the connection
	// cannot even reach query metadata validation a second time.
	ticket := quotaID()
	conn := &peerOffer{Ticket: ticket}
	for _, want := range []int{400, 403} {
		req := httptest.NewRequestWithContext(context.WithValue(t.Context(), peerConnKey{}, conn), "POST", peerQueryPath, strings.NewReader("{}"))
		req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{"localhost"}}}}}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Curral-Peer-Ticket", ticket)
		rec := httptest.NewRecorder()
		receiver.Handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("one-use ticket returned %d, want %d", rec.Code, want)
		}
	}
	var probes, posts atomic.Int32
	var lose, redirect, waitForCancel, pauseNext atomic.Bool
	paused, proceed := make(chan struct{}), make(chan struct{})
	continuePost := sync.OnceFunc(func() { close(proceed) })
	posted, canceled := make(chan struct{}), make(chan struct{})
	private := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-For") != "" {
			t.Error("caller headers leaked")
		}
		switch r.URL.Path {
		case peerProbePath:
			probes.Add(1)
			if r.Header.Get("Authorization") != "" {
				t.Error("probe contained authorization")
			}
			if redirect.Load() {
				http.Redirect(w, r, origin, 307)
				return
			}
		case peerQueryPath:
			posts.Add(1)
			if pauseNext.Swap(false) {
				close(paused)
				<-proceed
			}
			if waitForCancel.Load() {
				_, _ = io.Copy(io.Discard, r.Body)
				close(posted)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-time.After(3 * time.Second):
					t.Error("peer never canceled")
				}
				return
			}
			if lose.Load() {
				panic(http.ErrAbortHandler)
			}
		}
		receiver.Handler.ServeHTTP(w, r)
	}))
	private.Config.ConnContext = receiver.ConnContext
	private.TLS = &tls.Config{Certificates: cfg.ClientTLS.Certificates, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cfg.ClientTLS.RootCAs}
	private.StartTLS()
	defer private.Close()
	defer continuePost()
	defer unblock()
	source, _, sent := start(strings.Replace(private.URL, "127.0.0.1", "localhost", 1))
	call := func(ctx context.Context, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, "POST", "/v1/query?format=csv", strings.NewReader(`{"sql":"SELECT $1","params":[9007199254740993]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Curral-Peer-ID", "spoofed")
		req.Header.Set("X-Forwarded-For", "10.0.0.1")
		req.Header.Set("Cookie", "private")
		rec := httptest.NewRecorder()
		source.ServeHTTP(rec, req)
		return rec
	}
	result := make(chan int, 1)
	go func() { result <- call(t.Context(), first).Code }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("source did not dispatch")
	}
	if probes.Load() != 0 {
		t.Fatal("probed with local capacity")
	}
	if rec := call(t.Context(), first); rec.Code != 429 || executions.Load() != 1 {
		t.Fatalf("shared quota bypass or wrong refusal: %d", rec.Code)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	rec := call(ctx, second)
	resp := rec.Result()
	defer resp.Body.Close()
	if rec.Code != 200 || rec.Body.String() != "n\n1\n" || resp.Trailer.Get("X-Curral-Row-Count") != "1" || resp.Trailer.Get("X-Curral-Error") != "row limit reached" || resp.Trailer.Get("X-Curral-Complete") != "" {
		t.Fatalf("spill response %d %v", rec.Code, resp.Trailer)
	}
	select {
	case c := <-forwarded:
		if c.Principal.Name != "second" || c.Principal.Attributes["tenant"] != "west" || c.RequestID != resp.Header.Get("X-Request-Id") || c.RequestID == "spoofed" || c.ClientIP != "192.0.2.1" || c.DeadlineMS != deadline.UnixMilli() || !strings.Contains(string(c.Args), "9007199254740993") {
			t.Fatal("forwarded identity, request deadline or parameters changed")
		}
	default:
		t.Fatal("missing forwarded worker call")
	}
	redirect.Store(true)
	if call(t.Context(), second).Code != 503 || posts.Load() != 2 {
		t.Fatal("followed redirect or sent SQL without capacity")
	}
	redirect.Store(false)
	lose.Store(true)
	if call(t.Context(), second).Code != 503 || posts.Load() != 3 || probes.Load() != 4 || executions.Load() != 2 {
		t.Fatal("retried ambiguous peer request")
	}
	checkMetric := func(h http.Handler, want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
	checkMetric(sent, "curral_gateway_peer_local_saturated_total 4")
	checkMetric(received, "curral_gateway_peer_accepted_total 1")
	lose.Store(false)
	waitForCancel.Store(true)
	stopped, stop := context.WithCancel(t.Context())
	defer stop()
	returned := make(chan int, 1)
	go func() { returned <- call(stopped, second).Code }()
	select {
	case <-posted:
		stop()
	case <-time.After(3 * time.Second):
		t.Fatal("missing cancel test request")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("public cancellation did not propagate")
	}
	<-returned
	if posts.Load() != 4 || executions.Load() != 2 {
		t.Fatal("replayed after cancel")
	}
	tr, err := gatewayTransport(cfg.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.CloseIdleConnections()
	mismatch := sqlGateway{peer: &gatewayPeer{origin: strings.Replace(private.URL, "127.0.0.1", "localhost", 1), domain: quotaDigest("foreign revision")}}
	if _, ok := mismatch.probePeer(t.Context(), tr, gateway.Batch); ok {
		t.Fatal("peer accepted another quota domain")
	}
	// An offer proves spare capacity only at probe time. Pause the first
	// SQL POST until another forwarded query takes the last receiver slot.
	waitForCancel.Store(false)
	pauseNext.Store(true)
	done := make(chan int, 2)
	go func() { done <- call(t.Context(), second).Code }()
	select {
	case <-paused:
	case <-time.After(3 * time.Second):
		t.Fatal("first offer missing")
	}
	go func() { done <- call(t.Context(), third).Code }()
	select {
	case <-busy:
	case <-time.After(3 * time.Second):
		t.Fatal("competing query did not take slot")
	}
	continuePost()
	timeout := time.Now().Add(3 * time.Second)
	for {
		rec := httptest.NewRecorder()
		received.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		if strings.Contains(rec.Body.String(), `curral_gateway_queued{class="batch"} 1`) {
			break
		}
		if time.Now().After(timeout) {
			unblock()
			t.Fatal("valid offer did not enter receiver queue")
		}
		time.Sleep(10 * time.Millisecond)
	}
	unblock()
	if <-done != 200 || <-done != 200 || executions.Load() != 4 || posts.Load() != 6 {
		t.Fatal("each concurrent offer should dispatch exactly once")
	}
	release()
	if <-result != 200 {
		t.Fatal("local request failed")
	}
}
