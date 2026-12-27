package gateway

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// Scheduler serializes membership changes, admissions and releases under one
// lock. Its private selector is accessed only while holding that lock.
type Scheduler struct {
	mu              sync.Mutex
	cfg             Admission
	closed          bool
	pool            *Selector
	lastWorker      map[Class]string // rotation cursor per pool, shared uses ""
	overrode        map[Class]bool
	poolCapacity    map[Class]int
	ready, capacity int
	// usage survives removal from pool until the last reservation is released.
	usage           map[string]*workerUsage
	active, healthy map[Class]int
	owners          map[string]int
	queues          map[Class]*classQueue
	classes         []Class // ordered by reservation priority during capacity loss
	reserved        map[Class]int
	totalReserved   int
	minimum         map[Class]int
	next            int // next turn for surplus capacity
}

type workerUsage struct {
	total    int
	capacity int
	active   map[Class]int
}

func NewScheduler(cfg Admission) (*Scheduler, error) {
	classes := []Class{Interactive, Batch}
	reserved := map[Class]int{Interactive: cfg.InteractiveSlots, Batch: cfg.BatchSlots}
	if cfg.WorkloadMode() {
		if cfg.InteractiveSlots != 0 || cfg.BatchSlots != 0 || len(cfg.Pools) != 0 {
			return nil, errors.New("gateway: workload classes cannot use legacy reservations or dedicated pools")
		}
		classes = []Class{Dashboard, ETL, Agent, Default}
		reserved = map[Class]int{Dashboard: cfg.DashboardSlots, ETL: cfg.ETLSlots, Agent: cfg.AgentSlots}
	}
	if cfg.MaxPerIdentity < 0 || cfg.QueuePerClass < 0 || cfg.QueuePerIdentity < 0 || cfg.QueueTimeout < 0 {
		return nil, errors.New("gateway: admission limits must be nonnegative")
	}
	total := 0
	active := make(map[Class]int)
	queues := make(map[Class]*classQueue)
	for _, c := range classes {
		if reserved[c] < 0 || reserved[c] > math.MaxInt-total {
			return nil, errors.New("gateway: slot reservations must be nonnegative and their sum must fit in an int")
		}
		total += reserved[c]
		active[c] = 0
		queues[c] = newClassQueue()
	}
	if (cfg.QueuePerClass == 0) != (cfg.QueuePerIdentity == 0) ||
		(cfg.QueuePerClass == 0) != (cfg.QueueTimeout == 0) || cfg.QueuePerIdentity > cfg.QueuePerClass {
		return nil, errors.New("gateway: queues require a timeout and both limits with identity limit <= class limit")
	}
	var capacity map[Class]int
	if len(cfg.Pools) > 0 {
		if cfg.InteractiveSlots != 0 || cfg.BatchSlots != 0 {
			return nil, errors.New("gateway: dedicated pools cannot use slot reservations")
		}
		seen := make(map[Class]bool)
		for id, c := range cfg.Pools {
			seen[c] = true
			if id == "" || strings.TrimSpace(id) != id || (c != Interactive && c != Batch) {
				return nil, fmt.Errorf("gateway: invalid pool binding for worker %q", id)
			}
		}
		if !seen[Interactive] || !seen[Batch] {
			return nil, errors.New("gateway: dedicated pools require both interactive and batch workers")
		}
		capacity = map[Class]int{Interactive: 0, Batch: 0}
	}
	cfg.Pools = maps.Clone(cfg.Pools)
	return &Scheduler{
		poolCapacity:  capacity,
		lastWorker:    make(map[Class]string),
		overrode:      make(map[Class]bool),
		cfg:           cfg,
		usage:         make(map[string]*workerUsage),
		owners:        make(map[string]int),
		active:        active,
		healthy:       make(map[Class]int),
		queues:        queues,
		classes:       classes,
		reserved:      reserved,
		totalReserved: total,
		minimum:       make(map[Class]int),
	}, nil
}

// Update atomically publishes a complete inventory. An ID with outstanding
// reservations must still denote the same instance, even after omission.
func (s *Scheduler) Update(workers []Worker) error {
	pool, err := NewSelector(workers)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrNoCapacity
	}
	var ready, capacity int
	healthy := make(map[Class]int)
	var capacities map[Class]int
	if s.poolCapacity != nil {
		capacities = map[Class]int{Interactive: 0, Batch: 0}
	}
	for i := range pool.workers {
		w := &pool.workers[i]
		if capacities != nil {
			w.pool = s.cfg.Pools[w.ID]
			if w.pool == "" {
				return fmt.Errorf("gateway: worker %q has no pool binding", w.ID)
			}
		}
		u := s.usage[w.ID]
		if u != nil {
			if u.capacity != w.Capacity {
				return fmt.Errorf("gateway: capacity changed with active reservations on %q", w.ID)
			}
			w.inFlight = u.total
		}
		if w.State != Ready {
			continue
		}
		if capacity > math.MaxInt-w.Capacity {
			return errors.New("gateway: ready capacity overflow")
		}
		ready++
		capacity += w.Capacity
		if capacities != nil {
			capacities[w.pool] += w.Capacity
		}
		if u != nil {
			for c, n := range u.active {
				healthy[c] += n
			}
		}
	}
	// Clip minima in priority order without evicting running work.
	remaining := capacity
	for _, c := range s.classes {
		s.minimum[c] = min(remaining, s.reserved[c])
		remaining -= s.minimum[c]
	}
	s.poolCapacity = capacities
	s.pool, s.ready, s.capacity, s.healthy = pool, ready, capacity, healthy
	s.dispatch()
	return nil
}

