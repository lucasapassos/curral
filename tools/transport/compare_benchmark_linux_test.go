package transport

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func BenchmarkCompareTransport(b *testing.B) {
	const rows = 1 << 18
	for _, format := range []string{"arrow", "ndjson"} {
		b.Run(format, func(b *testing.B) {
			for _, protocol := range []string{"http", "grpc"} {
				b.Run(protocol, func(b *testing.B) {
					b.Run("fast", func(b *testing.B) {
						benchmarkCompareTransfer(b, format, protocol, rows, 0)
					})
					b.Run("slow", func(b *testing.B) {
						benchmarkCompareTransfer(b, format, protocol, rows, time.Millisecond)
					})
				})
			}
		})
	}
}

func benchmarkCompareTransfer(b *testing.B, format, protocol string, rows int, pause time.Duration) {
	payload := makeComparePayload(b, format, rows)
	if len(payload) > compareMinCap {
		b.Fatalf("fixture has %d bytes, exceeds comparison ceiling %d", len(payload), compareMinCap)
	}
	digest := sha256.Sum256(payload)
	lab := openCompareLab(b, protocol, payload)
	buffer := make([]byte, compareReadSize)
	transfer := func() compareTransfer {
		ctx, cancel := context.WithTimeout(b.Context(), compareTimeout)
		defer cancel()
		result, err := readCompareStream(ctx, lab, len(payload), buffer, pause)
		if err != nil {
			b.Fatal(err)
		}
		if result.digest != digest {
			b.Fatalf("SHA-256 = %x, want %x", result.digest, digest)
		}
		return result
	}
	transfer()

	before := compareProcessUsage(b)
	var first, last, complete time.Duration
	for b.Loop() {
		result := transfer()
		first += result.firstByte
		last += result.lastByte
		complete += result.complete
	}
	after := compareProcessUsage(b)
	repetitions := float64(b.N)
	metrics := map[string]float64{
		"first-byte-ns/op":      float64(first.Nanoseconds()) / repetitions,
		"last-byte-ns/op":       float64(last.Nanoseconds()) / repetitions,
		"complete-ns/op":        float64(complete.Nanoseconds()) / repetitions,
		"payload-MiB/s":         float64(len(payload)) * repetitions / complete.Seconds() / (1 << 20),
		"payload-B/op":          float64(len(payload)),
		"rows/op":               float64(rows),
		"lab-cpu-ns/op":         float64((after.cpu - before.cpu).Nanoseconds()) / repetitions,
		"lab-rss-before-B":      float64(before.rss),
		"lab-rss-after-B":       float64(after.rss),
		"process-peak-before-B": float64(before.peak),
		"process-peak-after-B":  float64(after.peak),
	}
	for name, value := range metrics {
		b.ReportMetric(value, name)
	}
	record, err := json.Marshal(struct {
		Scenario string             `json:"scenario"`
		Runs     int                `json:"runs"`
		SHA256   string             `json:"payload_sha256"`
		Metrics  map[string]float64 `json:"metrics"`
	}{b.Name(), b.N, fmt.Sprintf("%x", digest), metrics})
	if err != nil {
		b.Fatalf("encode transport result: %v", err)
	}
	b.Logf("transport_result %s", record)
}

type compareUsage struct {
	cpu  time.Duration
	rss  int64
	peak int64
}

func compareProcessUsage(b *testing.B) compareUsage {
	b.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		b.Fatalf("get process usage: %v", err)
	}
	stat, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		b.Fatalf("read process RSS: %v", err)
	}
	fields := strings.Fields(string(stat))
	if len(fields) < 2 {
		b.Fatal("read process RSS: missing resident page count")
	}
	rssPages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		b.Fatal(fmt.Errorf("parse resident page count: %w", err))
	}
	return compareUsage{
		cpu:  time.Duration(usage.Utime.Nano() + usage.Stime.Nano()),
		rss:  rssPages * int64(os.Getpagesize()),
		peak: int64(usage.Maxrss) * 1024,
	}
}
