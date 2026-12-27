// Package gateway handles admission to a pool of SQL workers.
package gateway

import (
	"errors"
	"fmt"
	"math/bits"
	"strings"
	"sync"
)

// ErrNoCapacity means no ready worker has a free slot.
var ErrNoCapacity = errors.New("gateway: no worker capacity")

type WorkerState uint8

const (
	Unavailable WorkerState = iota
	Ready
	Draining
)

// Worker describes a static pool member. State defaults to Unavailable.
type Worker struct {
	ID       string
	Capacity int
	State    WorkerState
}

type member struct {
	Worker
	inFlight int
	pool     Class // empty for shared workers
}

// Selector coordinates concurrent reservations for one pool.
// It must not be copied.
type Selector struct {
	mu      sync.Mutex
	workers []member
	byID    map[string]int
	next    int
}

// NewSelector snapshots workers in tie-breaking order. An empty pool has no capacity.
func NewSelector(workers []Worker) (*Selector, error) {
	s := &Selector{workers: make([]member, len(workers)), byID: make(map[string]int, len(workers))}
	for i, w := range workers {
		if w.ID == "" || strings.TrimSpace(w.ID) != w.ID {
			return nil, fmt.Errorf("gateway: invalid worker ID at index %d", i)
		}
		if _, ok := s.byID[w.ID]; ok {
			return nil, fmt.Errorf("gateway: duplicate worker ID %q", w.ID)
		}
		if w.Capacity <= 0 || w.State > Draining {
			return nil, fmt.Errorf("gateway: invalid capacity or state for worker %q", w.ID)
		}
		s.workers[i].Worker = w
		s.byID[w.ID] = i
	}
	return s, nil
}

// SetState affects future admissions only. Outstanding reservations survive
// draining, loss of readiness and recovery until explicitly released.
func (s *Selector) SetState(id string, state WorkerState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok := s.byID[id]
	if !ok || state > Draining {
		return fmt.Errorf("gateway: unknown worker or invalid state for %q", id)
	}
	s.workers[i].State = state
	return nil
}

// Reservation holds one slot from admission through completion of execution.
// Copies share the same release operation.
type Reservation struct {
	WorkerID string
	release  func()
}

// Release returns the slot once, even if called concurrently.
func (r Reservation) Release() {
	if r.release != nil {
		r.release()
	}
}

// WithRelease returns a reservation whose copies run fn once before returning
// the slot. Use the returned reservation for all subsequent releases.
func (r Reservation) WithRelease(fn func()) Reservation {
	if fn == nil {
		return r
	}
	return Reservation{WorkerID: r.WorkerID, release: sync.OnceFunc(func() {
		defer r.Release()
		fn()
	})}
}

// Reserve immediately claims a slot on a least-loaded ready worker or returns
// ErrNoCapacity. Equal loads are scanned starting after the last winner.
func (s *Selector) Reserve() (Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	best := s.pick("", s.next)
	if best < 0 {
		return Reservation{}, ErrNoCapacity
	}
	s.next = (best + 1) % len(s.workers)
	w := &s.workers[best]
	w.inFlight++
	return Reservation{WorkerID: w.ID, release: sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.inFlight--
	})}, nil
}

// pick scans only the requested pool. The caller owns its tie breaker and lock.
func (s *Selector) pick(pool Class, start int) int {
	best := -1
	for offset := range s.workers {
		i := (start + offset) % len(s.workers)
		w := &s.workers[i]
		if w.pool != pool || w.State != Ready || w.inFlight >= w.Capacity {
			continue
		}
		if best < 0 || lessLoaded(w, &s.workers[best]) {
			best = i
		}
	}
	return best
}

func lessLoaded(a, b *member) bool {
	// Compare fractions exactly, retaining both words of each cross product.
	ah, al := bits.Mul(uint(a.inFlight), uint(b.Capacity))
	bh, bl := bits.Mul(uint(b.inFlight), uint(a.Capacity))
	return ah < bh || (ah == bh && al < bl)
}
