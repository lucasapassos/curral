package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type QuotaEtcdConfig struct {
	Endpoints, Key, CA, Cert, KeyFile, TokenFile string
}

type quotaEtcd struct {
	origins   []string
	key       []byte
	token     string
	transport *http.Transport
	next      atomic.Uint64
	cluster   uint64
	created   int64
	gate      chan struct{}
}

var errEtcdQuota = errors.New("quota store unavailable or invalid")

const etcdRangeTimeout = 600 * time.Millisecond

func quotaEtcdToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	const maxToken = 4096
	file, err := os.Open(path)
	if err != nil {
		return "", errEtcdQuota
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errEtcdQuota
	}
	data, err := io.ReadAll(io.LimitReader(file, maxToken+3))
	token := strings.TrimSuffix(string(data), "\n")
	if len(token) < len(data) {
		token = strings.TrimSuffix(token, "\r")
	}
	if err != nil || len(token) == 0 || len(token) > maxToken || strings.IndexFunc(token, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return "", errEtcdQuota
	}
	return token, nil
}

// Validate checks local configuration and credentials without contacting etcd.
func (cfg QuotaEtcdConfig) Validate() error {
	_, err := cfg.connect()
	return err
}

func (cfg QuotaEtcdConfig) connect() (*quotaEtcd, error) {
	invalid := errors.New("invalid quota etcd origins, key or mTLS configuration")
	if len(cfg.Endpoints) > 4096 || len(cfg.Key) < 2 || len(cfg.Key) > 512 || cfg.Key[0] != '/' {
		return nil, invalid
	}
	for _, part := range strings.Split(cfg.Key[1:], "/") {
		if part == "" || part == "." || part == ".." || strings.IndexFunc(part, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return nil, invalid
		}
	}
	origins := strings.Split(cfg.Endpoints, ",")
	if len(origins) > 8 {
		return nil, invalid
	}
	for i, raw := range origins {
		origin := strings.TrimSpace(raw)
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host || strings.HasSuffix(origin, ":") || strings.ContainsAny(u.Host, "%*") {
			return nil, invalid
		}
		if u.Port() != "" {
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || port == 0 {
				return nil, invalid
			}
		}
		origins[i] = origin
	}
	roots := x509.NewCertPool()
	ca, err := os.ReadFile(cfg.CA)
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, invalid
	}
	pair, err := tls.LoadX509KeyPair(cfg.Cert, cfg.KeyFile)
	if err != nil {
		return nil, invalid
	}
	token, err := quotaEtcdToken(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		// net/http can continue dialing after request cancellation. Bound
		// both connection phases and match the serialized store gate.
		DialContext:            (&net.Dialer{Timeout: etcdRangeTimeout}).DialContext,
		TLSHandshakeTimeout:    etcdRangeTimeout,
		MaxConnsPerHost:        1,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{pair}},
		MaxResponseHeaderBytes: 8192, DisableCompression: true, IdleConnTimeout: 30 * time.Second,
	}
	return &quotaEtcd{origins: origins, key: []byte(cfg.Key), token: token, transport: tr, gate: make(chan struct{}, 1)}, nil
}

// InitializeQuotaEtcd is the only path that can create a key.
func InitializeQuotaEtcd(cfg QuotaEtcdConfig) (string, error) {
	e, err := cfg.connect()
	if err != nil {
		return "", err
	}
	defer e.transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	c := &quotaCoordinator{epoch: quotaID()}
	if committed, _ := e.commit(ctx, e.origins[0], 0, c.snapshot(1)); !committed {
		return "", errEtcdQuota
	}
	return c.epoch, nil
}

func NewEtcdQuotaCoordinator(gateway string, cfg QuotaEtcdConfig) (http.Handler, string, error) {
	e, err := cfg.connect()
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	c, _, _ := e.read(ctx)
	if c == nil {
		e.transport.CloseIdleConnections()
		return nil, "", errEtcdQuota
	}
	return &quotaCoordinator{gateway: gateway, epoch: c.epoch, store: e}, c.epoch, nil
}

type etcdHeader struct {
	Cluster  uint64 `json:"cluster_id,string"`
	Member   uint64 `json:"member_id,string"`
	Revision int64  `json:"revision,string"`
	Term     uint64 `json:"raft_term,string"`
}

type etcdKV struct {
	Key     []byte `json:"key"`
	Value   []byte `json:"value"`
	Created int64  `json:"create_revision,string"`
	Mod     int64  `json:"mod_revision,string"`
	Version int64  `json:"version,string"`
	Lease   int64  `json:"lease,string"`
}

type etcdRange struct {
	Header etcdHeader `json:"header"`
	Count  int64      `json:"count,string"`
	KVs    []etcdKV   `json:"kvs"`
	More   bool       `json:"more"`
}

type etcdTxn struct {
	Header    etcdHeader `json:"header"`
	Succeeded bool       `json:"succeeded"`
	Responses []struct {
		Put *struct {
			Header etcdHeader `json:"header"`
		} `json:"response_put"`
		Range *etcdRange `json:"response_range"`
	} `json:"responses"`
}

const maxEtcdRPC = 768 << 10

