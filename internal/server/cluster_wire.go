package server

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"time"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/partition"
	"github.com/lucasapassos/curral/internal/telemetry"
)

// ClusterConfig is immutable for one process lifetime. Gateway processes set
// Workers and ClientTLS. Worker processes set WorkerID, GatewayName and Capacity.
type ClusterConfig struct {
	Revision              string
	QuotaCoordinator      string // HTTPS origin, paired with QuotaEpoch in the revision
	QuotaEpoch            string
	QueryTimeout          time.Duration
	Workers               map[string]string // worker ID to HTTPS origin
	ClientTLS             *tls.Config
	WorkerID, GatewayName string
	WorkerFenceFile       string // optional, Linux worker only
	Capacity              int
	Telemetry             func() (telemetry.Sample, bool)    // optional, worker only
	WorkerResources       map[string]gateway.WorkerResources // pinned for all pool IDs, including inactive ones
	Users                 *config.Users
	Issuers               []string

	// Gateway-only settings do not change the worker execution policy.
	GatewayJournal              string // optional private directory for coordinated quota recovery
	RoutingMode                 string
	PartitionJobs               map[string]partition.Job
	Admission                   gateway.Admission
	InteractivePrincipals       []string
	WorkloadPrincipals          WorkloadPrincipals
	WorkerInventory             func() (WorkerInventory, error)
	RegisterGatewayMetrics      func(http.Handler)
	PeerGateway, PeerClientName string
	RegisterPeerServer          func(*http.Server)
}

// WorkerInventory is a complete versioned set of desired HTTPS origins.
// An empty set requests draining the entire pool.
type WorkerInventory struct {
	Generation uint64
	Workers    map[string]string
}

const clusterVersion = 1

type clusterReady struct {
	Version    int    `json:"version"`
	Revision   string `json:"revision"`
	WorkerID   string `json:"worker_id"`
	InstanceID string `json:"instance_id"`
	Capacity   int    `json:"capacity"`
}

// Execution and cancellation use the same admission key and deadline.
type clusterTicket struct {
	Version    int    `json:"version"`
	Revision   string `json:"revision"`
	WorkerID   string `json:"worker_id"`
	InstanceID string `json:"instance_id"`
	RequestID  string `json:"request_id"`
	DeadlineMS int64  `json:"deadline_ms"`
}

type clusterCall struct {
	clusterTicket
	ClientIP  string           `json:"client_ip"`
	Principal clusterPrincipal `json:"principal"`
	Op        string           `json:"op"`
	Args      json.RawMessage  `json:"args"`
}

type clusterPrincipal struct {
	Name                string            `json:"name"`
	Method              string            `json:"method"`
	Issuer              string            `json:"issuer"`
	Actor               string            `json:"actor"`
	Roles               []string          `json:"roles"`
	AllowedRoles        []string          `json:"allowed_roles"`
	RolesBeforeCeiling  []string          `json:"roles_before_ceiling"`
	Attributes          map[string]string `json:"attributes"`
	ActorMaxConcurrency int64             `json:"actor_max_concurrency"`
	Identity            json.RawMessage   `json:"identity"`
	Caller              json.RawMessage   `json:"caller"`
}

type clusterSchema struct {
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Table    string `json:"table"`
}

type clusterCancelled struct {
	InstanceID string `json:"instance_id"`
	RequestID  string `json:"request_id"`
}
