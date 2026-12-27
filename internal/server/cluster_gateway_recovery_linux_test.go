package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lucasapassos/curral/internal/policy"
)

// Real mTLS control calls, including an expired ticket. Neither the deadline,
// a different instance nor an ambiguous cancellation can release a charge.
func TestGatewayJournalReconcile(t *testing.T) {
	h, epoch := NewQuotaCoordinator("localhost")
	var loseReply atomic.Bool
	cfg, origin := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if loseReply.Load() {
			// Commit release but drop the coordinator's acknowledgement.
			h.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(503)
			return
		}
		h.ServeHTTP(w, r)
	})
	cfg.QuotaCoordinator, cfg.QuotaEpoch = origin, epoch
	client := quotaTestClient(t, cfg)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "journal")
	j := openTestJournal(t, dir, epoch, cfg.Revision)
	nonce := strings.Repeat("a", 64)
	ticket := journalTestTicket()
	ticket.WorkerID, ticket.Revision = "one", cfg.Revision
	ticket.InstanceID = fencedInstance("one", cfg.Revision, nonce)
	var mode atomic.Int32
	var cancels atomic.Int32
	worker, workerURL := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			m := mode.Load()
			if m == 0 {
				w.WriteHeader(503)
				return
			}
			pin := clusterReady{Version: clusterVersion, Revision: cfg.Revision, WorkerID: "one", InstanceID: ticket.InstanceID, Capacity: 1}
			if m == 1 || m == 4 {
				pin.InstanceID = strings.Repeat("d", 32)
				if m == 4 {
					w.Header().Set(predecessorHeader, nonce)
				}
			}
			writeJSON(w, 200, pin)
		case "/internal/v1/cancel":
			cancels.Add(1)
			var got clusterTicket
			if json.NewDecoder(r.Body).Decode(&got) != nil || got != ticket {
				t.Error("different ticket")
			}
			ack := clusterCancelled{InstanceID: ticket.InstanceID, RequestID: ticket.RequestID}
			if mode.Load() == 2 {
				ack.RequestID = "another"
			}
			writeJSON(w, 200, ack)
		default:
			t.Error("unexpected request or SQL replay")
			w.WriteHeader(500)
		}
	})
	tr, err := gatewayTransport(worker.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.CloseIdleConnections()
	pool := &gatewayPool{transport: tr, revision: cfg.Revision, desired: WorkerInventory{Workers: map[string]string{"one": workerURL}}}
	a := quotaAdmission{User: "example", Fallback: 1}
	r := newGatewayRecovery(j, client, pool)
	acquire := func() *remoteQuotaLease {
		l, err := client.acquireTracked(ctx, a, policy.Limits{}, r, ticket)
		if err != nil || j.pending()[l.id] != ticket {
			t.Fatal("missing durable binding", err)
		}
		return l
	}
	restart := func() {
		if err := j.close(); err != nil {
			t.Fatal(err)
		}
		j = openTestJournal(t, dir, epoch, cfg.Revision)
		r = newGatewayRecovery(j, client, pool)
		if r.ready() {
			t.Fatal("admitted before reconciliation")
		}
	}
	acquire()
	restart()
	for _, m := range []int32{0, 1, 2} {
		mode.Store(m)
		r.reconcile(ctx)
		if _, err := client.acquire(ctx, a, policy.Limits{}); !errors.Is(err, errConcurrency) || r.ready() || len(j.pending()) != 1 {
			t.Fatalf("released without proof in mode %d: %v", m, err)
		}
	}
	mode.Store(3)
	loseReply.Store(true)
	r.reconcile(ctx)
	if len(j.pending()) != 1 || r.ready() {
		t.Fatal("forgot ambiguous release")
	}
	loseReply.Store(false)
	r.reconcile(ctx)
	if !r.ready() || r.recovered.Load() != 1 || len(j.pending()) != 0 || cancels.Load() != 2 {
		t.Fatal("idempotent release failure")
	}
	acquire()
	restart()
	mode.Store(4)
	r.reconcile(ctx)
	if !r.ready() || r.recovered.Load() != 1 || cancels.Load() != 2 {
		t.Fatal("failed predecessor proof")
	}
	l := acquire()
	loseReply.Store(true)
	l.release()
	if len(j.pending()) != 1 || r.ready() {
		t.Fatal("failed live release was lost")
	}
	loseReply.Store(false)
	r.reconcile(ctx)
	if !r.ready() || len(j.pending()) != 0 || cancels.Load() != 2 {
		t.Fatal("failed live retry")
	}
	acquire().release()
	if len(j.pending()) != 0 {
		t.Fatal("normal release retained record")
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.acquireTracked(ctx, a, policy.Limits{}, r, ticket); !errors.Is(err, errQuotaUnavailable) || r.ready() {
		t.Fatal("journal error did not block admission")
	}
	plain, err := client.acquire(ctx, a, policy.Limits{})
	if err != nil {
		t.Fatal("pre-dispatch failure leaked quota", err)
	}
	plain.release()
}
