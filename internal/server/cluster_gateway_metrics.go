package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/lucasapassos/curral/internal/gateway"
)

type gatewayAuthResponse struct {
	http.ResponseWriter
	status int
}

func (w *gatewayAuthResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

type gatewayFirstWrite struct {
	http.ResponseWriter
	arrived time.Time
	first   time.Duration
	class   gateway.Class
	metrics *gatewayMetrics
}

func (w *gatewayFirstWrite) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gatewayFirstWrite) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 && w.first == 0 {
		w.first = time.Since(w.arrived)
		if w.metrics != nil {
			w.metrics.duration.WithLabelValues(string(w.class), "first_byte").Observe(w.first.Seconds())
		}
	}
	return n, err
}

// Worker labels come from the fixed pool map, never from requests or
// dynamically discovered instances. Client identities never appear.
type gatewayMetrics struct {
	saturated, accepted prometheus.Counter
	handler             http.Handler
	duration            *prometheus.HistogramVec
	requests            *prometheus.CounterVec
}

func newGatewayMetrics(pool *gatewayPool, routing *routingHistory) *gatewayMetrics {
	snapshot := pool.snapshot
	reg := prometheus.NewRegistry()
	if r := pool.recovery; r != nil {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "curral_gateway_journal_pending", Help: "Unresolved journal entries blocking gateway admission.",
		}, func() float64 { return float64(r.count()) }), prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "curral_gateway_journal_recovered_total", Help: "Quota journal entries reconciled after restart or ambiguous release.",
		}, func() float64 { return float64(r.recovered.Load()) }), prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "curral_gateway_journal_failed", Help: "Persistent journal I/O failure blocking admission.",
		}, func() float64 {
			if r.failed.Load() {
				return 1
			}
			return 0
		}))
	}
	if routing != nil {
		reg.MustRegister(routing.decisions, routing.observations, routing.cost, routing.capacity)
		if routing.adaptive != nil {
			reg.MustRegister(routing.adaptive)
		}
	}
	m := &gatewayMetrics{
		saturated: prometheus.NewCounter(prometheus.CounterOpts{Name: "curral_gateway_peer_local_saturated_total", Help: "Eligible public reads finding all healthy local class slots occupied."}),
		accepted:  prometheus.NewCounter(prometheus.CounterOpts{Name: "curral_gateway_peer_accepted_total", Help: "Incoming peer reads admitted to worker dispatch after quota and audit reservation."}),
		handler:   promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "curral_gateway_requests_total", Help: "Admission attempts by final gateway status, including pre-dispatch refusals.",
		}, []string{"class", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "curral_gateway_duration_seconds", Help: "Seconds waiting for admission, or from arrival to first body write or request completion.",
		}, []string{"class", "stage"}),
	}
	reg.MustRegister(m.saturated, m.accepted, m.requests, m.duration, collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "curral_gateway_uncertain_pending", Help: "Unconfirmed reservations awaiting cancellation or worker exit proof.",
	}, func() float64 {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		pending := 0
		for _, n := range pool.nodes {
			pending += len(n.pending)
		}
		return float64(pending)
	}), prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "curral_gateway_uncertain_recovered_total", Help: "Unconfirmed reservations released through worker exit proof.",
	}, func() float64 { return float64(pool.recovered.Load()) }))
	if len(pool.pools) > 0 {
		reg.MustRegister(&inventoryCollector{pool: pool})
	}
	gauge := func(name, help string, labels prometheus.Labels, value func(gateway.Snapshot) int) {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "curral_gateway_" + name, Help: help, ConstLabels: labels},
			func() float64 { return float64(value(snapshot())) }))
	}
	gauge("ready_workers", "Eligible worker count.", nil, func(s gateway.Snapshot) int { return s.ReadyWorkers })
	gauge("capacity", "Total slots on eligible workers.", nil, func(s gateway.Snapshot) int { return s.Capacity })
	gauge("degraded", "A class reservation is unmet or a dedicated pool is unavailable.", nil, func(s gateway.Snapshot) int {
		if s.Degraded {
			return 1
		}
		return 0
	})
	for class := range pool.scheduler.Snapshot().Active {
		labels := prometheus.Labels{"class": string(class)}
		gauge("pool_capacity", "Healthy slots dedicated to this class, zero for shared workers.", labels, func(s gateway.Snapshot) int { return s.PoolCapacity[class] })
		gauge("active", "Occupied slots including unconfirmed executions.", labels, func(s gateway.Snapshot) int { return s.Active[class] })
		gauge("queued", "Requests waiting for admission.", labels, func(s gateway.Snapshot) int { return s.Queued[class] })
	}
	return m
}

