package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/partition"
	"github.com/lucasapassos/curral/internal/policy"
)

// Jobs are named by the operator. The only caller input is the exact name.
// Keep the original request budget across admission, all waves and reduction.
func (g *sqlGateway) partitionJob(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	s := g.s
	start := r.Context().Value(gatewayArrivalKey{}).(time.Time)
	var req struct {
		Job string `json:"job"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, min(s.MaxBody, 1024)))
	if err != nil || r.URL.RawQuery != "" || json.Unmarshal(body, &req, json.RejectUnknownMembers(true)) != nil || req.Job == "" {
		ev := s.newEvent(r, "job", p)
		ev.ClusterRevision, ev.JobID = g.revision, ev.RequestID
		ev.Status, ev.Decision, ev.DecidedBy, ev.Error = 400, "error", "request", "invalid job request"
		s.Audit.Record(ev)
		writeError(w, 400, ev.Error)
		return
	}
	r, p = s.refreshHTTPPrincipal(w, r, p, surfaceRead)
	if p == nil {
		return
	}
	ev := s.newEvent(r, "job", p)
	ev.ClusterRevision, ev.JobID = g.revision, ev.RequestID
	reservation, err := s.Audit.Reserve(0)
	if err != nil {
		writeError(w, 503, "audit unavailable")
		return
	}
	defer recordUnfinished(reservation, ev)
	finish := func(status int, msg string) {
		ev.Status, ev.Decision, ev.DecidedBy, ev.Error = status, "allow", "gateway", msg
		if status == 403 || status == 401 {
			ev.Decision = "deny"
		} else if status != 200 {
			ev.Decision = "error"
		}
		ev.TimingMS = map[string]float64{"total": ms(time.Since(start))}
		reservation.Write(ev)
		if status != 200 {
			if status == 429 {
				w.Header().Set("Retry-After", "1")
			}
			writeError(w, status, msg)
		}
	}
	if !g.localReady() || s.configFor(r.Context()) != g.config {
		finish(503, "gateway unavailable")
		return
	}
	class, err := clusterRoute(r.Context(), g.config.policy, p, "query")
	ev.WorkloadClass = string(class)
	if err != nil || class != gateway.Batch {
		finish(403, "batch authorization required")
		return
	}
	identity, err := g.gatewayIdentity(p)
	if err != nil {
		finish(403, "execution identity refused")
		return
	}
	job, ok := g.jobs[req.Job]
	if !ok {
		finish(404, "unknown job")
		return
	}
	ev.JobName, ev.Database, ev.Partitions = job.Name, job.Database, len(job.Cuts)+1
	select {
	case g.jobSlots <- struct{}{}:
		defer func() { <-g.jobSlots }()
	default:
		finish(429, "job capacity exhausted")
		return
	}

	// Resolve the timeout once, before scheduling. The worker must confirm
	// this decision against its actual inspection before starting execution.
	input := map[string]any{
		"user": p.Name, "roles": p.Roles, "sql": job.ReferenceSQL(), "statement_type": "SELECT",
		"database": job.Database, "tables": []string{job.Database + "." + job.Schema + "." + job.Table},
		"databases": []string{job.Database}, "targets": []string{}, "functions": []string{},
		"resolved": true, "hidden_remote_scans": 0,
	}
	queryPolicyIdentity(input, p)
	limits, err := g.config.policy.Limits(r.Context(), input)
	if err != nil {
		finish(503, "job policy unavailable")
		return
	}
	if limits.Timeout > 0 {
		ctx, cancel := context.WithDeadline(r.Context(), start.Add(limits.Timeout))
		defer cancel()
		r = r.WithContext(ctx)
	}
	// Parallelism is a ceiling. Avoid racing this job's own fragments
	// against a known capacity limit. Actual admission stays per fragment.
	admission, err := admissionLimits(r.Context(), g.config.policy, p, false)
	if err != nil {
		finish(503, "job policy unavailable")
		return
	}
	quota := quotaAdmissionFor(s, p)
	width := min(job.Parallelism, max(1, g.pool.snapshot().PoolCapacity[gateway.Batch]))
	for _, cap := range []int64{int64(g.jobIdentityLimit), quota.KeyLimit, quota.Fallback, admission.MaxConcurrency, limits.MaxConcurrency} {
		if cap > 0 && cap < int64(width) {
			width = int(cap)
		}
	}
	var policyProof string
	var pin sync.Once
	result, err := partition.Run(r.Context(), ev.JobID, g.revision, ev.Partitions, width,
		func(ctx context.Context, ticket partition.Ticket) (partition.Partial, error) {
			sql, err := job.SQL(ticket.Index)
			if err != nil {
				return partition.Partial{}, err
			}
			f := &jobFragment{
				ticket: ticket, identity: identity, header: make(http.Header), job: job, timeout: limits.Timeout,
				query: queryRequest{SQL: sql, Database: job.Database, Format: "ndjson", Params: []any{}},
			}
			part, err := g.executeFragment(ctx, r, p, f)
			if err != nil {
				return partition.Partial{}, err
			}
			proof := f.header.Get(partitionPolicyHeader)
			pin.Do(func() { policyProof = proof })
			if proof == "" || proof != policyProof {
				return partition.Partial{}, fragmentFailure(403)
			}
			return part, nil
		})
	if code := gatewayContextStatus(r.Context()); code != 0 {
		finish(code, "job cancelled or timed out")
		return
	}
	if err != nil || !g.localReady() {
		code := 503
		var status fragmentFailure
		if errors.As(err, &status) {
			code = int(status)
		}
		finish(code, "job failed")
		return
	}
	ev.Rows = 1
	finish(200, "")
	writeJSON(w, 200, struct {
		JobID      string `json:"job_id"`
		Partitions int    `json:"partitions"`
		partition.Result
	}{ev.JobID, ev.Partitions, result})
}

type fragmentFailure int

func (c fragmentFailure) Error() string { return http.StatusText(int(c)) }

const partitionPolicyHeader = "X-Curral-Partition-Policy"

// A policy may branch on the SQL text. Authorize the unsplit aggregate too,
// and reject any change to its effective limits, masks or row filters.
// Bind every worker to the same decision, even for a dynamic policy.
func (s *Server) authorizePartition(ctx context.Context, e *workerExecution, p *auth.Principal, input map[string]any, i engine.Inspection, limits policy.Limits, enforcement map[string]engine.Protection) bool {
	j := e.fragment.Job
	if len(i.Tables) != 1 || len(i.Functions) != 0 || !i.Resolved || i.Database != j.Database {
		return false
	}
	name, err := engine.ParseTableName(i.Tables[0])
	if err != nil || name != engine.NewTableName(j.Database, j.Schema, j.Table) {
		return false
	}
	reference := maps.Clone(input)
	reference["sql"] = j.ReferenceSQL()
	pol := s.policyFor(ctx)
	ok, err := pol.Allow(ctx, reference)
	if err != nil || !ok {
		return false
	}
	refLimits, err := pol.Limits(ctx, reference)
	if err != nil || refLimits != limits || limits.Timeout != e.fragment.Timeout ||
		limits.Timeout > 0 && e.ticket.DeadlineMS > time.Now().Add(limits.Timeout).UnixMilli() {
		return false
	}
	var ref map[string]engine.Protection
	_, err = s.protections(ctx, pol, reference, i, p, &ref)
	if err != nil || !reflect.DeepEqual(ref, enforcement) {
		return false
	}
	for _, pr := range enforcement {
		if !engine.SafePartitionProtection(pr) {
			return false
		}
	}
	// gatewayMarshal uses encoding/json's deterministic string map ordering.
	data, err := gatewayMarshal([]any{limits, enforcement})
	if err != nil {
		return false
	}
	digest := sha256.Sum256(data)
	e.writer.Header().Set(partitionPolicyHeader, hex.EncodeToString(digest[:]))
	return true
}

type fragmentArgs struct {
	Timeout time.Duration `json:"timeout_ns"`
	JobID   string        `json:"job_id"`
	Index   int           `json:"index"`
	Job     partition.Job `json:"job"`
}

// Only a single NDJSON record is expected. Never stream worker errors or
// intermediate values to the caller, even on a truncated 200 response.
type jobFragment struct {
	timeout  time.Duration
	job      partition.Job
	ticket   partition.Ticket
	identity clusterPrincipal
	query    queryRequest
	header   http.Header
	status   int
	body     bytes.Buffer
	complete bool
}

func (f *jobFragment) Header() http.Header  { return f.header }
func (f *jobFragment) WriteHeader(code int) { f.status = code }
func (f *jobFragment) Write(b []byte) (int, error) {
	if len(b) > 4096-f.body.Len() {
		return 0, io.ErrShortWrite
	}
	return f.body.Write(b)
}

func (g *sqlGateway) executeFragment(ctx context.Context, r *http.Request, p *auth.Principal, f *jobFragment) (part partition.Partial, err error) {
	// Worker calls run outside net/http's panic boundary.
	defer func() {
		if recover() != nil {
			part, err = partition.Partial{}, fragmentFailure(503)
		}
	}()
	ctx = context.WithValue(ctx, ctxKey{}, newRequestID())
	// A later wave starts a fresh queue wait, under the same job deadline.
	ctx = context.WithValue(ctx, gatewayArrivalKey{}, time.Now())
	g.dispatchRequest("query", f)(f, r.WithContext(ctx), p)
	return f.partial()
}

func (f *jobFragment) partial() (partition.Partial, error) {
	switch f.status {
	case 401, 403, 429, 504:
		return partition.Partial{}, fragmentFailure(f.status)
	}
	data := jsontext.Value(f.body.Bytes())
	var fields map[string]any
	var result partition.Result
	if !f.complete || f.status != 200 || f.header.Get("X-Curral-Row-Count") != "1" || f.header.Get("X-Curral-Error") != "" ||
		!data.IsValid() || !workerDecode(data, &fields) || !workerFields(fields, "rows_count values_count total fragment", "total") ||
		fields["fragment"] != strconv.Itoa(f.ticket.Index) || !workerDecode(data, &result) {
		return partition.Partial{}, fragmentFailure(503)
	}
	return partition.Partial{Ticket: f.ticket, Result: result}, nil
}
