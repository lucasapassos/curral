package server

import (
	"context"
	"sync"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/policy"
)

// One ledger per gateway or coordinator, independent of worker, pool and operation. A
// statement can only add charges or tighten limits. Keep even uncapped
// users counted: a later inspection may impose their first cap.
type clusterQuotaLedger struct {
	mu     sync.Mutex
	active map[string]*clusterQuotaCount
}

type clusterQuotaCount struct {
	total  int64
	limits map[int64]int
}

type clusterQuotaLease struct {
	ledger   *clusterQuotaLedger
	user     string
	fallback int64
	held     map[string]int64 // protected by ledger.mu, nil after release
}

func (g *clusterQuotaLedger) acquire(s *Server, p *auth.Principal, l policy.Limits) (*clusterQuotaLease, bool) {
	return g.admit(quotaAdmissionFor(s, p), l)
}

type quotaAdmission struct {
	User     string `json:"user"`
	Actor    string `json:"actor"`
	Fallback int64  `json:"fallback"`
	KeyLimit int64  `json:"key_limit"`
}

func quotaAdmissionFor(s *Server, p *auth.Principal) quotaAdmission {
	a := quotaAdmission{User: userGroup(p), Fallback: s.MaxConcurrencyPerUser, KeyLimit: p.ActorMaxConcurrency}
	if p.Actor != "" {
		a.Actor = p.Actor
		a.KeyLimit = minLimit(s.MaxConcurrencyPerActor, p.ActorMaxConcurrency)
	}
	return a
}

func (g *clusterQuotaLedger) admit(a quotaAdmission, l policy.Limits) (*clusterQuotaLease, bool) {
	lease := &clusterQuotaLease{ledger: g, user: a.User, fallback: a.Fallback, held: make(map[string]int64)}
	charges := map[string]int64{a.User: a.Fallback}
	if a.Actor != "" {
		charges["actor:"+a.Actor] = a.KeyLimit
	} else {
		charges[a.User] = minLimit(a.Fallback, a.KeyLimit)
	}
	if !lease.reserve(charges, l) {
		return nil, false
	}
	return lease, true
}

func (q *clusterQuotaLease) reconcile(l policy.Limits) bool {
	return q.reserve(make(map[string]int64), l)
}

func (q *clusterQuotaLease) reserve(charges map[string]int64, l policy.Limits) bool {
	if l.MaxConcurrency < 0 {
		return false
	}
	if l.ConcurrencyGroup == "" {
		charges[q.user] = minLimit(charges[q.user], l.MaxConcurrency)
	} else {
		limit := l.MaxConcurrency
		if limit == 0 {
			limit = q.fallback
		}
		charges[policyGroup(l.ConcurrencyGroup)] = limit
	}
	g := q.ledger
	g.mu.Lock()
	defer g.mu.Unlock()
	if q.held == nil {
		return false
	}
	// Check every dimension before changing any. A less restrictive
	// statement must also respect limits held by concurrent statements.
	for key, limit := range charges {
		c := g.active[key]
		if c == nil {
			continue
		}
		n := c.total
		if old, ok := q.held[key]; ok {
			limit = minLimit(limit, old)
			charges[key] = limit
		} else {
			n++
		}
		for cap := range c.limits {
			limit = minLimit(limit, cap)
		}
		if limit > 0 && n > limit {
			return false
		}
	}
	if g.active == nil {
		g.active = make(map[string]*clusterQuotaCount)
	}
	for key, limit := range charges {
		c := g.active[key]
		if c == nil {
			c = &clusterQuotaCount{limits: make(map[int64]int)}
			g.active[key] = c
		}
		if old, ok := q.held[key]; ok {
			c.remove(old)
		}
		c.total++
		c.limits[limit]++
		q.held[key] = limit
	}
	return true
}

func (c *clusterQuotaCount) remove(limit int64) {
	c.total--
	c.limits[limit]--
	if c.limits[limit] == 0 {
		delete(c.limits, limit)
	}
}

func (q *clusterQuotaLease) release() {
	g := q.ledger
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, limit := range q.held {
		c := g.active[key]
		c.remove(limit)
		if c.total == 0 {
			delete(g.active, key)
		}
	}
	q.held = nil
}

type quotaReservation interface {
	inspect(context.Context, policy.Limits) (bool, error)
	release()
}

func (q *clusterQuotaLease) inspect(_ context.Context, l policy.Limits) (bool, error) {
	return q.reconcile(l), nil
}

type clusterQuotaKey struct{}

func withClusterQuota(ctx context.Context, lease quotaReservation) context.Context {
	return context.WithValue(ctx, clusterQuotaKey{}, lease)
}
