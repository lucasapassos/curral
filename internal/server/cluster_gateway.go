package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/partition"
	"github.com/lucasapassos/curral/internal/policy"
)

type sqlGateway struct {
	s                *Server
	config           *accessConfig
	pool             *gatewayPool
	revision         string
	issuers          []string
	invalid          atomic.Bool
	interactive      map[string]bool
	workloads        map[string]gateway.Class
	metrics          *gatewayMetrics
	routing          *routingHistory
	queued           bool
	quotas           clusterQuotaLedger
	coordinator      *quotaClient
	peer             *gatewayPeer
	jobs             map[string]partition.Job
	jobSlots         chan struct{}
	jobIdentityLimit int
}

type gatewayArrivalKey struct{}

// GatewayHandler registers the initial pool before accepting traffic.
// ctx controls polling for the lifetime of the public listener.
func (s *Server) GatewayHandler(ctx context.Context, cfg ClusterConfig) (http.Handler, error) {
	return s.gatewayHandler(ctx, cfg, nil)
}

func (s *Server) gatewayHandler(ctx context.Context, cfg ClusterConfig, flight *flightGateway) (http.Handler, error) {
	config := s.currentConfig()
	if config.auth == nil || config.policy == nil || s.Audit == nil || s.AuditSQL != AuditSQLHash || s.MaxBody <= 0 || s.MaxBody > (math.MaxInt64-65536)/6 || cfg.QueryTimeout <= 0 {
		return nil, errors.New("gateway requires authentication, policy, hash audit and positive body and time limits")
	}
	if _, err := hex.DecodeString(cfg.Revision); err != nil || len(cfg.Revision) != 64 || strings.ToLower(cfg.Revision) != cfg.Revision {
		return nil, errors.New("invalid gateway revision")
	}
	if s.Docs != nil || cfg.WorkerFenceFile != "" || cfg.WorkerID != "" || cfg.GatewayName != "" || cfg.Capacity != 0 || cfg.Telemetry != nil {
		return nil, errors.New("unsupported gateway settings")
	}
	if err := gateway.ValidateResources(cfg.Admission.Pools, cfg.WorkerResources); err != nil {
		return nil, err
	}
	if capacityRouting(cfg.RoutingMode) && len(cfg.WorkerResources) == 0 {
		return nil, errors.New("capacity routing requires --worker-resources")
	}
	dedicated := len(cfg.Admission.Pools) != 0
	if len(cfg.PartitionJobs) != 0 && !dedicated {
		return nil, errors.New("partition jobs require dedicated pools")
	}
	if err := ValidateRoutingMode(cfg.RoutingMode, dedicated, cfg.RegisterGatewayMetrics != nil); err != nil {
		return nil, err
	}
	if !dedicated && cfg.QuotaCoordinator != "" {
		return nil, errors.New("quota coordination requires dedicated pools")
	}
	if dedicated && len(cfg.InteractivePrincipals) != 0 {
		return nil, errors.New("dedicated pools require policy routing only")
	}
	if s.MaxConcurrencyPerUser < 0 || s.MaxConcurrencyPerActor < 0 ||
		!dedicated && (s.MaxConcurrencyPerUser != 0 || s.MaxConcurrencyPerActor != 0) {
		return nil, errors.New("gateway user and actor limits require dedicated pools and nonnegative values")
	}
	if cfg.Users != nil {
		for _, k := range cfg.Users.APIKeys {
			if k.MaxConcurrency < 0 || !dedicated && k.MaxConcurrency != 0 {
				return nil, errors.New("gateway API key concurrency limits require dedicated pools and nonnegative values")
			}
		}
	}
	workloads, err := cfg.WorkloadPrincipals.Bindings(cfg.Admission, cfg.InteractivePrincipals)
	if err != nil {
		return nil, err
	}
	cfg.Admission.Workloads = workloads != nil
	interactive := make(map[string]bool)
	for _, key := range cfg.InteractivePrincipals {
		method, name, ok := strings.Cut(key, ":")
		if !ok || (method != auth.MethodAPIKey && method != auth.MethodBasic) || strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) || interactive[key] {
			return nil, errors.New("interactive identities require unique basic:NAME or api_key:NAME entries")
		}
		interactive[key] = true
	}
	if cfg.Admission.InteractiveSlots > 0 && len(interactive) == 0 {
		return nil, errors.New("reserved interactive slots require interactive principals")
	}
	coordinator, err := newQuotaClient(cfg)
	if err != nil {
		return nil, err
	}
	peer, err := newGatewayPeer(cfg)
	if err != nil {
		return nil, err
	}
	var journal *gatewayJournal
	if cfg.GatewayJournal != "" {
		if coordinator == nil {
			return nil, errors.New("gateway journal requires quota coordination")
		}
		journal, err = openGatewayJournal(cfg.GatewayJournal, cfg.QuotaEpoch, cfg.Revision)
		if err != nil {
			return nil, errors.New("cannot open gateway journal, verify exclusive storage, epoch and revision")
		}
	}
	pool, err := newGatewayPool(ctx, cfg, &s.requests)
	if err != nil {
		if journal != nil {
			journal.close()
		}
		return nil, err
	}
	if journal != nil {
		pool.recovery = newGatewayRecovery(journal, coordinator, pool)
		go pool.recovery.run(ctx, s)
	}
	g := &sqlGateway{peer: peer, coordinator: coordinator, s: s, config: config, pool: pool, revision: cfg.Revision, issuers: slices.Clone(cfg.Issuers),
		interactive: interactive, workloads: workloads, queued: cfg.Admission.QueuePerClass > 0}
	if cfg.RoutingMode != "" && cfg.RoutingMode != "off" {
		g.routing = newRoutingHistory(ctx, cfg.RoutingMode)
		if capacityRouting(cfg.RoutingMode) {
			g.routing.resources = maps.Clone(cfg.WorkerResources)
		}
	}
	if cfg.RegisterGatewayMetrics != nil {
		g.metrics = newGatewayMetrics(pool, g.routing)
		cfg.RegisterGatewayMetrics(g.metrics.handler)
	}
	if peer != nil {
		cfg.RegisterPeerServer(g.peerServer(ctx))
	}
	if flight != nil {
		flight.gateway = g
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ctx.Err() != nil || !g.localReady() || !pool.ready() || !g.coordinator.ready(r.Context()) {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	})
	api := http.NewServeMux()
	api.HandleFunc("GET /v1/capabilities", s.authedOn(surfaceIntro, g.capabilities))
	api.HandleFunc("POST /v1/query", s.authed(g.dispatch("query")))
	if len(cfg.PartitionJobs) != 0 {
		g.jobs = cfg.PartitionJobs
		g.jobIdentityLimit = cfg.Admission.MaxPerIdentity
		g.jobSlots = make(chan struct{}, 4)
		api.HandleFunc("POST /v1/jobs", s.authed(g.partitionJob))
	}
	api.HandleFunc("GET /v1/schema", s.authed(g.dispatch("schema")))
	api.HandleFunc("GET /v1/databases", s.authed(g.dispatch("databases")))
	publicAPI := withCompression(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if ctx.Err() != nil || !g.localReady() {
			writeError(w, 503, "gateway unavailable")
			return
		}
		api.ServeHTTP(w, r)
	}))
	mux.Handle("/v1/", publicAPI)
	if s.MCPEnabled {
		// Keep tool calls on this gateway's authenticated API. The internal
		// request inherits the outer deadline and admission arrival time.
		s.mcpRoute(api)
		mux.Handle("/mcp", publicAPI)
	}
	h := s.trackHTTP(withRequestID(s.browserRequests(mux)))
	standalone := WithHTTPProgress(h, DefaultHTTPProgressTimeout)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), gatewayArrivalKey{}, time.Now()), cfg.QueryTimeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		// publicHTTPServer has already installed the configured progress
		// guard. Clamp its socket controller directly, since nesting another
		// guard would let the outer one overwrite our absolute deadline.
		if out, ok := w.(*progressWriter); ok {
			out.rc = http.NewResponseController(&gatewayDeadlineWriter{out.ResponseWriter, deadline})
			if body, ok := r.Body.(*progressBody); ok {
				body.rc = out.rc
			}
			h.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		standalone.ServeHTTP(&gatewayDeadlineWriter{w, deadline}, r.WithContext(ctx))
	}), nil
}

