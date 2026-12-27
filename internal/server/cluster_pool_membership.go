package server

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
)

const (
	gatewayLease = 10 * time.Second
	// Never evict a tombstone to admit another instance. A coordinated
	// restart is required if this many distinct boots have been observed.
	gatewayPinLimit = 65536
)

// Validate and publish a complete desired set before probing additions.
// A stale, conflicting or unreadable file leaves the previous set intact.
func (p *gatewayPool) install(next WorkerInventory) error {
	if next.Generation == 0 || next.Workers == nil {
		return errors.New("missing worker generation or inventory")
	}
	if err := validateGatewayWorkers(next.Workers); err != nil {
		return err
	}
	if len(p.pools) != 0 {
		for id := range next.Workers {
			if _, ok := p.pools[id]; !ok {
				return errors.New("worker has no pool in this revision")
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if next.Generation <= p.desired.Generation {
		if next.Generation == p.desired.Generation && maps.Equal(next.Workers, p.desired.Workers) {
			return nil
		}
		return errors.New("stale or conflicting worker inventory")
	}
	next.Workers = maps.Clone(next.Workers)
	p.desired = next
	for id, n := range p.nodes {
		if n.origin != next.Workers[id] {
			n.lastOK = time.Time{}
		}
	}
	return p.publishLocked()
}

// Polls never overlap. All probe goroutines finish before the next inventory
// read, and no network operation holds the pool lock.
func (p *gatewayPool) poll(ctx context.Context) {
	defer p.transport.CloseIdleConnections()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	invalid := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !p.requests.begin() {
				return
			}
			if p.inventory != nil {
				next, err := p.inventory()
				if err == nil && ctx.Err() == nil {
					err = p.install(next)
				}
				if err != nil && !invalid {
					slog.Warn("gateway worker inventory reload failed, retaining last accepted generation")
				} else if err == nil && invalid {
					slog.Info("gateway worker inventory reload recovered")
				}
				invalid = err != nil
			}
			err := p.refresh(ctx)
			p.requests.end()
			if err != nil {
				return
			}
		}
	}
}

type gatewayProbe struct {
	pressure    *workerPressure
	ready       clusterReady
	predecessor string
	at          time.Time
}

func (p *gatewayPool) refresh(ctx context.Context) error {
	p.mu.Lock()
	desired := p.desired
	probes := make(map[string]*gatewayProbe)
	for _, origin := range desired.Workers {
		probes[origin] = new(gatewayProbe)
	}
	// Even a drained origin may still owe proof for a blocked relay or lost response.
	// Bound extra probes independently of churn in the desired set.
	extra := 32
	for _, n := range p.nodes {
		if extra > 0 && probes[n.origin] == nil && !n.fenced() && p.scheduler.InFlight(n.pin.WorkerID) > 0 {
			extra--
			probes[n.origin] = new(gatewayProbe)
		}
	}
	p.mu.Unlock()

	var wg sync.WaitGroup
	for origin, result := range probes {
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			if info, pressure, predecessor, ok := p.probe(ctx, origin); ok && info.Revision == p.revision {
				result.pressure, result.predecessor = pressure, predecessor
				result.ready, result.at = info, time.Now()
			}
		})
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.desired.Generation != desired.Generation {
		return nil
	}
	for id, n := range p.nodes {
		n.lastOK = time.Time{}
		result := probes[n.origin]
		// A successor may have moved to the new inventory origin. Remember
		// the proof even if an initial cancel or a retry is still in flight.
		for _, candidate := range []*gatewayProbe{result, probes[desired.Workers[id]]} {
			if candidate != nil && time.Since(candidate.at) < gatewayLease && candidate.provesExit(n.pin) && !p.seen[candidate.ready.InstanceID] {
				n.proveExit()
				p.seen[n.pin.InstanceID] = true
				break
			}
		}
		if n.fenced() {
			p.retryLocked(ctx, n)
		} else if result != nil && result.ready == n.pin && time.Since(result.at) < gatewayLease {
			if desired.Workers[id] == n.origin {
				n.lastOK, n.pressure = result.at, result.pressure
			}
			p.retryLocked(ctx, n)
		}
	}
	// Fence the old IDs in the scheduler before observing InFlight. This
	// includes reservations handed to waiters that have not resumed yet.
	if err := p.publishLocked(); err != nil {
		return err
	}
	for id, n := range p.nodes {
		if desired.Workers[id] != n.origin && len(n.pending) == 0 && p.scheduler.InFlight(id) == 0 {
			n.retired.Store(true)
			delete(p.nodes, id)
		}
	}
	for id, origin := range desired.Workers {
		result := probes[origin]
		pin := result.ready
		if pin.WorkerID != id || time.Since(result.at) >= gatewayLease {
			continue
		}
		old := p.nodes[id]
		if old != nil && (old.pin == pin && old.origin == origin || len(old.pending) != 0 || p.scheduler.InFlight(id) != 0) {
			continue
		}
		previous := p.lastPin[id]
		// Static registration pins the initial process. Dynamic mode can
		// replace it, but the first capacity for an ID is immutable even
		// across removal and re-addition in a later generation.
		if previous.Capacity != 0 && (p.inventory == nil || previous.Capacity != pin.Capacity) {
			continue
		}
		if rejected, known := p.seen[pin.InstanceID]; known {
			// A drain/re-add may restore the same process, but an older
			// instance, a changed capacity or a protocol reject stays out.
			if rejected || previous != pin {
				continue
			}
		} else if len(p.seen) >= gatewayPinLimit {
			continue
		}
		if old != nil {
			old.retired.Store(true)
		}
		p.lastPin[id] = pin
		p.seen[pin.InstanceID] = false
		// The proof signal must outlive the probe and any individual caller.
		exit, proveExit := context.WithCancel(context.Background())
		p.nodes[id] = &gatewayNode{origin: origin, pin: pin, lastOK: result.at, pressure: result.pressure, exit: exit, proveExit: proveExit}
	}
	return p.publishLocked()
}

