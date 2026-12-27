package gateway

import (
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkloadReservations(t *testing.T) {
	for _, a := range []Admission{
		{DashboardSlots: -1}, {ETLSlots: -1}, {AgentSlots: -1},
		{DashboardSlots: math.MaxInt - 1, ETLSlots: 1, AgentSlots: 1},
		{Workloads: true, InteractiveSlots: 1}, {AgentSlots: 1, BatchSlots: 1},
		{Workloads: true, Pools: map[string]Class{"a": Interactive, "b": Batch}},
	} {
		if _, err := NewScheduler(a); err == nil {
			t.Errorf("accepted %+v", a)
		}
	}
	for _, first := range []Class{Dashboard, ETL, Agent, Default} {
		t.Run(string(first), func(t *testing.T) {
			w := Worker{"a", 5, Ready}
			s := setupScheduler(t, Admission{DashboardSlots: 2, ETLSlots: 1, AgentSlots: 1}, w)
			defer acquire(t, s, first, "surplus", nil).Release()
			for _, c := range []Class{Dashboard, Dashboard, ETL, Agent} {
				if c == first {
					defer acquire(t, s, c, string(c), nil).Release()
				}
			}
			acquire(t, s, first, "overflow", ErrNoCapacity)
			acquire(t, s, Default, "unknown", ErrNoCapacity)
			for _, c := range []Class{Dashboard, Dashboard, ETL, Agent} {
				if c != first {
					defer acquire(t, s, c, string(c), nil).Release()
				}
			}
			updatePool(t, s, w)
			if s.InFlight("a") != 5 || s.Snapshot().Degraded {
				t.Fatal(s.Snapshot())
			}
			acquire(t, s, Batch, "legacy", ErrNoCapacity)
		})
	}
}

func TestWorkloadCapacityLoss(t *testing.T) {
	a, b := Worker{"a", 1, Ready}, Worker{"b", 2, Ready}
	s := setupScheduler(t, Admission{DashboardSlots: 1, ETLSlots: 1, AgentSlots: 1, MaxPerIdentity: 1}, a, b)
	held := acquire(t, s, Agent, "key", nil)
	defer held.Release()
	if held.WorkerID != "a" {
		t.Fatal(held.WorkerID)
	}
	updatePool(t, s, b)
	if snap := s.Snapshot(); !snap.Degraded || snap.Active[Agent] != 1 || s.InFlight("a") != 1 {
		t.Fatal(snap)
	}
	acquire(t, s, Agent, "extra", ErrNoCapacity)
	acquire(t, s, Dashboard, "key", ErrIdentityLimit)
	defer acquire(t, s, ETL, "etl", nil).Release()
	defer acquire(t, s, Dashboard, "bi", nil).Release()
	updatePool(t, s, a, b)
	if s.Snapshot().Degraded {
		t.Fatal("still degraded")
	}
	acquire(t, s, Agent, "extra", ErrNoCapacity)
	held.Release()
	defer acquire(t, s, Agent, "extra", nil).Release()
}

func TestWorkloadQueueRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := setupScheduler(t, Admission{Workloads: true, QueuePerIdentity: 1, QueuePerClass: 2, QueueTimeout: time.Minute}, Worker{"a", 1, Ready})
		held := acquire(t, s, Default, "held", nil)
		var order []<-chan admissionResult
		for _, owner := range []string{"first", "second"} {
			for _, c := range []Class{Dashboard, ETL, Agent, Default} {
				order = append(order, enqueue(t.Context(), s, c, string(c)+owner, time.Now()))
			}
		}
		acquire(t, s, Agent, "dashboardfirst", ErrIdentityLimit)
		held.Release()
		for _, ch := range order {
			result(t, ch, nil).Release()
		}
	})
}