// Clamp rolling progress deadlines to the request budget. Allow a fresh
// progress window for the small pre-commit timeout response itself.
type gatewayDeadlineWriter struct {
	http.ResponseWriter
	deadline time.Time
}

func (w *gatewayDeadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *gatewayDeadlineWriter) SetReadDeadline(t time.Time) error {
	if t.After(w.deadline) {
		t = w.deadline
	}
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(t)
}
func (w *gatewayDeadlineWriter) SetWriteDeadline(t time.Time) error {
	if t.After(w.deadline) && time.Now().Before(w.deadline) {
		t = w.deadline
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(t)
}

func (g *sqlGateway) localReady() bool {
	return !g.invalid.Load() && g.config == g.s.currentConfig() && g.s.Audit.Healthy() == nil && g.pool.recovery.ready()
}

func (g *sqlGateway) capabilities(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	ev := g.s.newEvent(r, "capabilities", p)
	ev.ClusterRevision, ev.Status, ev.Decision, ev.DecidedBy = g.revision, 200, "allow", "auth"
	g.s.Audit.Record(ev)
	formats := []string{"json", "csv", "ndjson"}
	if engine.ArrowAvailable {
		formats = append(formats, "arrow", "parquet")
	}
	result := map[string]any{"execution_context_version": 1, "version": g.s.Version,
		"delegation_required": p.Delegation, "subject": p.Name, "attributes": stringMap(p.Attributes),
		"formats": formats, "docs": g.s.docsCapability(p)}
	if len(p.AllowedRoles) > 0 {
		result["allowed_roles"] = p.AllowedRoles
	}
	writeJSON(w, 200, result)
}

// Keep context objects compact across both encoding passes. HTML escaping
// could otherwise expand a valid public context beyond the worker's limit.
func gatewayMarshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

func gatewayContext(c *auth.ExecutionContext) (json.RawMessage, error) {
	if c == nil {
		return nil, nil
	}
	raw, err := gatewayMarshal(c.Fields)
	if err != nil {
		return nil, err
	}
	// Refuse a context locally if normalization changed its wire validity.
	_, err = auth.DecodeExecutionContext(base64.RawURLEncoding.EncodeToString(raw))
	return raw, err
}

func (g *sqlGateway) gatewayIdentity(p *auth.Principal) (clusterPrincipal, error) {
	if strings.TrimSpace(p.Name) == "" || p.Method == auth.MethodJWT && (p.Issuer == "" || !slices.Contains(g.issuers, p.Issuer)) {
		return clusterPrincipal{}, auth.ErrExecutionIdentity
	}
	attrs := p.Attributes
	if attrs == nil {
		attrs = map[string]string{}
	}
	id, err := gatewayContext(p.Identity)
	if err != nil {
		return clusterPrincipal{}, err
	}
	caller, err := gatewayContext(p.Caller)
	if err != nil {
		return clusterPrincipal{}, err
	}
	return clusterPrincipal{Name: p.Name, Method: p.Method, Issuer: p.Issuer, Actor: p.Actor,
		Roles: nonNil(p.Roles), AllowedRoles: nonNil(p.AllowedRoles), RolesBeforeCeiling: p.RolesBeforeCeiling,
		Attributes: attrs, ActorMaxConcurrency: p.ActorMaxConcurrency, Identity: id, Caller: caller}, nil
}

func gatewayQuery(w http.ResponseWriter, r *http.Request, maxBody int64) (queryRequest, error) {
	var q queryRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	d.UseNumber()
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return q, errors.New("invalid request body")
	}
	if strings.TrimSpace(q.SQL) == "" {
		return q, errors.New("sql is required")
	}
	if q.MaxRows < 0 {
		return q, errors.New("max_rows must be >= 0")
	}
	if q.Params == nil {
		q.Params = []any{}
	}
	// Validate here but leave json.Number intact for worker conversion.
	if _, err := convertParams(q.Params); err != nil {
		return q, errors.New("invalid scalar parameters")
	}
	f, ok := pickFormat(q.Format, r)
	if !ok {
		return q, errors.New("unsupported format (csv, json, ndjson, arrow, parquet)")
	}
	q.Format = string(f)
	return q, nil
}

