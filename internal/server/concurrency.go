package server

import (
	"context"
	"fmt"
	"sync"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/policy"
)

func userGroup(p *auth.Principal) string {
	if p.Actor != "" {
		// An asserted subject is local to the actor that asserted it.
		return fmt.Sprintf("delegated:%q:%s", p.Actor, p.IdentityKey())
	}
	return "user:" + p.IdentityKey()
}

func policyGroup(name string) string { return "policy:" + name }

func (s *Server) concurrencyLimit(p *auth.Principal, limits policy.Limits) int64 {
	max := limits.MaxConcurrency
	if max == 0 {
		max = s.MaxConcurrencyPerUser
	}
	if p.Actor == "" {
		max = minLimit(max, p.ActorMaxConcurrency)
	}
	return max
}

// admissionLimits supplies only principal information for query admission.
// Statement-dependent limits are evaluated again after inspection.
func admissionLimits(ctx context.Context, pol *policy.Policy, p *auth.Principal, listing bool) (policy.Limits, error) {
	if pol == nil {
		return policy.Limits{}, nil
	}
	in := map[string]any{
		"user": p.Name, "roles": p.Roles,
		"tables": []string{}, "targets": []string{}, "functions": []string{},
		"databases": []string{}, "resolved": true,
	}
	if listing {
		in["statement_type"] = "SELECT"
	}
	queryPolicyIdentity(in, p)
	return pol.Limits(ctx, in)
}

// groupSlots counts running queries per concurrency group (a user, or a
// group named by the policy) so one caller cannot occupy every engine slot.
type groupSlots struct {
	mu     sync.Mutex
	active map[string]int
}

// tryAcquire takes a slot for group if fewer than max are in use. It never
// waits: a caller over its share is refused instead of holding a global
// slot and a transaction while it queues.
func (g *groupSlots) tryAcquire(group string, max int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		g.active = map[string]int{}
	}
	if int64(g.active[group]) >= max {
		return false
	}
	g.active[group]++
	return true
}

func (g *groupSlots) release(group string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active[group] <= 1 {
		delete(g.active, group)
		return
	}
	g.active[group]--
}

// withinLimit checks whether group (which the caller already holds a slot in)
// is still at or below max. If not, it releases the caller's slot and returns
// false.
func (g *groupSlots) withinLimit(group string, max int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if int64(g.active[group]) <= max {
		return true
	}
	if g.active[group] <= 1 {
		delete(g.active, group)
	} else {
		g.active[group]--
	}
	return false
}

// running is the number of groups with queries in flight.
func (g *groupSlots) running() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.active)
}
