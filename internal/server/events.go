package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
)

const (
	eventQueueSize    = 32
	eventWriteTimeout = 5 * time.Second
	maxLiveSQLBytes   = 4096
)

// Events holds the active queries and an optional bounded replay window.
type Events struct {
	mu          sync.Mutex
	running     map[*queryLifecycle]audit.Event
	ring        []streamEvent
	next, size  int
	subscribers map[eventOwner]map[*eventSubscriber]struct{}
	heartbeat   time.Duration
	done        chan struct{}
	closed      bool
	generation  uint64
}

// NewEvents tracks running queries. A positive buffer also enables SSE.
func NewEvents(buffer int, heartbeat time.Duration) *Events {
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}
	e := &Events{running: make(map[*queryLifecycle]audit.Event), heartbeat: heartbeat}
	if buffer > 0 {
		e.ring = make([]streamEvent, buffer)
		e.subscribers = make(map[eventOwner]map[*eventSubscriber]struct{})
		e.done = make(chan struct{})
	}
	return e
}

// Running returns a snapshot of queries that have started execution.
func (e *Events) Running() []audit.Event {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]audit.Event, 0, len(e.running))
	for _, ev := range e.running {
		out = append(out, ev)
	}
	return out
}

// Close ends event streams, including streams waiting for a heartbeat.
func (e *Events) Close() {
	if !e.streaming() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.closed = true
		close(e.done)
	}
}

func (e *Events) streaming() bool { return e != nil && len(e.ring) > 0 }

func (e *Events) invalidate() {
	if !e.streaming() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.generation++
	for _, subs := range e.subscribers {
		for sub := range subs {
			close(sub.done)
		}
	}
	clear(e.subscribers)
	clear(e.ring)
	e.next, e.size = 0, 0
}

func (e *Events) currentGeneration() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.generation
}

type eventOwner struct{ user, actor, method, issuer string }

func ownerOf(ev audit.Event) eventOwner {
	return eventOwner{ev.User, ev.Actor, ev.AuthMethod, ev.Issuer}
}

type streamEvent struct {
	id string
	audit.Event
}

type eventFilter struct {
	agent, runID, phase string
}

func (f eventFilter) match(ev audit.Event) bool {
	return (f.agent == "" || ev.Agent == f.agent) &&
		(f.runID == "" || ev.RunID == f.runID) &&
		(f.phase == "" || ev.Event == f.phase)
}

type eventSubscriber struct {
	events chan streamEvent
	done   chan struct{}
	filter eventFilter
}

func (e *Events) publishLocked(ev audit.Event) {
	if !e.streaming() || e.closed {
		return
	}
	// Opaque cursors do not reveal the volume of other identities' queries.
	msg := streamEvent{id: rand.Text(), Event: ev}
	e.ring[e.next] = msg
	e.next = (e.next + 1) % len(e.ring)
	if e.size < len(e.ring) {
		e.size++
	}
	subs := e.subscribers[ownerOf(ev)]
	for sub := range subs {
		if !sub.filter.match(ev) {
			continue
		}
		select {
		case sub.events <- msg:
		default:
			delete(subs, sub)
			close(sub.done)
		}
	}
}

// subscribe captures replay and registers for live events under the same lock.
func (e *Events) subscribe(owner eventOwner, filter eventFilter, cursor string, generation uint64) ([]streamEvent, *eventSubscriber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.generation != generation {
		return nil, nil
	}
	var replay []streamEvent
	if cursor != "" {
		first := (e.next - e.size + len(e.ring)) % len(e.ring)
		for i := range e.size {
			ev := e.ring[(first+i)%len(e.ring)]
			if ownerOf(ev.Event) != owner {
				continue
			}
			if ev.id == cursor {
				replay = replay[:0]
			} else if filter.match(ev.Event) {
				replay = append(replay, ev)
			}
		}
	}
	sub := &eventSubscriber{
		events: make(chan streamEvent, eventQueueSize),
		done:   make(chan struct{}),
		filter: filter,
	}
	if e.subscribers[owner] == nil {
		e.subscribers[owner] = make(map[*eventSubscriber]struct{})
	}
	e.subscribers[owner][sub] = struct{}{}
	return replay, sub
}

func (e *Events) unsubscribe(owner eventOwner, sub *eventSubscriber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	subs := e.subscribers[owner]
	delete(subs, sub)
	if len(subs) == 0 {
		delete(e.subscribers, owner)
	}
}

