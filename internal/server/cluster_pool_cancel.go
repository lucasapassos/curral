package server

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

// One record per unconfirmed slot. Neither expiration of the original
// deadline nor an instance change proves that the engine has stopped.
type pendingCancel struct {
	slot     gateway.Reservation
	retrying bool
}

func (p *gatewayPool) confirm(ctx context.Context, n *gatewayNode, t clusterTicket) bool {
	if t.InstanceID != n.pin.InstanceID || t.WorkerID != n.pin.WorkerID || t.Revision != n.pin.Revision || t.Version != n.pin.Version || !validWorkerRequestID(t.RequestID) {
		return false
	}
	data, _ := json.Marshal(t)
	var ack clusterCancelled
	return p.control(ctx, n.origin+"/internal/v1/cancel", data, &ack) != nil && ctx.Err() == nil &&
		ack.InstanceID == t.InstanceID && ack.RequestID == t.RequestID
}

func (p *gatewayPool) cancel(n *gatewayNode, t clusterTicket, slot gateway.Reservation) {
	// The first attempt survives public disconnect and shutdown. Account
	// for it under DrainRequests, or finish in the already tracked handler.
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	attempt := func() {
		defer stop()
		if p.confirm(ctx, n, t) {
			slot.Release()
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if n.pending == nil {
			n.pending = make(map[clusterTicket]*pendingCancel)
		}
		n.pending[t] = &pendingCancel{slot: slot}
		_ = p.publishLocked()
	}
	if !p.requests.begin() {
		attempt()
		return
	}
	go func() { defer p.requests.end(); attempt() }()
}

// Called only after an authenticated probe matches the entire original pin.
// Limit retries across the pool and never overlap attempts for one ticket.
func (p *gatewayPool) retryLocked(ctx context.Context, n *gatewayNode) {
	for ticket, record := range n.pending {
		if record.retrying {
			continue
		}
		select {
		case p.retrySlots <- struct{}{}:
		default:
			return
		}
		if !p.requests.begin() {
			<-p.retrySlots
			return
		}
		record.retrying = true
		go func() {
			defer p.requests.end()
			defer func() { <-p.retrySlots }()
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			confirmed := p.confirm(ctx, n, ticket)
			p.mu.Lock()
			if !confirmed || n.pending[ticket] != record {
				record.retrying = false
				p.mu.Unlock()
				return
			}
			// Keep the record marked retrying and the worker quarantined
			// while releasing. A remote quota release performs bounded I/O.
			p.mu.Unlock()
			record.slot.Release()
			p.mu.Lock()
			defer p.mu.Unlock()
			if n.pending[ticket] == record {
				delete(n.pending, ticket)
				if len(n.pending) == 0 {
					_ = p.publishLocked()
				}
			}
		}()
	}
}
