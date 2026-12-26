package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

func benchQuery(b *testing.B, body string) {
	ts, _ := newServerWithAudit(b, "")
	h := lastServer.Handler()
	_ = ts
	b.ReportAllocs()
	var bytes int64
	for b.Loop() {
		req := httptest.NewRequest("POST", "/v1/query", strings.NewReader(body))
		req.SetBasicAuth("analyst", "analyst-pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		bytes = int64(rec.Body.Len())
	}
	b.SetBytes(bytes)
}

func BenchmarkSelect1(b *testing.B) { benchQuery(b, `{"sql":"SELECT 1"}`) }
func BenchmarkPointLookup(b *testing.B) {
	benchQuery(b, `{"sql":"SELECT id, amount FROM orders WHERE id = 2"}`)
}

// BenchmarkProtectedHTTP measures a warm point lookup over loopback HTTP.
// Use -cpu=8 for eight clients in the parallel cases.
func BenchmarkProtectedHTTP(b *testing.B) {
	for _, mode := range []struct {
		name      string
		rls, mask bool
	}{
		{"plain", false, false},
		{"rls", true, false},
		{"mask", false, true},
		{"both", true, true},
	} {
		for _, parallel := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/parallel=%t", mode.name, parallel), func(b *testing.B) {
				ts, _ := newServerWithAudit(b, "", func(s *Server) {
					dir := b.TempDir()
					if mode.rls {
						file := filepath.Join(dir, "rls.yaml")
						if err := os.WriteFile(file, []byte("tables:\n  sales.main.orders:\n    rules: [{roles: [analyst], where: 'id > 0'}]\n"), 0o600); err != nil {
							b.Fatal(err)
						}
						rules, err := rls.Load(file)
						if err != nil {
							b.Fatal(err)
						}
						s.SetRowFilters(rules)
					}
					file := filepath.Join(dir, "policy.rego")
					rego := "package curral\nallow := true\n"
					queries := policy.Queries{Allow: "data.curral.allow"}
					if mode.mask {
						rego += "masks := {\"sales.main.orders\": {\"amount\": \"null\"}}\n"
						queries.Masks = "data.curral.masks"
					}
					if err := os.WriteFile(file, []byte(rego), 0o600); err != nil {
						b.Fatal(err)
					}
					pol, err := policy.LoadQueries(context.Background(), []string{file}, queries)
					if err != nil {
						b.Fatal(err)
					}
					s.SetPolicy(pol)
				})
				client := ts.Client()
				point := func() error {
					req, err := http.NewRequest("POST", ts.URL+"/v1/query", strings.NewReader(`{"sql":"SELECT id, amount FROM orders WHERE id = 2"}`))
					if err != nil {
						return err
					}
					req.SetBasicAuth("analyst", "analyst-pw")
					resp, err := client.Do(req)
					if err != nil {
						return err
					}
					defer resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						body, _ := io.ReadAll(resp.Body)
						return fmt.Errorf("HTTP %d: %s", resp.StatusCode, body)
					}
					_, err = io.Copy(io.Discard, resp.Body)
					return err
				}
				for range 32 {
					if err := point(); err != nil {
						b.Fatal(err)
					}
				}
				if parallel {
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							if err := point(); err != nil {
								b.Error(err)
								return
							}
						}
					})
					b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
					return
				}
				var times []time.Duration
				for b.Loop() {
					start := time.Now()
					if err := point(); err != nil {
						b.Fatal(err)
					}
					times = append(times, time.Since(start))
				}
				slices.Sort(times)
				b.ReportMetric(float64(times[len(times)/2])/float64(time.Millisecond), "ms/p50")
			})
		}
	}
}
func BenchmarkLargeCSV(b *testing.B) {
	benchQuery(b, `{"sql":"SELECT range AS id, range * 1.5 AS v, 'name-' || range AS s, DATE '2026-01-01' + (range % 365)::INT AS d FROM range(1000000)","format":"csv"}`)
}
func BenchmarkLargeJSON(b *testing.B) {
	benchQuery(b, `{"sql":"SELECT range AS id, range * 1.5 AS v, 'name-' || range AS s, DATE '2026-01-01' + (range % 365)::INT AS d FROM range(1000000)","format":"json"}`)
}

func BenchmarkLargeArrow(b *testing.B) {
	if !engine.ArrowAvailable {
		b.Skip("build with -tags duckdb_arrow")
	}
	benchQuery(b, `{"sql":"SELECT range AS id, range * 1.5 AS v, 'name-' || range AS s, DATE '2026-01-01' + (range % 365)::INT AS d FROM range(1000000)","format":"arrow"}`)
}
