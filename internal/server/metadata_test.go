package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestDryRunDeniedViewOmitsExpansion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	ts, writer := newServerWithAudit(t, path)
	defer writer.Close()
	if r := do(t, ts, "admin", `{"sql":"CREATE VIEW pay AS SELECT name FROM salaries, range(1)"}`); r.status != 200 {
		t.Fatalf("create view: %d %s", r.status, r.body)
	}
	for _, col := range []string{"name", "missing"} {
		r := do(t, ts, "analyst", `{"sql":"SELECT `+col+` FROM pay","dry_run":true}`)
		if r.status != 200 || !strings.Contains(r.body, `"decision":"deny"`) ||
			!strings.Contains(r.body, "pay") || strings.Contains(r.body, "salaries") || strings.Contains(r.body, "range") {
			t.Fatalf("denied dry run: %d %s", r.status, r.body)
		}
	}
	writer.Close()
	for _, ev := range readAudit(t, path) {
		if ev.Event == "dry_run" && strings.Contains(strings.Join(ev.Tables, ","), "salaries") &&
			strings.Contains(strings.Join(ev.Functions, ","), "range") {
			return
		}
	}
	t.Fatal("audit lost the inspected view expansion")
}

func TestAllowedDryRunHidesSourcesOutsideViewGrant(t *testing.T) {
	ts := newServer(t)
	if r := do(t, ts, "admin", `{"sql":"CREATE VIEW pay AS SELECT name FROM salaries, range(1)"}`); r.status != 200 {
		t.Fatalf("create view: %d %s", r.status, r.body)
	}
	loadAdmissionPolicy(t, lastServer, `default allow := false
allow if "admin" in input.roles
allow if input.sql == "SELECT name FROM pay"`)
	r := do(t, ts, "analyst", `{"sql":"SELECT name FROM pay","dry_run":true}`)
	if r.status != 200 || !strings.Contains(r.body, `"decision":"allow"`) ||
		strings.Contains(r.body, "salaries") || strings.Contains(r.body, "range") || strings.Contains(r.body, "sales") {
		t.Fatalf("contextual view grant returned private metadata: %d %s", r.status, r.body)
	}
	r = do(t, ts, "admin", `{"sql":"SELECT name FROM pay","dry_run":true}`)
	if r.status != 200 || !strings.Contains(r.body, "salaries") || !strings.Contains(r.body, "range") {
		t.Fatalf("admin dry run lost expanded sources: %d %s", r.status, r.body)
	}
}

func TestDryRunHidesImplicitDefaultDatabase(t *testing.T) {
	ts := newServer(t)
	loadAdmissionPolicy(t, lastServer, `default allow := false
allow if count(input.tables) == 0
allow if {
	count(input.tables) > 0
	every t in input.tables { startswith(t, "logs.") }
}`)
	r := do(t, ts, "analyst", `{"sql":"SELECT 1","dry_run":true}`)
	if r.status != 200 || !strings.Contains(r.body, `"decision":"allow"`) || strings.Contains(r.body, "sales") {
		t.Fatalf("dry run exposed the default database: %d %s", r.status, r.body)
	}
	for _, dry := range []string{"true", "false"} {
		hidden := do(t, ts, "analyst", `{"sql":"SELECT 1","database":"sales","dry_run":`+dry+`}`)
		missing := do(t, ts, "analyst", `{"sql":"SELECT 1","database":"missing","dry_run":`+dry+`}`)
		if hidden.status != 403 || missing.status != hidden.status || missing.body != hidden.body {
			t.Fatalf("different HTTP refusals: %+v / %+v", hidden, missing)
		}
	}
}

func TestIndirectLakeRefusalOmitsProtectionNames(t *testing.T) {
	newServer(t)
	s := lastServer
	policyPath := filepath.Join(t.TempDir(), "policy.rego")
	if err := os.WriteFile(policyPath, []byte(`package curral
allow := true
masks := {"lake.main.restricted": {"id": "null"}}
`), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{policyPath}, policy.Queries{
		Allow: "data.curral.allow", Masks: "data.curral.masks",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.protections(t.Context(), pol, map[string]any{}, engine.Inspection{HiddenRemoteScans: 1}, &auth.Principal{}, nil)
	if !errors.Is(err, engine.ErrForbidden) || strings.Contains(err.Error(), "restricted") {
		t.Fatalf("indirect lake refusal: %v", err)
	}
}

func TestColdListingsLeaveAuditCapacityAvailable(t *testing.T) {
	for _, listing := range []string{"schema", "databases"} {
		t.Run(listing, func(t *testing.T) {
			newServer(t)
			s := lastServer
			writer, err := audit.Open(filepath.Join(t.TempDir(), "audit.jsonl"), 1, s.Log)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			s.Audit = writer
			p := s.currentConfig().auth.Authenticate("analyst", "analyst-pw")
			hold, stop := context.WithCancel(t.Context())
			defer stop()
			_, _, limit := s.Engine.Load()
			ready := make(chan struct{}, limit)
			errs := make(chan error, limit)
			for range limit {
				go func() {
					errs <- s.Engine.Query(hold, engine.Request{SQL: "SELECT 1"}, func(ctx context.Context, _ engine.Inspection) error {
						ready <- struct{}{}
						<-ctx.Done()
						return ctx.Err()
					}, nil)
				}()
			}
			defer func() {
				stop()
				for range limit {
					<-errs
				}
			}()
			for range limit {
				select {
				case <-ready:
				case err := <-errs:
					errs <- err
					t.Fatalf("engine slot fixture: %v", err)
				}
			}
			list := func(ctx context.Context) int {
				if listing == "schema" {
					_, status, _ := s.listSchema(ctx, p, &audit.Event{}, engine.SchemaFilter{}, nil)
					return status
				}
				_, status, _ := s.listDatabases(ctx, p, &audit.Event{})
				return status
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan int, 1)
			go func() { result <- list(ctx) }()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				if _, waiting, _ := s.Engine.Load(); waiting != 0 {
					break
				}
				select {
				case status := <-result:
					t.Fatalf("listing returned before waiting for the catalog: %d", status)
				case <-tick.C:
				}
			}
			res, err := writer.Reserve(0)
			if err != nil {
				t.Fatalf("cold listing held the audit slot: %v", err)
			}
			res.Release()
			cancel()
			if status := <-result; status != 499 {
				t.Fatalf("canceled listing: %d", status)
			}
			stop()
			writer.Close()
			if status := list(t.Context()); status != http.StatusServiceUnavailable {
				t.Fatalf("listing with closed audit writer: %d", status)
			}
		})
	}
}
