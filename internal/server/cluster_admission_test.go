package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestClusterRouteExcludesCaller(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.rego")
	module := `package curral
allow := true
default pool := "batch"
pool := "interactive" if input.caller.subject == "dashboard"
pool := "interactive" if input.attributes.service == "dashboard"
`
	if err := os.WriteFile(path, []byte(module), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(t.Context(), []string{path}, policy.Queries{Allow: "data.curral.allow", Pool: "data.curral.pool"})
	if err != nil {
		t.Fatal(err)
	}
	p := &auth.Principal{Name: "service", Method: auth.MethodAPIKey,
		Caller: &auth.ExecutionContext{Fields: map[string]any{"subject": "dashboard"}}}
	if class, err := clusterRoute(t.Context(), pol, p, "query"); err != nil || class != gateway.Batch {
		t.Fatalf("caller metadata changed routing: %q %v", class, err)
	}
	p.Attributes = map[string]string{"service": "dashboard"}
	if class, err := clusterRoute(t.Context(), pol, p, "query"); err != nil || class != gateway.Interactive {
		t.Fatalf("trusted service attribute was lost: %q %v", class, err)
	}
}

func TestGatewayAdmissionIdentity(t *testing.T) {
	g := sqlGateway{interactive: map[string]bool{"api_key:dashboard": true, "basic:reader": true}}
	key := &auth.Principal{Method: auth.MethodAPIKey, Name: "dashboard"}
	first, owner := g.admissionIdentity(key)
	if first != gateway.Interactive || owner != key.IdentityKey() {
		t.Fatal("API key did not receive its configured class")
	}
	for _, subject := range []string{"alice", "bob"} {
		class, id := g.admissionIdentity(&auth.Principal{Method: auth.MethodAPIKey, Name: subject, Actor: key.Name, Identity: &auth.ExecutionContext{Subject: subject}})
		if class != first || id != owner {
			t.Fatal("delegation changed the key's budget")
		}
	}
	for _, principal := range []*auth.Principal{
		{Method: auth.MethodBasic, Name: "dashboard"},
		{Method: auth.MethodAPIKey, Name: "reader"},
		{Method: auth.MethodAPIKey, Name: "dashboard", Actor: "etl", Identity: &auth.ExecutionContext{Subject: "dashboard"}},
		{Method: auth.MethodJWT, Name: "reader", Issuer: "issuer-a"},
	} {
		if class, id := g.admissionIdentity(principal); class != gateway.Batch || id == owner {
			t.Fatalf("incorrect admission for %+v", principal)
		}
	}
	_, a := g.admissionIdentity(&auth.Principal{Method: auth.MethodJWT, Name: "reader", Issuer: "issuer-a"})
	_, b := g.admissionIdentity(&auth.Principal{Method: auth.MethodJWT, Name: "reader", Issuer: "issuer-b"})
	if a == b {
		t.Fatal("different issuers share a queue budget")
	}
}
