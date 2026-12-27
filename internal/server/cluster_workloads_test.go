package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/gateway"
)

func TestWorkloadOwner(t *testing.T) {
	w := WorkloadPrincipals{Dashboard: []string{"basic:reader"}, ETL: []string{"api_key:loader"}, Agent: []string{"api_key:reader"}}
	bindings, err := w.Bindings(gateway.Admission{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := sqlGateway{workloads: bindings}
	for _, tc := range []struct {
		p    auth.Principal
		want gateway.Class
	}{
		{auth.Principal{Method: auth.MethodBasic, Name: "reader"}, gateway.Dashboard},
		{auth.Principal{Method: auth.MethodAPIKey, Name: "reader"}, gateway.Agent},
		{auth.Principal{Method: auth.MethodJWT, Name: "reader", Issuer: "issuer"}, gateway.Default},
		{auth.Principal{Method: auth.MethodAPIKey, Name: "unlisted", Caller: &auth.ExecutionContext{Subject: "reader"}}, gateway.Default},
	} {
		if class, id := g.admissionIdentity(&tc.p); class != tc.want || id != tc.p.IdentityKey() {
			t.Fatalf("got %s, %s for %+v", class, id, tc.p)
		}
	}
	for _, actor := range []string{"loader", "unlisted"} {
		key := &auth.Principal{Method: auth.MethodAPIKey, Name: actor}
		want := gateway.Default
		if actor == "loader" {
			want = gateway.ETL
		}
		p := &auth.Principal{Method: auth.MethodAPIKey, Name: "reader", Actor: actor, Identity: &auth.ExecutionContext{Subject: "reader"}}
		if class, id := g.admissionIdentity(p); class != want || id != key.IdentityKey() {
			t.Fatalf("delegation changed %s to %s, %s", actor, class, id)
		}
	}
}

func TestWorkloadMetrics(t *testing.T) {
	s, err := gateway.NewScheduler(gateway.Admission{AgentSlots: 1, ETLSlots: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update([]gateway.Worker{{ID: "one", Capacity: 1, State: gateway.Ready}}); err != nil {
		t.Fatal(err)
	}
	slot, err := s.Acquire(t.Context(), gateway.ETL, "private-owner", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Release()
	rec := httptest.NewRecorder()
	newGatewayMetrics(&gatewayPool{scheduler: s}, nil).handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`curral_gateway_active{class="etl"} 1`, `curral_gateway_queued{class="dashboard"} 0`,
		`curral_gateway_active{class="agent"} 0`, `curral_gateway_active{class="default"} 0`,
		"curral_gateway_degraded 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(body, "private-owner") || strings.Contains(body, `class="batch"`) {
		t.Fatal("unexpected metric labels")
	}
}
