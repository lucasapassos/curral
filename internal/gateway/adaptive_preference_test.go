package gateway

import (
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAdaptivePreference(t *testing.T) {
	for _, tc := range []struct {
		name, demand, hot, stale   string
		apply                      bool
		worker, decision, pressure string
	}{
		{"disabled", "heavy", "", "", true, "c", "changed", ""},
		{"all cool", "heavy", "", "", true, "c", "changed", "balanced"},
		{"all hot", "light", "abc", "", true, "a", "same", "balanced"},
		{"heavy", "heavy", "c", "", true, "b", "changed", "avoided"},
		{"light", "light", "a", "", true, "b", "changed", "avoided"},
		{"median in rotation", "medium", "c", "", true, "a", "same", "avoided"},
		{"still best", "heavy", "a", "", true, "c", "changed", "mixed"},
		{"missing peer", "light", "a", "c", true, "a", "same", "unavailable"},
		{"shadow", "heavy", "c", "", false, "a", "would_change", "avoided"},
		{"shadow normal", "heavy", "bc", "", false, "a", "same", "avoided"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupScheduler(t, preferenceAdmission(), Worker{"a", 1, Ready}, Worker{"b", 1, Ready}, Worker{"c", 1, Ready}, Worker{"x", 1, Ready})
			p := resourceHint(tc.demand)
			p.Apply = tc.apply
			calls := map[string]int{}
			if tc.pressure != "" {
				p.Pressure = func(id string) (bool, bool) {
					calls[id]++
					return strings.Contains(tc.hot, id), id != tc.stale
				}
			}
			r, err := s.Acquire(WithPreference(t.Context(), &p), Interactive, "owner", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			defer r.Release()
			if r.WorkerID != tc.worker || p.Decision != tc.decision || p.PressureDecision != tc.pressure {
				t.Fatalf("got %q %q %q, want %q %q %q", r.WorkerID, p.Decision, p.PressureDecision, tc.worker, tc.decision, tc.pressure)
			}
			if tc.pressure != "" && (len(calls) != 3 || calls["a"] != 1 || calls["b"] != 1 || calls["c"] != 1) {
				t.Fatalf("pressure calls = %v", calls)
			}
		})
	}
}

func TestAdaptivePreferenceMinimumLoad(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"a", 2, Ready}, Worker{"b", 4, Ready}, Worker{"c", 1, Draining})
	defer acquire(t, s, Interactive, "first", nil).Release()
	defer acquire(t, s, Interactive, "second", nil).Release()
	// Only b is at the minimum load (1/4 versus 1/2).
	p := resourceHint("heavy")
	p.Pressure = func(id string) (bool, bool) { return id == "b", id == "b" }
	r, err := s.Acquire(WithPreference(t.Context(), &p), Interactive, "owner", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Release()
	if r.WorkerID != "b" || p.Decision != "same" || p.PressureDecision != "balanced" {
		t.Fatalf("grant = %q %q %q", r.WorkerID, p.Decision, p.PressureDecision)
	}
}

func TestAdaptivePreferenceQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := preferenceAdmission()
		cfg.MaxPerIdentity, cfg.QueuePerClass, cfg.QueuePerIdentity, cfg.QueueTimeout = 1, 2, 1, time.Minute
		s := setupScheduler(t, cfg, Worker{"a", 1, Ready}, Worker{"b", 1, Ready}, Worker{"x", 1, Ready})
		held := acquire(t, s, Batch, "owner", nil)
		var hot atomic.Bool
		p := resourceHint("heavy")
		p.Pressure = func(id string) (bool, bool) { return id == "b" && hot.Load(), true }
		ch := enqueue(WithPreference(t.Context(), &p), s, Interactive, "owner", time.Now())
		if s.Snapshot().Queued[Interactive] != 1 {
			t.Fatal("bypassed owner limit")
		}
		hot.Store(true)
		held.Release()
		r := result(t, ch, nil)
		defer r.Release()
		if r.WorkerID != "a" || p.Decision != "same" || p.PressureDecision != "avoided" {
			t.Fatalf("queued grant = %q %q %q", r.WorkerID, p.Decision, p.PressureDecision)
		}
	})
}
