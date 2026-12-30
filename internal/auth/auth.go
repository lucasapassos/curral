// Package auth authenticates requests: local users (Basic), API keys and
// OIDC-issued JWTs.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/lucasapassos/curral/internal/config"
)

// Principal is an authenticated user or service.
type Principal struct {
	// agentFields holds what only the built-in chat agent sets: empty, and
	// so of no size, in a build without the agent tag (agent_off.go).
	agentFields
	Name   string
	Roles  []string
	Method string // basic, api_key, jwt
	// ExpiresAt bounds long-lived requests for credentials with an expiry.
	ExpiresAt time.Time
	// Issuer is the verified OIDC issuer for JWT principals.
	Issuer string
	// requireIdentityIssuer is set when JWTs from several issuers are accepted.
	requireIdentityIssuer bool
	verifiedEmail         bool // name came from the email claim and was verified by the issuer
	// Delegation and Attributes come from the API key entry. On a delegated
	// principal, Actor names that key and Identity is what it asserted;
	// Caller is the audit-only context a shared key may send instead.
	Delegation bool
	Attributes map[string]string
	// DocsWrite (delegating keys only) allows delegated semantic document
	// writes; the docs policy still decides for the effective identity.
	DocsWrite bool
	// AllowedRoles (delegating keys only) caps the roles an effective
	// identity may receive (subject_roles ∩ allowed_roles).
	AllowedRoles []string
	// RolesBeforeCeiling is set when delegation removes any subject roles.
	RolesBeforeCeiling []string
	// ActorMaxConcurrency is the API key's configured max_concurrency (for a
	// delegating key, enforced across all its delegated identities).
	ActorMaxConcurrency int64
	Actor               string
	Identity            *ExecutionContext
	Caller              *ExecutionContext
}

// IdentityKey names a principal in its authentication namespace. Delegated
// subjects share a per-user identity across delegating keys, separate from
// the keys themselves. Agent principals already have their own method.
func (p *Principal) IdentityKey() string {
	method := p.Method
	if method == MethodAPIKey && p.Identity != nil {
		method = "delegated"
	}
	key, _ := json.Marshal([3]string{method, p.Issuer, p.Name})
	return string(key)
}

// Authentication methods.
const (
	MethodBasic  = "basic"
	MethodAPIKey = "api_key"
	MethodJWT    = "jwt"
)

// APIKeyPrefix marks curral API keys, telling them apart from JWTs.
const APIKeyPrefix = "curral_"

type cacheEntry struct {
	password [sha256.Size]byte
	p        *Principal
	expires  time.Time
}

// maxAuthCache caps cached password verifications in memory.
const maxAuthCache = 4096

// Authenticator checks bcrypt hashes and caches successful verifications so
// repeated requests do not pay bcrypt's cost (tens of ms) every time.
type Authenticator struct {
	users map[string]config.User
	keys  map[[32]byte]apiKey
	ids   []config.Identity
	// bcrypt is deliberately slow; bound how many run at once so a flood of
	// wrong passwords cannot take every CPU.
	bcryptSlots chan struct{}
	ttl         time.Duration
	cacheMu     sync.Mutex
	cache       map[string]cacheEntry
	dummy       []byte
}

func New(users *config.Users, ttl time.Duration) *Authenticator {
	a := &Authenticator{users: map[string]config.User{}, keys: map[[32]byte]apiKey{}, ids: users.Identities, ttl: ttl,
		bcryptSlots: make(chan struct{}, runtime.NumCPU()), cache: make(map[string]cacheEntry)}
	for _, u := range users.Users {
		a.users[u.Name] = u
	}
	for _, k := range users.APIKeys {
		var h [32]byte
		hex.Decode(h[:], []byte(strings.ToLower(k.KeyHash)))
		exp, _ := k.ExpiresAt()
		var allowedRoles []string
		if k.Delegation {
			allowedRoles = slices.Clone(k.AllowedRoles)
		}
		a.keys[h] = apiKey{p: &Principal{Name: k.Name, Roles: k.Roles, Method: MethodAPIKey, ExpiresAt: exp,
			Delegation: k.Delegation, Attributes: k.Attributes, DocsWrite: k.Delegation && k.DocsWrite,
			AllowedRoles: allowedRoles, ActorMaxConcurrency: k.MaxConcurrency}, expires: exp}
	}
	// Unknown users still pay one bcrypt so timing does not reveal them.
	a.dummy, _ = bcrypt.GenerateFromPassword([]byte("curral-dummy"), bcrypt.DefaultCost)
	return a
}

