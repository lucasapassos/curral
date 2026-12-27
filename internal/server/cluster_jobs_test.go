package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/partition"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestPartitionJobFailure(t *testing.T) {
	for _, mode := range []string{"timeout", "disconnect", "wrong-proof", "missing-completion", "duplicate", "malformed", "error-trailer", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			started, cancelled := make(chan string, 4), make(chan string, 4)
			deadlines := make(chan int64, 2)
			cfg, _ := poolTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/readyz":
					writeJSON(w, 200, clusterReady{Version: clusterVersion, Revision: strings.Repeat("a", 64), InstanceID: strings.Repeat("b", 32), WorkerID: "one", Capacity: 2})
					return
				case "/internal/v1/cancel":
					var ticket clusterTicket
					if json.NewDecoder(r.Body).Decode(&ticket) != nil {
						t.Error("cancel ticket")
						return
					}
					cancelled <- ticket.RequestID
					writeJSON(w, 200, clusterCancelled{ticket.InstanceID, ticket.RequestID})
					return
				}
				var c clusterCall
				var a fragmentArgs
				if json.NewDecoder(r.Body).Decode(&c) != nil || c.Op != "partition" || json.Unmarshal(c.Args, &a) != nil || a.JobID == "" || c.RequestID == a.JobID {
					t.Error("fragment request")
					return
				}
				started <- c.RequestID
				if mode == "timeout" {
					if a.Timeout != time.Second {
						t.Error("missing policy limit")
					}
					deadlines <- c.DeadlineMS
					if a.Index == 0 {
						time.Sleep(50 * time.Millisecond)
					}
				}
				if mode == "disconnect" || mode == "timeout" && a.Index == 1 {
					select {
					case <-r.Context().Done():
					case <-time.After(4 * time.Second):
						t.Error("worker request not cancelled")
					}
					return
				}
				proof := strings.Repeat("1", 64)
				if mode == "wrong-proof" && a.Index == 1 {
					proof = strings.Repeat("2", 64)
				}
				w.Header().Set(partitionPolicyHeader, proof)
				w.Header().Set("Trailer", "X-Curral-Complete, X-Curral-Row-Count, X-Curral-Error")
				row := fmt.Sprintf(`{"rows_count":"1","values_count":"1","total":"12","fragment":"%d"}`, a.Index)
				if a.Index == 1 {
					switch mode {
					case "duplicate":
						row = strings.Replace(row, `"fragment":"1"`, `"fragment":"0"`, 1)
					case "malformed":
						row += row
					case "oversized":
						row += strings.Repeat(" ", 4096)
					}
				}
				fmt.Fprintln(w, row)
				w.Header().Set("X-Curral-Row-Count", "1")
				if mode == "error-trailer" && a.Index == 1 {
					w.Header().Set("X-Curral-Error", "row limit reached")
				}
				if mode != "missing-completion" || a.Index != 1 {
					w.Header().Set("X-Curral-Complete", c.InstanceID+"/"+c.RequestID)
				}
			})
			cfg.QueryTimeout = 6 * time.Second
			cfg.Admission.Pools = map[string]gateway.Class{"one": gateway.Batch, "two": gateway.Interactive}
			cfg.PartitionJobs = map[string]partition.Job{"j": {Name: "j", Database: "db", Schema: "main", Table: "t", Key: "id", Value: "n", Cuts: []int64{0}, Parallelism: 2}}
			if mode == "timeout" {
				job := cfg.PartitionJobs["j"]
				job.Parallelism = 1
				cfg.PartitionJobs["j"] = job
			}
			token, hash, err := auth.NewAPIKey()
			if err != nil {
				t.Fatal(err)
			}
			cfg.Users = &config.Users{APIKeys: []config.APIKey{{Name: "reader", KeyHash: hash}}}
			path := filepath.Join(t.TempDir(), "route.rego")
			module := "package curral\nallow := true\npool := \"batch\"\n"
			if mode == "timeout" {
				module += `limits := {"timeout":"1s"} if input.statement_type == "SELECT"`
			}
			if err := os.WriteFile(path, []byte(module), 0600); err != nil {
				t.Fatal(err)
			}
			pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{Allow: "data.curral.allow", Pool: "data.curral.pool", Limits: "data.curral.limits"})
			if err != nil {
				t.Fatal(err)
			}
			log, err := audit.Open(filepath.Join(t.TempDir(), "audit.jsonl"), 64, slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			s := &Server{MaxBody: 4096, Log: slog.Default(), Audit: log, AuditSQL: AuditSQLHash}
			s.SetAuth(auth.New(cfg.Users, time.Minute))
			s.SetPolicy(pol)
			h, err := s.GatewayHandler(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "POST", "/v1/jobs", strings.NewReader(`{"job":"j"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(rec, req) }()
			wait := func(ch chan string) string {
				select {
				case id := <-ch:
					return id
				case <-time.After(3 * time.Second):
					t.Fatal("missing fragment or cancel")
					return ""
				}
			}
			if mode == "disconnect" {
				ids := map[string]bool{wait(started): true, wait(started): true}
				cancel()
				if len(ids) != 2 {
					t.Fatal("repeated id")
				}
				delete(ids, wait(cancelled))
				delete(ids, wait(cancelled))
				if len(ids) != 0 {
					t.Fatal("wrong cancellations")
				}
			}
			<-done
			if mode == "timeout" && (rec.Code != 504 || len(deadlines) != 2 || <-deadlines != <-deadlines) {
				t.Fatal("expected one deadline for both waves", rec.Code)
			}
			if rec.Code < 400 || strings.Contains(rec.Body.String(), "total") || rec.Header().Get(partitionPolicyHeader) != "" {
				t.Fatalf("unsafe response %d %s", rec.Code, rec.Body)
			}
			<-s.DrainRequests()
		})
	}
}
