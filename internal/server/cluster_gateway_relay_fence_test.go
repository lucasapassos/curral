package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/gateway"
)

type fenceStreamRecorder struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (w *fenceStreamRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.onFlush()
}

func TestFenceInterruptsBlockedWorkerTransport(t *testing.T) {
	for _, stage := range []string{"headers", "ndjson", "disconnect"} {
		t.Run(stage, func(t *testing.T) {
			stream := stage == "ndjson"
			rev, nonce := strings.Repeat("a", 64), strings.Repeat("b", 64)
			first := clusterReady{clusterVersion, rev, "one", fencedInstance("one", rev, nonce), 1}
			second := first
			second.InstanceID = strings.Repeat("c", 32)
			var phase, executes, releases atomic.Int32
			blocked, interrupted, cleanup := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(cleanup)
			signal := sync.OnceFunc(func() { close(blocked) })
			cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/readyz":
					switch phase.Load() {
					case 0:
						writeJSON(w, 200, first)
						return
					case 1:
						w.Header().Set(predecessorHeader, strings.Repeat("d", 64))
					case 2:
						w.Header().Set(predecessorHeader, nonce)
					}
					writeJSON(w, 200, second)
				case "/internal/v1/execute":
					if executes.Add(1) != 1 {
						t.Error("SQL replay")
						w.WriteHeader(500)
						return
					}
					_, _ = io.Copy(io.Discard, r.Body)
					if stream {
						w.Header().Set("Trailer", "X-Curral-Complete")
						w.Header().Set("Content-Type", "application/x-ndjson")
						_, _ = io.WriteString(w, "{}\n")
						w.(http.Flusher).Flush()
					} else {
						signal()
					}
					// Simulate an old TCP connection that never returns EOF.
					select {
					case <-r.Context().Done():
						close(interrupted)
					case <-cleanup:
					}
				case "/internal/v1/cancel":
					if stage != "disconnect" {
						t.Error("sent cancel after exit proof")
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					t.Error("unexpected request to successor", r.URL.Path)
					w.WriteHeader(400)
				}
			})
			cfg.Workers = nil
			cfg.WorkerInventory = func() (WorkerInventory, error) { return WorkerInventory{1, map[string]string{"one": origin}}, nil }
			p := poolTestRegister(t, cfg)
			node, slot, err := p.acquire(t.Context(), gateway.Batch, "reader", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			deadline, _ := ctx.Deadline()
			ticket := clusterTicket{first.Version, rev, "one", first.InstanceID, "blocked", deadline.UnixMilli()}
			rec := &fenceStreamRecorder{httptest.NewRecorder(), signal}
			ev := new(audit.Event)
			done := make(chan struct{})
			var code int
			var abort bool
			go func() {
				defer close(done)
				code, abort = p.relay(rec, ctx, node, slot.WithRelease(func() { releases.Add(1) }), ticket, []byte("{}"), stream, ev)
			}()
			wait := func(ch <-chan struct{}, message string) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(3 * time.Second):
					t.Fatal(message)
				}
			}
			wait(blocked, "worker did not block")
			if stream {
				if err := p.install(WorkerInventory{2, map[string]string{}}); err != nil {
					t.Fatal(err)
				}
			}
			phase.Store(1)
			if err := p.refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if node.fenced() || releases.Load() != 0 || p.scheduler.InFlight("one") != 1 {
				t.Fatal("pin change or invalid proof interrupted relay")
			}
			if stage == "disconnect" {
				cancel()
				wait(done, "caller cancellation did not interrupt worker")
				poolTestWait(t, func() bool {
					p.mu.Lock()
					defer p.mu.Unlock()
					return node.pending[ticket] != nil
				})
				if code != 499 || abort || rec.Body.Len() != 0 || releases.Load() != 0 || p.scheduler.InFlight("one") != 1 {
					t.Fatal("disconnect changed status or released unconfirmed reservation")
				}
			}
			phase.Store(2)
			if err := p.refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			wait(done, "relay waited for caller timeout")
			wait(interrupted, "worker connection was left open")
			if stage != "disconnect" && (ctx.Err() != nil || code != 503 || abort != stream || ev.Error != "worker response incomplete") {
				t.Fatalf("caller=%v code=%d abort=%v error=%q", ctx.Err(), code, abort, ev.Error)
			}
			if stream && (rec.Code != 200 || rec.Body.String() != "{}\n") || stage == "headers" && (rec.Code != 503 || !strings.Contains(rec.Body.String(), "worker unavailable")) {
				t.Fatalf("unexpected public response %d %q", rec.Code, rec.Body.String())
			}
			poolTestWait(t, func() bool { return p.recovered.Load() == 1 && p.scheduler.InFlight("one") == 0 })
			if executes.Load() != 1 || releases.Load() != 1 {
				t.Fatal("expected one dispatch and one recovery")
			}
		})
	}
}
