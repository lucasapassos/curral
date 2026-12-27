package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/lucasapassos/curral/internal/policy"
)

const (
	quotaRPCPath   = "/internal/v1/coordination"
	quotaRPCBytes  = 2048
	maxQuotaLeases = 65536
)

// All identity and group names on this wire are fixed-size digests. Never
// send a principal, policy input, credential, worker ticket or query.
type quotaRPC struct {
	Epoch     string         `json:"epoch"`
	Revision  string         `json:"revision"`
	Nonce     string         `json:"nonce"`
	Op        string         `json:"op"`
	Lease     string         `json:"lease"`
	Admission quotaAdmission `json:"admission"`
	Group     string         `json:"group"`
	Max       int64          `json:"max"`
}

type quotaReply struct {
	Nonce string `json:"nonce"`
	Lease string `json:"lease"`
}

func quotaID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func quotaHex(s string, n int) bool {
	if len(s) != n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (q quotaRPC) valid() bool {
	if !quotaHex(q.Epoch, 32) || !quotaHex(q.Revision, 64) || !quotaHex(q.Nonce, 32) || q.Max < 0 || q.Group != "" && !quotaHex(q.Group, 64) {
		return false
	}
	a := q.Admission
	if q.Op == "acquire" {
		return q.Lease == "" && quotaHex(a.User, 64) && (a.Actor == "" || quotaHex(a.Actor, 64)) && a.Fallback >= 0 && a.KeyLimit >= 0
	}
	if a != (quotaAdmission{}) {
		return false
	}
	if q.Op == "inspect" {
		return quotaHex(q.Lease, 32) && (q.Group != "" || q.Max > 0)
	}
	return q.Group == "" && q.Max == 0 && (q.Op == "ready" && q.Lease == "" || q.Op == "release" && quotaHex(q.Lease, 32))
}

type coordinatedLease struct {
	lease     *clusterQuotaLease
	inspected bool
}

// In persistent mode each transaction uses a private copy of the ledger.
type quotaCoordinator struct {
	gateway, epoch string
	store          *quotaEtcd
	mu             sync.Mutex
	revision       string
	ledger         clusterQuotaLedger
	leases         map[string]*coordinatedLease
}

// NewQuotaCoordinator creates a new in-memory ledger and its unique epoch.
// Publish the epoch only after binding the private mTLS listener.
func NewQuotaCoordinator(gatewayName string) (http.Handler, string) {
	epoch := quotaID()
	return &quotaCoordinator{gateway: gatewayName, epoch: epoch, leases: make(map[string]*coordinatedLease)}, epoch
}

func (c *quotaCoordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 ||
		c.gateway == "" || strings.Contains(c.gateway, "*") || !slices.Contains(r.TLS.VerifiedChains[0][0].DNSNames, c.gateway) {
		w.WriteHeader(403)
		return
	}
	if r.Method != "POST" || r.RequestURI != quotaRPCPath || r.Proto != "HTTP/1.1" ||
		len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" ||
		len(r.Header.Values("Content-Encoding")) != 0 || r.ContentLength <= 0 || r.ContentLength > quotaRPCBytes || len(r.TransferEncoding) != 0 {
		w.WriteHeader(400)
		return
	}
	var q quotaRPC
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, quotaRPCBytes))
	if err != nil || !quotaDecode(data, &q) || !q.valid() {
		w.WriteHeader(400)
		return
	}
	var lease string
	var status int
	if c.store != nil {
		lease, status = c.store.apply(r.Context(), c.epoch, q)
	} else {
		lease, status = c.apply(q)
	}
	if status != 200 {
		w.WriteHeader(status)
		return
	}
	data, _ = json.Marshal(quotaReply{Nonce: q.Nonce, Lease: lease})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (c *quotaCoordinator) apply(q quotaRPC) (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if q.Epoch != c.epoch || c.revision != "" && q.Revision != c.revision {
		return "", 409
	}
	if q.Op == "ready" || q.Op == "acquire" {
		c.revision = q.Revision
		if len(c.leases) >= maxQuotaLeases {
			return "", 503
		}
	}
	limits := policy.Limits{ConcurrencyGroup: q.Group, MaxConcurrency: q.Max}
	switch q.Op {
	case "ready":
		return "", 200
	case "acquire":
		id := quotaID()
		if c.leases[id] != nil {
			return "", 503
		}
		lease, ok := c.ledger.admit(q.Admission, limits)
		if !ok {
			return "", 429
		}
		c.leases[id] = &coordinatedLease{lease: lease}
		return id, 200
	case "inspect":
		state := c.leases[q.Lease]
		if state == nil || state.inspected {
			return "", 409
		}
		// Bound every lease to one additional group, even for a faulty peer.
		state.inspected = true
		if !state.lease.reconcile(limits) {
			return "", 429
		}
	case "release":
		if state := c.leases[q.Lease]; state != nil {
			state.lease.release()
			delete(c.leases, q.Lease)
		}
	default:
		return "", 400
	}
	return q.Lease, 200
}
