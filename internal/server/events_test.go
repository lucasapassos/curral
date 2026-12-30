package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/engine"
)

func TestEventStreamLifecycleAndReplay(t *testing.T) {
	var hub *Events
	ts, _ := newServerWithAudit(t, "", func(s *Server) {
		hub = NewEvents(32, 20*time.Millisecond)
		s.Events = hub
		s.AuditSQL = AuditSQLFull
	})
	defer hub.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect := func(user, query, cursor string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/events"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Last-Event-ID", cursor)
		if user != "" {
			req.SetBasicAuth(user, user+"-pw")
		}
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	if res := connect("", "", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated stream status = %d", res.StatusCode)
	}
	if res := connect("analyst", "?user=admin", ""); res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-user stream status = %d", res.StatusCode)
	}

	res := connect("analyst", "?user=analyst", "")
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream status = %d, headers = %v", res.StatusCode, res.Header)
	}
	scanner := bufio.NewScanner(res.Body)
	for scanner.Scan() && scanner.Text() != ": heartbeat" {
	}
	if scanner.Text() != ": heartbeat" {
		t.Fatalf("heartbeat missing: %v", scanner.Err())
	}
	if got := do(t, ts, "admin", `{"sql":"SELECT 1"}`); got.status != http.StatusOK {
		t.Fatalf("admin query: %+v", got)
	}
	query := do(t, ts, "analyst", `{"sql":"SELECT 'secret' /* private */"}`)
	if query.status != http.StatusOK {
		t.Fatalf("analyst query: %+v", query)
	}
	cursor := ""
	for _, phase := range []string{"query.received", "query.started", "query.completed"} {
		id, ev := readStreamEvent(t, scanner)
		if ev.Event != phase || ev.RequestID != query.header.Get("X-Request-Id") ||
			ev.User != "analyst" || ev.SQL != "SELECT ?" || ev.Error != "" {
			t.Fatalf("expected phase %q with redacted SQL, got %+v", phase, ev)
		}
		if phase == "query.started" {
			cursor = id
		}
	}
	res.Body.Close()
	if len(hub.Running()) != 0 {
		t.Fatalf("completed queries remain in registry: %+v", hub.Running())
	}

	denied := do(t, ts, "analyst", `{"sql":"SELECT * FROM salaries"}`)
	if denied.status != http.StatusForbidden {
		t.Fatalf("denied query: %+v", denied)
	}
	res = connect("analyst", "", cursor)
	scanner = bufio.NewScanner(res.Body)
	for _, phase := range []string{"query.completed", "query.received", "query.denied"} {
		_, ev := readStreamEvent(t, scanner)
		if ev.Event != phase || ev.Error != "" {
			t.Fatalf("replay expected %q, got %+v", phase, ev)
		}
	}
}

func readStreamEvent(t *testing.T, scanner *bufio.Scanner) (string, audit.Event) {
	t.Helper()
	var id, name string
	for scanner.Scan() {
		line := scanner.Text()
		if value, ok := strings.CutPrefix(line, "id: "); ok {
			id = value
		}
		if value, ok := strings.CutPrefix(line, "event: "); ok {
			name = value
		}
		if value, ok := strings.CutPrefix(line, "data: "); ok {
			var ev audit.Event
			if err := json.Unmarshal([]byte(value), &ev); err != nil {
				t.Fatal(err)
			}
			if id == "" || ev.Event != name {
				t.Fatalf("invalid event envelope: id=%q event=%q data=%+v", id, name, ev)
			}
			return id, ev
		}
	}
	t.Fatalf("stream ended: %v", scanner.Err())
	return "", audit.Event{}
}

func TestEventFiltersReplayAndSlowSubscriber(t *testing.T) {
	hub := NewEvents(2, time.Second)
	defer hub.Close()
	owner := eventOwner{user: "alice", actor: "portal"}
	filter := eventFilter{agent: "cli", runID: "run-1", phase: "query.completed"}
	ev := audit.Event{User: owner.user, Actor: owner.actor, Agent: filter.agent, RunID: filter.runID, Event: filter.phase}
	publish := func(ev audit.Event) {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		hub.publishLocked(ev)
	}
	_, sub := hub.subscribe(owner, filter, "", hub.currentGeneration())
	defer hub.unsubscribe(owner, sub)
	otherIssuer := ev
	otherIssuer.Issuer = "another-issuer"
	otherActor := ev
	otherActor.Actor = "other"
	otherAgent := ev
	otherAgent.Agent = "other"
	otherRun := ev
	otherRun.RunID = "other"
	otherPhase := ev
	otherPhase.Event = "query.started"
	for _, different := range []audit.Event{otherIssuer, otherActor, otherAgent, otherRun, otherPhase} {
		publish(different)
	}
	publish(ev)
	if len(sub.events) != 1 {
		t.Fatalf("filtered live event count = %d", len(sub.events))
	}
	saved := <-sub.events
	for range eventQueueSize + 1 {
		publish(ev)
	}
	select {
	case <-sub.done:
	default:
		t.Fatal("slow subscriber is still active")
	}
	replay, next := hub.subscribe(owner, filter, saved.id, hub.currentGeneration())
	defer hub.unsubscribe(owner, next)
	if len(replay) != 2 || replay[0].id == saved.id || replay[0].id == replay[1].id {
		t.Fatalf("expired cursor replay = %+v", replay)
	}
	oldGeneration := hub.currentGeneration()
	hub.invalidate()
	select {
	case <-next.done:
	default:
		t.Fatal("reload did not disconnect the subscriber")
	}
	if _, stale := hub.subscribe(owner, filter, "", oldGeneration); stale != nil {
		t.Fatal("a stream authenticated before reload was accepted")
	}
	replay, fresh := hub.subscribe(owner, filter, saved.id, hub.currentGeneration())
	defer hub.unsubscribe(owner, fresh)
	if len(replay) != 0 {
		t.Fatalf("reload retained events from its prior generation: %+v", replay)
	}
}

func TestRegistryWithoutEventStreaming(t *testing.T) {
	s := Server{Events: NewEvents(0, 0), AuditSQL: AuditSQLHash}
	trace := s.queryLifecycle(&audit.Event{User: "analyst", RequestID: "request"}, "SELECT 'secret'", true)
	if s.Events.streaming() || len(s.Events.Running()) != 0 {
		t.Fatal("query registered before execution")
	}
	trace.start(engine.Inspection{StatementType: "SELECT", Database: "sales"})
	running := s.Events.Running()
	if len(running) != 1 || running[0].RequestID != "request" || running[0].SQL != "" || running[0].StatementType != "SELECT" {
		t.Fatalf("unexpected running snapshot: %+v", running)
	}
	trace.finish(context.Background(), queryRun{status: http.StatusOK}, 0, 0, engine.Timing{}, time.Second, "allow", "policy")
	if len(s.Events.Running()) != 0 {
		t.Fatal("finished query is still active")
	}
}
