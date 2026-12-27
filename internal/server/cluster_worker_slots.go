package server

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const workerCancelLimit = 4096

type workerSlot struct {
	quota    *quotaWait
	deadline int64
	cancel   context.CancelFunc
	done     chan struct{}
}

// Each instance has one admission lock. A cancelled dispatch can still be
// arriving on another connection, even after the cancel response has left.
type workerSlots struct {
	mu        sync.Mutex
	active    map[string]*workerSlot
	cancelled map[string]int64
}

func (s *workerSlots) admit(ctx context.Context, t clusterTicket, capacity int, cancel context.CancelFunc) (func(), int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	if now >= t.DeadlineMS || ctx.Err() != nil {
		return nil, http.StatusGatewayTimeout
	}
	if s.active[t.RequestID] != nil || s.cancelled[t.RequestID] > now {
		return nil, http.StatusConflict
	}
	if len(s.active) >= capacity {
		return nil, http.StatusServiceUnavailable
	}
	slot := &workerSlot{deadline: t.DeadlineMS, cancel: cancel, done: make(chan struct{})}
	if s.active == nil {
		s.active = make(map[string]*workerSlot)
	}
	s.active[t.RequestID] = slot
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, t.RequestID)
		close(slot.done)
	}, http.StatusOK
}

func (s *workerSlots) stop(ctx context.Context, t clusterTicket) bool {
	s.mu.Lock()
	slot := s.active[t.RequestID]
	if slot != nil {
		s.mu.Unlock()
		if slot.deadline != t.DeadlineMS {
			return false
		}
		slot.cancel()
		select {
		case <-ctx.Done():
			return false
		case <-slot.done:
			return true
		}
	}
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	if deadline := s.cancelled[t.RequestID]; deadline > now {
		return deadline == t.DeadlineMS
	}
	if t.DeadlineMS <= now {
		return true
	}
	if len(s.cancelled) >= workerCancelLimit {
		for id, d := range s.cancelled {
			if d <= now {
				delete(s.cancelled, id)
			}
		}
		if len(s.cancelled) >= workerCancelLimit {
			return false
		}
	}
	if s.cancelled == nil {
		s.cancelled = make(map[string]int64)
	}
	s.cancelled[t.RequestID] = t.DeadlineMS
	return true
}
