package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/gateway"
)

const (
	peerProbePath = "/internal/v1/peer/capacity"
	peerQueryPath = "/internal/v1/peer/query"
	peerLimit     = 32
)

type gatewayPeer struct {
	origin, name, domain string
	timeout              time.Duration
	incoming, outgoing   chan struct{}
}
type peerProbe struct {
	Domain string
	Class  gateway.Class
	Nonce  string
}
type peerOffer struct {
	Probe  peerProbe
	Ticket string
}
type peerConnKey struct{}
type peerHopKey struct{}
type peerHop struct {
	class    gateway.Class
	identity string
}

func newGatewayPeer(cfg ClusterConfig) (*gatewayPeer, error) {
	if cfg.PeerGateway == "" && cfg.PeerClientName == "" && cfg.RegisterPeerServer == nil {
		return nil, nil
	}
	if len(cfg.Admission.Pools) == 0 || cfg.QuotaCoordinator == "" ||
		cfg.PeerGateway == cfg.QuotaCoordinator || cfg.RegisterPeerServer == nil ||
		cfg.PeerClientName == "" || strings.Contains(cfg.PeerClientName, "*") ||
		validateGatewayWorkers(map[string]string{"peer": cfg.PeerGateway}) != nil {
		return nil, errors.New("peer gateway requires a dedicated HTTPS DNS peer, verified client name, dedicated pools and shared quota coordinator")
	}
	return &gatewayPeer{
		origin: cfg.PeerGateway, name: cfg.PeerClientName, timeout: cfg.QueryTimeout,
		domain:   quotaDigest(cfg.Revision + ":" + cfg.QuotaEpoch + ":" + cfg.QuotaCoordinator),
		incoming: make(chan struct{}, peerLimit), outgoing: make(chan struct{}, peerLimit),
	}, nil
}

// Ignore active reservations belonging to draining workers. A missing class
// is unavailable, never a reason to export a credential.
func (p *gatewayPool) peerCapacity(class gateway.Class) (ready, spare bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for id, n := range p.nodes {
		if p.pools[id] == class && n.eligible(now) {
			ready = true
			if p.scheduler.InFlight(id) < n.pin.Capacity {
				return true, true
			}
		}
	}
	return ready, false
}

func peerEligible(r *http.Request, p clusterPrincipal, q queryRequest) bool {
	// Deliberately narrow fast path. The worker still inspects the bound
	// statement and enforces SELECT-only execution and normal SQL policy.
	sql := strings.TrimSpace(q.SQL)
	return !q.DryRun && len(sql) > 6 && strings.EqualFold(sql[:6], "select") && strings.ContainsRune(" \t\r\n", rune(sql[6])) && !strings.Contains(strings.TrimSuffix(sql, ";"), ";") &&
		p.Method == auth.MethodAPIKey && p.Actor == "" && p.Identity == nil && p.Caller == nil &&
		len(r.Header.Values(executionContextHeader)) == 0 && len(r.Header.Values(callerContextHeader)) == 0 &&
		len(r.Header.Values("Authorization")) == 1 && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+auth.APIKeyPrefix)
}

func peerIdentity(p clusterPrincipal) string {
	b, _ := json.Marshal(p)
	return quotaDigest(string(b))
}