// RoundTrip avoids redirects. A transaction with a lost reply is ambiguous,
// so disable transport replay and never fail it over to another member.
func (e *quotaEtcd) post(ctx context.Context, endpoint string, payload, reply any) (valid, unreachable bool) {
	body, err := json.Marshal(payload)
	if err != nil || len(body) > maxEtcdRPC {
		return false, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false, false
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	if e.token != "" {
		req.Header.Set("Authorization", e.token)
	}
	resp, err := e.transport.RoundTrip(req)
	if err != nil {
		return false, true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK ||
		len(resp.Header.Values("Content-Encoding")) != 0 || len(resp.Header.Values("Content-Type")) != 1 || resp.Header.Get("Content-Type") != "application/json" {
		return false, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxEtcdRPC+1))
	if len(data) > maxEtcdRPC || len(resp.Trailer) != 0 {
		return false, false
	}
	if err != nil || ctx.Err() != nil {
		return false, true
	}
	return jsonv2.Unmarshal(data, reply, jsonv2.RejectUnknownMembers(true)) == nil, false
}

// QuotaEtcdReadiness exposes no coordination RPCs and cannot pin a revision.
func QuotaEtcdReadiness(handler http.Handler) http.Handler {
	c, _ := handler.(*quotaCoordinator)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet || r.RequestURI != "/readyz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if c != nil && c.store != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
			defer cancel()
			select {
			case c.store.gate <- struct{}{}:
				defer func() { <-c.store.gate }()
				state, _, _ := c.store.read(ctx)
				if state != nil && state.epoch == c.epoch && ctx.Err() == nil {
					w.WriteHeader(http.StatusOK)
					return
				}
			case <-ctx.Done():
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
}

// Use a linearizable exact-key range. Pin both cluster and key incarnation
// on the initial load. Only transport failures on reads permit failover.
func (e *quotaEtcd) read(ctx context.Context) (*quotaCoordinator, etcdKV, string) {
	start := int((e.next.Add(1) - 1) % uint64(len(e.origins)))
	for i := range e.origins {
		if ctx.Err() != nil {
			break
		}
		origin := e.origins[(start+i)%len(e.origins)]
		var r etcdRange
		attempt, cancel := context.WithTimeout(ctx, etcdRangeTimeout)
		ok, unreachable := e.post(attempt, origin+"/v3/kv/range", map[string]any{"key": e.key}, &r)
		cancel()
		if unreachable {
			continue
		}
		if !ok || r.Header.Cluster == 0 || r.Count != 1 || len(r.KVs) != 1 || r.More {
			break
		}
		kv := r.KVs[0]
		if !bytes.Equal(kv.Key, e.key) || kv.Lease != 0 || kv.Created <= 0 || kv.Mod < kv.Created || kv.Mod > r.Header.Revision ||
			kv.Version > kv.Mod-kv.Created+1 || kv.Version == math.MaxInt64 {
			break
		}
		if e.cluster == 0 {
			e.cluster, e.created = r.Header.Cluster, kv.Created
		}
		if r.Header.Cluster != e.cluster || kv.Created != e.created {
			break
		}
		return restoreQuota(kv.Value, kv.Version), kv, origin
	}
	return nil, etcdKV{}, ""
}

func (e *quotaEtcd) commit(ctx context.Context, origin string, mod int64, value []byte) (committed, conflict bool) {
	if len(value) == 0 {
		return false, false
	}
	cmp := map[string]any{"key": e.key, "result": "EQUAL", "target": "MOD", "mod_revision": strconv.FormatInt(mod, 10)}
	if mod == 0 {
		cmp = map[string]any{"key": e.key, "result": "EQUAL", "target": "VERSION", "version": "0"}
	}
	txn := map[string]any{
		"compare": []any{cmp},
		"success": []any{map[string]any{"request_put": map[string]any{"key": e.key, "value": value}}},
		"failure": []any{map[string]any{"request_range": map[string]any{"key": e.key, "count_only": true}}},
	}
	var r etcdTxn
	ok, _ := e.post(ctx, origin+"/v3/kv/txn", txn, &r)
	if !ok || r.Header.Cluster == 0 || e.cluster != 0 && r.Header.Cluster != e.cluster || r.Header.Revision <= mod || len(r.Responses) != 1 {
		return false, false
	}
	op := r.Responses[0]
	if r.Succeeded {
		return op.Put != nil && op.Range == nil && op.Put.Header.Revision == r.Header.Revision, false
	}
	// Proto JSON can omit false. Require evidence of the failure branch.
	return false, op.Put == nil && op.Range != nil && op.Range.Count == 1 && !op.Range.More && len(op.Range.KVs) == 0
}

func (e *quotaEtcd) apply(parent context.Context, epoch string, q quotaRPC) (string, int) {
	ctx, cancel := context.WithTimeout(parent, 1750*time.Millisecond)
	defer cancel()
	if q.Epoch != epoch {
		return "", 409
	}
	// Serialize locally to limit memory and avoid contention with ourselves.
	select {
	case e.gate <- struct{}{}:
		defer func() { <-e.gate }()
	case <-ctx.Done():
		return "", 503
	}
	for range 8 {
		c, kv, origin := e.read(ctx)
		if c == nil || c.epoch != epoch || ctx.Err() != nil {
			break
		}
		revision := c.revision
		_, held := c.leases[q.Lease]
		id, status := c.apply(q)
		// A denied inspection still consumes the one inspection opportunity.
		changed := revision != c.revision || q.Op == "acquire" && status == 200 ||
			q.Op == "inspect" && (status == 200 || status == 429) || q.Op == "release" && held && status == 200
		if !changed {
			return id, status
		}
		committed, conflict := e.commit(ctx, origin, kv.Mod, c.snapshot(kv.Version+1))
		if committed && ctx.Err() == nil {
			return id, status
		}
		if !conflict {
			break
		}
	}
	return "", 503
}
