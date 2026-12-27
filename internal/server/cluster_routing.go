package server

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
)

const (
	historySize   = 4096
	historyTTL    = 5 * time.Minute
	recentSamples = 12
)

func capacityRouting(mode string) bool {
	return mode == "capacity" || mode == "capacity-shadow" || adaptiveRouting(mode)
}

func adaptiveRouting(mode string) bool {
	return mode == "adaptive" || mode == "adaptive-shadow"
}

// ValidateRoutingMode also accepts the zero value used by embedded servers.
func ValidateRoutingMode(mode string, dedicated, metrics bool) error {
	switch mode {
	case "", "off":
		return nil
	case "shadow", "affinity", "capacity", "capacity-shadow", "adaptive", "adaptive-shadow":
		if !dedicated || !metrics {
			return errors.New("routing preferences require dedicated pools and --metrics-listen")
		}
		return nil
	default:
		return errors.New("--routing-mode must be off, shadow, affinity, capacity-shadow, capacity, adaptive-shadow or adaptive")
	}
}

type routingSample struct {
	worker, instance string
	elapsed          time.Duration
	bytes            int64
}

type routingWindow struct {
	// Queued grants can check freshness without locking history or retaining
	// its records after eviction.
	version *atomic.Uint64
	key     [32]byte
	until   time.Time
	recent  []routingSample // newest first
}

// The FIFO uses fixed windows. A hot key cannot extend the lifetime of its
// oldest sample. Only digests, trusted worker pins and measurements survive.
type routingHistory struct {
	mu                                      sync.Mutex
	keys                                    map[[32]byte]*routingWindow
	fifo                                    list.List
	apply                                   bool
	resources                               map[string]gateway.WorkerResources
	decisions, observations, cost, capacity *prometheus.CounterVec
	adaptive                                *prometheus.CounterVec
}

func newRoutingHistory(ctx context.Context, mode string) *routingHistory {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "curral_gateway_routing" + name + "_total", Help: help}, labels)
	}
	h := &routingHistory{
		keys: make(map[[32]byte]*routingWindow), apply: mode == "affinity" || mode == "capacity" || mode == "adaptive",
		capacity:     counter("_capacity", "Capacity routing decisions at dispatch.", "class", "demand", "decision"),
		decisions:    counter("", "Affinity decisions at dispatch.", "class", "decision"),
		observations: counter("_observations", "Successful, complete executions retained for routing.", "class"),
		cost:         counter("_cost_shadow", "Simulated cost comparisons at dispatch. Never changes the selected worker.", "class", "decision"),
	}
	if adaptiveRouting(mode) {
		h.adaptive = counter("_adaptive", "Adaptive placement versus rotation and pressure effect versus static ranking.", "class", "demand", "decision", "pressure")
	}
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				h.mu.Lock()
				h.expire(time.Now())
				h.mu.Unlock()
			}
		}
	}()
	return h
}

func (h *routingHistory) evict() {
	old := h.fifo.Remove(h.fifo.Front()).(*routingWindow)
	old.version.Add(1)
	delete(h.keys, old.key)
}

func (h *routingHistory) expire(now time.Time) {
	for h.fifo.Len() > 0 && !now.Before(h.fifo.Front().Value.(*routingWindow).until) {
		h.evict()
	}
}

func routingKey(revision string, class gateway.Class, principal clusterPrincipal, q queryRequest) ([32]byte, bool) {
	shape, ok := engine.RoutingShape(q.SQL)
	if !ok {
		return [32]byte{}, false
	}
	// Pin the complete execution domain, including delegated identity and role
	// ceiling. The revision binds snapshots, policies and engine settings.
	data, err := json.Marshal([]any{revision, class, principal, q.Database, q.Format, q.MaxRows, shape})
	return sha256.Sum256(data), err == nil
}

type routingTrial struct {
	h      *routingHistory
	key    [32]byte
	class  gateway.Class
	reason string
	hint   *gateway.Preference
}