// HTTP/1 serializes requests on this connection. The offer belongs to this
// TLS session only and is consumed before authentication or dispatch.
func (g *sqlGateway) peerServer(lifetime context.Context) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Server{
		Protocols: protocols, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		IdleTimeout: 3 * time.Second, MaxHeaderBytes: 16 << 10,
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, peerConnKey{}, new(peerOffer))
		},
		Handler: g.s.trackHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := g.peer
			w.Header().Set("Cache-Control", "no-store")
			if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 || !slices.Contains(r.TLS.VerifiedChains[0][0].DNSNames, p.name) {
				w.WriteHeader(403)
				return
			}
			if r.ProtoMajor != 1 || r.Method != "POST" || r.RequestURI != r.URL.Path ||
				len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" ||
				r.ContentLength <= 0 || len(r.TransferEncoding) != 0 || len(r.Header.Values("Content-Encoding")) != 0 {
				w.WriteHeader(400)
				return
			}
			select {
			case p.incoming <- struct{}{}:
				defer func() { <-p.incoming }()
			default:
				w.WriteHeader(503)
				return
			}
			offer, ok := r.Context().Value(peerConnKey{}).(*peerOffer)
			if !ok || lifetime.Err() != nil || !g.localReady() {
				w.WriteHeader(503)
				return
			}
			switch r.URL.Path {
			case peerProbePath:
				if offer.Ticket != "" || r.ContentLength > 1024 || len(r.Header.Values("Authorization")) != 0 {
					w.WriteHeader(400)
					return
				}
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Second))
				data, err := io.ReadAll(io.LimitReader(r.Body, 1025))
				var probe peerProbe
				if err != nil || !quotaDecode(data, &probe) || probe.Domain != p.domain || !quotaHex(probe.Nonce, 32) || (probe.Class != gateway.Batch && probe.Class != gateway.Interactive) {
					w.WriteHeader(409)
					return
				}
				if _, spare := g.pool.peerCapacity(probe.Class); !spare || !g.coordinator.ready(ctx) {
					w.WriteHeader(503)
					return
				}
				*offer = peerOffer{probe, quotaID()}
				raw, _ := json.Marshal(offer)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
			case peerQueryPath:
				w.Header().Set("Connection", "close")
				ticket := *offer
				*offer = peerOffer{}
				if ticket.Ticket == "" || len(r.Header.Values("X-Curral-Peer-Ticket")) != 1 ||
					r.Header.Get("X-Curral-Peer-Ticket") != ticket.Ticket || r.ContentLength > g.s.MaxBody {
					w.WriteHeader(403)
					return
				}
				g.receivePeer(w, r, ticket)
			default:
				w.WriteHeader(404)
			}
		}))}
}

func (g *sqlGateway) receivePeer(w http.ResponseWriter, r *http.Request, ticket peerOffer) {
	id, ip, identity := r.Header.Get("X-Curral-Peer-ID"), r.Header.Get("X-Curral-Peer-IP"), r.Header.Get("X-Curral-Peer-Identity")
	deadline, err := strconv.ParseInt(r.Header.Get("X-Curral-Peer-Deadline"), 10, 64)
	arrival, arrivalErr := strconv.ParseInt(r.Header.Get("X-Curral-Peer-Arrival"), 10, 64)
	addr, ipErr := netip.ParseAddr(ip)
	if err != nil || arrivalErr != nil || ipErr != nil || addr.Zone() != "" ||
		len(id) != 27 || !quotaHex("0"+id, 28) || !quotaHex(identity, 64) ||
		arrival <= 0 || arrival >= deadline || deadline <= time.Now().UnixMilli() ||
		len(r.Header.Values("Authorization")) != 1 || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+auth.APIKeyPrefix) ||
		len(r.Header.Values(callerContextHeader))+len(r.Header.Values(executionContextHeader)) != 0 {
		w.WriteHeader(400)
		return
	}
	now := time.Now()
	end := time.UnixMilli(deadline)
	if limit := now.Add(g.peer.timeout); end.After(limit) {
		end = limit
	}
	ctx, cancel := context.WithDeadline(r.Context(), end)
	defer cancel()
	ctx = context.WithValue(ctx, ctxKey{}, id)
	ctx = context.WithValue(ctx, gatewayArrivalKey{}, time.UnixMilli(min(arrival, now.UnixMilli())))
	ctx = context.WithValue(ctx, peerHopKey{}, peerHop{ticket.Probe.Class, identity})
	r = r.WithContext(ctx)
	r.RemoteAddr = net.JoinHostPort(ip, "0")
	r.Header = http.Header{"Authorization": {r.Header.Get("Authorization")}, "Content-Type": {"application/json"}}
	r.URL.Path, r.RequestURI = "/v1/query", "/v1/query"
	w.Header().Set("Trailer", "X-Curral-Complete")
	h := WithHTTPProgress(g.s.authed(g.dispatch("query")), DefaultHTTPProgressTimeout)
	h.ServeHTTP(&gatewayDeadlineWriter{w, end}, r)
	w.Header().Set("X-Curral-Complete", ticket.Ticket+"/"+id)
}

