// Package catalogcache is a loopback caching proxy for Iceberg REST catalogs.
//
// DuckDB asks the catalog for table metadata (loadTable) once per transaction,
// and nothing in DuckDB caches it across transactions; against a remote
// catalog that round trip is most of a query's latency. The proxy caches
// successful GET responses for a TTL, collapses concurrent identical requests,
// and bypasses the cache while a write is in flight.
package catalogcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxBody bounds what is kept in memory per cached response.
const maxBody = 16 << 20

const requestTimeout = 60 * time.Second

// maxCacheBytes caps the total cached response bytes held by one proxy.
const maxCacheBytes = 128 << 20

// credentialMargin is how long before vended credentials expire a cached
// response stops being served.
const credentialMargin = time.Minute

type entry struct {
	header  http.Header
	body    []byte
	expires time.Time
}

type fetchCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	resp    *response
	err     error
}

type fetchKey struct {
	key string
	gen uint64
}

type Proxy struct {
	upstream *url.URL
	ttl      time.Duration
	client   *http.Client
	ln       net.Listener
	srv      *http.Server
	log      *slog.Logger
	stop     chan struct{}
	stopOnce sync.Once

	mu      sync.RWMutex
	entries map[string]entry
	bytes   int64
	gen     uint64 // bumped on invalidation so in-flight fills are discarded
	writes  int
	calls   map[fetchKey]*fetchCall

	Hits, Misses, Passthrough atomic.Int64
}

// Start listens on a random loopback port and proxies to upstream, the
// catalog endpoint as given to ATTACH (scheme, host and base path).
func Start(upstream string, ttl time.Duration, log *slog.Logger) (*Proxy, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("catalog cache: invalid endpoint %q", upstream)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{
		upstream: u,
		ttl:      ttl,
		client: &http.Client{
			Timeout:   requestTimeout,
			Transport: &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second, ForceAttemptHTTP2: true},
			// Hand redirects back to DuckDB instead of following them with
			// forwarded credentials.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		ln:      ln,
		log:     log,
		stop:    make(chan struct{}),
		entries: map[string]entry{},
		calls:   map[fetchKey]*fetchCall{},
	}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go p.srv.Serve(ln)
	go p.sweepLoop()
	return p, nil
}

func (p *Proxy) sweepLoop() {
	interval := max(p.ttl, time.Second)
	if interval > time.Minute {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
			p.Sweep()
		}
	}
}

// Sweep removes expired entries from memory.
func (p *Proxy) Sweep() {
	now := time.Now()
	p.mu.Lock()
	p.sweepLocked(now)
	p.mu.Unlock()
}

func (p *Proxy) sweepLocked(now time.Time) {
	for k, e := range p.entries {
		if !now.Before(e.expires) {
			p.bytes -= int64(len(e.body))
			delete(p.entries, k)
		}
	}
	if p.bytes < 0 {
		p.bytes = 0
	}
}

// URL is the endpoint to give DuckDB instead of the upstream one.
func (p *Proxy) URL() string {
	return "http://" + p.ln.Addr().String() + strings.TrimRight(p.upstream.Path, "/")
}

func (p *Proxy) Close() error {
	p.stopOnce.Do(func() { close(p.stop) })
	return p.srv.Close()
}

// Invalidate drops every cached response.
func (p *Proxy) Invalidate() {
	p.mu.Lock()
	p.invalidateLocked()
	p.mu.Unlock()
}

func (p *Proxy) invalidateLocked() {
	p.entries = map[string]entry{}
	p.bytes = 0
	p.gen++
}

var hopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length", "Content-Encoding",
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, strings.TrimRight(p.upstream.Path, "/")+"/") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		p.Passthrough.Add(1)
		p.forward(w, r)
		return
	}

	resp, err := p.get(r)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		http.Error(w, "catalog cache: "+err.Error(), http.StatusBadGateway)
		return
	}
	if resp.status == http.StatusOK {
		writeEntry(w, entry{header: resp.header, body: resp.body})
		return
	}
	copyHeader(w.Header(), resp.header)
	w.WriteHeader(resp.status)
	w.Write(resp.body)
}

func (p *Proxy) get(r *http.Request) (*response, error) {
	key := cacheKey(r)
	p.mu.Lock()
	if p.writes != 0 {
		p.mu.Unlock()
		p.Misses.Add(1)
		return p.do(r)
	}
	if e, ok := p.entries[key]; ok && time.Now().Before(e.expires) {
		p.mu.Unlock()
		p.Hits.Add(1)
		return &response{status: http.StatusOK, header: e.header, body: e.body}, nil
	}

	p.Misses.Add(1)
	id := fetchKey{key: key, gen: p.gen}
	call := p.calls[id]
	if call == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
		call = &fetchCall{done: make(chan struct{}), cancel: cancel}
		p.calls[id] = call
		go p.fetch(r.Clone(ctx), id, call)
	}
	call.waiters++
	p.mu.Unlock()

	select {
	case <-call.done:
		return call.resp, call.err
	case <-r.Context().Done():
		p.mu.Lock()
		if p.calls[id] == call {
			call.waiters--
			if call.waiters == 0 {
				delete(p.calls, id)
				call.cancel()
			}
		}
		p.mu.Unlock()
		return nil, r.Context().Err()
	}
}

