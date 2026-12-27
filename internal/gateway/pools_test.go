package gateway

import (
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDedicatedPoolValidation(t *testing.T) {
	pools := map[string]Class{"a": Interactive, "b": Batch}
	for _, cfg := range []Admission{
		{Pools: map[string]Class{"": Interactive, "b": Batch}},
		{Pools: map[string]Class{"a": Interactive, " b": Batch}},
		{Pools: map[string]Class{"a": Interactive, "b": Batch, "c": "other"}},
		{Pools: map[string]Class{"a": Interactive}},
		{Pools: map[string]Class{"b": Batch}},
		{Pools: pools, InteractiveSlots: 1},
		{Pools: pools, BatchSlots: 1},
	} {
		if _, err := NewScheduler(cfg); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
	if s := setupScheduler(t, Admission{Pools: map[string]Class{}}); s.Snapshot().PoolCapacity != nil {
		t.Fatal("empty bindings enabled dedicated pools")
	}
	workers := []Worker{{"a", 2, Ready}, {"b", 1, Ready}}
	s := setupScheduler(t, Admission{Pools: pools}, workers...)
	pools["a"] = Batch
	updatePool(t, s, workers...)
	if err := s.Update([]Worker{{"b", 1, Ready}, {"unknown", 1, Unavailable}}); err == nil {
		t.Fatal("accepted unbound worker")
	}
	snap := s.Snapshot()
	if snap.Degraded || snap.Capacity != 3 || !maps.Equal(snap.PoolCapacity, map[Class]int{Interactive: 2, Batch: 1}) {
		t.Fatalf("changed inventory: %+v", snap)
	}
	snap.PoolCapacity[Batch] = 100
	b := acquire(t, s, Batch, "b", nil)
	defer b.Release()
	if b.WorkerID != "b" {
		t.Fatal(b.WorkerID)
	}
	acquire(t, s, Batch, "extra", ErrNoCapacity)
	acquire(t, s, "other", "unknown", ErrNoCapacity)
}

func TestDedicatedPoolRotation(t *testing.T) {
	cfg := Admission{Pools: map[string]Class{"a": Interactive, "b": Batch, "c": Interactive}}
	workers := []Worker{{"a", 1, Ready}, {"c", 1, Ready}, {"b", 1, Ready}}
	s := setupScheduler(t, cfg, workers...)
	for _, id := range []string{"a", "b", "c", "b", "a"} {
		updatePool(t, s, workers...)
		r := acquire(t, s, cfg.Pools[id], "owner", nil)
		if r.WorkerID != id {
			t.Fatalf("got %q, want %q", r.WorkerID, id)
		}
		r.Release()
	}
	for range 2 {
		defer acquire(t, s, Interactive, "reader", nil).Release()
	}
	acquire(t, s, Interactive, "extra", ErrNoCapacity)
}

func TestDedicatedPoolQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Admission{Pools: map[string]Class{"a": Interactive, "b": Batch}, MaxPerIdentity: 1, QueuePerClass: 3, QueuePerIdentity: 2, QueueTimeout: time.Minute}
		a, b := Worker{"a", 1, Ready}, Worker{"b", 1, Ready}
		s := setupScheduler(t, cfg, a, b)
		i := acquire(t, s, Interactive, "actor", nil)
		blocked := enqueue(t.Context(), s, Batch, "actor", time.Now())
		held := acquire(t, s, Batch, "held", nil)
		next := enqueue(t.Context(), s, Interactive, "actor", time.Now())
		acquire(t, s, Batch, "actor", ErrIdentityLimit)
		peer := enqueue(t.Context(), s, Batch, "peer", time.Now())
		last := enqueue(t.Context(), s, Batch, "last", time.Now())
		acquire(t, s, Batch, "overflow", ErrNoCapacity)
		held.Release()
		result(t, peer, nil).Release()
		running := result(t, last, nil)
		updatePool(t, s, Worker{"a", 1, Draining}, b)
		result(t, next, ErrNoCapacity)
		acquire(t, s, Interactive, "arrival", ErrNoCapacity)
		running.Release()
		if snap := s.Snapshot(); !snap.Degraded || snap.PoolCapacity[Interactive] != 0 || snap.Queued[Batch] != 1 || snap.Active[Interactive] != 1 {
			t.Fatalf("unexpected drain: %+v", snap)
		}
		i.Release()
		grant := result(t, blocked, nil)
		if grant.WorkerID != "b" {
			t.Fatal(grant.WorkerID)
		}
		waiting := enqueue(t.Context(), s, Batch, "waiting", time.Now())
		updatePool(t, s, a)
		result(t, waiting, ErrNoCapacity)
		acquire(t, s, Batch, "arrival", ErrNoCapacity)
		acquire(t, s, Interactive, "reader", nil).Release()
		updatePool(t, s, a, b)
		if snap := s.Snapshot(); snap.Degraded || snap.Active[Batch] != 1 {
			t.Fatal(snap)
		}
		grant.Release()
		s.Close()
		if snap := s.Snapshot(); !snap.Degraded || snap.PoolCapacity[Batch] != 0 || snap.PoolCapacity[Interactive] != 0 {
			t.Fatal(snap)
		}
	})
}

func TestReservationWithRelease(t *testing.T) {
	s := setupScheduler(t, Admission{}, Worker{"a", 1, Ready})
	original := acquire(t, s, Batch, "owner", nil)
	var calls atomic.Int32
	wrapped := original.WithRelease(func() {
		calls.Add(1)
		if s.InFlight("a") != 1 {
			t.Error("slot reused before callback")
		}
	})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(wrapped.Release)
	}
	wg.Wait()
	original.Release()
	if wrapped.WorkerID != "a" || calls.Load() != 1 || s.InFlight("a") != 0 {
		t.Fatal("incorrect release")
	}
}