// One fresh transport per attempted spill. Only the very same authenticated
// socket that returned the offer may ever carry the bearer and query.
func (g *sqlGateway) probePeer(ctx context.Context, tr *http.Transport, class gateway.Class) (peerOffer, bool) {
	tr.TLSHandshakeTimeout = 2 * time.Second
	var dialed atomic.Bool
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("peer connection lost")
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, address)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	probe := peerProbe{g.peer.domain, class, quotaID()}
	raw, _ := json.Marshal(probe)
	req, err := http.NewRequestWithContext(ctx, "POST", g.peer.origin+peerProbePath, bytes.NewReader(raw))
	if err != nil {
		return peerOffer{}, false
	}
	req.GetBody = nil
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Content-Type", "application/json")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return peerOffer{}, false
	}
	defer resp.Body.Close()
	var offer peerOffer
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	ok := err == nil && ctx.Err() == nil && resp.StatusCode == 200 && !resp.Close &&
		resp.Header.Get("Content-Type") == "application/json" && len(resp.Header.Values("Content-Encoding")) == 0 && len(resp.Trailer) == 0 &&
		quotaDecode(data, &offer) && offer.Probe == probe && quotaHex(offer.Ticket, 32)
	return offer, ok
}

// false permits normal local admission only before any SQL POST is attempted.
func (g *sqlGateway) spill(w http.ResponseWriter, r *http.Request, class gateway.Class, principal clusterPrincipal, q queryRequest, ev *audit.Event) bool {
	if ready, spare := g.pool.peerCapacity(class); !ready || spare {
		return false
	}
	if g.metrics != nil {
		g.metrics.saturated.Inc()
	}
	select {
	case g.peer.outgoing <- struct{}{}:
		defer func() { <-g.peer.outgoing }()
	default:
		return false
	}
	body, err := gatewayMarshal(q)
	if err != nil || int64(len(body)) > g.s.MaxBody {
		return false
	}
	// Reuse the cluster TLS verification settings without sharing any sockets.
	tr := g.pool.transport.Clone()
	defer tr.CloseIdleConnections()
	offer, ok := g.probePeer(r.Context(), tr, class)
	if !ok || !g.localReady() || r.Context().Err() != nil {
		return false
	}
	if ready, spare := g.pool.peerCapacity(class); !ready || spare {
		return false
	}
	req, err := http.NewRequestWithContext(r.Context(), "POST", g.peer.origin+peerQueryPath, bytes.NewReader(body))
	if err != nil {
		return false
	}
	deadline, _ := r.Context().Deadline()
	arrived := r.Context().Value(gatewayArrivalKey{}).(time.Time)
	req.GetBody = nil
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	req.Header.Set("X-Curral-Peer-Ticket", offer.Ticket)
	req.Header.Set("X-Curral-Peer-ID", requestID(r))
	req.Header.Set("X-Curral-Peer-IP", g.s.clientIP(r))
	req.Header.Set("X-Curral-Peer-Identity", peerIdentity(principal))
	req.Header.Set("X-Curral-Peer-Deadline", strconv.FormatInt(deadline.UnixMilli(), 10))
	req.Header.Set("X-Curral-Peer-Arrival", strconv.FormatInt(arrived.UnixMilli(), 10))
	reservation, err := g.s.Audit.Reserve(0)
	if err != nil {
		writeError(w, 503, "audit unavailable")
		return true
	}
	defer recordUnfinished(reservation, ev)
	committed, done := false, false
	fail := func() (int, bool) {
		status := gatewayContextStatus(r.Context())
		if status == 0 {
			status = 503
		}
		ev.Error = "peer response incomplete"
		if !committed && status != 499 {
			writeError(w, status, "peer unavailable")
		}
		return status, committed
	}
	var status int
	var abort bool
	resp, err := tr.RoundTrip(req)
	if err != nil {
		status, abort = fail()
	} else {
		defer resp.Body.Close()
		status, abort = relayGatewayResponse(w, r.Context(), resp, true, ev, offer.Ticket+"/"+requestID(r), &done, &committed, fail)
	}
	ev.Status, ev.DecidedBy, ev.Decision = status, "peer", "allow"
	if status == 403 {
		ev.Decision = "deny"
	} else if status >= 400 {
		ev.Decision = "error"
	}
	ev.TimingMS = map[string]float64{"total": ms(time.Since(arrived))}
	reservation.Write(ev)
	g.metrics.observe(class, 0, time.Since(arrived), status)
	if abort {
		panic(http.ErrAbortHandler)
	}
	return true
}
