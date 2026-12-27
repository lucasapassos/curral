package gateway

import (
	"context"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func setupScheduler(t *testing.T, cfg Admission, workers ...Worker) *Scheduler {
	t.Helper()
	s, err := NewScheduler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	updatePool(t, s, workers...)
	return s
}

func updatePool(t *testing.T, s *Scheduler, workers ...Worker) {
	t.Helper()
	if err := s.Update(workers); err != nil {
		t.Fatal(err)
	}
}

func acquire(t *testing.T, s *Scheduler, c Class, owner string, want error) Reservation {
	t.Helper()
	r, err := s.Acquire(t.Context(), c, owner, time.Now())
	if err != want || (err == nil) != (r.WorkerID != "") {
		t.Fatalf("Acquire(%s, %q) = %q, %v, want error %v", c, owner, r.WorkerID, err, want)
	}
	return r
}

func TestSchedulerValidation(t *testing.T) {
	for _, cfg := range []Admission{
		{InteractiveSlots: -1}, {BatchSlots: -1}, {MaxPerIdentity: -1},
		{InteractiveSlots: math.MaxInt, BatchSlots: 1},
		{QueuePerClass: -1}, {QueuePerIdentity: -1}, {QueueTimeout: -1},
		{QueuePerClass: 1}, {QueuePerIdentity: 1}, {QueueTimeout: time.Second},
		{QueuePerClass: 1, QueuePerIdentity: 1},
		{QueuePerClass: 1, QueueTimeout: time.Second},
		{QueuePerIdentity: 1, QueueTimeout: time.Second},
		{QueuePerClass: 1, QueuePerIdentity: 2, QueueTimeout: time.Second},
	} {
		if _, err := NewScheduler(cfg); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
	s := setupScheduler(t, Admission{}, Worker{"a", 1, Ready})
	r := acquire(t, s, Batch, "alice", nil)
	for _, workers := range [][]Worker{
		{{"b", math.MaxInt, Ready}, {"c", 1, Ready}},
		{{"a", 2, Ready}},
		{{"b", 1, Ready}, {"b", 1, Ready}},
	} {
		if err := s.Update(workers); err == nil {
			t.Errorf("accepted %+v", workers)
		}
		if snap := s.Snapshot(); snap.Capacity != 1 || s.InFlight("a") != 1 {
			t.Fatalf("failed update changed pool: %+v", snap)
		}
	}
	r.Release()
	updatePool(t, s, Worker{"a", 2, Ready})
	if s.Snapshot().Capacity != 2 {
		t.Fatal("capacity did not change after drain")
	}
}

func TestSchedulerDefaultRotationAcrossUpdates(t *testing.T) {
	workers := []Worker{{"a", 2, Ready}, {"b", 4, Ready}}
	s := setupScheduler(t, Admission{}, workers...)
	for _, id := range []string{"a", "b", "b", "a", "b", "b"} {
		updatePool(t, s, workers...)
		r := acquire(t, s, Batch, "owner", nil)
		defer r.Release()
		if r.WorkerID != id {
			t.Fatalf("got %q, want %q", r.WorkerID, id)
		}
	}
	acquire(t, s, Interactive, "owner", ErrNoCapacity)
}

func TestSchedulerDrainingAndRecovery(t *testing.T) {
	a, b := Worker{"a", 1, Ready}, Worker{"b", 1, Ready}
	s := setupScheduler(t, Admission{InteractiveSlots: 1, BatchSlots: 1, MaxPerIdentity: 1}, a, b)
	i := acquire(t, s, Interactive, "i", nil)
	if i.WorkerID != "a" {
		t.Fatal(i.WorkerID)
	}
	acquire(t, s, Interactive, "extra", ErrNoCapacity)
	for _, workers := range [][]Worker{{{"a", 1, Draining}, b}, {{"a", 1, Unavailable}, b}, {b}} {
		updatePool(t, s, workers...)
		snap := s.Snapshot()
		if !snap.Degraded || snap.Capacity != 1 || snap.ReadyWorkers != 1 || snap.Active[Interactive] != 1 || s.InFlight("a") != 1 {
			t.Fatalf("during drain: %+v", snap)
		}
		snap.Active[Interactive] = 99
		acquire(t, s, Batch, "b", ErrNoCapacity)
		acquire(t, s, Interactive, "i", ErrIdentityLimit)
		second := acquire(t, s, Interactive, "peer", nil)
		if second.WorkerID != "b" || s.Snapshot().Active[Interactive] != 2 {
			t.Fatal("unavailable work blocked healthy capacity")
		}
		acquire(t, s, Interactive, "third", ErrNoCapacity)
		second.Release()
	}
	updatePool(t, s, a, b)
	if s.Snapshot().Degraded {
		t.Fatal("still degraded after recovery")
	}
	batch := acquire(t, s, Batch, "b", nil)
	if batch.WorkerID != "b" {
		t.Fatal("occupied worker reused")
	}
	updatePool(t, s, b)
	i.Release()
	acquire(t, s, Interactive, "i", ErrNoCapacity)
	batch.Release()
	acquire(t, s, Interactive, "i", nil).Release()
}

type admissionResult struct {
	slot Reservation
	err  error
}

// Inside a synctest bubble, wait until the caller is parked or has returned.
func enqueue(ctx context.Context, s *Scheduler, c Class, owner string, arrived time.Time) <-chan admissionResult {
	ch := make(chan admissionResult, 1)
	go func() {
		r, err := s.Acquire(ctx, c, owner, arrived)
		ch <- admissionResult{r, err}
	}()
	synctest.Wait()
	return ch
}

func result(t *testing.T, ch <-chan admissionResult, want error) Reservation {
	t.Helper()
	synctest.Wait()
	select {
	case got := <-ch:
		if got.err != want || (got.err == nil) != (got.slot.WorkerID != "") {
			t.Fatalf("got %q, %v, want error %v", got.slot.WorkerID, got.err, want)
		}
		return got.slot
	default:
		t.Fatal("still queued")
	}
	return Reservation{}
}

func TestSchedulerIndependentQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{InteractiveSlots: 1, BatchSlots: 1, QueuePerClass: 2, QueuePerIdentity: 1, QueueTimeout: time.Minute}, Worker{"a", 2, Ready})
		b := acquire(t, s, Batch, "first", nil)
		second := enqueue(t.Context(), s, Batch, "second", time.Now())
		third := enqueue(t.Context(), s, Batch, "third", time.Now())
		acquire(t, s, Batch, "fourth", ErrNoCapacity)
		i := acquire(t, s, Interactive, "reader", nil)
		acquire(t, s, Interactive, "second", ErrIdentityLimit)
		next := enqueue(t.Context(), s, Interactive, "next", time.Now())
		if q := s.Snapshot().Queued; q[Batch] != 2 || q[Interactive] != 1 {
			t.Fatal(q)
		}
		i.Release()
		result(t, next, nil).Release()
		if s.Snapshot().Queued[Batch] != 2 {
			t.Fatal("lent idle interactive slot to batch")
		}
		b.Release()
		result(t, second, nil).Release()
		result(t, third, nil).Release()
	})
}

func TestSchedulerSurplusAndOwnerRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{QueuePerClass: 4, QueuePerIdentity: 3, QueueTimeout: time.Minute}, Worker{"a", 1, Ready})
		held := acquire(t, s, Batch, "held", nil)
		a1 := enqueue(t.Context(), s, Batch, "a", time.Now())
		a2 := enqueue(t.Context(), s, Batch, "a", time.Now())
		b := enqueue(t.Context(), s, Batch, "b", time.Now())
		i1 := enqueue(t.Context(), s, Interactive, "i", time.Now())
		i2 := enqueue(t.Context(), s, Interactive, "i", time.Now())
		held.Release()
		for _, ch := range []<-chan admissionResult{i1, a1, i2, b, a2} {
			result(t, ch, nil).Release()
		}
	})
}

func TestSchedulerSkipCappedOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{MaxPerIdentity: 1, QueuePerClass: 3, QueuePerIdentity: 2, QueueTimeout: time.Minute}, Worker{"a", 1, Ready})
		held := acquire(t, s, Interactive, "same", nil)
		blocked := enqueue(t.Context(), s, Batch, "same", time.Now())
		peer := enqueue(t.Context(), s, Batch, "peer", time.Now())
		updatePool(t, s, Worker{"a", 1, Ready}, Worker{"b", 1, Ready})
		result(t, peer, nil).Release()
		if s.Snapshot().Queued[Batch] != 1 {
			t.Fatal("identity cap bypassed")
		}
		held.Release()
		result(t, blocked, nil).Release()
	})
}

func TestSchedulerArrivalAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{QueuePerClass: 1, QueuePerIdentity: 1, QueueTimeout: time.Minute}, Worker{"a", 1, Ready})
		start := time.Now()
		held := acquire(t, s, Batch, "held", nil)
		time.Sleep(50 * time.Second)
		q := enqueue(t.Context(), s, Batch, "a", start)
		time.Sleep(9 * time.Second)
		if s.Snapshot().Queued[Batch] != 1 {
			t.Fatal("premature expiration")
		}
		time.Sleep(time.Second)
		result(t, q, ErrQueueTimeout)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		q = enqueue(ctx, s, Batch, "a", time.Now())
		time.Sleep(time.Second)
		result(t, q, context.DeadlineExceeded)
		ctx, stop := context.WithCancel(t.Context())
		q = enqueue(ctx, s, Batch, "a", time.Now())
		stop()
		result(t, q, context.Canceled)
		held.Release()
		result(t, enqueue(t.Context(), s, Batch, "a", start), ErrQueueTimeout)
		result(t, enqueue(ctx, s, Batch, "a", time.Now()), context.Canceled)
		if s.InFlight("a") != 0 || s.Snapshot().Queued[Batch] != 0 {
			t.Fatal("expired request retained")
		}
	})
}

func TestSchedulerLossAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{QueuePerClass: 2, QueuePerIdentity: 2, QueueTimeout: time.Minute})
		acquire(t, s, Interactive, "reader", ErrNoCapacity)
		updatePool(t, s, Worker{"a", 1, Ready})
		held := acquire(t, s, Batch, "held", nil)
		for _, closing := range []bool{false, true} {
			i := enqueue(t.Context(), s, Interactive, "i", time.Now())
			b := enqueue(t.Context(), s, Batch, "b", time.Now())
			if closing {
				s.Close()
				s.Close()
			} else {
				updatePool(t, s)
			}
			result(t, i, ErrNoCapacity)
			result(t, b, ErrNoCapacity)
			acquire(t, s, Batch, "new", ErrNoCapacity)
			if s.InFlight("a") != 1 {
				t.Fatal("lost active work")
			}
			if !closing {
				updatePool(t, s, Worker{"a", 1, Ready})
			}
		}
		held.Release()
		if s.InFlight("a") != 0 {
			t.Fatal("leaked slot after close")
		}
	})
}

func TestSchedulerConcurrentGrantCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{QueuePerClass: 1, QueuePerIdentity: 1, QueueTimeout: time.Minute}, Worker{"a", 1, Ready})
		for range 100 {
			held := acquire(t, s, Batch, "held", nil)
			ctx, cancel := context.WithCancel(t.Context())
			ch := enqueue(ctx, s, Batch, "waiting", time.Now())
			go held.Release()
			go cancel()
			synctest.Wait()
			got := <-ch
			switch got.err {
			case nil:
				got.slot.Release()
			case context.Canceled:
			default:
				t.Fatal(got.err)
			}
			if s.InFlight("a") != 0 || s.Snapshot().Queued[Batch] != 0 {
				t.Fatal("leaked slot or waiter")
			}
		}
	})
}

func TestSchedulerConcurrentUpdateAndRelease(t *testing.T) {
	workers := []Worker{{"a", 2, Ready}, {"b", 3, Ready}}
	s := setupScheduler(t, Admission{InteractiveSlots: 1, BatchSlots: 1}, workers...)
	var wg sync.WaitGroup
	slots := make(chan Reservation, 100)
	for i := range 100 {
		wg.Go(func() {
			if err := s.Update(workers); err != nil {
				t.Error(err)
			}
			c := Batch
			if i%2 == 0 {
				c = Interactive
			}
			r, err := s.Acquire(t.Context(), c, "owner", time.Now())
			if err == nil {
				slots <- r
			} else if err != ErrNoCapacity {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(slots)
	if len(slots) != 5 || s.InFlight("a") != 2 || s.InFlight("b") != 3 {
		t.Fatalf("bad capacity: %+v", s.Snapshot())
	}
	for r := range slots {
		wg.Go(r.Release)
		wg.Go(r.Release)
	}
	wg.Wait()
	if s.InFlight("a") != 0 || s.InFlight("b") != 0 {
		t.Fatal("incorrect release count")
	}
}
