package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/rls"
)

func TestBrowserOriginAndMCP(t *testing.T) {
	newServerWithAudit(t, "", func(s *Server) {
		s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		s.MCPEnabled = true
	})
	for _, tc := range []struct {
		path, body, origin, site string
		status                   int
	}{
		{"/v1/query", `{"sql":"SELECT 1"}`, "https://elsewhere.example", "cross-site", 403},
		{"/v1/query", `{"sql":"SELECT 1"}`, "https://elsewhere.example", "", 403},
		{"/v1/query", `{"sql":"SELECT 1"}`, "https://curral.example", "", 200},
		{"/v1/query", `{"sql":"SELECT 1"}`, "https://curral.example", "same-origin", 200},
		{"/v1/query", `{"sql":"SELECT 1"}`, "", "", 200},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "", "cross-site", 403},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "", "", 200},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://internal.example"+tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "curral.example")
		req.Header.Set("Content-Type", "application/json")
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.site != "" {
			req.Header.Set("Sec-Fetch-Site", tc.site)
		}
		req.SetBasicAuth("analyst", "analyst-pw")
		w := httptest.NewRecorder()
		lastServer.Handler().ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%+v: %d %s", tc, w.Code, w.Body)
		}
	}
}

func TestCredentiallessRequestsAndIPv6Limit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	_, aw := newServerWithAudit(t, path, func(s *Server) {
		s.IPLimiter = auth.NewLimiter(auth.LimiterConfig{MaxFailures: 2, Window: time.Minute, Lockout: time.Minute})
	})
	s := lastServer
	h := s.Handler()
	try := func(ip, password string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
		req.RemoteAddr = "[" + ip + "]:12345"
		if password != "" {
			req.SetBasicAuth("analyst", password)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	for range 3 {
		if got := try("2001:db8::1", ""); got != 401 {
			t.Fatalf("credentialless request: %d", got)
		}
	}
	if a, b := try("2001:db8::1", "wrong"), try("2001:db8::2", "wrong"); a != 401 || b != 401 {
		t.Fatalf("wrong credentials before lockout: %d, %d", a, b)
	}
	if a, b := try("2001:db8::3", "analyst-pw"), try("2001:db8:0:1::1", "analyst-pw"); a != 429 || b != 200 {
		t.Fatalf("same and different IPv6 prefixes: %d, %d", a, b)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	events := readAudit(t, path)
	if e := events[len(events)-1]; e.Event != "auth_blocked" || e.RemoteAddr != "2001:db8::3" {
		t.Fatalf("blocked event: %+v", e)
	}
}

func TestAnonymousAuditBoundsAndCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	_, aw := newServerWithAudit(t, path, func(s *Server) {
		s.AuthAuditInterval = time.Hour
		s.IPLimiter = auth.NewLimiter(auth.LimiterConfig{MaxFailures: 1, Window: time.Minute, Lockout: time.Minute})
	})
	s := lastServer
	h := s.Handler()
	for i := range DefaultAuthAuditBurst + 7 {
		req := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
		req.Header.Set("X-Forwarded-For", strings.Repeat("<", 8000))
		req.SetBasicAuth(strings.Repeat("x", 8000), "wrong")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		want := http.StatusTooManyRequests
		if i == 0 {
			want = http.StatusUnauthorized
		}
		if w.Code != want {
			t.Fatalf("authentication response %d: got %d, want %d", i, w.Code, want)
		}
	}
	// Advance the sampler clock without sleeping.
	s.authAudit.mu.Lock()
	s.authAudit.last = s.authAudit.last.Add(-time.Hour)
	s.authAudit.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	r, err := aw.Reserve(0)
	if err != nil {
		t.Fatalf("query audit admission: %v", err)
	}
	r.Release()
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	events := readAudit(t, path)
	if len(events) != DefaultAuthAuditBurst+1 || aw.Dropped.Load() != 0 || events[len(events)-1].Suppressed != 7 {
		t.Fatalf("audit counts: written %d, dropped %d, last %+v", len(events), aw.Dropped.Load(), events[len(events)-1])
	}
	for _, ev := range events[:len(events)-1] {
		if !ev.Truncated || len(ev.User) > 1024 || len(ev.ForwardedFor) > 1024 {
			t.Fatalf("unbounded sampled event")
		}
	}
}

type gatedRequestBody struct {
	io.Reader
	reading chan struct{}
	resume  chan struct{}
}

func (b *gatedRequestBody) Read(p []byte) (int, error) {
	if b.reading != nil {
		close(b.reading)
		b.reading = nil
		<-b.resume
	}
	return b.Reader.Read(p)
}

func TestHTTPBodyRechecksRevokedCredentials(t *testing.T) {
	newServer(t)
	s := lastServer
	reading, resume := make(chan struct{}), make(chan struct{})
	body := &gatedRequestBody{Reader: strings.NewReader(`{"sql":"SELECT 1"}`), reading: reading, resume: resume}
	req := httptest.NewRequest(http.MethodPost, "/v1/query", body)
	req.SetBasicAuth("analyst", "analyst-pw")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Handler().ServeHTTP(w, req)
	}()
	select {
	case <-reading:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("request did not begin reading")
	}
	s.ReloadConfig(auth.New(&config.Users{}, 0), s.Policy(), nil, nil)
	close(resume)
	<-done
	if w.Code != 401 {
		t.Fatalf("revoked request: %d %s", w.Code, w.Body)
	}
}

