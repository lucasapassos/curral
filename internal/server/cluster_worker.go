package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/policy"
)

var errWorkerQuota = errors.New("unsupported worker concurrency limit")

type clusterWorker struct {
	server      *Server
	cfg         ClusterConfig
	ready       clusterReady
	predecessor string
	access      *accessConfig
	auth        *auth.Authenticator
	lifetime    context.Context
	slots       workerSlots
	unsafeQuota atomic.Bool
}

// WorkerHandler serves only the authenticated private protocol. The listener
// must verify client certificates against the cluster CA.
func (s *Server) WorkerHandler(ctx context.Context, cfg ClusterConfig) (http.Handler, error) {
	if cfg.Capacity <= 0 || cfg.QueryTimeout <= 0 || cfg.WorkerID == "" || cfg.GatewayName == "" || strings.Contains(cfg.GatewayName, "*") ||
		cfg.Users == nil || s.MaxBody <= 0 || s.MaxBody > (math.MaxInt64-65536)/6 || s.Engine == nil || s.Policy() == nil || s.Audit == nil || s.AuditSQL != AuditSQLHash || s.Docs != nil {
		return nil, errors.New("worker requires pinned configuration, engine, policy, hash audit and positive limits")
	}
	if _, err := hex.DecodeString(cfg.Revision); err != nil || len(cfg.Revision) != 64 || strings.ToLower(cfg.Revision) != cfg.Revision {
		return nil, errors.New("invalid worker revision")
	}
	if cfg.GatewayJournal != "" || len(cfg.PartitionJobs) != 0 || cfg.RoutingMode != "" || len(cfg.Workers) != 0 || cfg.ClientTLS != nil || s.MCPEnabled || s.MaxRows < 0 || len(s.Engine.CachedDatabases()) != 0 {
		return nil, errors.New("unsupported worker settings")
	}
	if err := gateway.ValidateResources(cfg.Admission.Pools, cfg.WorkerResources); err != nil {
		return nil, err
	}
	if cfg.Telemetry != nil && len(cfg.WorkerResources) == 0 {
		return nil, errors.New("worker telemetry requires --worker-resources")
	}
	pooled := len(cfg.Admission.Pools) > 0
	if class := cfg.Admission.Pools[cfg.WorkerID]; pooled && class != gateway.Interactive && class != gateway.Batch {
		return nil, errors.New("worker requires a configured pool")
	}
	if s.MaxConcurrencyPerUser < 0 || s.MaxConcurrencyPerActor < 0 || !pooled && (s.MaxConcurrencyPerUser != 0 || s.MaxConcurrencyPerActor != 0) {
		return nil, errors.New("worker does not support user or actor quotas")
	}
	for _, k := range cfg.Users.APIKeys {
		if k.MaxConcurrency < 0 || !pooled && k.MaxConcurrency != 0 {
			return nil, errors.New("worker does not support API key quotas")
		}
	}
	if r, ok := cfg.WorkerResources[cfg.WorkerID]; ok {
		threads, memory, temp := s.Engine.ResourceLimits()
		if threads != r.Threads || memory != strconv.Itoa(r.MemoryMiB)+"MiB" || temp != strconv.Itoa(r.TempMiB)+"MiB" {
			return nil, errors.New("worker engine limits disagree with the assigned resource profile")
		}
	}
	_, _, limit := s.Engine.Load()
	if limit < cfg.Capacity || len(s.Engine.Databases()) == 0 {
		return nil, errors.New("worker needs attached databases and sufficient engine capacity")
	}
	for _, d := range s.Engine.Databases() {
		if !d.ReadOnly || d.Type != "duckdb" {
			return nil, errors.New("worker requires read-only DuckDB attachments")
		}
	}
	var instance, predecessor string
	if cfg.WorkerFenceFile != "" {
		var err error
		instance, predecessor, err = workerFence(cfg.WorkerFenceFile, cfg.WorkerID, cfg.Revision)
		if err != nil {
			return nil, err
		}
	} else {
		var id [16]byte
		rand.Read(id[:])
		instance = hex.EncodeToString(id[:])
	}
	return &clusterWorker{
		predecessor: predecessor, server: s, cfg: cfg, lifetime: ctx, access: s.currentConfig(), auth: auth.New(cfg.Users, 0),
		ready: clusterReady{
			Version: clusterVersion, WorkerID: cfg.WorkerID, Revision: cfg.Revision,
			Capacity: cfg.Capacity, InstanceID: instance,
		},
	}, nil
}

