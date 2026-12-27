package server

import (
	"encoding/json"
	"strings"
)

// Leave headroom for base64 and the transaction envelope. Counts are
// derived from held charges, never trusted as a second source of truth.
const maxQuotaState = 512 << 10

type quotaSnapshot struct {
	Format          int
	Version         int64
	Epoch, Revision string
	Leases          map[string]quotaHeld
}

type quotaHeld struct {
	User      string
	Fallback  int64
	Inspected bool
	Held      map[string]int64
}

func (c *quotaCoordinator) snapshot(version int64) []byte {
	s := quotaSnapshot{1, version, c.epoch, c.revision, make(map[string]quotaHeld, len(c.leases))}
	for id, state := range c.leases {
		l := state.lease
		s.Leases[id] = quotaHeld{l.user, l.fallback, state.inspected, l.held}
	}
	data, err := json.Marshal(s)
	if err != nil || len(data)+64 > maxQuotaState {
		return nil
	}
	return append([]byte(quotaDigest(string(data))), data...)
}

func restoreQuota(data []byte, version int64) *quotaCoordinator {
	var s quotaSnapshot
	if len(data) <= 64 || len(data) > maxQuotaState || quotaDigest(string(data[64:])) != string(data[:64]) ||
		!quotaDecode(data[64:], &s) || s.Format != 1 || version < 1 || s.Version != version ||
		!quotaHex(s.Epoch, 32) || s.Leases == nil || len(s.Leases) > maxQuotaLeases ||
		(version == 1 && (s.Revision != "" || len(s.Leases) != 0)) || (version > 1 && !quotaHex(s.Revision, 64)) {
		return nil
	}
	c := &quotaCoordinator{epoch: s.Epoch, revision: s.Revision, leases: make(map[string]*coordinatedLease, len(s.Leases))}
	c.ledger.active = make(map[string]*clusterQuotaCount)
	for id, l := range s.Leases {
		userLimit, ok := l.Held[l.User]
		if !quotaHex(id, 32) || !quotaHex(l.User, 64) || !ok || l.Fallback < 0 || l.Fallback > 0 && (userLimit == 0 || userLimit > l.Fallback) {
			return nil
		}
		actors, groups := 0, 0
		for key, limit := range l.Held {
			switch {
			case key == l.User:
			case strings.HasPrefix(key, "actor:") && quotaHex(key[len("actor:"):], 64):
				actors++
			case strings.HasPrefix(key, "policy:") && quotaHex(key[len("policy:"):], 64):
				groups++
			default:
				return nil
			}
			if limit < 0 || actors > 1 || groups > 2 || groups > 1 && !l.Inspected {
				return nil
			}
			count := c.ledger.active[key]
			if count == nil {
				count = &clusterQuotaCount{limits: make(map[int64]int)}
				c.ledger.active[key] = count
			}
			count.total++
			count.limits[limit]++
		}
		lease := &clusterQuotaLease{ledger: &c.ledger, user: l.User, fallback: l.Fallback, held: l.Held}
		c.leases[id] = &coordinatedLease{lease: lease, inspected: l.Inspected}
	}
	for _, count := range c.ledger.active {
		for limit := range count.limits {
			if limit > 0 && count.total > limit {
				return nil
			}
		}
	}
	return c
}
