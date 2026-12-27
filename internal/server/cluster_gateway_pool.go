package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

// origin and pin never change. A reservation keeps this node alive across
// inventory updates until relay or reconciliation proves completion.
type gatewayNode struct {
	retired    atomic.Bool   // invalidates queued preferences on removal or replacement
	ineligible atomic.Uint64 // invalidates queued hints even if a worker recovers
	origin     string
	pin        clusterReady
	lastOK     time.Time
	pressure   *workerPressure
	rejected   bool
	exit       context.Context // canceled only by authenticated proof of this boot's exit
	proveExit  context.CancelFunc
	pending    map[clusterTicket]*pendingCancel
}

func (n *gatewayNode) fenced() bool {
	return n.exit != nil && n.exit.Err() != nil
}

type gatewayPool struct {
	transport *http.Transport
	requests  *requestDrain
	scheduler *gateway.Scheduler
	revision  string
	inventory func() (WorkerInventory, error)
	pools     map[string]gateway.Class
	resources map[string]gateway.WorkerResources
	pressures atomic.Pointer[pressureView]

	// Only refresh changes membership. Never wait for admission or perform
	// I/O with mu held. Scheduler operations never call back into the pool.
	mu         sync.Mutex
	desired    WorkerInventory
	nodes      map[string]*gatewayNode
	expires    time.Time
	lastPin    map[string]clusterReady
	seen       map[string]bool // instance ID -> rejected or proven dead
	retrySlots chan struct{}
	recovered  atomic.Uint64
	recovery   *gatewayRecovery
}

func gatewayTransport(c *tls.Config) (*http.Transport, error) {
	if c == nil || c.InsecureSkipVerify || c.RootCAs == nil || len(c.Certificates) == 0 || c.ServerName != "" {
		return nil, errors.New("gateway requires verified cluster TLS with per-origin server name and client certificate")
	}
	cfg := c.Clone()
	verify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 || cs.ServerName == "" ||
			!slices.ContainsFunc(cs.VerifiedChains[0][0].DNSNames, func(name string) bool { return strings.EqualFold(name, cs.ServerName) }) {
			return errors.New("worker certificate requires an exact DNS SAN")
		}
		if verify != nil {
			return verify(cs)
		}
		return nil
	}
	// Direct HTTP/1.1 RoundTrip: no proxy, redirects, HTTP/2 stream retries
	// or automatic gzip. Execution POSTs also have no replayable body.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{TLSClientConfig: cfg, Protocols: protocols, DisableCompression: true, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10}, nil
}

func newGatewayPool(ctx context.Context, cfg ClusterConfig, requests *requestDrain) (*gatewayPool, error) {
	pool, err := registerGatewayPool(ctx, cfg, requests)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, pool.scheduler.Close)
	go pool.poll(ctx)
	return pool, nil
}

func registerGatewayPool(ctx context.Context, cfg ClusterConfig, requests *requestDrain) (*gatewayPool, error) {
	tr, err := gatewayTransport(cfg.ClientTLS)
	if err != nil {
		return nil, err
	}
	if cfg.WorkerInventory != nil && len(cfg.Workers) != 0 {
		return nil, errors.New("gateway requires a single source of workers")
	}
	if cfg.WorkerInventory == nil && len(cfg.Workers) == 0 {
		return nil, errors.New("gateway requires at least one worker")
	}
	scheduler, err := gateway.NewScheduler(cfg.Admission)
	if err != nil {
		return nil, err
	}
	pool := &gatewayPool{
		transport: tr, scheduler: scheduler, requests: requests,
		revision: cfg.Revision, inventory: cfg.WorkerInventory, pools: maps.Clone(cfg.Admission.Pools),
		resources: maps.Clone(cfg.WorkerResources),
		nodes:     make(map[string]*gatewayNode), seen: make(map[string]bool),
		lastPin: make(map[string]clusterReady), retrySlots: make(chan struct{}, 8),
	}
	initial := WorkerInventory{Generation: 1, Workers: cfg.Workers}
	if pool.inventory != nil {
		initial, err = pool.inventory()
	}
	if err == nil {
		err = pool.install(initial)
	}
	if err == nil {
		err = pool.refresh(ctx)
	}
	if err == nil && pool.inventory == nil {
		for id := range cfg.Workers {
			if pool.nodes[id] == nil {
				err = fmt.Errorf("cannot register worker %q: readiness or cluster agreement failed", id)
				break
			}
		}
	}
	if err != nil {
		scheduler.Close()
		tr.CloseIdleConnections()
		return nil, err
	}
	return pool, nil
}

func validateGatewayWorkers(workers map[string]string) error {
	seen := map[string]bool{}
	for id, raw := range workers {
		if id == "" || id != strings.TrimSpace(id) {
			return errors.New("invalid worker ID")
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil || raw != "https://"+u.Host || strings.HasSuffix(u.Hostname(), ".") {
			return fmt.Errorf("worker %q requires an HTTPS DNS origin", id)
		}
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		key := net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.FormatUint(port, 10))
		if err != nil || port == 0 || seen[key] {
			return fmt.Errorf("invalid or duplicate worker origin for %q", id)
		}
		seen[key] = true
	}
	return nil
}

func (p *gatewayPool) request(ctx context.Context, endpoint string, data []byte) (*http.Response, error) {
	method := http.MethodGet
	var body io.Reader
	if data != nil {
		method = http.MethodPost
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-store")
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return p.transport.RoundTrip(req)
}

// Both control responses are flat objects. Reject duplicate keys, aliases
// and trailing input, especially on cancellation acknowledgments.
func (p *gatewayPool) control(ctx context.Context, endpoint string, data []byte, out any) http.Header {
	resp, err := p.request(ctx, endpoint, data)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || len(resp.Header.Values("X-Curral-Internal-Reject")) != 0 || len(resp.Header.Values("Content-Encoding")) != 0 {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(b) > 65536 || len(resp.Trailer) != 0 {
		return nil
	}
	if jsonv2.Unmarshal(b, out, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil
	}
	return resp.Header
}

func (p *gatewayPool) probe(ctx context.Context, origin string) (clusterReady, *workerPressure, string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var info clusterReady
	started := time.Now()
	headers := p.control(ctx, origin+"/readyz", nil, &info)
	_, err := hex.DecodeString(info.InstanceID)
	ok := headers != nil && ctx.Err() == nil && strings.ToLower(info.InstanceID) == info.InstanceID && info.Version == clusterVersion && info.Capacity > 0 && info.Capacity <= math.MaxInt/gatewayPinLimit && len(info.InstanceID) == 32 && err == nil
	var predecessor string
	if values := headers.Values(predecessorHeader); len(values) == 1 {
		predecessor = values[0]
	}
	return info, parsePressure(headers, started, p.resources[info.WorkerID]), predecessor, ok
}