// Treat slow readers or parameter skew as uncertainty. The floors keep
// sub-millisecond timing noise and small response differences from dominating.
func stable(samples []routingSample) bool {
	if len(samples) < 3 {
		return false
	}
	lo, hi := samples[0].elapsed, samples[0].elapsed
	small, large := samples[0].bytes, samples[0].bytes
	for _, s := range samples[1:] {
		lo, hi = min(lo, s.elapsed), max(hi, s.elapsed)
		small, large = min(small, s.bytes), max(large, s.bytes)
	}
	return hi/4 <= max(lo, 2*time.Millisecond) && large/4 <= max(small, 128)
}

func (h *routingHistory) prepare(ctx context.Context, p *gatewayPool, class gateway.Class, principal clusterPrincipal, q queryRequest) (context.Context, *routingTrial) {
	key, ok := routingKey(p.revision, class, principal, q)
	if !ok {
		return ctx, nil
	}
	trial := &routingTrial{h: h, key: key, class: class, reason: "cold"}
	h.mu.Lock()
	w := h.keys[key]
	if w == nil || !time.Now().Before(w.until) || len(w.recent) < 3 {
		h.mu.Unlock()
		return ctx, trial
	}
	// Copy while locked. Another completion can shift the window in place.
	samples := [3]routingSample(w.recent[:3])
	last, until := samples[0], w.until
	version, observed := w.version, w.version.Load()
	h.mu.Unlock()
	if !stable(samples[:]) {
		trial.reason = "unstable"
		return ctx, trial
	}
	if h.resources != nil {
		return trial.prepareCapacity(ctx, p, samples, until, version, observed)
	}
	p.mu.Lock()
	n := p.nodes[last.worker]
	available := n.eligible(time.Now()) && n.pin.InstanceID == last.instance && p.pools[last.worker] == class
	var epoch uint64
	// Use the original probe's deadline even if a newer probe succeeds.
	// Long queue waits conservatively revert to ordinary rotation.
	if available {
		epoch = n.ineligible.Load()
		if lease := n.lastOK.Add(gatewayLease); lease.Before(until) {
			until = lease
		}
	}
	p.mu.Unlock()
	if !available {
		trial.reason = "blocked"
		return ctx, trial
	}
	trial.hint = &gateway.Preference{WorkerID: last.worker, Apply: h.apply, Valid: func() bool {
		return !n.retired.Load() && n.ineligible.Load() == epoch && version.Load() == observed && time.Now().Before(until)
	}}
	return gateway.WithPreference(ctx, trial.hint), trial
}

// Demand uses the median of the last three complete relay durations.
// This is a placement hint only. Never infer authorization or retry safety.
func demandFor(samples [3]routingSample) string {
	durations := [3]time.Duration{samples[0].elapsed, samples[1].elapsed, samples[2].elapsed}
	slices.Sort(durations[:])
	switch {
	case durations[1] <= 25*time.Millisecond:
		return "light"
	case durations[1] >= 100*time.Millisecond:
		return "heavy"
	default:
		return "medium"
	}
}

func (t *routingTrial) prepareCapacity(ctx context.Context, p *gatewayPool, samples [3]routingSample,
	until time.Time, version *atomic.Uint64, observed uint64) (context.Context, *routingTrial) {
	// All three samples contribute to the estimate. Bound a queued hint by
	// the earliest lease and fence every contributing instance on retirement.
	var sources [3]*gatewayNode
	var epochs [3]uint64
	p.mu.Lock()
	now := time.Now()
	for i, s := range samples {
		n := p.nodes[s.worker]
		if !n.eligible(now) || n.pin.InstanceID != s.instance || p.pools[s.worker] != t.class {
			p.mu.Unlock()
			t.reason = "blocked"
			return ctx, t
		}
		sources[i], epochs[i] = n, n.ineligible.Load()
		if lease := n.lastOK.Add(gatewayLease); lease.Before(until) {
			until = lease
		}
	}
	p.mu.Unlock()
	t.hint = &gateway.Preference{
		Resources: t.h.resources, Demand: demandFor(samples), Apply: t.h.apply,
		Valid: func() bool {
			if version.Load() != observed || !time.Now().Before(until) {
				return false
			}
			for i, n := range sources {
				if n.retired.Load() || n.ineligible.Load() != epochs[i] {
					return false
				}
			}
			return true
		},
	}
	if t.h.adaptive != nil {
		t.hint.Pressure = p.grantPressure()
	}
	return gateway.WithPreference(ctx, t.hint), t
}