// Charge delegated subjects to the authenticated key. A caller cannot grant
// itself priority or bypass its cap by changing a delegated subject.
func (g *sqlGateway) admissionIdentity(p *auth.Principal) (gateway.Class, string) {
	owner := p
	if p.Actor != "" {
		owner = &auth.Principal{Method: auth.MethodAPIKey, Name: p.Actor}
	}
	if g.workloads != nil {
		class := g.workloads[owner.Method+":"+owner.Name]
		if class == "" {
			class = gateway.Default
		}
		return class, owner.IdentityKey()
	}
	class := gateway.Batch
	if (owner.Method == auth.MethodBasic || owner.Method == auth.MethodAPIKey) && g.interactive[owner.Method+":"+owner.Name] {
		class = gateway.Interactive
	}
	return class, owner.IdentityKey()
}

// Route only on authenticated principal data. In particular, the optional
// caller context of a shared key is audit metadata, not a routing credential.
// The worker repeats this decision before applying normal SQL permissions.
func clusterRoute(ctx context.Context, pol *policy.Policy, p *auth.Principal, op string) (gateway.Class, error) {
	input := map[string]any{
		"user": p.Name, "roles": nonNil(p.Roles), "attributes": stringMap(p.Attributes), "operation": op,
	}
	queryPolicyIdentity(input, p)
	delete(input, "caller")
	pool, err := pol.Pool(ctx, input)
	if err != nil || (gateway.Class(pool) != gateway.Interactive && gateway.Class(pool) != gateway.Batch) {
		return "", errors.New("no authorized worker pool")
	}
	return gateway.Class(pool), nil
}