func (s *Scheduler) InFlight(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.usage[id]; u != nil {
		return u.total
	}
	return 0
}

func (s *Scheduler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := make(map[Class]int)
	for c, q := range s.queues {
		queued[c] = q.size
	}
	degraded := s.capacity < s.totalReserved
	if s.poolCapacity != nil {
		degraded = s.poolCapacity[Interactive] == 0 || s.poolCapacity[Batch] == 0
	}
	return Snapshot{
		PoolCapacity: maps.Clone(s.poolCapacity),
		ReadyWorkers: s.ready,
		Capacity:     s.capacity,
		Degraded:     degraded,
		Active:       maps.Clone(s.active),
		Queued:       queued,
	}
}

// Close rejects new arrivals and wakes all waiters. Existing reservations
// remain charged until released by their holders.
func (s *Scheduler) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.ready, s.capacity = 0, 0
	for c := range s.poolCapacity {
		s.poolCapacity[c] = 0
	}
	s.dispatch()
}

func (s *Scheduler) capacityFor(c Class) int {
	if s.poolCapacity != nil {
		return s.poolCapacity[c]
	}
	return s.capacity
}

func (s *Scheduler) available(c Class) bool {
	if s.poolCapacity != nil {
		return s.healthy[c] < s.poolCapacity[c]
	}
	// Protect every other minimum, including idle reservations. Subtract
	// incrementally so a large reservation plus active work cannot overflow.
	free := s.capacity - s.healthy[c]
	for _, other := range s.classes {
		if other != c {
			free -= max(s.healthy[other], s.minimum[other])
			if free <= 0 {
				return false
			}
		}
	}
	return free > 0
}

func (s *Scheduler) capped(owner string) bool {
	return s.cfg.MaxPerIdentity > 0 && s.owners[owner] >= s.cfg.MaxPerIdentity
}

// reserve requires a free physical slot and a class and owner eligible to use it.
func (s *Scheduler) reserve(ctx context.Context, c Class, owner string) Reservation {
	var pool Class
	if s.poolCapacity != nil {
		pool = c
	}
	start := 0
	if i, ok := s.pool.byID[s.lastWorker[pool]]; ok {
		start = i + 1
	}
	normal := s.pool.pick(pool, start)
	pref, _ := ctx.Value(preferenceKey{}).(*Preference)
	best := s.preferred(pool, normal, pref)
	w := &s.pool.workers[best]
	id := w.ID
	// Keep the skipped turn after affinity overrides. Resource routing
	// advances past the actual winner to rotate equally ranked workers.
	s.overrode[pool] = best != normal && pref.Resources == nil
	if !s.overrode[pool] {
		s.lastWorker[pool] = id
	}
	w.inFlight++
	if s.healthy[c] >= s.minimum[c] {
		s.next = (slices.Index(s.classes, c) + 1) % len(s.classes)
	}
	s.healthy[c]++
	s.active[c]++
	s.owners[owner]++
	u := s.usage[id]
	if u == nil {
		u = &workerUsage{capacity: w.Capacity, active: make(map[Class]int)}
		s.usage[id] = u
	}
	u.total++
	u.active[c]++
	return Reservation{WorkerID: id, release: sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if i, ok := s.pool.byID[id]; ok {
			current := &s.pool.workers[i]
			current.inFlight--
			if current.State == Ready {
				s.healthy[c]--
			}
		}
		u.total--
		u.active[c]--
		if u.total == 0 {
			delete(s.usage, id)
		}
		s.active[c]--
		s.owners[owner]--
		if s.owners[owner] == 0 {
			delete(s.owners, owner)
		}
		s.dispatch()
	})}
}

// Acquire admits immediately when possible. With queues enabled an owner at
// its active limit may wait, subject to its separate cross-class queue limit.
func (s *Scheduler) Acquire(ctx context.Context, c Class, owner string, arrived time.Time) (Reservation, error) {
	s.mu.Lock()
	slot, w, err := s.admit(ctx, c, owner, arrived)
	s.mu.Unlock()
	if w == nil {
		return slot, err
	}

	timer := time.NewTimer(time.Until(w.deadline))
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-w.done:
	}
	timer.Stop()

	s.mu.Lock()
	if w.elem != nil {
		s.queues[c].remove(owner, w, false)
		w.err = w.expired()
	}
	s.mu.Unlock()
	// A grant and cancellation can race. Release outside the scheduler lock.
	if err := ctx.Err(); err != nil {
		w.slot.Release()
		return Reservation{}, err
	}
	return w.slot, w.err
}

