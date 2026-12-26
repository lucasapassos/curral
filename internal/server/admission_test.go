package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestAdmissionPolicyQuotaBeforeSQLPreparation(t *testing.T) {
	ts := newServer(t)
	s := lastServer
	p := s.currentConfig().auth.Authenticate("analyst", "analyst-pw")
	loadAdmissionPolicy(t, s, `allow := true
limits := {"max_concurrency": 1} if "analyst" in input.roles`)
	group := userGroup(p)
	if !s.groups.tryAcquire(group, 1) {
		t.Fatal("could not hold the quota")
	}
	defer s.groups.release(group)
	for _, sql := range []string{
		`{"sql":"SELECT ("}`,
		`{"sql":"SELECT (","dry_run":true}`,
	} {
		if r := do(t, ts, "analyst", sql); r.status != 429 {
			t.Errorf("SQL preparation ran before quota admission: %d %s", r.status, r.body)
		}
	}
}

func TestRefusedDelegationUsesActorLocalQuota(t *testing.T) {
	newServer(t)
	s := lastServer
	s.MaxConcurrencyPerUser = 1
	s.MaxConcurrencyPerActor = 1
	loadAdmissionPolicy(t, s, `default allow := false
allow if input.actor.name == "trusted"
limits := {"max_concurrency": 1, "concurrency_group": "shared"}`)
	principal := func(actor string) *auth.Principal {
		return &auth.Principal{
			Name: "ana", Method: auth.MethodAPIKey, Actor: actor,
			Identity: &auth.ExecutionContext{Subject: "ana"},
		}
	}
	untrusted, trusted := principal("untrusted"), principal("trusted")
	release, status, _, _ := s.acquireListingSlot(t.Context(), s.Policy(), untrusted)
	if status != 200 {
		t.Fatalf("untrusted listing admission: %d", status)
	}
	defer release()
	run := s.runQuery(t.Context(), trusted, &audit.Event{}, queryCall{sql: "SELECT 1", dryRun: true})
	if !errors.Is(run.err, engine.ErrDryRun) || !run.allowed {
		t.Fatalf("untrusted listing blocked trusted subject: %+v", run)
	}
	release()
	if !s.groups.tryAcquire(policyGroup("shared"), 1) {
		t.Fatal("could not hold shared policy quota")
	}
	defer s.groups.release(policyGroup("shared"))
	run = s.runQuery(t.Context(), untrusted, &audit.Event{}, queryCall{sql: "SELECT 1", dryRun: true})
	if !errors.Is(run.err, engine.ErrForbidden) {
		t.Fatalf("a refused subject reached the shared quota: %+v", run)
	}
	if n := s.groups.running(); n != 1 {
		t.Fatalf("quota leaked after refusal: %d groups", n)
	}
}

func loadAdmissionPolicy(t *testing.T, s *Server, rules string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "admission.rego")
	if err := os.WriteFile(path, []byte("package curral\nimport rego.v1\n"+rules), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Load(t.Context(), "data.curral.allow", []string{path}, "data.curral.limits")
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicy(pol)
}

func TestQueryPanicReleasesDelegatedQuotas(t *testing.T) {
	newServer(t)
	s := lastServer
	s.MaxConcurrencyPerUser = 1
	s.MaxConcurrencyPerActor = 1
	loadAdmissionPolicy(t, s, `allow := true
limits := {"max_concurrency": 1, "concurrency_group": "shared"}`)
	p := &auth.Principal{Name: "ana", Method: auth.MethodAPIKey, Actor: "service",
		Identity: &auth.ExecutionContext{Subject: "ana"}}
	marker := errors.New("fixture panic")
	func() {
		defer func() {
			if got := recover(); got != marker {
				t.Errorf("sink panic: %v", got)
			}
		}()
		s.runQuery(t.Context(), p, &audit.Event{}, queryCall{
			sql: "SELECT 1",
			sink: resultSink{rows: func(engine.Inspection, int64, []engine.Column, engine.Rows) (int64, int64, error) {
				panic(marker)
			}},
		})
	}()
	if n := s.groups.running(); n != 0 {
		t.Fatalf("quota leaked after panic: %d groups", n)
	}
}