func (h *clusterWorker) pooled() bool { return len(h.cfg.Admission.Pools) > 0 }

func (h *clusterWorker) healthy(ctx context.Context) bool {
	s := h.server
	return ctx.Err() == nil && h.lifetime.Err() == nil && !h.unsafeQuota.Load() &&
		(h.pooled() || s.MaxConcurrencyPerActor == 0 && s.MaxConcurrencyPerUser == 0) &&
		s.currentConfig() == h.access && s.Audit.Healthy() == nil && s.Engine.Ping(ctx) == nil
}

func workerReject(w http.ResponseWriter, status int) {
	w.Header().Set("X-Curral-Internal-Reject", "1")
	writeError(w, status, "invalid internal request")
}

func (h *clusterWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 ||
		!slices.Contains(r.TLS.VerifiedChains[0][0].DNSNames, h.cfg.GatewayName) {
		workerReject(w, http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			return
		case "/readyz":
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if !h.server.requests.begin() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			defer h.server.requests.end()
			if !h.healthy(ctx) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if h.cfg.Telemetry != nil {
				if sample, ok := h.cfg.Telemetry(); ok {
					setPressureHeader(w.Header(), sample)
				}
			}
			if h.predecessor != "" {
				w.Header().Set(predecessorHeader, h.predecessor)
			}
			writeJSON(w, http.StatusOK, h.ready)
			return
		}
	}
	stopping := r.URL.Path == "/internal/v1/cancel"
	deciding := h.pooled() && r.URL.Path == clusterQuotaPath
	if r.Method != http.MethodPost || !stopping && !deciding && r.URL.Path != "/internal/v1/execute" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Encoding") != "" || r.URL.RawQuery != "" {
		workerReject(w, http.StatusBadRequest)
		return
	}
	budget := h.cfg.QueryTimeout
	if stopping || deciding {
		budget = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	rc := http.NewResponseController(w)
	if b, ok := r.Body.(*progressBody); ok {
		b.rc = http.NewResponseController(&workerDeadline{ResponseWriter: w, ctx: ctx})
	}
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	limit := 6*h.server.MaxBody + 65536
	if deciding {
		limit = quotaDecisionLimit
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var call clusterCall
	var decision quotaDecision
	if deciding {
		if err != nil || !quotaDecode(data, &decision) {
			workerReject(w, http.StatusBadRequest)
			return
		}
		call.clusterTicket = decision.clusterTicket
	} else if err != nil || !workerEnvelope(data, &call, stopping) {
		workerReject(w, http.StatusBadRequest)
		return
	}
	t := call.clusterTicket
	if t.Version != clusterVersion || t.WorkerID != h.ready.WorkerID || t.InstanceID != h.ready.InstanceID || t.Revision != h.ready.Revision {
		workerReject(w, http.StatusConflict)
		return
	}
	if !validWorkerRequestID(t.RequestID) || t.DeadlineMS <= 0 || t.DeadlineMS > time.Now().Add(h.cfg.QueryTimeout).UnixMilli() {
		workerReject(w, http.StatusBadRequest)
		return
	}
	if deciding {
		if ctx.Err() != nil || !h.slots.decide(decision) {
			workerReject(w, http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if stopping {
		if !h.slots.stop(ctx, t) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, clusterCancelled{InstanceID: t.InstanceID, RequestID: t.RequestID})
		return
	}
	if !h.server.requests.begin() {
		w.Header().Set("Retry-After", "1")
		w.Header().Add("Trailer", "X-Curral-Complete")
		writeError(w, http.StatusServiceUnavailable, "worker draining")
		w.Header().Set("X-Curral-Complete", t.InstanceID+"/"+t.RequestID)
		return
	}
	defer h.server.requests.end()
	h.execute(ctx, w, call)
}

func validWorkerRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type workerExecution struct {
	ticket       clusterTicket
	writer       http.ResponseWriter
	worker       *clusterWorker
	query        queryRequest
	flightParams []any
	fragment     *fragmentArgs
	event        *audit.Event
	reservation  *audit.Reservation
}
type workerExecutionKey struct{}

func workerOf(ctx context.Context) *workerExecution {
	e, _ := ctx.Value(workerExecutionKey{}).(*workerExecution)
	return e
}

func (h *clusterWorker) execute(ctx context.Context, w http.ResponseWriter, c clusterCall) {
	p := h.principal(c.Principal)
	if p == nil {
		workerReject(w, http.StatusForbidden)
		return
	}
	e := &workerExecution{worker: h}
	// Construct a fresh request. No private HTTP headers, credentials, or URL
	// arguments participate in authentication, format selection or audit.
	r := &http.Request{Header: make(http.Header), URL: &url.URL{}, RemoteAddr: c.ClientIP}
	var handle handler
	var fragment fragmentArgs
	switch c.Op {
	case "prepare", "flight_query":
		var st clusterFlightStatement
		if !workerDecode(c.Args, &st) || strings.TrimSpace(st.SQL) == "" {
			workerReject(w, http.StatusBadRequest)
			return
		}
		params, err := (flightStatement{Params: st.Params}).args()
		if err != nil {
			workerReject(w, http.StatusBadRequest)
			return
		}
		e.query = queryRequest{SQL: st.SQL, Database: st.Database, Format: "arrow"}
		if c.Op == "prepare" {
			handle = h.server.workerDescribe
		} else {
			e.flightParams = params
			handle = h.server.query
		}
		c.Op = "query" // Both operations require the normal query pool and quota.
	case "partition":
		if h.cfg.Admission.Pools[h.cfg.WorkerID] != gateway.Batch || !workerDecode(c.Args, &fragment) ||
			!validWorkerRequestID(fragment.JobID) || fragment.JobID == c.RequestID {
			workerReject(w, http.StatusBadRequest)
			return
		}
		sql, err := fragment.Job.SQL(fragment.Index)
		if err != nil {
			workerReject(w, http.StatusBadRequest)
			return
		}
		// Regenerate the statement and apply exactly the ordinary query policy.
		e.fragment = &fragment
		c.Op = "query"
		e.query = queryRequest{SQL: sql, Database: fragment.Job.Database, Format: "ndjson", Params: []any{}}
		handle = h.server.query
	case "query":
		q, ok := workerQuery(c.Args)
		if !ok {
			workerReject(w, http.StatusBadRequest)
			return
		}
		e.query = q
		handle = h.server.query
	case "schema":
		var f clusterSchema
		if !workerDecode(c.Args, &f) {
			workerReject(w, http.StatusBadRequest)
			return
		}
		r.URL.RawQuery = url.Values{"database": {f.Database}, "schema": {f.Schema}, "table": {f.Table}}.Encode()
		handle = h.server.schema
	case "databases":
		handle = h.server.databases
	default:
		workerReject(w, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(c.DeadlineMS))
	defer cancel()
	release, status := h.slots.admit(ctx, c.clusterTicket, h.cfg.Capacity, cancel)
	if status == http.StatusConflict {
		workerReject(w, status)
		return
	}
	w.Header().Add("Trailer", "X-Curral-Complete")
	if release != nil {
		defer release()
		rc := http.NewResponseController(w)
		if out, ok := w.(*progressWriter); ok {
			bounded := *out
			bounded.rc = http.NewResponseController(&workerDeadline{ResponseWriter: out.ResponseWriter, ctx: ctx})
			w = &bounded
		}
		deadline, _ := ctx.Deadline()
		_ = rc.SetWriteDeadline(deadline)
		// A cancel RPC must interrupt a blocked socket write as well as DuckDB.
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { _ = rc.SetWriteDeadline(time.Now()); close(done) })
		defer func() {
			if !stop() {
				<-done
			}
		}()
		if !h.healthy(ctx) {
			status = http.StatusServiceUnavailable
		}
	}
	if status == http.StatusOK {
		var class gateway.Class
		if h.pooled() {
			var err error
			class, err = clusterRoute(ctx, h.access.policy, p, c.Op)
			if err != nil || class != h.cfg.Admission.Pools[h.cfg.WorkerID] {
				workerReject(w, http.StatusForbidden)
				return
			}
			e.ticket, e.writer = c.clusterTicket, w
		}
		ctx = context.WithValue(ctx, accessConfigKey{}, h.access)
		ctx = context.WithValue(ctx, ctxKey{}, c.RequestID)
		ctx = context.WithValue(ctx, workerExecutionKey{}, e)
		r = r.WithContext(ctx)
		e.event = h.server.event(h.server.httpCaller(r), c.Op, p)
		e.event.WorkerID, e.event.ClusterRevision = h.ready.WorkerID, h.ready.Revision
		e.event.WorkerInstance = h.ready.InstanceID
		e.event.WorkloadClass = string(class)
		deadline, _ := ctx.Deadline()
		reservation, err := h.server.Audit.Reserve(min(time.Second, time.Until(deadline)))
		if err != nil {
			status = http.StatusServiceUnavailable
		} else {
			e.reservation = reservation
			defer recordUnfinished(reservation, e.event)
			if fragment.JobID != "" {
				j := fragment.Job
				e.event.JobID, e.event.JobName, e.event.Partition = fragment.JobID, j.Name, fragment.Index+1
				h.server.setSQL(e.event, e.query.SQL)
				if !h.server.Engine.SnapshotTable(ctx, j.Database, j.Schema, j.Table) {
					e.event.Status, e.event.Decision, e.event.DecidedBy, e.event.Error = 403, "deny", "worker", "partition source unavailable"
					reservation.Write(e.event)
					writeError(w, 403, e.event.Error)
					w.Header().Set("X-Curral-Complete", c.InstanceID+"/"+c.RequestID)
					return
				}
			}
			handle(w, r, p)
			if reservation.Pending() {
				panic(http.ErrAbortHandler)
			}
		}
	}
	if status != http.StatusOK {
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "1")
		}
		writeError(w, status, http.StatusText(status))
	}
	w.Header().Set("X-Curral-Complete", c.InstanceID+"/"+c.RequestID)
}

// Workers reserve once for every accepted operation, including denials,
// dry runs and listings. Standalone retains its existing reservation timing.
func (s *Server) recordRequest(ctx context.Context, ev *audit.Event) {
	if e := workerOf(ctx); e != nil {
		e.reservation.Write(ev)
		return
	}
	s.Audit.Record(ev)
}

func (s *Server) requestReservation(ctx context.Context, ev *audit.Event, listing bool) (*audit.Reservation, error) {
	if e := workerOf(ctx); e != nil {
		return e.reservation, nil
	}
	if listing {
		return s.reserveListing(ev)
	}
	return s.Audit.Reserve(time.Second)
}

func (e *workerExecution) pooled() bool { return e != nil && e.worker.pooled() }

func (e *workerExecution) unsupported(l policy.Limits) bool {
	if e == nil || e.pooled() || l.MaxConcurrency == 0 && l.ConcurrencyGroup == "" {
		return false
	}
	e.worker.unsafeQuota.Store(true)
	return true
}

func (h *clusterWorker) readable(i engine.Inspection) bool {
	if i.StatementType != "SELECT" || !i.Resolved || len(i.Targets) != 0 || i.HiddenRemoteScans != 0 {
		return false
	}
	for _, f := range i.Functions {
		switch f {
		case "range", "generate_series", "unnest":
		default:
			return false
		}
	}
	for _, db := range i.Databases {
		if !h.attached(db) {
			return false
		}
	}
	for _, table := range i.Tables {
		n, err := engine.ParseTableName(table)
		if err != nil || n[1] == "information_schema" || n[1] == "pg_catalog" ||
			!h.attached(n[0]) {
			return false
		}
	}
	return true
}

func (h *clusterWorker) attached(database string) bool {
	catalog := engine.NewTableName(database, "", "")[0]
	return slices.ContainsFunc(h.server.Engine.Databases(), func(d engine.DatabaseInfo) bool {
		return engine.NewTableName(d.Name, "", "")[0] == catalog
	})
}

// WithHTTPProgress rearms the socket before each chunk. Clamp its rolling
// windows to the private RPC deadline, even after a separate cancel RPC.
type workerDeadline struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *workerDeadline) limit(t time.Time) time.Time {
	if w.ctx.Err() != nil {
		return time.Now()
	}
	if deadline, ok := w.ctx.Deadline(); ok && (t.IsZero() || t.After(deadline)) {
		return deadline
	}
	return t
}

func (w *workerDeadline) SetReadDeadline(t time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(w.limit(t))
}
func (w *workerDeadline) SetWriteDeadline(t time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.limit(t))
}