func (n *gatewayNode) eligible(now time.Time) bool {
	return n != nil && !n.rejected && !n.fenced() && len(n.pending) == 0 && now.Before(n.lastOK.Add(gatewayLease))
}

func (p *gatewayPool) publishLocked() error {
	now := time.Now()
	p.expires = time.Time{}
	var workers []gateway.Worker
	var view pressureView
	for _, id := range slices.Sorted(maps.Keys(p.nodes)) {
		n := p.nodes[id]
		if n.eligible(now) {
			workers = append(workers, gateway.Worker{ID: id, Capacity: n.pin.Capacity, State: gateway.Ready})
			if n.pressure.fresh(now) {
				if view == nil {
					view = make(pressureView)
				}
				view[id] = n.pressure
			}
			until := n.lastOK.Add(gatewayLease)
			if p.expires.IsZero() || until.Before(p.expires) {
				p.expires = until
			}
		} else {
			// A later successful probe cannot revive an already queued hint.
			n.pressure = nil
			n.ineligible.Add(1)
		}
	}
	p.pressures.Store(&view)
	if err := p.scheduler.Update(workers); err != nil {
		// Never keep dispatching with a stale scheduler view.
		p.scheduler.Close()
		p.expires = time.Time{}
		return err
	}
	return nil
}

func (p *gatewayPool) quarantine(n *gatewayNode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n.rejected = true
	p.seen[n.pin.InstanceID] = true
	_ = p.publishLocked()
}

func (p *gatewayPool) ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.expires.IsZero() && !time.Now().Before(p.expires) {
		_ = p.publishLocked()
	}
	return !p.expires.IsZero()
}

func (p *gatewayPool) snapshot() gateway.Snapshot {
	p.ready()
	return p.scheduler.Snapshot()
}

func (p *gatewayPool) acquire(ctx context.Context, class gateway.Class, owner string, arrived time.Time) (*gatewayNode, gateway.Reservation, error) {
	p.ready()
	slot, err := p.scheduler.Acquire(ctx, class, owner, arrived)
	if err != nil {
		return nil, gateway.Reservation{}, err
	}
	// Recheck after a queue wait, including a lease expiring between polls.
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.nodes[slot.WorkerID]
	if !n.eligible(time.Now()) {
		_ = p.publishLocked()
		slot.Release()
		return nil, gateway.Reservation{}, gateway.ErrNoCapacity
	}
	return n, slot, nil
}
