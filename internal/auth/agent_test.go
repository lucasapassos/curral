//go:build agent

package auth

import (
	"slices"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/config"
)

func TestAgentTokens(t *testing.T) {
	var tokens AgentTokens
	s := agentapi.Session{ID: "s1", Subject: "ana@example.com", Channel: agentapi.ChannelTelegram}
	tok := tokens.Issue(s)
	if !strings.HasPrefix(tok, AgentTokenPrefix) || tok == tokens.Issue(s) {
		t.Fatalf("token %q", tok)
	}
	if got, ok := tokens.Session(tok); !ok || got != s {
		t.Fatalf("session %+v %v", got, ok)
	}
	for _, bad := range []string{"", AgentTokenPrefix, tok + "x", strings.TrimPrefix(tok, AgentTokenPrefix)} {
		if _, ok := tokens.Session(bad); ok {
			t.Fatalf("%q accepted", bad)
		}
	}
	tokens.Revoke(tok)
	if _, ok := tokens.Session(tok); ok {
		t.Fatal("revoked token accepted")
	}
	tokens.Revoke("unknown") // no-op
}

// The agent principal is delegated: the subject's identity roles only, the
// actor "agent" and the execution context the policy sees. Roles follow
// the authenticator in effect, so a reload changes them.
func TestAgentPrincipal(t *testing.T) {
	a := New(&config.Users{Identities: []config.Identity{{Match: "*@example.com", Roles: []string{"analyst"}}}}, 0)
	s := agentapi.Session{ID: "s1", Subject: "ana@example.com", Channel: agentapi.ChannelSlack}
	p := a.AgentPrincipal(s, true)
	if p.Name != s.Subject || p.Method != MethodAgent || p.Actor != AgentActor || p.AgentSession != "s1" ||
		!p.DocsWrite || p.Delegation || !slices.Equal(p.Roles, []string{"analyst"}) ||
		p.Identity.Subject != s.Subject || p.Identity.Kind != "user" || p.Identity.Fields["channel"] != "slack" ||
		p.Identity.Fields["direct"] != false {
		t.Fatalf("principal %+v", p)
	}
	s.Direct = true
	if d := a.AgentPrincipal(s, true); d.Identity.Fields["direct"] != true {
		t.Fatalf("direct chat: %+v", d.Identity.Fields)
	}
	s.Direct = false
	if !a.HasIdentityRoles("ana@example.com") || a.HasIdentityRoles("bob@other.org") {
		t.Fatal("HasIdentityRoles")
	}
	b := New(&config.Users{}, 0)
	if p := b.AgentPrincipal(s, false); len(p.Roles) != 0 || p.DocsWrite {
		t.Fatalf("after reload %+v", p)
	}
	for _, bad := range []agentapi.Session{{ID: "s1"}, {ID: "s1", Subject: " x"}, {Subject: "x"}} {
		if a.AgentPrincipal(bad, false) != nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
	// An agent principal cannot delegate further.
	if _, err := a.Delegate(p, &ExecutionContext{Subject: "x"}); err == nil {
		t.Fatal("agent principal delegated")
	}
}

// The chat user id is audit-only: in AuditContext, never in the identity
// the policy sees.
func TestAgentPrincipalChatUserID(t *testing.T) {
	a := New(&config.Users{Identities: []config.Identity{{Match: "*@example.com", Roles: []string{"analyst"}}}}, 0)
	p := a.AgentPrincipal(agentapi.Session{ID: "s1", Subject: "ana@example.com", Channel: agentapi.ChannelSlack, UserID: "U0ANA0001"}, false)
	if p.AuditContext["chat_user_id"] != "U0ANA0001" || len(p.AuditContext) != 1 {
		t.Fatalf("audit context %v", p.AuditContext)
	}
	if _, ok := p.Identity.Fields["chat_user_id"]; ok || p.Caller != nil {
		t.Fatalf("chat user id reached the identity: %v %v", p.Identity.Fields, p.Caller)
	}
	if q := a.AgentPrincipal(agentapi.Session{ID: "s1", Subject: "ana@example.com"}, false); q.AuditContext != nil {
		t.Fatalf("no user id: audit context %v", q.AuditContext)
	}
}
