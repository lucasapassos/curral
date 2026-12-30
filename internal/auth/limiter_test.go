package auth

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLimiterStoresFixedSizeKeys(t *testing.T) {
	l := NewLimiter(LimiterConfig{MaxFailures: 1, Window: time.Minute, Lockout: time.Hour})
	key := strings.Repeat("long-name", 4096)
	if !l.Fail(key) {
		t.Fatal("long key did not reach the threshold")
	}
	if _, ok := l.Blocked(key); !ok {
		t.Fatal("long key was not blocked on lookup")
	}
	if _, ok := l.keys[sha256.Sum256([]byte(key))]; !ok {
		t.Fatal("key was not retained as a fixed-size digest")
	}
}

func TestLimiterAtCapacityWithActiveBlocks(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(LimiterConfig{MaxFailures: 1, Window: time.Minute, Lockout: time.Hour, MaxKeys: 2})
	l.now = func() time.Time { return now }
	l.Fail("first")
	now = now.Add(time.Minute)
	l.Fail("second")
	if l.Fail("third") || len(l.keys) != 2 {
		t.Fatalf("all slots are locked, tracked %d keys", len(l.keys))
	}
	now = now.Add(time.Hour - time.Minute)
	if !l.Fail("third") || len(l.keys) != 2 {
		t.Fatalf("expired slot was not reused, tracked %d keys", len(l.keys))
	}
	if _, ok := l.Blocked("second"); !ok {
		t.Fatal("active block was dropped")
	}
	l.Sweep()
	if len(l.keys) != 2 {
		t.Fatal("sweep removed an active block")
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(LimiterConfig{MaxFailures: 3, Window: time.Minute, Lockout: 10 * time.Minute})
	l.now = func() time.Time { return now }

	for i := range 2 {
		if l.Fail("ip") {
			t.Fatalf("blocked after %d failures", i+1)
		}
	}
	// Failures outside the window do not add up.
	now = now.Add(2 * time.Minute)
	if l.Fail("ip") {
		t.Fatal("old failures counted")
	}
	l.Fail("ip")
	if !l.Fail("ip") {
		t.Fatal("not blocked after 3 failures in the window")
	}
	if left, ok := l.Blocked("ip"); !ok || left != 10*time.Minute {
		t.Fatalf("blocked=%v left=%v", ok, left)
	}
	if _, ok := l.Blocked("other"); ok {
		t.Fatal("other key blocked")
	}
	now = now.Add(10*time.Minute + time.Second)
	if _, ok := l.Blocked("ip"); ok {
		t.Fatal("block did not expire")
	}

	var nilL *Limiter
	if nilL.Fail("x") {
		t.Fatal("nil limiter blocks")
	}
	if _, ok := NewLimiter(LimiterConfig{}).Blocked("x"); ok {
		t.Fatal("disabled limiter blocks")
	}
}

func TestLimiterMemoryBound(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(LimiterConfig{MaxFailures: 1, Window: time.Minute, Lockout: time.Hour, MaxKeys: 100})
	l.now = func() time.Time { return now }
	l.Fail("attacker") // blocked
	for i := range 1000 {
		now = now.Add(time.Millisecond)
		l.cfg.MaxFailures = 5 // later keys are not blocked
		l.Fail(fmt.Sprint("k", i))
	}
	if len(l.keys) > 100 {
		t.Fatalf("%d keys tracked", len(l.keys))
	}
	if _, ok := l.Blocked("attacker"); !ok {
		t.Fatal("eviction dropped an active block")
	}
}

func TestLimiterReservesFailureBudget(t *testing.T) {
	l := NewLimiter(LimiterConfig{MaxFailures: 2, Window: time.Minute, Lockout: time.Hour, MaxKeys: 1})
	first, _, _ := l.Reserve("ip")
	second, _, _ := l.Reserve("ip")
	if first == nil || second == nil {
		t.Fatal("expected two attempts")
	}
	if attempt, wait, retry := l.Reserve("ip"); attempt != nil || wait == nil || retry != 0 {
		t.Fatalf("third request must wait: %v %v %v", attempt, wait, retry)
	}
	if attempt, _, retry := l.Reserve("other"); attempt != nil || retry <= 0 {
		t.Fatal("a reserved entry must not be evicted")
	}
	_, wait, _ := l.Reserve("ip")
	first.Settle(false)
	select {
	case <-wait:
	default:
		t.Fatal("settlement did not wake waiters")
	}
	third, _, _ := l.Reserve("ip")
	if third == nil || second.Settle(true) || !third.Settle(true) {
		t.Fatal("only the two verified failures should trigger a lockout")
	}
	if attempt, _, retry := l.Reserve("ip"); attempt != nil || retry <= 0 {
		t.Fatal("locked key admitted a request")
	}
}