func (t *routingTrial) completed(node *gatewayNode, elapsed time.Duration, size int64) {
	h := t.h
	h.mu.Lock()
	now := time.Now()
	h.expire(now)
	w := h.keys[t.key]
	if w == nil {
		if len(h.keys) >= historySize {
			h.evict()
		}
		w = &routingWindow{key: t.key, until: now.Add(historyTTL), recent: make([]routingSample, 0, recentSamples), version: new(atomic.Uint64)}
		h.keys[t.key] = w
		h.fifo.PushBack(w)
	}
	w.version.Add(1)
	if len(w.recent) < recentSamples {
		w.recent = append(w.recent, routingSample{})
	}
	copy(w.recent[1:], w.recent)
	w.recent[0] = routingSample{node.pin.WorkerID, node.pin.InstanceID, elapsed, size}
	h.mu.Unlock()
	h.observations.WithLabelValues(string(t.class)).Inc()
}

func (t *routingTrial) dispatched(p *gatewayPool, selected *gatewayNode) {
	decision := t.reason
	if t.hint != nil {
		decision = t.hint.Decision
	}
	if t.h.resources != nil {
		demand := "unknown"
		if t.hint != nil {
			demand = t.hint.Demand
		}
		if t.h.adaptive != nil {
			pressure := "skipped"
			if t.hint != nil && t.hint.PressureDecision != "" {
				pressure = t.hint.PressureDecision
			}
			t.h.adaptive.WithLabelValues(string(t.class), demand, decision, pressure).Inc()
		} else {
			t.h.capacity.WithLabelValues(string(t.class), demand, decision).Inc()
		}
		return
	}
	t.h.decisions.WithLabelValues(string(t.class), decision).Inc()
	t.h.cost.WithLabelValues(string(t.class), t.simulateCost(p, selected)).Inc()
}

// Compare like-for-like medians without reserving a second slot. Occupancy
// is sampled after the real grant and may change during this simulation.
func (t *routingTrial) simulateCost(p *gatewayPool, selected *gatewayNode) string {
	if t.hint == nil || !t.hint.Valid() {
		return "insufficient"
	}
	t.h.mu.Lock()
	w := t.h.keys[t.key]
	var samples []routingSample
	if w != nil && time.Now().Before(w.until) {
		samples = slices.Clone(w.recent)
	}
	t.h.mu.Unlock()
	if len(samples) < 6 || !stable(samples) {
		return "insufficient"
	}
	byWorker := make(map[string][]routingSample)
	for _, s := range samples {
		if len(byWorker[s.worker]) < 3 {
			byWorker[s.worker] = append(byWorker[s.worker], s)
		}
	}
	median := func(records []routingSample, n *gatewayNode) time.Duration {
		if len(records) < 3 || n == nil {
			return 0
		}
		var times [3]time.Duration
		for i, s := range records {
			if s.instance != n.pin.InstanceID {
				return 0
			}
			times[i] = s.elapsed
		}
		slices.Sort(times[:])
		return times[1]
	}
	baseline := median(byWorker[selected.pin.WorkerID], selected)
	if baseline == 0 {
		return "insufficient"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	decision := "insufficient"
	now := time.Now()
	for id, records := range byWorker {
		n := p.nodes[id]
		if n == selected || !n.eligible(now) || p.pools[id] != t.class || p.scheduler.InFlight(id) >= n.pin.Capacity {
			continue
		}
		if candidate := median(records, n); candidate > 0 {
			if candidate <= baseline-baseline/5 && candidate < baseline {
				return "would_change"
			}
			decision = "keep"
		}
	}
	return decision
}
