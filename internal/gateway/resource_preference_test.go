package gateway

import (
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func resourceHint(demand string) Preference {
	return Preference{Demand: demand, Apply: true, Resources: map[string]WorkerResources{
		"a": {Threads: 2, MemoryMiB: 512, TempMiB: 128},
		"b": {Threads: 4, MemoryMiB: 512, TempMiB: 128},
		"c": {Threads: 4, MemoryMiB: 1024, TempMiB: 128},
		"x": {Threads: 65535, MemoryMiB: math.MaxInt32, TempMiB: 128},
		"y": {Threads: 1, MemoryMiB: 1, TempMiB: 128},
	}}
}

func TestResourcePreferenceRank(t *testing.T) {
	workers := []Worker{{"a", 1, Ready}, {"b", 1, Ready}, {"c", 1, Ready}, {"x", 1, Ready}, {"y", 1, Ready}}
	s := setupScheduler(t, preferenceAdmission(), workers...)
	checkPreference(t, s, Interactive, resourceHint("medium"), "b", "changed")
	checkPreference(t, s, Interactive, resourceHint("light"), "a", "changed")
	checkPreference(t, s, Interactive, resourceHint("heavy"), "c", "changed")
	checkPreference(t, s, Batch, resourceHint("heavy"), "x", "same")
	checkPreference(t, s, Batch, resourceHint("heavy"), "x", "changed")

	// Four slots make c the weakest per slot despite its larger totals.
	workers[2].Capacity = 4
	updatePool(t, s, workers...)
	checkPreference(t, s, Interactive, resourceHint("light"), "c", "changed")
	checkPreference(t, s, Interactive, resourceHint("heavy"), "b", "changed")
}

func TestResourcePreferenceRotation(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"c", 1, Ready}, Worker{"a", 1, Ready}, Worker{"b", 2, Ready})
	p := resourceHint("light")
	p.Resources["b"] = WorkerResources{Threads: 4, MemoryMiB: 1024, TempMiB: 128}
	for range 8 {
		checkPreference(t, s, Interactive, p, "a", "changed")
		checkPreference(t, s, Interactive, p, "b", "same")
	}
	p.Resources["c"] = p.Resources["a"]
	p.Demand = "medium"
	for range 3 {
		for _, id := range []string{"c", "a", "b"} {
			checkPreference(t, s, Interactive, p, id, "same")
		}
	}
}

func TestResourcePreferenceShadow(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"a", 1, Ready}, Worker{"b", 1, Ready}, Worker{"c", 1, Ready})
	p := resourceHint("heavy")
	p.Apply = false
	checkPreference(t, s, Interactive, p, "a", "would_change")
	checkPreference(t, s, Interactive, p, "b", "would_change")
	checkPreference(t, s, Interactive, p, "c", "same")
}

func TestResourcePreferenceLoad(t *testing.T) {
	s := setupScheduler(t, preferenceAdmission(), Worker{"a", 4, Ready}, Worker{"c", 2, Ready})
	defer acquire(t, s, Interactive, "first", nil).Release()
	defer acquire(t, s, Interactive, "second", nil).Release()
	// a is 1/4 full and c is 1/2 full.
	checkPreference(t, s, Interactive, resourceHint("heavy"), "a", "same")
	defer acquire(t, s, Interactive, "third", nil).Release()
	// Both half full, so light can override c's turn.
	checkPreference(t, s, Interactive, resourceHint("light"), "a", "changed")
	defer acquire(t, s, Interactive, "fourth", nil).Release()
	checkPreference(t, s, Interactive, resourceHint("heavy"), "a", "same")
}

func TestResourcePreferenceFallback(t *testing.T) {
	a, b := Worker{"a", 1, Ready}, Worker{"b", 1, Ready}
	for _, invalidate := range []func(*Preference){
		func(p *Preference) { p.Demand = "unknown" },
		func(p *Preference) { p.Resources = nil },
		func(p *Preference) { p.Resources["b"] = WorkerResources{Threads: 65536, MemoryMiB: 512, TempMiB: 128} },
		func(p *Preference) { delete(p.Resources, "b") },
		func(p *Preference) { delete(p.Resources, "y"); p.Resources["z"] = p.Resources["a"] },
		func(p *Preference) { p.Resources["a"] = WorkerResources{MemoryMiB: 512, TempMiB: 128} },
		func(p *Preference) { p.Resources["b"] = WorkerResources{Threads: 4, TempMiB: 128} },
		func(p *Preference) { p.Resources["b"] = WorkerResources{Threads: 4, MemoryMiB: 512} },
	} {
		p := resourceHint("heavy")
		invalidate(&p)
		checkPreference(t, setupScheduler(t, preferenceAdmission(), a, b), Interactive, p, "a", "blocked")
	}
	checkPreference(t, setupScheduler(t, Admission{}, a, b), Interactive, resourceHint("heavy"), "a", "blocked")
}

func TestResourcePreferenceQueued(t *testing.T) {
	for _, tc := range []struct {
		name             string
		fresh            bool
		state            WorkerState
		worker, decision string
	}{
		{"fresh", true, Ready, "c", "changed"},
		{"stale", false, Ready, "a", "blocked"},
		{"drained", true, Draining, "b", "changed"},
		{"unavailable", true, Unavailable, "b", "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := preferenceAdmission()
				cfg.MaxPerIdentity, cfg.QueuePerClass, cfg.QueuePerIdentity, cfg.QueueTimeout = 1, 2, 1, time.Minute
				workers := []Worker{{"a", 1, Ready}, {"b", 1, Ready}, {"c", 1, Ready}, {"x", 1, Ready}}
				s := setupScheduler(t, cfg, workers...)
				held := acquire(t, s, Batch, "owner", nil)
				var fresh atomic.Bool
				fresh.Store(true)
				p := resourceHint("heavy")
				p.Valid = fresh.Load
				ch := enqueue(WithPreference(t.Context(), &p), s, Interactive, "owner", time.Now())
				if s.Snapshot().Queued[Interactive] != 1 {
					t.Fatal("bypassed owner limit")
				}
				fresh.Store(tc.fresh)
				workers[2].State = tc.state
				updatePool(t, s, workers...)
				held.Release()
				r := result(t, ch, nil)
				defer r.Release()
				if r.WorkerID != tc.worker || p.Decision != tc.decision {
					t.Fatalf("queued grant = %q %q, want %q %q", r.WorkerID, p.Decision, tc.worker, tc.decision)
				}
			})
		})
	}
}