// admit runs under mu and returns exactly one of a slot, a waiter or an error.
func (s *Scheduler) admit(ctx context.Context, c Class, owner string, arrived time.Time) (Reservation, *waiter, error) {
	if err := ctx.Err(); err != nil {
		return Reservation{}, nil, err
	}
	q := s.queues[c]
	if s.closed || s.capacityFor(c) == 0 || q == nil {
		return Reservation{}, nil, ErrNoCapacity
	}
	var deadline time.Time
	if s.cfg.QueueTimeout > 0 {
		deadline = arrived.Add(s.cfg.QueueTimeout)
		if !time.Now().Before(deadline) {
			return Reservation{}, nil, ErrQueueTimeout
		}
	}
	// Every change that frees capacity dispatches queued work before unlocking.
	if !s.capped(owner) && s.available(c) {
		return s.reserve(ctx, c, owner), nil, nil
	}
	if s.cfg.QueueTimeout == 0 {
		if s.capped(owner) {
			return Reservation{}, nil, ErrIdentityLimit
		}
		return Reservation{}, nil, ErrNoCapacity
	}
	remaining := s.cfg.QueuePerIdentity
	for _, queue := range s.queues {
		remaining -= queue.count(owner)
		if remaining <= 0 {
			return Reservation{}, nil, ErrIdentityLimit
		}
	}
	if q.size >= s.cfg.QueuePerClass {
		return Reservation{}, nil, ErrNoCapacity
	}
	w := &waiter{ctx: ctx, deadline: deadline, done: make(chan struct{})}
	q.push(owner, w)
	return Reservation{}, w, nil
}

// Fill protected minima first, then rotate contested surplus. Dispatch
// synchronously so a new arrival cannot jump an eligible waiter.
func (s *Scheduler) dispatch() {
	for s.dispatchNext(true) || s.dispatchNext(false) {
	}
}

func (s *Scheduler) dispatchNext(protected bool) bool {
	for i := range s.classes {
		c := s.classes[(s.next+i)%len(s.classes)]
		if (s.healthy[c] < s.minimum[c]) == protected && s.dispatchOne(c) {
			return true
		}
	}
	return false
}

func (s *Scheduler) dispatchOne(c Class) bool {
	q := s.queues[c]
	if q.size == 0 || (s.capacityFor(c) > 0 && !s.available(c)) {
		return false
	}
	for e := q.order.Front(); e != nil; {
		owner := e.Value.(string)
		fifo := q.owners[owner].fifo
		e = e.Next()
		for fifo.Len() > 0 {
			w := fifo.Front().Value.(*waiter)
			err := w.expired()
			if err == nil && s.capacityFor(c) == 0 {
				err = ErrNoCapacity
			}
			if err == nil && s.capped(owner) {
				break
			}
			q.remove(owner, w, err == nil)
			w.err = err
			if err == nil {
				w.slot = s.reserve(w.ctx, c, owner)
			}
			close(w.done)
			if err == nil {
				return true
			}
		}
	}
	return false
}

// Each class rotates owners after a grant. Each owner has a FIFO with
// constant-time cancellation even when another owner is blocked by its cap.
type classQueue struct {
	size   int
	order  list.List
	owners map[string]*ownerQueue
}

type ownerQueue struct {
	turn *list.Element
	fifo *list.List
}

type waiter struct {
	ctx      context.Context
	deadline time.Time
	done     chan struct{}
	elem     *list.Element
	slot     Reservation
	err      error
}

func (w *waiter) expired() error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(w.deadline) {
		return ErrQueueTimeout
	}
	return nil
}

func newClassQueue() *classQueue { return &classQueue{owners: make(map[string]*ownerQueue)} }

func (q *classQueue) count(owner string) int {
	if o := q.owners[owner]; o != nil {
		return o.fifo.Len()
	}
	return 0
}

func (q *classQueue) push(owner string, w *waiter) {
	o := q.owners[owner]
	if o == nil {
		o = &ownerQueue{turn: q.order.PushBack(owner), fifo: list.New()}
		q.owners[owner] = o
	}
	w.elem = o.fifo.PushBack(w)
	q.size++
}

func (q *classQueue) remove(owner string, w *waiter, grant bool) {
	o := q.owners[owner]
	o.fifo.Remove(w.elem)
	w.elem = nil
	q.size--
	if o.fifo.Len() == 0 {
		q.order.Remove(o.turn)
		delete(q.owners, owner)
	} else if grant {
		q.order.MoveToBack(o.turn)
	}
}