func (g *sqlGateway) dispatch(op string) handler {
	return g.dispatchRequest(op, nil)
}

func (g *sqlGateway) dispatchRequest(op string, fragment *jobFragment) handler {
	return func(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
		s := g.s
		flight, _ := w.(*flightResponse)
		ev := s.newEvent(r, "dispatch", p)
		ev.ClusterRevision = g.revision
		reject := func(status int, msg string) {
			if code := gatewayContextStatus(r.Context()); code != 0 {
				status, msg = code, http.StatusText(code)
			}
			ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "error", "gateway", status, msg
			switch status {
			case http.StatusForbidden:
				ev.Decision = "deny"
			case http.StatusTooManyRequests:
				ev.DecidedBy = "concurrency"
			}
			s.Audit.Record(ev)
			writeError(w, status, msg)
		}
		var args any
		stream := false
		// Listings have no request-body arguments. Still bound and consume
		// any supplied body before spending a worker slot.
		if op != "query" && r.Body != nil && r.Body != http.NoBody {
			if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, s.MaxBody)); err != nil {
				reject(400, "invalid request body")
				return
			}
			r, p = s.refreshHTTPPrincipal(w, r, p, surfaceRead)
			if p == nil {
				return
			}
			ev = s.newEvent(r, "dispatch", p)
			ev.ClusterRevision = g.revision
		}
		switch op {
		case "query":
			var q queryRequest
			if flight != nil {
				q = flight.query
			} else if fragment != nil {
				ev.JobID, ev.Partition = fragment.ticket.JobID, fragment.ticket.Index+1
				q = fragment.query
				check := &gatewayAuthResponse{ResponseWriter: w}
				r, p = s.refreshHTTPPrincipal(check, r, p, surfaceRead)
				if p == nil {
					ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "deny", "auth", check.status, "authentication failed before partition"
					s.Audit.Record(ev)
					return
				}
			} else {
				var err error
				q, err = gatewayQuery(w, r, s.MaxBody)
				if err != nil {
					reject(400, err.Error())
					return
				}
				r, p = s.refreshHTTPPrincipal(w, r, p, surfaceRead)
				if p == nil {
					return
				}
				ev = s.newEvent(r, "dispatch", p)
				ev.ClusterRevision = g.revision
			}
			s.setSQL(ev, q.SQL)
			ev.Database, ev.ParamsCount = q.Database, len(q.Params)
			args, stream = q, !q.DryRun
		case "schema":
			f := r.URL.Query()
			args = clusterSchema{Database: f.Get("database"), Schema: f.Get("schema"), Table: f.Get("table")}
			ev.Database = f.Get("database")
		case "databases":
			args = struct{}{}
		}
		limits, err := admissionLimits(r.Context(), g.config.policy, p, op != "query")
		if err != nil {
			reject(500, "policy evaluation failed")
			return
		}
		dedicated := len(g.pool.pools) != 0
		if !dedicated && (limits.MaxConcurrency != 0 || limits.ConcurrencyGroup != "" || p.ActorMaxConcurrency != 0) {
			g.invalid.Store(true)
		}
		if !g.localReady() || s.configFor(r.Context()) != g.config {
			reject(503, "gateway unavailable")
			return
		}
		principal, err := g.gatewayIdentity(p)
		if err != nil {
			reject(403, "execution identity refused")
			return
		}
		wireOp := op
		if fragment != nil {
			wireOp = "partition"
			args = fragmentArgs{JobID: fragment.ticket.JobID, Index: fragment.ticket.Index, Job: fragment.job, Timeout: fragment.timeout}
		}
		wireArgs := args
		if flight != nil && op == "query" {
			wireOp, wireArgs = flight.operation()
		}
		raw, err := json.Marshal(wireArgs)
		if flight != nil && int64(len(raw)) > s.MaxBody {
			reject(400, "request exceeds gateway limit")
			return
		}
		if err != nil {
			reject(400, "invalid arguments")
			return
		}
		if gatewayContextStatus(r.Context()) != 0 {
			reject(504, "gateway timeout")
			return
		}
		deadline, _ := r.Context().Deadline()
		arrived := r.Context().Value(gatewayArrivalKey{}).(time.Time)
		class, owner := g.admissionIdentity(p)
		if dedicated {
			class, err = clusterRoute(r.Context(), g.config.policy, p, op)
			if err != nil {
				reject(403, "no authorized worker pool")
				return
			}
		}
		ev.WorkloadClass = string(class)
		admission := r.Context()
		var route *routingTrial
		if fragment != nil && (class != gateway.Batch || !reflect.DeepEqual(principal, fragment.identity) || fragment.ticket.Revision != g.revision) {
			reject(403, "partition authorization changed")
			return
		}
		hop, forwarded := r.Context().Value(peerHopKey{}).(peerHop)
		if flight == nil && g.peer != nil && fragment == nil && op == "query" {
			q := args.(queryRequest)
			eligible := peerEligible(r, principal, q)
			if forwarded {
				if !eligible || hop.class != class || hop.identity != peerIdentity(principal) {
					reject(403, "peer identity or class mismatch")
					return
				}
				// The probe did not reserve a slot. A competing request may
				// have taken it since. Let normal bounded admission handle
				// contention under the original queue deadline.
				if ready, _ := g.pool.peerCapacity(class); !ready {
					reject(503, "no worker capacity")
					return
				}
			} else if eligible && g.spill(w, r, class, principal, q, ev) {
				return
			}
		}
		if q, ok := args.(queryRequest); ok && fragment == nil && g.routing != nil && !q.DryRun {
			admission, route = g.routing.prepare(admission, g.pool, class, principal, q)
		}
		start := time.Now()
		node, slot, err := g.pool.acquire(admission, class, owner, arrived)
		wait := time.Since(start)
		ev.TimingMS = map[string]float64{"queue": ms(wait)}
		defer func() { g.metrics.observe(class, wait, time.Since(arrived), ev.Status) }()
		if err != nil {
			w.Header().Set("Retry-After", "1")
			switch {
			case errors.Is(err, gateway.ErrIdentityLimit):
				reject(429, "identity capacity exhausted")
			case errors.Is(err, gateway.ErrQueueTimeout):
				reject(503, "gateway queue timeout")
			default:
				reject(503, "no worker capacity")
			}
			return
		}
		if g.queued {
			// A token can expire while waiting. Require the same execution
			// identity and policy snapshot at dispatch as at admission.
			var refreshed *auth.Principal
			check := &gatewayAuthResponse{ResponseWriter: w}
			if flight != nil {
				refreshed, check.status = flight.refresh(r.Context())
				if refreshed == nil {
					writeError(w, check.status, "authentication failed after admission")
				}
			} else {
				r, refreshed = s.refreshHTTPPrincipal(check, r, p, surfaceRead)
			}
			if refreshed == nil {
				slot.Release()
				ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "deny", "auth", check.status, "authentication failed after admission"
				s.Audit.Record(ev)
				return
			}
			updated, identityErr := g.gatewayIdentity(refreshed)
			if identityErr != nil || !reflect.DeepEqual(principal, updated) {
				slot.Release()
				reject(403, "execution identity changed while queued")
				return
			}
		}
		if !g.localReady() || s.configFor(r.Context()) != g.config || gatewayContextStatus(r.Context()) != 0 {
			slot.Release()
			reject(503, "gateway unavailable")
			return
		}
		ticket := clusterTicket{Version: clusterVersion, Revision: g.revision, WorkerID: slot.WorkerID,
			InstanceID: node.pin.InstanceID, RequestID: requestID(r), DeadlineMS: deadline.UnixMilli()}
		if dedicated {
			if g.pool.pools[slot.WorkerID] != class {
				slot.Release()
				reject(503, "worker pool mismatch")
				return
			}
			// Take quota after a possible queue wait. Couple it to the slot
			// so an uncertain cancellation cannot free either reservation.
			var lease quotaReservation
			if g.coordinator != nil {
				lease, err = g.coordinator.acquireTracked(r.Context(), quotaAdmissionFor(s, p), limits, g.pool.recovery, ticket)
			} else if local, ok := g.quotas.acquire(s, p, limits); ok {
				lease = local
			} else {
				err = errConcurrency
			}
			if err != nil {
				slot.Release()
				w.Header().Set("Retry-After", "1")
				if errors.Is(err, errConcurrency) {
					reject(429, "concurrency limit reached")
				} else {
					reject(503, "quota unavailable")
				}
				return
			}
			slot = slot.WithRelease(lease.release)
			r = r.WithContext(withClusterQuota(r.Context(), lease))
		}
		ev.WorkerID, ev.WorkerInstance = slot.WorkerID, node.pin.InstanceID
		call := clusterCall{
			clusterTicket: ticket,
			ClientIP:      s.clientIP(r), Principal: principal, Op: wireOp, Args: raw,
		}
		data, err := gatewayMarshal(call)
		if err != nil || int64(len(data)) > 6*s.MaxBody+65536 {
			slot.Release()
			reject(400, "request exceeds worker limit")
			return
		}
		reservation, err := s.Audit.Reserve(0)
		if err != nil {
			slot.Release()
			reject(503, "audit unavailable")
			return
		}
		defer recordUnfinished(reservation, ev)
		out := &gatewayFirstWrite{ResponseWriter: w, arrived: arrived, class: class, metrics: g.metrics}
		var dispatched time.Time
		if route != nil {
			route.dispatched(g.pool, node)
			dispatched = time.Now()
		}
		if forwarded && g.metrics != nil {
			g.metrics.accepted.Inc()
		}
		status, abort := g.pool.relay(out, r.Context(), node, slot, call.clusterTicket, data, stream, ev)
		if flight != nil {
			if abort {
				flight.body.Reset() // Never surface an unverified worker error.
			} else if status == http.StatusOK && flight.result != nil && json.Unmarshal(flight.body.Bytes(), flight.result) != nil {
				status, ev.Error = http.StatusServiceUnavailable, "invalid worker metadata"
				flight.body.Reset()
			}
			flight.code = status
		}
		if route != nil && !abort && status == http.StatusOK && ev.Error == "" && r.Context().Err() == nil {
			route.completed(node, time.Since(dispatched), ev.Bytes)
		}
		ev.TimingMS["total"] = ms(time.Since(arrived))
		if out.first > 0 {
			ev.TimingMS["first_byte"] = ms(out.first)
		}
		ev.Status, ev.DecidedBy, ev.Decision = status, "gateway", "allow"
		if status == 403 {
			ev.Decision = "deny"
		} else if status >= 400 {
			ev.Decision = "error"
		}
		reservation.Write(ev)
		if fragment != nil {
			fragment.complete = !abort && status == 200 && ev.Error == ""
		} else if abort && flight == nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func gatewayContextStatus(ctx context.Context) int {
	if ctx.Err() == context.Canceled {
		return 499
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return 504
	}
	if ctx.Err() == context.DeadlineExceeded {
		return 504
	}
	return 0
}
