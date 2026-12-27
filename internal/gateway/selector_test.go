package gateway

import (
	"math"
	"sync"
	"testing"
)

func newTestSelector(t *testing.T, workers ...Worker) *Selector {
	t.Helper()
	s, err := NewSelector(workers)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func take(t *testing.T, s *Selector, id string) Reservation {
	t.Helper()
	r, err := s.Reserve()
	if err != nil || r.WorkerID != id {
		t.Fatalf("Reserve() = %q, %v, want %q, nil", r.WorkerID, err, id)
	}
	return r
}

func expectFull(t *testing.T, s *Selector) {
	t.Helper()
	if r, err := s.Reserve(); err != ErrNoCapacity || r.WorkerID != "" {
		t.Fatalf("Reserve() = %q, %v, want no capacity", r.WorkerID, err)
	}
}

func TestSelectorConfig(t *testing.T) {
	for _, workers := range [][]Worker{
		{{ID: "", Capacity: 1}},
		{{ID: " a", Capacity: 1}},
		{{ID: "a", Capacity: 0}},
		{{ID: "a", Capacity: -1}},
		{{ID: "a", Capacity: 1, State: 255}},
		{{ID: "a", Capacity: 1}, {ID: "a", Capacity: 2}},
	} {
		if _, err := NewSelector(workers); err == nil {
			t.Errorf("accepted invalid workers %+v", workers)
		}
	}
	expectFull(t, newTestSelector(t))
	workers := []Worker{{"a", 1, Ready}}
	s := newTestSelector(t, workers...)
	workers[0] = Worker{"b", 2, Draining}
	defer take(t, s, "a").Release()
	expectFull(t, s)
}

func TestLeastLoadAndEqualFractions(t *testing.T) {
	s := newTestSelector(t, Worker{"a", 2, Ready}, Worker{"b", 4, Ready})
	for _, id := range []string{"a", "b", "b", "a", "b", "b"} {
		defer take(t, s, id).Release()
	}
	expectFull(t, s)
}

func TestLargeCapacities(t *testing.T) {
	s := newTestSelector(t, Worker{"a", math.MaxInt - 1, Ready}, Worker{"b", math.MaxInt, Ready})
	for _, id := range []string{"a", "b", "b", "a", "b", "a"} {
		defer take(t, s, id).Release()
	}
}

func TestRotateIdleWorkers(t *testing.T) {
	s := newTestSelector(t, Worker{"a", 1, Ready}, Worker{"off", 1, Unavailable}, Worker{"b", 2, Ready}, Worker{"c", 1, Ready})
	for range 10 {
		for _, id := range []string{"a", "b", "c"} {
			take(t, s, id).Release()
		}
	}
}

func TestStateChangesPreserveReservations(t *testing.T) {
	s := newTestSelector(t, Worker{ID: "a", Capacity: 2})
	expectFull(t, s)
	if s.SetState("missing", Ready) == nil || s.SetState("a", 255) == nil {
		t.Fatal("accepted unknown worker or state")
	}
	set := func(state WorkerState) {
		t.Helper()
		if err := s.SetState("a", state); err != nil {
			t.Fatal(err)
		}
	}
	set(Ready)
	first := take(t, s, "a")
	for _, state := range []WorkerState{Draining, Unavailable} {
		set(state)
		expectFull(t, s)
		set(Ready)
		second := take(t, s, "a")
		expectFull(t, s)
		set(state)
		second.Release()
		expectFull(t, s)
	}
	first.Release()
	set(Ready)
	defer take(t, s, "a").Release()
	defer take(t, s, "a").Release()
	expectFull(t, s)
}

func TestConcurrentReservations(t *testing.T) {
	s := newTestSelector(t, Worker{"a", 3, Ready}, Worker{"b", 7, Ready}, Worker{"c", 2, Draining})
	const clients = 128
	for range 10 {
		start := make(chan struct{})
		results := make(chan Reservation, clients)
		var wg sync.WaitGroup
		for range clients {
			wg.Go(func() {
				<-start
				r, err := s.Reserve()
				switch err {
				case nil:
					results <- r
				case ErrNoCapacity:
				default:
					t.Errorf("Reserve: %v", err)
				}
			})
		}
		close(start)
		wg.Wait()
		close(results)

		// Hold every successful reservation until all contenders have tried.
		counts := make(map[string]int)
		var held []Reservation
		for r := range results {
			counts[r.WorkerID]++
			held = append(held, r)
		}
		if len(counts) != 2 || counts["a"] != 3 || counts["b"] != 7 {
			t.Fatalf("unexpected admissions: %v", counts)
		}
		expectFull(t, s)

		first := held[0]
		for range clients {
			copyOfFirst := first
			wg.Go(copyOfFirst.Release)
		}
		wg.Wait()
		replacement := take(t, s, first.WorkerID)
		first.Release()
		expectFull(t, s)
		replacement.Release()
		for _, r := range held[1:] {
			wg.Go(r.Release)
		}
		wg.Wait()
	}
}