func TestPinnedAccessConfigKeepsOldProtection(t *testing.T) {
	newServer(t)
	s := lastServer
	old := &rls.Rules{}
	s.SetRowFilters(old)
	ctx := s.pinConfig(t.Context())
	before := s.configFor(ctx)
	next := auth.New(&config.Users{}, 0)
	s.ReloadConfig(next, s.Policy(), nil, nil)
	if snap := s.configFor(ctx); snap != before || snap.rules != old || snap.auth == next {
		t.Fatal("pinned request mixed access configurations")
	}
	if snap := s.currentConfig(); snap.auth != next || snap.rules != nil {
		t.Fatal("fresh request did not receive reloaded configuration")
	}
}

func TestSkillTransportRequiresLocalHostOrHTTPS(t *testing.T) {
	s := &Server{ServeSkill: SkillAll}
	for _, tc := range []struct {
		host, forwarded, proto string
		want                   bool
	}{
		{"localhost:8080", "", "", true},
		{"curral.example", "", "", false},
		{"localhost:8080", "198.51.100.3", "", false},
		{"curral.example", "198.51.100.3", "http", false},
		{"curral.example", "198.51.100.3", "https", true},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/skill/scripts/install.sh", nil)
		r.RemoteAddr = "127.0.0.1:40000"
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if tc.proto != "" {
			r.Header.Set("X-Forwarded-Proto", tc.proto)
		}
		if got := s.secureTransport(r); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

func TestHTTPProgressStopsBlockedBodyAndWrite(t *testing.T) {
	for _, read := range []bool{true, false} {
		t.Run(fmt.Sprint("read=", read), func(t *testing.T) {
			result := make(chan error, 1)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if read {
					_, err := io.ReadAll(r.Body)
					result <- err
					return
				}
				// Keep the server's socket buffer small so this is independent
				// of the operating system's auto-tuned TCP buffer bounds.
				var err error
				for range 256 {
					if _, err = w.Write(make([]byte, 32<<10)); err != nil {
						break
					}
				}
				result <- err
			})
			ts := httptest.NewUnstartedServer(WithHTTPProgress(h, 80*time.Millisecond))
			ts.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
				_ = c.(*net.TCPConn).SetWriteBuffer(8192)
				return ctx
			}
			ts.Start()
			defer ts.Close()
			conn, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.(*net.TCPConn).SetReadBuffer(8192)
			raw := "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"
			if read {
				raw = "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\na"
			}
			if _, err := io.WriteString(conn, raw); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				var op net.Error
				if !errors.As(err, &op) || !op.Timeout() {
					t.Fatalf("expected I/O timeout, got %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocked HTTP operation did not return")
			}
		})
	}
}

func TestDrainWaitsForAuditEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	w, err := audit.Open(path, 8, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	s := &Server{}
	started := make(chan struct{})
	finish := make(chan struct{})
	h := s.trackHTTP(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		r, err := w.Reserve(0)
		if err != nil {
			t.Error(err)
			close(started)
			return
		}
		close(started)
		<-finish
		r.Write(&audit.Event{Event: "query"})
	}))
	go h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	<-started
	drained := s.DrainRequests()
	select {
	case <-drained:
		t.Error("drained with a handler still holding an audit reservation")
	default:
	}
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/", nil))
	if resp.Code != http.StatusServiceUnavailable {
		t.Errorf("new request during shutdown: %d", resp.Code)
	}
	close(finish)
	<-drained
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if events := readAudit(t, path); len(events) != 1 || events[0].Event != "query" {
		t.Fatalf("audit after drain: %+v", events)
	}
}

type simulatedProgressWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *simulatedProgressWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *simulatedProgressWriter) Write(p []byte) (int, error) {
	time.Sleep(20 * time.Millisecond)
	if w.deadline.IsZero() || time.Now().After(w.deadline) {
		return 0, context.DeadlineExceeded
	}
	return w.ResponseRecorder.Write(p)
}

func TestHTTPProgressRenewedAcrossLargeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &simulatedProgressWriter{ResponseRecorder: httptest.NewRecorder()}
		payload := make([]byte, 1<<20)
		var writeErr error
		h := WithHTTPProgress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, writeErr = w.Write(payload)
		}), 30*time.Millisecond)
		start := time.Now()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if writeErr != nil || w.Body.Len() != len(payload) || time.Since(start) <= 30*time.Millisecond {
			t.Fatalf("progressing download: %d bytes in %v, error %v", w.Body.Len(), time.Since(start), writeErr)
		}
	})
}
