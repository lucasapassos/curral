package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Recovery records are written before forwarding any SQL. Only records
// inherited at startup require worker proof. For a live release the existing
// reservation callback already has that proof, even if the RPC fails.
type gatewayRecovery struct {
	journal   *gatewayJournal
	client    *quotaClient
	pool      *gatewayPool
	failed    atomic.Bool
	recovered atomic.Uint64
	mu        sync.Mutex
	pending   map[string]clusterTicket
	wake      chan struct{}
}

func newGatewayRecovery(j *gatewayJournal, client *quotaClient, pool *gatewayPool) *gatewayRecovery {
	return &gatewayRecovery{journal: j, client: client, pool: pool, pending: j.pending(), wake: make(chan struct{}, 1)}
}

func (r *gatewayRecovery) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

func (r *gatewayRecovery) ready() bool {
	return r == nil || (!r.failed.Load() && r.count() == 0)
}

// Never obtain a worker URL from disk. Only the trusted, live inventory
// can identify an origin. An absent worker leaves the charge outstanding.
func (p *gatewayPool) confirmPrevious(ctx context.Context, ticket clusterTicket) bool {
	p.mu.Lock()
	origin := p.desired.Workers[ticket.WorkerID]
	p.mu.Unlock()
	if origin == "" || ticket.Revision != p.revision || ticket.Version != clusterVersion {
		return false
	}
	ready, _, predecessor, ok := p.probe(ctx, origin)
	if !ok || ready.WorkerID != ticket.WorkerID || ready.Revision != ticket.Revision {
		return false
	}
	if ready.InstanceID == ticket.InstanceID {
		return p.confirm(ctx, &gatewayNode{origin: origin, pin: ready}, ticket)
	}
	proof := gatewayProbe{ready: ready, predecessor: predecessor}
	old := ready
	old.InstanceID = ticket.InstanceID
	return proof.provesExit(old)
}

func (r *gatewayRecovery) forget(id string) bool {
	if err := r.journal.remove(id); err != nil {
		r.failed.Store(true)
		return false
	}
	return true
}

// release is idempotent in the same epoch. Do not retry acquisition or
// execution. Serialize reconciliation and perform no I/O under pool locks.
func (r *gatewayRecovery) reconcile(ctx context.Context) {
	r.mu.Lock()
	batch := make(map[string]clusterTicket, len(r.pending))
	for id, t := range r.pending {
		batch[id] = t
	}
	r.mu.Unlock()
	for id, t := range batch {
		if ctx.Err() != nil || r.failed.Load() {
			return
		}
		if t != (clusterTicket{}) {
			attempt, cancel := context.WithTimeout(ctx, 7*time.Second)
			confirmed := r.pool.confirmPrevious(attempt, t)
			cancel()
			if !confirmed {
				continue
			}
			// A later restart must re-establish proof from the durable ticket.
			r.mu.Lock()
			r.pending[id] = clusterTicket{}
			r.mu.Unlock()
		}
		if _, err := r.client.rpc(ctx, quotaRPC{Op: "release", Lease: id}); err != nil || !r.forget(id) {
			continue
		}
		r.mu.Lock()
		delete(r.pending, id)
		r.recovered.Add(1)
		r.mu.Unlock()
	}
}

func (r *gatewayRecovery) retryRelease(id string) {
	r.mu.Lock()
	r.pending[id] = clusterTicket{}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *gatewayRecovery) run(ctx context.Context, s *Server) {
	defer func() {
		// Never surrender ownership to a new process while a handler or a
		// detached cancel can still dispatch or update this journal.
		<-s.DrainRequests()
		r.journal.close()
	}()
	for ctx.Err() == nil {
		r.reconcile(ctx)
		var retry <-chan time.Time
		if r.count() > 0 && !r.failed.Load() {
			retry = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-retry:
		}
	}
}
