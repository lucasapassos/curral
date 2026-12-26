package catalogcache

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setup(t *testing.T, ttl time.Duration, handler http.HandlerFunc) (*Proxy, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(up.Close)
	p, err := Start(up.URL+"/acct/bucket", ttl, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p, &calls
}

func get(t *testing.T, url, auth string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func echo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
}

func TestCachesGETs(t *testing.T) {
	p, calls := setup(t, time.Minute, echo)
	url := p.URL() + "/v1/ns/tables/t?x=1"
	for range 3 {
		code, body := get(t, url, "Bearer a")
		if code != 200 || body != "GET /acct/bucket/v1/ns/tables/t?x=1 Bearer a" {
			t.Fatalf("%d %q", code, body)
		}
	}
	if calls.Load() != 1 || p.Hits.Load() != 2 {
		t.Fatalf("calls=%d hits=%d", calls.Load(), p.Hits.Load())
	}
	// Different credentials never share an entry.
	if _, body := get(t, url, ""); strings.Contains(body, "Bearer a") || calls.Load() != 2 {
		t.Fatalf("cache shared across credentials: %q", body)
	}
}

func TestTTLExpiry(t *testing.T) {
	p, calls := setup(t, 30*time.Millisecond, echo)
	get(t, p.URL()+"/v1/t", "a")
	time.Sleep(50 * time.Millisecond)
	get(t, p.URL()+"/v1/t", "a")
	if calls.Load() != 2 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestWritesInvalidate(t *testing.T) {
	p, calls := setup(t, time.Minute, echo)
	get(t, p.URL()+"/v1/t", "a")
	resp, err := http.Post(p.URL()+"/v1/t", "application/json", strings.NewReader(`{"commit":1}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(b), "POST /acct/bucket/v1/t") {
		t.Fatalf("post: %q", b)
	}
	get(t, p.URL()+"/v1/t", "a")
	if calls.Load() != 3 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestReadsOverlappingWritesDoNotFillCache(t *testing.T) {
	var snapshot atomic.Int32
	var reads atomic.Int32
	started := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	release := [2]chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}
	defer close(release[0])
	defer close(release[1])
	p, _ := setup(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			reads.Add(1)
			fmt.Fprint(w, snapshot.Load())
			return
		}
		if r.URL.Path == "/acct/bucket/first" {
			close(started[0])
			<-release[0]
			snapshot.Store(1)
			return
		}
		close(started[1])
		<-release[1]
		// An upstream error does not imply the write had no side effects.
		snapshot.Store(2)
		http.Error(w, "write response failed", http.StatusInternalServerError)
	})
	post := func(path string) *http.Request {
		return httptest.NewRequestWithContext(t.Context(), "POST", p.URL()+path, strings.NewReader("{}"))
	}
	first, firstDone := serveAsync(p, post("/first"))
	waitSignal(t, started[0], "first write")
	second, secondDone := serveAsync(p, post("/second"))
	waitSignal(t, started[1], "second write")

	checkRead := func(want string) {
		t.Helper()
		if code, got := get(t, p.URL()+"/v1/t", ""); code != 200 || got != want {
			t.Fatalf("GET = %d %q, want 200 %q", code, got, want)
		}
	}
	checkRead("0")
	checkRead("0")
	release[0] <- struct{}{}
	waitSignal(t, firstDone, "first answer")
	checkRead("1")
	checkRead("1")
	release[1] <- struct{}{}
	waitSignal(t, secondDone, "second answer")
	checkRead("2")
	checkRead("2")
	if first.Code != http.StatusOK || second.Code != http.StatusInternalServerError || reads.Load() != 5 {
		t.Fatalf("write statuses %d and %d, upstream reads %d", first.Code, second.Code, reads.Load())
	}
}

type headerObserver struct {
	*httptest.ResponseRecorder
	beforeHeader func()
}

func (w headerObserver) WriteHeader(status int) {
	w.beforeHeader()
	w.ResponseRecorder.WriteHeader(status)
}

func TestWriteInvalidatesBeforeAnswerAndSeparatesOlderFetch(t *testing.T) {
	var updated atomic.Bool
	started, release := make(chan struct{}), make(chan struct{}, 1)
	defer close(release)
	p, calls := setup(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			updated.Store(true)
			return
		}
		if !updated.Load() {
			close(started)
			<-release
			io.WriteString(w, "old")
			return
		}
		io.WriteString(w, "new")
	})
	read := func() *http.Request {
		return httptest.NewRequestWithContext(t.Context(), "GET", p.URL()+"/v1/t", nil)
	}
	old, oldDone := serveAsync(p, read())
	waitSignal(t, started, "old fetch")

	var generation uint64
	p.ServeHTTP(headerObserver{httptest.NewRecorder(), func() {
		p.mu.RLock()
		generation = p.gen
		p.mu.RUnlock()
	}}, httptest.NewRequestWithContext(t.Context(), "POST", p.URL()+"/v1/t", strings.NewReader("{}")))
	if generation != 2 {
		t.Fatalf("generation at write response = %d, want 2", generation)
	}
	fresh, freshDone := serveAsync(p, read())
	waitSignal(t, freshDone, "read after write")
	if fresh.Body.String() != "new" {
		t.Fatalf("fresh read = %q", fresh.Body.String())
	}
	// Release the old fetch after the fresh generation has filled the cache.
	release <- struct{}{}
	waitSignal(t, oldDone, "old read")
	if old.Body.String() != "old" {
		t.Fatalf("overlapping read = %q", old.Body.String())
	}
	if code, got := get(t, p.URL()+"/v1/t", ""); code != http.StatusOK || got != "new" || calls.Load() != 3 {
		t.Fatalf("cached read = %d %q after %d upstream calls", code, got, calls.Load())
	}
}

func TestErrorsNotCached(t *testing.T) {
	p, calls := setup(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	})
	for range 2 {
		if code, _ := get(t, p.URL()+"/v1/missing", "a"); code != 404 {
			t.Fatal(code)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestCollapsesConcurrentMisses(t *testing.T) {
	p, calls := setup(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		echo(w, r)
	})
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { get(t, p.URL()+"/v1/t", "a") })
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func serveAsync(p *Proxy, r *http.Request) (*httptest.ResponseRecorder, <-chan struct{}) {
	out := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ServeHTTP(out, r)
	}()
	return out, done
}

func TestSharedFetchSurvivesFirstCallerCancellation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{}, 1)
	defer close(release)
	p, calls := setup(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			io.WriteString(w, "metadata")
		case <-r.Context().Done():
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := httptest.NewRequestWithContext(ctx, "GET", p.URL()+"/v1/t", nil)
	_, firstDone := serveAsync(p, first)
	waitSignal(t, started, "upstream fetch")
	second := httptest.NewRequestWithContext(t.Context(), "GET", p.URL()+"/v1/t", nil)
	out, secondDone := serveAsync(p, second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.RLock()
		call := p.calls[fetchKey{key: cacheKey(first), gen: p.gen}]
		joined := call != nil && call.waiters == 2
		p.mu.RUnlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second request did not join the shared fetch")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	waitSignal(t, firstDone, "cancelled caller")
	// Release the upstream only after the cancelled caller has returned.
	release <- struct{}{}
	waitSignal(t, secondDone, "remaining caller")
	if out.Code != http.StatusOK || out.Body.String() != "metadata" || calls.Load() != 1 {
		t.Fatalf("remaining caller got %d %q after %d upstream calls", out.Code, out.Body, calls.Load())
	}
}

func TestSharedFetchStopsWhenLastCallerLeaves(t *testing.T) {
	started, stopped, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	p, _ := setup(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-release:
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, done := serveAsync(p, httptest.NewRequestWithContext(ctx, "GET", p.URL()+"/v1/t", nil))
	waitSignal(t, started, "upstream fetch")
	cancel()
	waitSignal(t, done, "cancelled caller")
	waitSignal(t, stopped, "upstream cancellation")
}

func TestRejectsPathsOutsideEndpoint(t *testing.T) {
	p, calls := setup(t, time.Minute, echo)
	base := strings.TrimSuffix(p.URL(), "/acct/bucket")
	if code, _ := get(t, base+"/other/v1/t", "a"); code != 404 || calls.Load() != 0 {
		t.Fatalf("code=%d calls=%d", code, calls.Load())
	}
}

func TestCredentialExpiryCapsTTL(t *testing.T) {
	soon := time.Now().Add(time.Minute + 200*time.Millisecond).UnixMilli()
	p, calls := setup(t, time.Hour, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"config":{"s3.session-token-expires-at-ms":"%d"}}`, soon)
	})
	get(t, p.URL()+"/v1/t", "a")
	get(t, p.URL()+"/v1/t", "a")
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
	time.Sleep(300 * time.Millisecond) // past expiry minus the 1 minute margin
	get(t, p.URL()+"/v1/t", "a")
	if calls.Load() != 2 {
		t.Fatalf("expired credentials served from cache: calls=%d", calls.Load())
	}
}

func TestCredentialExpiryParsing(t *testing.T) {
	exp, ok := credentialExpiry([]byte(`{"config":{"a":"b"},"storage-credentials":[{"config":{"s3.session-token-expires-at-ms":1700000000000}},{"config":{"x.expires-at-ms":"1600000000000"}}]}`))
	if !ok || exp.UnixMilli() != 1600000000000 {
		t.Fatalf("exp=%v ok=%v", exp, ok)
	}
	if _, ok := credentialExpiry([]byte(`{"config":{"s3.access-key-id":"k"}}`)); ok {
		t.Fatal("no expiry expected")
	}
}

func TestSweepEvictsExpired(t *testing.T) {
	p, _ := setup(t, 25*time.Millisecond, echo)
	get(t, p.URL()+"/v1/a", "tok")
	get(t, p.URL()+"/v1/b", "tok")
	p.mu.RLock()
	before := len(p.entries)
	p.mu.RUnlock()
	if before != 2 {
		t.Fatalf("before=%d", before)
	}
	time.Sleep(40 * time.Millisecond)
	p.Sweep()
	p.mu.RLock()
	after, bytes := len(p.entries), p.bytes
	p.mu.RUnlock()
	if after != 0 || bytes != 0 {
		t.Fatalf("after sweep: entries=%d bytes=%d", after, bytes)
	}
}