var (
	inventoryDesc    = prometheus.NewDesc("curral_gateway_inventory_generation", "Accepted worker inventory generation.", nil, nil)
	workerReadyDesc  = prometheus.NewDesc("curral_gateway_worker_ready", "Worker is eligible for new requests.", []string{"worker"}, nil)
	workerActiveDesc = prometheus.NewDesc("curral_gateway_worker_active", "Outstanding worker reservations including uncertain executions.", []string{"worker"}, nil)
)

func workerGauge(name, help string) *prometheus.Desc {
	return prometheus.NewDesc("curral_gateway_worker_"+name, help, []string{"worker"}, nil)
}

var (
	pressureValid     = workerGauge("pressure_valid", "Fresh telemetry from this eligible worker.")
	pressureHot       = workerGauge("pressure_hot", "At least one pressure threshold was reached.")
	pressureCPU       = workerGauge("cpu_ratio", "CPU usage relative to the cgroup quota.")
	pressureMemory    = workerGauge("memory_ratio", "Memory usage relative to the cgroup limit.")
	pressureAvailable = workerGauge("memory_headroom_bytes", "Bytes remaining below the cgroup memory limit.")
	pressureSpill     = workerGauge("spill_ratio", "Temporary file sizes relative to the DuckDB temporary space budget.")
	pressureBytes     = workerGauge("spill_bytes", "Logical size of files in the worker spill directory.")
)

type inventoryCollector struct{ pool *gatewayPool }

func (*inventoryCollector) Describe(out chan<- *prometheus.Desc) {
	out <- inventoryDesc
	out <- workerReadyDesc
	out <- workerActiveDesc
	for _, d := range []*prometheus.Desc{pressureValid, pressureHot, pressureCPU, pressureMemory, pressureAvailable, pressureSpill, pressureBytes} {
		out <- d
	}
}

func (c *inventoryCollector) Collect(out chan<- prometheus.Metric) {
	// Read the generation and every drained worker under one membership
	// lock. Do not block membership changes while exporting the sample.
	p := c.pool
	type sample struct {
		id            string
		ready, active float64
		pressure      *workerPressure
	}
	samples := make([]sample, 0, len(p.pools))
	p.mu.Lock()
	gen := p.desired.Generation
	now := time.Now()
	for id := range p.pools {
		item := sample{id: id, active: float64(p.scheduler.InFlight(id))}
		if p.nodes[id].eligible(now) {
			item.ready = 1
			item.pressure = p.nodes[id].pressure
		}
		samples = append(samples, item)
	}
	p.mu.Unlock()
	// Float64 loses integer precision beyond this point. Never report a
	// rounded generation as proof of a completed inventory update.
	if gen <= 1<<53-1 {
		out <- prometheus.MustNewConstMetric(inventoryDesc, prometheus.GaugeValue, float64(gen))
	}
	for _, item := range samples {
		out <- prometheus.MustNewConstMetric(workerReadyDesc, prometheus.GaugeValue, item.ready, item.id)
		out <- prometheus.MustNewConstMetric(workerActiveDesc, prometheus.GaugeValue, item.active, item.id)
		if len(p.resources) == 0 {
			continue
		}
		emit := func(desc *prometheus.Desc, value float64) {
			out <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, item.id)
		}
		s := item.pressure
		if !s.fresh(now) {
			emit(pressureValid, 0)
			continue
		}
		emit(pressureValid, 1)
		hot := 0.
		if s.hot() {
			hot = 1
		}
		emit(pressureHot, hot)
		emit(pressureCPU, s.cpu)
		emit(pressureMemory, s.memory)
		emit(pressureAvailable, float64(s.available))
		emit(pressureSpill, s.spill)
		emit(pressureBytes, float64(s.spillBytes))
	}
}

func (m *gatewayMetrics) observe(class gateway.Class, wait, total time.Duration, status int) {
	if m == nil {
		return
	}
	m.duration.WithLabelValues(string(class), "queue").Observe(wait.Seconds())
	m.duration.WithLabelValues(string(class), "total").Observe(total.Seconds())
	m.requests.WithLabelValues(string(class), strconv.Itoa(status)).Inc()
}