func (s *Server) eventsHandler() http.HandlerFunc {
	type generationKey struct{}
	authenticated := s.authed(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
		generation := r.Context().Value(generationKey{}).(uint64)
		s.streamEvents(w, r, p, generation)
	})
	return func(w http.ResponseWriter, r *http.Request) {
		generation := s.Events.currentGeneration()
		authenticated(w, r.WithContext(context.WithValue(r.Context(), generationKey{}, generation)))
	}
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, p *auth.Principal, generation uint64) {
	if p.Caller != nil {
		writeError(w, http.StatusForbidden, "event streams require an authenticated effective identity")
		return
	}
	ctx := r.Context()
	if !p.ExpiresAt.IsZero() {
		if !time.Now().Before(p.ExpiresAt) {
			writeError(w, http.StatusUnauthorized, "credential expired")
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, p.ExpiresAt)
		defer cancel()
	}
	params := r.URL.Query()
	if user := params.Get("user"); user != "" && user != p.Name {
		writeError(w, http.StatusForbidden, "event stream is limited to the effective user")
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		return
	}
	e := s.Events
	owner := eventOwner{p.Name, p.Actor, p.Method, p.Issuer}
	filter := eventFilter{agent: params.Get("agent"), runID: params.Get("run_id"), phase: params.Get("event")}
	replay, sub := e.subscribe(owner, filter, r.Header.Get("Last-Event-ID"), generation)
	if sub == nil {
		writeError(w, http.StatusServiceUnavailable, "event stream is closed")
		return
	}
	defer e.unsubscribe(owner, sub)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	write := func(frame string) bool {
		select {
		case <-e.done:
			return false
		case <-sub.done:
			return false
		case <-ctx.Done():
			return false
		default:
		}
		deadline := time.Now().Add(eventWriteTimeout)
		if expires, ok := ctx.Deadline(); ok && expires.Before(deadline) {
			deadline = expires
		}
		_ = rc.SetWriteDeadline(deadline)
		if _, err := fmt.Fprint(w, frame); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return true
	}
	send := func(ev streamEvent) bool {
		data, err := json.Marshal(ev.Event)
		return err == nil && write(fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", ev.id, ev.Event.Event, data))
	}
	if !write(": connected\n\n") {
		return
	}
	for _, ev := range replay {
		if !send(ev) {
			return
		}
	}
	ticker := time.NewTicker(e.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-e.done:
			return
		case <-sub.done:
			return
		case <-ctx.Done():
			return
		case ev := <-sub.events:
			if !send(ev) {
				return
			}
		case <-ticker.C:
			if !write(": heartbeat\n\n") {
				return
			}
		}
	}
}

type queryLifecycle struct {
	hub        *Events
	base       audit.Event
	started    bool
	stream     bool
	generation uint64
}

func (s *Server) queryLifecycle(ev *audit.Event, sql string, verifiedOwner bool) *queryLifecycle {
	l := &queryLifecycle{
		hub: s.Events,
		base: audit.Event{
			RequestID: ev.RequestID, User: ev.User, Issuer: ev.Issuer, Actor: ev.Actor, AuthMethod: ev.AuthMethod,
			Agent: ev.Agent, RunID: ev.RunID, ParentRunID: ev.ParentRunID, Version: ev.Version,
			PolicySHA256: ev.PolicySHA256, SQLSHA256: ev.SQLSHA256, ParamsCount: ev.ParamsCount,
			Database: ev.Database,
		},
	}
	l.stream = verifiedOwner && l.hub.streaming()
	if l.stream {
		l.generation = l.hub.currentGeneration()
	}
	if len(sql) <= maxLiveSQLBytes && s.AuditSQLMode() != AuditSQLHash {
		l.base.SQL, _ = engine.RedactSQL(sql)
	}
	l.phase("received")
	return l
}

func (l *queryLifecycle) phase(phase string) {
	if !l.stream {
		return
	}
	ev := l.base
	ev.Event, ev.TS = "query."+phase, time.Now().UTC()
	l.hub.mu.Lock()
	defer l.hub.mu.Unlock()
	l.publishLocked(ev)
}

func (l *queryLifecycle) publishLocked(ev audit.Event) {
	if l.stream && l.generation == l.hub.generation {
		l.hub.publishLocked(ev)
	}
}

func (l *queryLifecycle) start(i engine.Inspection) {
	l.started = true
	l.base.Database, l.base.StatementType = i.Database, i.StatementType
	ev := l.base
	ev.Event, ev.TS = "query.started", time.Now().UTC()
	ev.Decision, ev.DecidedBy = "allow", "policy"
	l.hub.mu.Lock()
	defer l.hub.mu.Unlock()
	l.hub.running[l] = ev
	l.publishLocked(ev)
}

func (l *queryLifecycle) finish(ctx context.Context, run queryRun, rows, bytes int64,
	timing engine.Timing, total time.Duration, decision, decidedBy string) {
	if !l.started && !l.stream {
		return
	}
	l.hub.mu.Lock()
	if l.started {
		delete(l.hub.running, l)
	}
	if !l.stream || l.hub.closed || l.generation != l.hub.generation {
		l.hub.mu.Unlock()
		return
	}
	defer l.hub.mu.Unlock()
	ev := l.base
	ev.Event, ev.TS = "query."+outcome(ctx, run, decision), time.Now().UTC()
	ev.Status, ev.Rows, ev.Bytes = run.status, rows, bytes
	ev.Decision, ev.DecidedBy = decision, decidedBy
	if run.insp.Database != "" {
		ev.Database = run.insp.Database
	}
	ev.StatementType = run.insp.StatementType
	ev.TimingMS = map[string]float64{
		"queue": ms(timing.Queue), "inspect": ms(timing.Inspect), "authorize": ms(timing.Authorize),
		"execute": ms(timing.Execute), "total": ms(total),
	}
	l.hub.publishLocked(ev)
}

func outcome(ctx context.Context, run queryRun, decision string) string {
	switch {
	case run.status == 0:
		return "failed"
	case run.err == nil, errors.Is(run.err, engine.ErrMaxRows):
		return "completed"
	case errors.Is(run.err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(run.err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return "cancelled"
	case decision == "deny", errors.Is(run.err, engine.ErrForbidden):
		return "denied"
	default:
		return "failed"
	}
}