func (p *Proxy) fetch(r *http.Request, id fetchKey, call *fetchCall) {
	defer call.cancel()
	start := time.Now()
	resp, err := p.do(r)
	p.log.Debug("catalog cache miss", "path", r.URL.Path, "duration", time.Since(start), "err", err)
	var expires time.Time
	if err == nil && resp.status == http.StatusOK && len(resp.body) <= maxBody {
		expires = time.Now().Add(p.ttl)
		if credExp, ok := credentialExpiry(resp.body); ok && credExp.Add(-credentialMargin).Before(expires) {
			expires = credExp.Add(-credentialMargin)
		}
	}

	p.mu.Lock()
	now := time.Now()
	if p.gen == id.gen && p.writes == 0 && r.Context().Err() == nil && now.Before(expires) {
		p.storeLocked(id.key, entry{header: resp.header, body: resp.body, expires: expires}, now)
	}
	if p.calls[id] == call {
		delete(p.calls, id)
	}
	call.resp, call.err = resp, err
	close(call.done)
	p.mu.Unlock()
}

func (p *Proxy) storeLocked(key string, next entry, now time.Time) {
	if prev, exists := p.entries[key]; exists {
		p.bytes -= int64(len(prev.body))
		delete(p.entries, key)
	}
	size := int64(len(next.body))
	if p.bytes+size > maxCacheBytes {
		p.sweepLocked(now)
	}
	for k, e := range p.entries {
		if p.bytes+size <= maxCacheBytes {
			break
		}
		p.bytes -= int64(len(e.body))
		delete(p.entries, k)
	}
	p.entries[key] = next // maxBody is smaller than maxCacheBytes
	p.bytes += size
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (p *Proxy) do(r *http.Request) (*response, error) {
	req, err := p.outgoing(r, nil)
	if err != nil {
		return nil, err
	}
	res, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	h := res.Header.Clone()
	for _, k := range hopHeaders {
		h.Del(k)
	}
	return &response{status: res.StatusCode, header: h, body: body}, nil
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.writes++
	p.invalidateLocked()
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.writes--
		p.mu.Unlock()
	}()

	res, status, err := p.forwardRequest(r)
	// Start a fresh generation before sending any response, including an
	// error. Keep bypassing the cache until the response has been copied.
	p.Invalidate()
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	defer res.Body.Close()
	copyHeader(w.Header(), res.Header)
	for _, k := range hopHeaders {
		w.Header().Del(k)
	}
	w.WriteHeader(res.StatusCode)
	io.Copy(w, res.Body)
}

func (p *Proxy) forwardRequest(r *http.Request) (*http.Response, int, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	req, err := p.outgoing(r, body)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	res, err := p.client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("catalog cache: %w", err)
	}
	return res, res.StatusCode, nil
}

func (p *Proxy) outgoing(r *http.Request, body []byte) (*http.Request, error) {
	target := *p.upstream
	target.Path = r.URL.Path
	target.RawPath = r.URL.RawPath
	target.RawQuery = r.URL.RawQuery
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), rd)
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	for _, k := range hopHeaders {
		req.Header.Del(k)
	}
	// Let the Go transport negotiate and undo compression.
	req.Header.Del("Accept-Encoding")
	req.Host = p.upstream.Host
	return req, nil
}

// credentialExpiry finds the earliest "...expires-at-ms" value in a loadTable
// response (config and storage-credentials, per the Iceberg REST spec), so a
// cached response never hands out expired vended credentials.
func credentialExpiry(body []byte) (time.Time, bool) {
	var doc struct {
		Config             map[string]any `json:"config"`
		StorageCredentials []struct {
			Config map[string]any `json:"config"`
		} `json:"storage-credentials"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return time.Time{}, false
	}
	var earliest time.Time
	check := func(m map[string]any) {
		for k, v := range m {
			if !strings.HasSuffix(strings.ToLower(k), "expires-at-ms") {
				continue
			}
			var ms int64
			switch t := v.(type) {
			case string:
				ms, _ = strconv.ParseInt(t, 10, 64)
			case float64:
				ms = int64(t)
			}
			if ms > 0 {
				if exp := time.UnixMilli(ms); earliest.IsZero() || exp.Before(earliest) {
					earliest = exp
				}
			}
		}
	}
	check(doc.Config)
	for _, c := range doc.StorageCredentials {
		check(c.Config)
	}
	return earliest, !earliest.IsZero()
}

// cacheKey separates callers by credentials: a local process without the
// catalog token never gets a response (and its vended credentials) cached
// for someone else.
func cacheKey(r *http.Request) string {
	h := sha256.New()
	for _, k := range []string{"Authorization", "X-Iceberg-Access-Delegation", "Accept"} {
		h.Write([]byte(k + "=" + r.Header.Get(k) + "\n"))
	}
	return r.URL.RequestURI() + "#" + hex.EncodeToString(h.Sum(nil))
}

func writeEntry(w http.ResponseWriter, e entry) {
	copyHeader(w.Header(), e.header)
	w.WriteHeader(http.StatusOK)
	w.Write(e.body)
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		dst[k] = append([]string(nil), vs...)
	}
}
