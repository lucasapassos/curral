//go:build agent

package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"sync"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// agentFields are the parts of a Principal only the built-in agent sets.
// Without the agent build tag the type is empty (agent_off.go), so a
// Principal carries nothing for it.
type agentFields struct {
	// AgentSession is the agentapi.Session.ID of a built-in agent
	// conversation (MethodAgent): its document writes become proposals.
	AgentSession string
	// AuditContext holds audit-only fields, written to the audit event's
	// "caller" (like Caller's) but never shown to the policy and never
	// making the request delegated: for the built-in agent, the person's
	// chat user id and, on an approved write, the proposal it applies.
	AuditContext map[string]any
}

// AgentTokenPrefix marks the bearer tokens of built-in agent sessions
// (--agent), telling them apart from API keys, session tokens and JWTs.
const AgentTokenPrefix = "curral-agent."

// MethodAgent is the authentication method of an agent session token.
const MethodAgent = "agent"

// AgentActor names the built-in agent as the actor of the requests it
// makes for a person: input.actor.name in the policy, actor in the audit.
const AgentActor = "agent"

// AgentTokens holds the bearer tokens issued to the built-in agent, one per
// conversation. A token is random (256 bits) and lives only in memory, keyed
// by its SHA-256 so the map never holds a usable credential: it dies with a
// restart or Revoke. It carries no roles: those come, on every request, from
// the identities file in effect, so a reload changes them at once. The zero
// value is ready to use.
type AgentTokens struct {
	mu     sync.RWMutex
	tokens map[[32]byte]agentapi.Session
}

// Issue returns a new token standing for s.
func (t *AgentTokens) Issue(s agentapi.Session) string {
	var b [32]byte
	rand.Read(b[:])
	token := AgentTokenPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tokens == nil {
		t.tokens = map[[32]byte]agentapi.Session{}
	}
	t.tokens[sha256.Sum256([]byte(token))] = s
	return token
}

// Revoke voids token; an unknown one is ignored.
func (t *AgentTokens) Revoke(token string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.tokens, sha256.Sum256([]byte(token)))
}

// Session returns the session a live token was issued for.
func (t *AgentTokens) Session(token string) (agentapi.Session, bool) {
	if !strings.HasPrefix(token, AgentTokenPrefix) {
		return agentapi.Session{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	s, ok := t.tokens[sha256.Sum256([]byte(token))]
	return s, ok
}

// AgentPrincipal is who an agent session's requests run as: the person's
// subject, delegated by the actor "agent", with an execution context of
// {subject, kind: "user", channel, direct}, the audit-only context
// {chat_user_id} and exactly the roles the identities
// file maps to the subject (as for Delegate). Being delegated, it is
// read-only for SQL whatever the policy says. docsWrite is the server's
// setting for document writes from the agent, which are never made by the
// session itself but proposed to the person for approval. It returns nil
// for a subject a delegating key could not assert either.
func (a *Authenticator) AgentPrincipal(s agentapi.Session, docsWrite bool) *Principal {
	if !validName(s.Subject) || s.ID == "" {
		return nil
	}
	// direct (a boolean, which a decoded execution context may carry as
	// well) lets the policy tell a one-to-one chat from a shared channel,
	// where everyone present reads the answers.
	c := &ExecutionContext{Subject: s.Subject, Kind: "user",
		Fields: map[string]any{"subject": s.Subject, "kind": "user", "channel": s.Channel, "direct": s.Direct}}
	p := &Principal{Name: s.Subject, Method: MethodAgent, Actor: AgentActor,
		Identity: c, DocsWrite: docsWrite, agentFields: agentFields{AgentSession: s.ID}}
	// The chat user id tells apart, in the audit log, several chat
	// accounts mapped to one subject. It stays out of the identity: the
	// policy decides on the subject the operator mapped, not on a chat
	// service's account id, and a rule keyed on such ids would be a second
	// user list beside the agent file's.
	if s.UserID != "" {
		p.AuditContext = map[string]any{"chat_user_id": s.UserID}
	}
	return a.MapIdentity(p)
}

// HasIdentityRoles reports whether the identities file maps any role to
// subject.
func (a *Authenticator) HasIdentityRoles(subject string) bool {
	return len(a.MapIdentity(&Principal{Name: subject}).Roles) > 0
}