// Authenticate returns the principal, or nil if the credentials are wrong.
func (a *Authenticator) Authenticate(user, pass string) *Principal {
	p, _ := a.AuthenticateContext(context.Background(), user, pass, nil)
	return p
}

// AuthenticateContext verifies a password after obtaining a bcrypt slot.
// allow rechecks admission at that point. checked is false when verification
// was skipped.
func (a *Authenticator) AuthenticateContext(ctx context.Context, user, pass string, allow func() bool) (p *Principal, checked bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	u, known := a.users[user]
	var password [sha256.Size]byte
	if known && a.ttl > 0 {
		password = sha256.Sum256([]byte(pass))
		a.cacheMu.Lock()
		e, cached := a.cache[user]
		if cached && !time.Now().Before(e.expires) {
			delete(a.cache, user)
			cached = false
		}
		a.cacheMu.Unlock()
		if cached && e.password == password {
			return e.p, true
		}
	}

	select {
	case a.bcryptSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	defer func() { <-a.bcryptSlots }()
	if ctx.Err() != nil || (allow != nil && !allow()) {
		return nil, false
	}
	if !known {
		_ = bcrypt.CompareHashAndPassword(a.dummy, []byte(pass))
		return nil, true
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(pass)) != nil {
		return nil, true
	}
	p = &Principal{Name: u.Name, Roles: u.Roles, Method: MethodBasic}
	if a.ttl > 0 {
		a.cacheMu.Lock()
		if _, cached := a.cache[u.Name]; cached || len(a.cache) < maxAuthCache {
			a.cache[u.Name] = cacheEntry{password: password, p: p, expires: time.Now().Add(a.ttl)}
		}
		a.cacheMu.Unlock()
	}
	return p, true
}

// Sweep removes expired entries from the password cache.
func (a *Authenticator) Sweep() {
	if a == nil || a.ttl <= 0 {
		return
	}
	now := time.Now()
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	for name, entry := range a.cache {
		if !now.Before(entry.expires) {
			delete(a.cache, name)
		}
	}
}

type apiKey struct {
	p       *Principal
	expires time.Time
}

// AuthenticateAPIKey checks a bearer API key. Keys are random and long, so a
// plain SHA-256 lookup is enough (no bcrypt cost per request).
func (a *Authenticator) AuthenticateAPIKey(key string) *Principal {
	if !strings.HasPrefix(key, APIKeyPrefix) {
		return nil
	}
	k, ok := a.keys[sha256.Sum256([]byte(key))]
	if !ok || (!k.expires.IsZero() && time.Now().After(k.expires)) {
		return nil
	}
	return k.p
}

// MapIdentity adds roles from matching identity entries in the principal's
// issuer scope. The input is not modified.
func (a *Authenticator) MapIdentity(p *Principal) *Principal {
	roles := slices.Clone(p.Roles)
	for _, id := range a.ids {
		if id.Issuer != "" && (p.Method != MethodJWT || id.Issuer != p.Issuer) {
			continue
		}
		if id.Issuer == "" && p.Method == MethodJWT && p.requireIdentityIssuer {
			continue
		}
		if p.requireIdentityIssuer && !p.verifiedEmail && strings.HasPrefix(id.Match, "*@") {
			continue
		}
		if id.MatchesClaim(p.Name) {
			for _, r := range id.Roles {
				if !slices.Contains(roles, r) {
					roles = append(roles, r)
				}
			}
		}
	}
	out := *p
	out.Roles = roles
	return &out
}

// NewAPIKey returns a new random key and the hash to put in the users file.
func NewAPIKey() (key, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	key = APIKeyPrefix + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	sum := sha256.Sum256([]byte(key))
	return key, hex.EncodeToString(sum[:]), nil
}

// Hash produces a bcrypt hash for the users file.
func Hash(pass string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	return string(b), err
}
