package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/telemetry"
)

const (
	pressureHeader = "X-Curral-Pressure"
	pressureTTL    = 5 * time.Second
)

// Measurements accompany only the authenticated readiness response. Keep the
// process pin independent of volatile values and never compare wall clocks.
func setPressureHeader(header http.Header, s telemetry.Sample) {
	age := time.Since(s.At)
	if age < 0 || age > telemetry.MaxAge || s.CPUPerMille < 0 || s.CPUPerMille > 1000 || s.MemoryLimitBytes == 0 {
		return
	}
	ms := (age + time.Millisecond - 1) / time.Millisecond
	header.Set(pressureHeader, fmt.Sprintf("1:%d:%d:%d:%d:%d", ms, s.CPUPerMille, s.MemoryBytes, s.MemoryLimitBytes, s.SpillBytes))
}

type workerPressure struct {
	until                 time.Time
	cpu, memory, spill    float64
	available, spillBytes uint64
}

func (s *workerPressure) fresh(now time.Time) bool {
	return s != nil && now.Before(s.until)
}

func (s *workerPressure) hot() bool {
	return s.cpu >= .90 || s.memory >= .85 || s.spill >= .75
}

func parsePressure(headers http.Header, started time.Time, profile gateway.WorkerResources) *workerPressure {
	values := headers.Values(pressureHeader)
	if profile.TempMiB <= 0 || len(values) != 1 || len(values[0]) > 96 {
		return nil
	}
	fields := strings.Split(values[0], ":")
	if len(fields) != 6 || fields[0] != "1" {
		return nil
	}
	var v [5]uint64
	for i, field := range fields[1:] {
		n, err := strconv.ParseUint(field, 10, 63)
		if err != nil || strconv.FormatUint(n, 10) != field {
			return nil
		}
		v[i] = n
	}
	age, cpu, used, limit, spill := v[0], v[1], v[2], v[3], v[4]
	if age > uint64(telemetry.MaxAge/time.Millisecond) || cpu > 1000 || limit == 0 {
		return nil
	}
	// Charge the full probe round trip to the age. Linux may temporarily
	// report usage above memory.max. In that case there is no headroom.
	return &workerPressure{
		until:      started.Add(pressureTTL - time.Duration(age)*time.Millisecond),
		cpu:        float64(cpu) / 1000,
		memory:     float64(used) / float64(limit),
		spill:      float64(spill) / (float64(profile.TempMiB) * (1 << 20)),
		available:  limit - min(used, limit),
		spillBytes: spill,
	}
}

type pressureView map[string]*workerPressure

// One snapshot per grant. A queued hint observes the latest complete view
// when it first needs pressure, without taking the membership lock.
func (p *gatewayPool) grantPressure() func(string) (bool, bool) {
	var view pressureView
	var now time.Time
	return func(id string) (bool, bool) {
		if now.IsZero() {
			if published := p.pressures.Load(); published != nil {
				view = *published
			}
			now = time.Now()
		}
		s := view[id]
		if !s.fresh(now) {
			return false, false
		}
		return s.hot(), true
	}
}
