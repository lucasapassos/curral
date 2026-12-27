package gateway

import (
	"errors"
	"time"
)

// Class is assigned by the gateway from an authenticated principal.
type Class string

const (
	Interactive Class = "interactive"
	Batch       Class = "batch"
	Dashboard   Class = "dashboard"
	ETL         Class = "etl"
	Agent       Class = "agent"
	Default     Class = "default"
)

// Admission controls one gateway. Zero values preserve immediate admission
// without reservations or per-identity caps.
type Admission struct {
	// Pools binds each worker ID to one dedicated class. Empty means shared.
	Pools            map[string]Class
	InteractiveSlots int
	BatchSlots       int
	// Workloads selects workload classes even when all three minima are zero.
	Workloads        bool
	DashboardSlots   int
	ETLSlots         int
	AgentSlots       int
	QueuePerClass    int
	QueuePerIdentity int
	MaxPerIdentity   int
	QueueTimeout     time.Duration
}

var (
	ErrIdentityLimit = errors.New("gateway: identity capacity exhausted")
	ErrQueueTimeout  = errors.New("gateway: queue deadline exceeded")
)

// Snapshot contains aggregate values only. An uncertain execution remains
// active until its original worker confirms completion.
type Snapshot struct {
	ReadyWorkers int
	Capacity     int
	PoolCapacity map[Class]int // ready slots by dedicated class, nil for shared admission
	Degraded     bool
	Active       map[Class]int
	Queued       map[Class]int
}

// WorkloadMode also recognizes nonzero reservations from programmatic callers.
func (a Admission) WorkloadMode() bool {
	return a.Workloads || a.DashboardSlots != 0 || a.ETLSlots != 0 || a.AgentSlots != 0
}
