// Package telemetry samples worker resource use outside the request path.
package telemetry

import (
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// MaxAge bounds both sample freshness and the CPU averaging interval.
const MaxAge = 3 * time.Second

type Sample struct {
	At               time.Time
	CPUPerMille      int
	MemoryBytes      uint64
	MemoryLimitBytes uint64
	SpillBytes       uint64
}

type reading struct {
	Sample
	group                string
	usage, quota, period uint64
}

// Start returns a snapshot reader. CPU needs two consecutive valid observations.
// Cancel ctx to stop sampling.
func Start(ctx context.Context, spillDir string) func() (Sample, bool) {
	var latest atomic.Pointer[Sample]
	if runtime.GOOS == "linux" && spillDir != "" {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			var prev reading
			for ctx.Err() == nil {
				current := observe("/proc/self/cgroup", "/sys/fs/cgroup", spillDir)
				latest.Store(delta(prev, current))
				prev = current
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	return func() (Sample, bool) {
		if ctx.Err() != nil {
			return Sample{}, false
		}
		return fresh(latest.Load(), time.Now())
	}
}

func fresh(s *Sample, now time.Time) (Sample, bool) {
	if s == nil || now.Before(s.At) || now.Sub(s.At) > MaxAge {
		return Sample{}, false
	}
	return *s, true
}

func delta(prev, cur reading) *Sample {
	elapsed := cur.At.Sub(prev.At)
	if prev.At.IsZero() || cur.At.IsZero() || elapsed <= 0 || elapsed > MaxAge || prev.group != cur.group ||
		prev.quota != cur.quota || prev.period != cur.period || cur.usage < prev.usage {
		return nil
	}
	used := float64(cur.usage-prev.usage) / 1e6
	capacity := elapsed.Seconds() * float64(cur.quota) / float64(cur.period)
	cur.CPUPerMille = int(math.Round(min(1000, 1000*used/capacity)))
	return &cur.Sample
}

// The unified hierarchy is relative to the process's cgroup namespace.
// Never substitute the mount root for an inaccessible host membership.
func membership(proc string) string {
	data, err := os.ReadFile(proc)
	if err != nil {
		return ""
	}
	var group string
	for line := range strings.Lines(string(data)) {
		path, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "0::")
		if !ok {
			continue
		}
		if group != "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return ""
		}
		group = path
	}
	return group
}

func observe(proc, mount, spill string) reading {
	group := membership(proc)
	if group == "" {
		return reading{}
	}
	root, err := os.OpenRoot(mount)
	if err != nil {
		return reading{}
	}
	defer root.Close()
	dir, err := root.OpenRoot("." + group)
	if err != nil {
		return reading{}
	}
	defer dir.Close()
	fields := func(name string) []string {
		data, err := dir.ReadFile(name)
		if err != nil {
			return nil
		}
		return strings.Fields(string(data))
	}
	cpu, mem, limit := fields("cpu.max"), fields("memory.current"), fields("memory.max")
	if len(cpu) != 2 || len(mem) != 1 || len(limit) != 1 {
		return reading{}
	}
	var r reading
	r.group = group
	// Invalid or overflowing quotas are unusable, just like a zero limit.
	if r.quota, err = strconv.ParseUint(cpu[0], 10, 64); err != nil || r.quota == 0 {
		return reading{}
	}
	if r.period, err = strconv.ParseUint(cpu[1], 10, 64); err != nil || r.period == 0 {
		return reading{}
	}
	if r.MemoryLimitBytes, err = strconv.ParseUint(limit[0], 10, 64); err != nil || r.MemoryLimitBytes == 0 {
		return reading{}
	}
	if r.MemoryBytes, err = strconv.ParseUint(mem[0], 10, 64); err != nil {
		return reading{}
	}
	stat, err := dir.ReadFile("cpu.stat")
	if err != nil {
		return reading{}
	}
	r.At = time.Now()
	found := false
	for line := range strings.Lines(string(stat)) {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "usage_usec" {
			continue
		}
		if found || len(f) != 2 {
			return reading{}
		}
		r.usage, err = strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return reading{}
		}
		found = true
	}
	if !found {
		return reading{}
	}
	size, ok := spillSize(spill, maxEntries)
	if !ok {
		return reading{}
	}
	r.SpillBytes = size
	return r
}

const maxEntries = 4096

// DuckDB writes directly into its private directory. Bound all entries,
// including skipped ones, and never report a partial total.
func spillSize(path string, limit int) (uint64, bool) {
	info, err := os.Lstat(filepath.Clean(path))
	if err != nil || !info.IsDir() {
		return 0, false
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return 0, false
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return 0, false
	}
	dir, err := root.Open(".")
	if err != nil {
		return 0, false
	}
	defer dir.Close()
	names, err := dir.Readdirnames(limit + 1)
	if (err != nil && err != io.EOF) || len(names) > limit {
		return 0, false
	}
	var total uint64
	for _, name := range names {
		file, err := root.Lstat(name)
		if err != nil {
			return 0, false
		}
		if !file.Mode().IsRegular() {
			continue
		}
		size := uint64(file.Size())
		if file.Size() < 0 || size > math.MaxUint64-total {
			return 0, false
		}
		total += size
	}
	return total, true
}
