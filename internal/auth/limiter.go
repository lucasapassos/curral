package auth

import (
	"container/list"
	"crypto/sha256"
	"sync"
	"time"
)

// LimiterConfig sets when repeated authentication failures block a key.
type LimiterConfig struct {
	MaxFailures int           // failures within Window that trigger a block; 0 disables
	Window      time.Duration // how far back failures count
	Lockout     time.Duration // how long a block lasts
	MaxKeys     int           // bound on tracked keys; oldest unblocked keys are dropped
}

type failures struct {
	key     [sha256.Size]byte
	entry   *list.Element
	count   int
	pending int
	changed chan struct{} // closed when a pending attempt settles
	start   time.Time     // window start
	blocked time.Time     // blocked until
}

// Limiter counts authentication failures per key (a client IP, a user name)
// and blocks keys that fail too often. Checking happens before credentials
// are verified, so blocked attempts cost no bcrypt time.
type Limiter struct {
	cfg       LimiterConfig
	mu        sync.Mutex
	keys      map[[sha256.Size]byte]*failures
	unblocked list.List // least recently seen first
	locked    list.List // earliest block deadline first
	now       func() time.Time
}

func NewLimiter(cfg LimiterConfig) *Limiter {
	if cfg.MaxKeys <= 0 {
		cfg.MaxKeys = 100_000
	}
	return &Limiter{cfg: cfg, keys: make(map[[sha256.Size]byte]*failures), now: time.Now}
}

// Blocked reports whether key is locked out and for how much longer.
func (l *Limiter) Blocked(key string) (time.Duration, bool) {
	if l == nil || l.cfg.MaxFailures <= 0 || key == "" {
		return 0, false
	}
	digest := sha256.Sum256([]byte(key))
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.keys[digest]
	if !ok {
		return 0, false
	}
	if left := f.blocked.Sub(l.now()); left > 0 {
		return left, true
	}
	return 0, false
}

// Reserve budgets one potential failure before credentials are verified.
// A non-nil wait channel signals that pending attempts occupy the remaining
// budget. A positive retry duration means the caller should be refused.
func (l *Limiter) Reserve(key string) (attempt *Attempt, wait <-chan struct{}, retry time.Duration) {
	if l == nil || l.cfg.MaxFailures <= 0 || key == "" {
		return nil, nil, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	f := l.trackLocked(key, now)
	if f == nil {
		return nil, nil, time.Second
	}
	if left := f.blocked.Sub(now); left > 0 {
		return nil, nil, left
	}
	l.resetWindow(f, now)
	if f.count+f.pending >= l.cfg.MaxFailures {
		if f.changed == nil {
			f.changed = make(chan struct{})
		}
		return nil, f.changed, 0
	}
	if f.pending == 0 {
		l.unblocked.Remove(f.entry)
		f.entry = nil
	}
	f.pending++
	return &Attempt{limiter: l, failures: f}, nil, 0
}

// Attempt holds a potential failure against one limiter key.
type Attempt struct {
	limiter  *Limiter
	failures *failures
}

// Settle releases the reservation, charging it only for rejected credentials.
// It reports a new lockout. The owner calls it once, including on cancellation.
func (a *Attempt) Settle(failed bool) bool {
	if a == nil {
		return false
	}
	l, f := a.limiter, a.failures
	l.mu.Lock()
	defer l.mu.Unlock()
	f.pending--
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
	if f.pending == 0 && f.blocked.IsZero() {
		if !failed && f.count == 0 {
			delete(l.keys, f.key)
			return false
		}
		f.entry = l.unblocked.PushBack(f)
	}
	return failed && l.failLocked(f, l.now())
}

// Fail records a failure for key and reports whether it is now blocked.
func (l *Limiter) Fail(key string) bool {
	if l == nil || l.cfg.MaxFailures <= 0 || key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	f := l.trackLocked(key, now)
	return f != nil && l.failLocked(f, now)
}

func (l *Limiter) trackLocked(key string, now time.Time) *failures {
	digest := sha256.Sum256([]byte(key))
	f := l.keys[digest]
	if f == nil {
		if len(l.keys) >= l.cfg.MaxKeys && !l.evictLocked(now) {
			return nil
		}
		f = &failures{key: digest, start: now}
		f.entry = l.unblocked.PushBack(f)
		l.keys[digest] = f
	} else if !f.blocked.IsZero() && !now.Before(f.blocked) {
		l.locked.Remove(f.entry)
		f.entry = nil
		f.blocked = time.Time{}
		if f.pending == 0 {
			f.entry = l.unblocked.PushBack(f)
		}
	} else if f.blocked.IsZero() && f.entry != nil {
		l.unblocked.MoveToBack(f.entry)
	}
	return f
}

func (l *Limiter) resetWindow(f *failures, now time.Time) {
	if now.Sub(f.start) > l.cfg.Window {
		f.count, f.start = 0, now
	}
}

func (l *Limiter) failLocked(f *failures, now time.Time) bool {
	l.resetWindow(f, now)
	f.count++
	if f.count >= l.cfg.MaxFailures && f.blocked.IsZero() {
		f.blocked = now.Add(l.cfg.Lockout)
		f.count, f.start = 0, now
		if f.entry != nil {
			l.unblocked.Remove(f.entry)
		}
		f.entry = l.locked.PushBack(f)
		return true
	}
	return false
}

// evictLocked frees one slot in constant time without dropping active blocks.
func (l *Limiter) evictLocked(now time.Time) bool {
	if e := l.locked.Front(); e != nil {
		f := e.Value.(*failures)
		if !now.Before(f.blocked) && f.pending == 0 {
			l.removeLocked(f)
			return true
		}
	}
	if e := l.unblocked.Front(); e != nil {
		l.removeLocked(e.Value.(*failures))
		return true
	}
	return false
}

func (l *Limiter) removeLocked(f *failures) {
	if f.blocked.IsZero() {
		l.unblocked.Remove(f.entry)
	} else {
		l.locked.Remove(f.entry)
	}
	delete(l.keys, f.key)
}

// Sweep removes entries that no longer matter; call it periodically.
func (l *Limiter) Sweep() {
	if l == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range l.keys {
		if f.pending == 0 && !now.Before(f.blocked) && now.Sub(f.start) > l.cfg.Window {
			l.removeLocked(f)
		}
	}
}
