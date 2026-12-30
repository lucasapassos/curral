package gateway

import (
	"maps"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func preferenceAdmission() Admission {
	return Admission{Pools: map[string]Class{
		"a": Interactive, "b": Interactive, "c": Interactive,
		"x": Batch, "y": Batch,
	}}
}

func checkPreference(t *testing.T, s *Scheduler, c Class, p Preference, worker, decision string) {
	t.Helper()
	r, err := s.Acquire(WithPreference(t.Context(), &p), c, "owner", time.Now())
	defer r.Release()
	if err != nil || r.WorkerID != worker || p.Decision != decision {
		t.Fatalf("hint %q apply=%v: got %q %q %v, want %q %q", p.WorkerID, p.Apply, r.WorkerID, p.Decision, err, worker, decision)
	}
}

func TestPreferenceEligibility(t *testing.T) {
	a, b, x := Worker{"a", 1, Ready}, Worker{"b", 1, Ready}, Worker{"x", 1, Ready}
	for _, tc := range []struct {
		id    string
		state WorkerState
	}{
		{"b", Draining}, {"b", Unavailable}, {"c", Ready}, {"x", Ready}, {"", Ready},
	} {
		for _, apply := range []bool{false, true} {
			s := setupScheduler(t, preferenceAdmission(), a, Worker{"b", 1, tc.state}, x)
			checkPreference(t, s, Interactive, Preference{WorkerID: tc.id, Apply: apply}, "a", "blocked")
		}
	}
	dedicated := setupScheduler(t, preferenceAdmission(), a, b, x)
	defer acquire(t, dedicated, Interactive, "first", nil).Release()
	checkPreference(t, dedicated, Interactive, Preference{WorkerID: "a", Apply: true}, "b", "blocked")

	s := setupScheduler(t, Admission{}, a, b)
	checkPreference(t, s, Interactive, Preference{WorkerID: "b", Apply: true}, "a", "blocked")
}

func TestPreferenceShadow(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"a", 1, Ready}, Worker{"b", 1, Ready})
	for range 4 {
		checkPreference(t, s, Interactive, Preference{WorkerID: "b"}, "a", "would_change")
		checkPreference(t, s, Interactive, Preference{WorkerID: "a"}, "b", "would_change")
	}
	checkPreference(t, s, Interactive, Preference{WorkerID: "a"}, "a", "same")
	checkPreference(t, s, Interactive, Preference{WorkerID: "b", Apply: true}, "b", "same")
}

func TestPreferenceRelativeLoad(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"a", 4, Ready}, Worker{"b", 2, Ready})
	defer acquire(t, s, Interactive, "first", nil).Release()
	defer acquire(t, s, Interactive, "second", nil).Release()
	// Equal counts, but b is twice as busy relative to its capacity.
	checkPreference(t, s, Interactive, Preference{WorkerID: "b", Apply: true}, "a", "blocked")
	defer acquire(t, s, Interactive, "third", nil).Release()
	// With both half full, b is next in rotation and a can override it.
	checkPreference(t, s, Interactive, Preference{WorkerID: "a", Apply: true}, "a", "changed")
}

func TestPreferenceRotation(t *testing.T) {
	workers := []Worker{{"a", 1, Ready}, {"b", 1, Ready}, {"c", 1, Ready}, {"x", 1, Ready}, {"y", 1, Ready}}
	s := setupScheduler(t, preferenceAdmission(), workers...)
	p := Preference{WorkerID: "c", Apply: true}
	for range 20 {
		checkPreference(t, s, Interactive, p, "c", "changed")
		updatePool(t, s, workers...)
		checkPreference(t, s, Batch, Preference{WorkerID: "y", Apply: true}, "y", "changed")
		checkPreference(t, s, Interactive, p, "a", "blocked")
		acquire(t, s, Batch, "other", nil).Release()
		acquire(t, s, Batch, "other", nil).Release()
		checkPreference(t, s, Interactive, p, "c", "changed")
		checkPreference(t, s, Interactive, p, "b", "blocked")
		checkPreference(t, s, Interactive, p, "c", "same")
	}
}

func TestPreferenceQueued(t *testing.T) {
	for _, tc := range []struct {
		name             string
		valid            bool
		state            WorkerState
		worker, decision string
	}{
		{"fresh", true, Ready, "b", "changed"},
		{"expired", false, Ready, "a", "blocked"},
		{"drained", true, Draining, "a", "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := preferenceAdmission()
				cfg.MaxPerIdentity, cfg.QueuePerClass, cfg.QueuePerIdentity, cfg.QueueTimeout = 1, 2, 1, time.Minute
				a, b, x := Worker{"a", 1, Ready}, Worker{"b", 1, Ready}, Worker{"x", 1, Ready}
				s := setupScheduler(t, cfg, a, b, x)
				held := acquire(t, s, Batch, "owner", nil)
				valid := true
				p := &Preference{WorkerID: "b", Apply: true, Valid: func() bool { return valid }}
				ch := enqueue(WithPreference(t.Context(), p), s, Interactive, "owner", time.Now())
				if s.Snapshot().Queued[Interactive] != 1 {
					t.Fatal("bypassed identity limit")
				}
				valid = tc.valid
				b.State = tc.state
				updatePool(t, s, a, b, x)
				held.Release()
				r := result(t, ch, nil)
				defer r.Release()
				if r.WorkerID != tc.worker || p.Decision != tc.decision {
					t.Fatalf("queued grant = %q %q", r.WorkerID, p.Decision)
				}
			})
		})
	}
}

func TestPreferenceConcurrentCapacity(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"a", 2, Ready}, Worker{"b", 4, Ready}, Worker{"x", 8, Ready})
	const n = 64
	grants := make(chan Reservation, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			p := &Preference{WorkerID: "a", Apply: true}
			r, err := s.Acquire(WithPreference(t.Context(), p), Interactive, "owner", time.Now())
			switch err {
			case nil:
				grants <- r
			case ErrNoCapacity:
				if p.Decision != "" {
					t.Error("reported decision on rejection")
				}
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(grants)
	counts := make(map[string]int)
	for r := range grants {
		counts[r.WorkerID]++
		r.Release()
	}
	if !maps.Equal(counts, map[string]int{"a": 2, "b": 4}) || s.Snapshot().Active[Interactive] != 0 {
		t.Fatalf("grants = %v, snapshot = %+v", counts, s.Snapshot())
	}
}
