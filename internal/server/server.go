// Package server exposes the REST API and, optionally, Flight SQL.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/encode"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/mcp"
	"github.com/lucasapassos/curral/internal/metrics"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rerank"
	"github.com/lucasapassos/curral/internal/rls"
)

// SQL text modes for audit events.
const (
	AuditSQLRedacted = "redacted"
	AuditSQLFull     = "full"
	AuditSQLHash     = "hash"
)

// DefaultAuthMaxPending bounds admitted credential checks and their waiters.
const DefaultAuthMaxPending = 1024

type Server struct {
	auditMode atomic.Pointer[string]
	Engine    *engine.Engine
	Log       *slog.Logger
	Events    *Events // nil disables query lifecycle tracking
	MaxRows   int64
	MaxBody   int64

	Metrics *metrics.Metrics        // nil disables metrics
	OIDC    auth.TokenAuthenticator // nil disables bearer JWTs
	// MultipleOIDCIssuers scopes SQL protections and legacy authorship.
	MultipleOIDCIssuers bool

	// Brute-force protection: failures are counted per client IP and per
	// claimed user name; nil disables either.
	IPLimiter      *auth.Limiter
	UserLimiter    *auth.Limiter
	AuthMaxPending int // zero uses DefaultAuthMaxPending
	authPending    atomic.Int64

	AuthAuditInterval time.Duration // zero uses DefaultAuthAuditInterval
	AuthAuditBurst    int           // zero uses DefaultAuthAuditBurst
	authAudit         authAuditSampler

	// TrustedProxies may set X-Forwarded-For; only then is it used to find
	// the client address (for limits and audit).
	TrustedProxies []netip.Prefix

	// MaxConcurrencyPerUser applies when the policy sets no max_concurrency
	// (0 = no per-user limit).
	MaxConcurrencyPerUser int64
	// MaxConcurrencyPerActor caps simultaneous requests from a single
	// delegating API key across all its effective identities (0 = no limit).
	MaxConcurrencyPerActor int64
	groups                 groupSlots
	Audit                  *audit.Writer // nil disables auditing
	AuditSQL               string        // redacted (default), full or hash
	Version                string
	// ServeSkill says how much of the agent skill (skills/curral) the
	// server hands out, unauthenticated, at GET / and GET /skill/...:
	// SkillDocs (the default, also ""), SkillAll or SkillOff.
	ServeSkill string

	Docs *docs.Store // semantic documents; nil disables /v1/docs
	// DocsScope is DocsScopeAll (every caller with an effective role reads
	// every document) or DocsScopeSchema (a document about tables is served
	// only when the caller may read one of them).
	DocsScope string
	// DocsValidateNames is DocsNamesOff (tables and schemas are saved as
	// written), DocsNamesWarn or DocsNamesStrict: writes resolve them to
	// qualified catalog names, logging or refusing those that do not.
	DocsValidateNames string
	// DocsValidateSQL is DocsSQLOff, DocsSQLWarn or DocsSQLStrict: writes
	// prepare each context.sqls[].sql against the catalog without executing it.
	DocsValidateSQL string
	// MaskSalt is the server secret exposed as curral_mask_salt for the "hash"
	// column mask preset. Empty refuses queries that use the hash preset.
	MaskSalt string
	// MCPEnabled exposes the Streamable HTTP MCP endpoint at POST /mcp.
	MCPEnabled bool
	// Judge, when set, decides which documents /v1/docs/search returns and
	// ranks them; nil ranks by BM25 alone.
	Judge           rerank.Judge
	SearchThreshold float64 // minimum Judge probability to match: 0.7
	SearchFloor     float64 // minimum to return when none matches (0 = any)
	SearchShortlist int     // best BM25 candidates handed to Judge: 20

	// agentState is the built-in chat agent's (agent.go): empty, and so of
	// no size, in a build without the agent tag.
	agentState

	config                atomic.Pointer[accessConfig]
	requests              requestDrain
	nextProtectionWarning atomic.Int64
	visible               visibleDBs
}

func (s *Server) SetAuth(a *auth.Authenticator) {
	s.editConfig(func(c *accessConfig) { c.auth = a })
}

// SweepAuth evicts expired entries from the active password verification cache.
func (s *Server) SweepAuth() {
	if a := s.currentConfig().auth; a != nil {
		a.Sweep()
	}
}

// SetRowFilters swaps in a validated RLS rule set (nil: none).
func (s *Server) SetRowFilters(rules *rls.Rules) {
	s.editConfig(func(c *accessConfig) { c.rules = rules })
}

// protections combines the caller's row filters (RLS file) and column masks
// (policy) for the tables the statement reads. Tables with neither are
// left out, so their queries run unchanged.
func (s *Server) protections(ctx context.Context, pol *policy.Policy, input map[string]any,
	insp engine.Inspection, p *auth.Principal, enforcement *map[string]engine.Protection,
) (map[string]engine.Protection, error) {
	if insp.StatementType == "ALTER" {
		input = maps.Clone(input)
		input["tables"] = append(slices.Clone(insp.Tables), insp.Targets...)
	}
	masks, err := pol.Masks(ctx, input)
	if err != nil {
		return nil, err
	}
	filters, err := pol.RowFilters(ctx, input)
	if err != nil {
		return nil, err
	}
	if insp.HiddenRemoteScans > 0 {
		return nil, fmt.Errorf("%w: cannot verify an indirect catalog read", errProtection)
	}
	var beforeFilters map[string]string
	if p.RolesBeforeCeiling != nil {
		before := maps.Clone(input)
		before["roles"] = p.RolesBeforeCeiling
		beforeFilters, err = pol.RowFilters(ctx, before)
		if err != nil {
			return nil, err
		}
	}
	rules := s.configFor(ctx).rules
	multiIssuerJWT := s.MultipleOIDCIssuers && p.Method == auth.MethodJWT
	subject := rls.Subject{Name: p.Name, Issuer: p.Issuer, Roles: p.Roles, MultipleIssuers: multiIssuerJWT}
	beforeSubject := subject
	beforeSubject.Roles = p.RolesBeforeCeiling

	filterKeys := make(map[engine.TableName]string, len(filters)+len(beforeFilters))
	for _, defined := range []map[string]string{filters, beforeFilters} {
		seen := make(map[engine.TableName]bool, len(defined))
		for name, predicate := range defined {
			key, err := engine.ParseTableName(name)
			if err != nil {
				return nil, err
			}
			if seen[key] {
				return nil, fmt.Errorf("multiple row filter keys for %s", key)
			}
			seen[key] = true
			if multiIssuerJWT && rls.AmbiguousUserExpression(predicate) {
				s.warnAmbiguousPolicyProtection("filter", key, "")
				predicate = "FALSE"
			}
			filterKeys[key] = intersectFilters(filterKeys[key], predicate)
		}
	}
	maskKeys := make(map[engine.TableName]map[string]string, len(masks))
	for name, cols := range masks {
		key, err := engine.ParseTableName(name)
		if err != nil {
			return nil, err
		}
		if _, duplicate := maskKeys[key]; duplicate {
			return nil, fmt.Errorf("multiple mask keys for %s", key)
		}
		if multiIssuerJWT {
			for col, predicate := range cols {
				if rls.AmbiguousUserExpression(predicate) {
					s.warnAmbiguousPolicyProtection("mask", key, col)
					// Retain the column's type, like the null mask preset.
					cols[col] = `CASE WHEN false THEN "` + strings.ReplaceAll(col, `"`, `""`) + `" END`
				}
			}
		}
		maskKeys[key] = cols
	}

	protectionFor := func(key engine.TableName) engine.Protection {
		filter, _ := rules.Filter(key.String(), subject)
		if p.RolesBeforeCeiling != nil {
			before, _ := rules.Filter(key.String(), beforeSubject)
			filter = intersectFilters(filter, before)
		}
		return engine.Protection{Filter: intersectFilters(filter, filterKeys[key]), Masks: maskKeys[key], Isolate: rules.Isolate(key)}
	}
	protectedTables := func() []string {
		names := rules.TablesFor(subject)
		if p.RolesBeforeCeiling != nil {
			names = append(names, rules.TablesFor(beforeSubject)...)
		}
		return names
	}
	out := map[string]engine.Protection{}
	add := func(to map[string]engine.Protection, name string, key engine.TableName) {
		if pr := protectionFor(key); pr.Filter != "" || len(pr.Masks) > 0 {
			to[name] = pr
		}
	}
	for _, name := range insp.Targets {
		if key, err := engine.ParseTableName(name); err == nil && rules.Unavailable(key) {
			return nil, fmt.Errorf("%w: row filters unavailable for %s", errProtection, key)
		}
	}
	names := insp.Tables
	if insp.StatementType == "ALTER" {
		if !insp.Resolved && (len(protectedTables()) > 0 || len(filterKeys) > 0 || len(maskKeys) > 0) {
			return nil, fmt.Errorf("%w: cannot verify ALTER targets", errProtection)
		}
		names = append(slices.Clone(names), insp.Targets...)
	}
	for _, name := range names {
		if key, err := engine.ParseTableName(name); err == nil {
			if rules.Unavailable(key) {
				return nil, fmt.Errorf("%w: row filters unavailable for %s", errProtection, key)
			}
			add(out, name, key)
		}
	}
	if enforcement != nil {
		*enforcement = out
		// A view name and an unused branch can be absent from the plan.
		// Keep the full set available to the syntax verifier during SELECT.
		if insp.StatementType == "SELECT" {
			*enforcement = map[string]engine.Protection{}
			for _, name := range protectedTables() {
				key, err := engine.ParseTableName(name)
				if err != nil {
					return nil, err
				}
				add(*enforcement, key.String(), key)
			}
			for key := range filterKeys {
				add(*enforcement, key.String(), key)
			}
			for key := range maskKeys {
				add(*enforcement, key.String(), key)
			}
		}
	}
	return out, nil
}

// Limit these warnings across the server without tracking policy-generated
// table and column names in memory.
func (s *Server) warnAmbiguousPolicyProtection(kind string, table engine.TableName, column string) {
	now := time.Now()
	next := s.nextProtectionWarning.Load()
	if s.Log != nil && now.UnixNano() >= next && s.nextProtectionWarning.CompareAndSwap(next, now.Add(time.Minute).UnixNano()) {
		s.Log.Warn("policy protection uses an ambiguous session user; compare curral_issuer with the ACL issuer as well as curral_user with the ACL user",
			"kind", kind, "table", table.String(), "column", column)
	}
}

func intersectFilters(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "" || a == b:
		return a
	default:
		return "(" + a + ") AND (" + b + ")"
	}
}

// RowFilters returns the rules in force.
func (s *Server) RowFilters() *rls.Rules { return s.currentConfig().rules }

func (s *Server) SetPolicy(p *policy.Policy) {
	s.editConfig(func(c *accessConfig) { c.policy = p })
}

func (s *Server) Policy() *policy.Policy { return s.currentConfig().policy }

// Reload swaps in new users and policy (validated by the caller) and records
// the change in the audit log. A non-nil err reports a failed reload attempt;
// the previous configuration stays in effect.
func (s *Server) Reload(a *auth.Authenticator, p *policy.Policy, err error) {
	s.ReloadConfig(a, p, s.currentConfig().rules, err)
}

// errProtection means row filters or masks could not be guaranteed.
var errProtection = engine.ErrForbidden

// errConcurrency means the caller already runs its share of queries.
var errConcurrency = errors.New("too many concurrent queries for this user")

// errAudit means the query was refused because it could not be audited.
var errAudit = errors.New("audit log unavailable: query refused")

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.apiRoutes(mux)
	if s.ServeSkill != SkillOff {
		s.skillRoutes(mux)
	}
	if s.MCPEnabled {
		s.mcpRoute(mux)
	}
	return s.trackHTTP(withRequestID(s.browserRequests(withCompression(mux))))
}

// apiRoutes are the authenticated API, served by both the public listener
// and the agent's internal one.
func (s *Server) apiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/capabilities", s.authedOn(surfaceIntro, s.capabilities))
	mux.HandleFunc("POST /v1/query", s.authed(s.query))
	if s.Events.streaming() {
		mux.HandleFunc("GET /v1/events", s.eventsHandler())
	}
	mux.HandleFunc("GET /v1/databases", s.authed(s.databases))
	mux.HandleFunc("GET /v1/schema", s.authed(s.schema))
	mux.HandleFunc("GET /healthz", s.health)
	if s.Docs != nil {
		s.docRoutes(mux)
	}
}

// mcpRoute serves POST /mcp, dispatching tool calls in process to mux.
func (s *Server) mcpRoute(mux *http.ServeMux) {
	mcpHandler := mcp.NewHandler(withRequestID(mux), mcp.Options{
		Version:     s.Version,
		DocsEnabled: s.Docs != nil,
		MaxBody:     s.MaxBody,
	})
	mux.HandleFunc("POST /mcp", s.requireLogin(mcpHandler))
}

// requireLogin authenticates the caller (checking brute-force lockouts) before
// handing the request to next. Used for POST /mcp so unauthenticated requests
// are rejected before initialize/tools/list, while tools/call still runs full
// execution-context delegation inside the dispatched /v1/* handler.
func (s *Server) requireLogin(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := s.httpCaller(r)
		c.ctx = s.pinConfig(c.ctx)
		p, blockedFor, blocked := s.login(c, r.Header.Get("Authorization"), nil)
		switch {
		case blocked:
			w.Header().Set("Retry-After", strconv.Itoa(int(blockedFor.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, errLockedOut)
		case p == nil:
			w.Header().Set("WWW-Authenticate", `Basic realm="curral", charset="UTF-8"`)
			if s.OIDC != nil {
				w.Header().Add("WWW-Authenticate", `Bearer realm="curral"`)
			}
			writeError(w, http.StatusUnauthorized, "invalid credentials")
		default:
			// Tool requests authenticate against the current snapshot after
			// MCP has decoded its envelope, including bodyless tool requests.
			next.ServeHTTP(w, r)
		}
	}
}

type ctxKey struct{}

// withRequestID tags every request with an ID, returned in X-Request-Id and
// used in both operational and audit logs.
func withRequestID(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set("X-Request-Id", id)
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

func newRequestID() string {
	var b [8]byte
	rand.Read(b[:])
	return fmt.Sprintf("%011x%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func requestID(r *http.Request) string {
	id, _ := r.Context().Value(ctxKey{}).(string)
	return id
}

type handler func(http.ResponseWriter, *http.Request, *auth.Principal)

// authed authenticates a read: a delegated identity may run it.
func (s *Server) authed(h handler) http.HandlerFunc { return s.authedOn(surfaceRead, h) }

func (s *Server) authedOn(on surface, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(s.pinConfig(r.Context()))
		p, blockedFor, blocked := s.login(s.httpCaller(r), r.Header.Get("Authorization"), nil)
		switch {
		case blocked:
			w.Header().Set("Retry-After", strconv.Itoa(int(blockedFor.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, errLockedOut)
		case p == nil:
			w.Header().Set("WWW-Authenticate", `Basic realm="curral", charset="UTF-8"`)
			if s.OIDC != nil {
				w.Header().Add("WWW-Authenticate", `Bearer realm="curral"`)
			}
			writeError(w, http.StatusUnauthorized, "invalid credentials")
		default:
			effective, err := s.executionPrincipal(r.Context(), p, r.Header.Values(executionContextHeader), r.Header.Values(callerContextHeader), on)
			if err != nil {
				s.delegationDenied(s.httpCaller(r), p)
				writeError(w, http.StatusForbidden, "execution identity refused")
				return
			}
			w.Header().Set(effectiveSubjectHeader, effective.Name)
			h(w, r, effective)
		}
	}
}

func (s *Server) delegationDenied(c caller, p *auth.Principal) {
	if s.Audit != nil {
		ev := s.event(c, "delegation_denied", p)
		ev.Decision, ev.DecidedBy, ev.Status = "deny", "delegation", http.StatusForbidden
		s.Audit.Record(ev)
	}
}

const errLockedOut = "too many failed authentication attempts; try again later"

// login authenticates the Authorization header of a request from c. A nil
// principal turns the caller away: locked out after repeated failures
// (blocked, for blockedFor) or with wrong credentials. Locked-out callers
// are refused before any credential check. Failures are logged, counted
// towards lockouts and audited. sessions, when set, also accepts its bearer
// tokens.
func (s *Server) login(c caller, header string, sessions *auth.Sessions) (p *auth.Principal, blockedFor time.Duration, blocked bool) {
	if p, ok := s.agentLogin(c, header); ok {
		return p, 0, false
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	claimed, _, _ := parseBasic(header)
	maxPending := s.AuthMaxPending
	if maxPending == 0 {
		maxPending = DefaultAuthMaxPending
	}
	n := s.authPending.Add(1)
	defer s.authPending.Add(-1)
	if n > int64(maxPending) {
		return s.refuseLogin(c, claimed, "queue", time.Second)
	}

	userKey := strings.ToLower(claimed)
	if len(userKey) > 256 {
		sum := sha256.Sum256([]byte(userKey))
		userKey = "\x00" + hex.EncodeToString(sum[:])
	}
	ipKey := clientLimitKey(c.addr)
	var ipAttempt, userAttempt *auth.Attempt
	for ctx.Err() == nil {
		var wait <-chan struct{}
		var left time.Duration
		ipAttempt, wait, left = s.IPLimiter.Reserve(ipKey)
		if left > 0 {
			return s.refuseLogin(c, claimed, "ip", left)
		}
		if wait == nil {
			userAttempt, wait, left = s.UserLimiter.Reserve(userKey)
			if wait == nil && left == 0 {
				break
			}
			ipAttempt.Settle(false)
			ipAttempt = nil
			if left > 0 {
				return s.refuseLogin(c, claimed, "user", left)
			}
		} else if left, ok := s.UserLimiter.Blocked(userKey); ok {
			return s.refuseLogin(c, claimed, "user", left)
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	failed := false
	defer func() {
		if userAttempt.Settle(failed) {
			s.Metrics.AuthLockout("user")
			s.Log.Warn("user locked out after repeated authentication failures", "user", audit.LimitText(claimed))
		}
		if ipAttempt.Settle(failed) {
			s.Metrics.AuthLockout("ip")
			s.Log.Warn("client locked out after repeated authentication failures", "client", c.addr)
		}
	}()
	var scope string
	allow := func() bool {
		if left, ok := s.IPLimiter.Blocked(ipKey); ok {
			blockedFor, scope = left, "ip"
		} else if left, ok := s.UserLimiter.Blocked(userKey); ok {
			blockedFor, scope = left, "user"
		}
		return scope == ""
	}
	if ctx.Err() != nil {
		return nil, 0, false
	}
	if !allow() {
		return s.refuseLogin(c, claimed, scope, blockedFor)
	}
	p, method, user, reason := s.authenticate(ctx, header, sessions, allow)
	if scope != "" {
		return s.refuseLogin(c, claimed, scope, blockedFor)
	}
	if p == nil && reason != "" {
		failed = method != "none"
		s.loginFailure(c, method, user, reason)
	}
	return p, 0, false
}

func (s *Server) refuseLogin(c caller, user, scope string, left time.Duration) (*auth.Principal, time.Duration, bool) {
	s.Metrics.AuthBlocked(scope)
	reason := scope + " locked out"
	if scope == "queue" {
		reason = "authentication queue is full"
	}
	s.recordLogin(c, "auth_blocked", "", user, reason, http.StatusTooManyRequests)
	return nil, left, true
}

// clientIP is the peer address, or, when the peer is a trusted proxy, the
// right-most address in X-Forwarded-For that is not itself a trusted proxy.
// Addresses a client writes into the header are never trusted.
func (s *Server) clientIP(r *http.Request) string {
	return s.clientAddr(r.RemoteAddr, r.Header.Values("X-Forwarded-For"))
}

// clientAddr resolves the client address from the peer's host:port and the
// X-Forwarded-For values received, as clientIP does.
func (s *Server) clientAddr(remote string, forwardedFor []string) string {
	peer, err := netip.ParseAddrPort(remote)
	if err != nil {
		return remote
	}
	addr := peer.Addr().Unmap()
	if !s.trusted(addr) {
		return addr.String()
	}
	hops := strings.Split(strings.Join(forwardedFor, ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break // garbage: stop at the last address we could vouch for
		}
		addr = hop.Unmap()
		if !s.trusted(addr) {
			break
		}
	}
	return addr.String()
}

func (s *Server) trusted(a netip.Addr) bool {
	for _, p := range s.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// authenticate picks the method from an Authorization header: Basic for
// local users, "Bearer curral_..." for API keys, a bearer token of sessions
// (when given) for a Basic login made earlier, any other Bearer for OIDC
// JWTs. On failure it returns the attempted method, the claimed user (if
// any) and a reason for the logs; the client only ever sees 401.
func (s *Server) authenticate(ctx context.Context, h string, sessions *auth.Sessions, allow func() bool) (p *auth.Principal, method, user, reason string) {
	scheme, cred, _ := strings.Cut(h, " ")
	cred = strings.TrimSpace(cred)
	if method, reason, ok := agentTokenElsewhere(scheme, cred); ok {
		return nil, method, "", reason
	}
	switch {
	case h == "":
		return nil, "none", "", "no credentials"
	case strings.EqualFold(scheme, "Basic"):
		user, pass, ok := parseBasic(h)
		if !ok {
			return nil, auth.MethodBasic, "", "malformed basic credentials"
		}
		p, checked := s.configFor(ctx).auth.AuthenticateContext(ctx, user, pass, allow)
		if !checked {
			return nil, auth.MethodBasic, user, ""
		}
		if p == nil {
			return nil, auth.MethodBasic, user, "wrong user or password"
		}
		return p, auth.MethodBasic, user, ""
	case strings.EqualFold(scheme, "Bearer") && sessions != nil && strings.HasPrefix(cred, auth.SessionPrefix):
		if p = sessions.Check(s.configFor(ctx).auth, cred); p == nil {
			return nil, auth.MethodBasic, "", "invalid or expired session token"
		}
		return p, auth.MethodBasic, p.Name, ""
	case strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(cred, auth.APIKeyPrefix):
		if p = s.configFor(ctx).auth.AuthenticateAPIKey(cred); p == nil {
			return nil, auth.MethodAPIKey, "", "unknown or expired api key"
		}
		return p, auth.MethodAPIKey, p.Name, ""
	case strings.EqualFold(scheme, "Bearer"):
		if s.OIDC == nil {
			return nil, auth.MethodJWT, "", "jwt authentication not configured"
		}
		p, err := s.OIDC.Authenticate(cred)
		if err != nil {
			return nil, auth.MethodJWT, "", oneLine(err.Error())
		}
		// Roles from the users file's identities (reloadable) join the
		// token's own roles, e.g. for providers like Google that send none.
		return s.configFor(ctx).auth.MapIdentity(p), auth.MethodJWT, p.Name, ""
	}
	return nil, "unknown", "", "unsupported authorization scheme"
}

// parseBasic reads "Basic base64(user:password)", with or without base64
// padding (gRPC clients often leave it out).
func parseBasic(h string) (user, pass string, ok bool) {
	scheme, cred, found := strings.Cut(h, " ")
	if !found || !strings.EqualFold(scheme, "Basic") {
		return "", "", false
	}
	cred = strings.TrimSpace(cred)
	b, err := base64.StdEncoding.DecodeString(cred)
	if err != nil {
		if b, err = base64.RawStdEncoding.DecodeString(cred); err != nil {
			return "", "", false
		}
	}
	return strings.Cut(string(b), ":")
}

// caller is where a request came from, for logs, lockouts and audit.
type caller struct {
	// agentCaller is empty without the agent build tag. First, since a
	// zero-size last field would be padded.
	agentCaller
	ctx          context.Context
	requestID    string
	addr         string // client address, resolved through trusted proxies
	forwardedFor string // X-Forwarded-For as received
}

func (s *Server) httpCaller(r *http.Request) caller {
	return caller{ctx: r.Context(), requestID: requestID(r), addr: s.clientIP(r), forwardedFor: r.Header.Get("X-Forwarded-For"),
		agentCaller: agentCallerOf(r)}
}

func (s *Server) newEvent(r *http.Request, kind string, p *auth.Principal) *audit.Event {
	if e := workerOf(r.Context()); e != nil {
		return e.event
	}
	return s.event(s.httpCaller(r), kind, p)
}

func (s *Server) event(c caller, kind string, p *auth.Principal) *audit.Event {
	ev := &audit.Event{
		TS:           time.Now().UTC(),
		Event:        kind,
		RequestID:    c.requestID,
		RemoteAddr:   c.addr,
		ForwardedFor: c.forwardedFor,
		Version:      s.Version,
	}
	if pol := s.policyFor(c.ctx); pol != nil {
		ev.PolicySHA256 = pol.SHA256
	}
	if p != nil {
		ev.User, ev.Roles, ev.AuthMethod, ev.Issuer = p.Name, p.Roles, p.Method, p.Issuer
		ev.Actor = p.Actor
		if p.Identity != nil {
			ev.Identity = p.Identity.Fields
			ev.Agent = p.Identity.Agent
			ev.RunID = p.Identity.RunID
			ev.ParentRunID = p.Identity.ParentRunID
		}
		if p.Caller != nil {
			ev.Caller = p.Caller.Fields
			if p.Identity == nil {
				ev.Agent = p.Caller.Agent
				ev.RunID = p.Caller.RunID
				ev.ParentRunID = p.Caller.ParentRunID
			}
		}
		agentEvent(ev, p)
	}
	return ev
}

// AuditSQLMode returns the active SQL privacy mode across logging reloads.
func (s *Server) AuditSQLMode() string {
	if mode := s.auditMode.Load(); mode != nil {
		return *mode
	}
	return s.AuditSQL
}

func (s *Server) SetAuditSQLMode(mode string) { s.auditMode.Store(&mode) }

// setSQL records the statement according to the audit SQL mode. The hash is
// always kept so a known statement can be matched later.
func (s *Server) setSQL(ev *audit.Event, sql string) {
	sum := sha256.Sum256([]byte(sql))
	ev.SQLSHA256 = hex.EncodeToString(sum[:])
	switch s.AuditSQLMode() {
	case AuditSQLFull:
		ev.SQL = sql
	case AuditSQLHash:
	default:
		if red, ok := engine.RedactSQL(sql); ok {
			ev.SQL = red
		}
	}
}

type queryRequest struct {
	SQL      string `json:"sql"`
	Params   []any  `json:"params"`
	Database string `json:"database"`
	Format   string `json:"format"`
	DryRun   bool   `json:"dry_run"` // inspect and decide, never execute
	// MaxRows lowers the row limit for this request (0 = the server's and
	// the role's limits only); it can never raise them.
	MaxRows int64 `json:"max_rows"`
}

// dryRunResponse is what a dry run reports instead of executing.
type dryRunResponse struct {
	DryRun        bool                `json:"dry_run"`
	Decision      string              `json:"decision"`
	DecidedBy     string              `json:"decided_by"`
	Reason        string              `json:"reason,omitempty"`
	StatementType string              `json:"statement_type,omitempty"`
	Database      string              `json:"database,omitempty"`
	Tables        []string            `json:"tables"`
	Targets       []string            `json:"targets"`
	Functions     []string            `json:"functions"`
	Databases     []string            `json:"databases"`
	Resolved      bool                `json:"resolved"`
	Limits        map[string]any      `json:"limits,omitempty"`
	MaxRows       int64               `json:"max_rows,omitempty"` // effective row limit
	RowFilters    []string            `json:"row_filters,omitempty"`
	MaskedColumns map[string][]string `json:"masked_columns,omitempty"`
	PolicySHA256  string              `json:"policy_sha256"`
}

// startOnWrite calls start before the first write.
type startOnWrite struct {
	w       io.Writer
	start   func()
	started bool
}

func (s *startOnWrite) Write(b []byte) (int, error) {
	if !s.started {
		s.started = true
		s.start()
	}
	return s.w.Write(b)
}

type countingWriter struct {
	w   io.Writer
	n   int64
	err error
}

func (c *countingWriter) Write(b []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func (s *Server) query(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	start := time.Now()
	ev := s.newEvent(r, "query", p)

	// Requests rejected before anything runs are recorded best-effort.
	reject := func(status int, msg string) {
		writeError(w, status, msg)
		s.Metrics.ObserveQuery(metrics.Query{
			Status: strconv.Itoa(status), Decision: "error", DecidedBy: "request", Roles: p.Roles,
			Stages: map[string]time.Duration{metrics.StageTotal: time.Since(start)},
		})
		if s.Audit != nil {
			ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "error", "request", status, msg
			s.recordRequest(r.Context(), ev)
		}
	}

	var req queryRequest
	if e := workerOf(r.Context()); e != nil {
		req = e.query
	} else {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.MaxBody))
		dec.UseNumber()
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			reject(http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		r, p = s.refreshHTTPPrincipal(w, r, p, surfaceRead)
		if p == nil {
			return
		}
		ev = s.newEvent(r, "query", p)
	}
	s.setSQL(ev, req.SQL)
	ev.ParamsCount = len(req.Params)
	ev.Database = req.Database
	if strings.TrimSpace(req.SQL) == "" {
		reject(http.StatusBadRequest, "sql is required")
		return
	}
	if req.MaxRows < 0 {
		reject(http.StatusBadRequest, "max_rows must be >= 0")
		return
	}
	params, err := convertParams(req.Params)
	if e := workerOf(r.Context()); e != nil && e.flightParams != nil {
		params = e.flightParams
		ev.ParamsCount = len(params)
	}
	if err != nil {
		reject(http.StatusBadRequest, err.Error())
		return
	}
	format, ok := pickFormat(req.Format, r)
	if !ok {
		reject(http.StatusBadRequest, "unsupported format (csv, json, ndjson, arrow, parquet)")
		return
	}
	if (format == encode.Arrow || format == encode.Parquet) && !engine.ArrowAvailable {
		reject(http.StatusNotImplemented, engine.ErrArrowUnavailable.Error())
		return
	}

	var (
		bytes   = countingWriter{w: w}
		started bool
	)
	startStream := func(insp engine.Inspection, maxRows int64) {
		started = true
		h := w.Header()
		h.Set("Content-Type", format.ContentType())
		h.Set("X-Curral-Statement-Type", insp.StatementType)
		h.Add("Trailer", "X-Curral-Error, X-Curral-Row-Count")
		if maxRows > 0 {
			// Clients that cannot read trailers can still tell that a
			// result with exactly this many rows may have been cut.
			h.Set("X-Curral-Max-Rows", strconv.FormatInt(maxRows, 10))
		}
		w.WriteHeader(http.StatusOK)
	}
	trailers := func(rows int64, err error) {
		w.Header().Set("X-Curral-Row-Count", fmt.Sprint(rows))
		if err != nil {
			w.Header().Set("X-Curral-Error", oneLine(err.Error()))
		}
	}
	sink := resultSink{
		rows: func(insp engine.Inspection, maxRows int64, cols []engine.Column, rs engine.Rows) (int64, int64, error) {
			startStream(insp, maxRows)
			rc := http.NewResponseController(w)
			flush := func() {
				if bytes.err == nil {
					if err := rc.Flush(); !errors.Is(err, http.ErrNotSupported) {
						bytes.err = err
					}
				}
			}
			n, err := encode.Write(&bytes, format, cols, rs, encode.Options{
				MaxRows: maxRows,
				Flush:   flush,
			})
			if err == nil {
				flush()
				err = bytes.err
			}
			trailers(n, err)
			return n, bytes.n, err
		},
		started: func() bool { return started },
	}
	if format == encode.Arrow || format == encode.Parquet {
		sink.records = func(insp engine.Inspection, maxRows int64, rr array.RecordReader) (int64, int64, error) {
			// Headers go out with the first byte, so a query that fails
			// before producing data still gets a proper error status.
			out := &startOnWrite{w: &bytes, start: func() { startStream(insp, maxRows) }}
			var (
				n   int64
				err error
			)
			if format == encode.Parquet {
				n, err = engine.WriteParquet(out, rr, maxRows)
			} else {
				n, err = writeIPC(out, rr, maxRows)
			}
			if started {
				if err == nil {
					if flushErr := http.NewResponseController(w).Flush(); !errors.Is(flushErr, http.ErrNotSupported) {
						err = flushErr
					}
				}
				trailers(n, err)
			}
			return n, bytes.n, err
		}
	}

	run := s.runQuery(r.Context(), p, ev, queryCall{
		sql: req.SQL, params: params, database: req.Database, maxRows: req.MaxRows,
		dryRun: req.DryRun, format: string(format), sink: sink,
	})
	if req.DryRun {
		s.finishDryRun(r.Context(), w, ev, run)
		return
	}
	if run.err != nil && !started {
		if run.status == http.StatusServiceUnavailable || run.status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		writeError(w, run.status, run.publicError())
	}
	// A real failure after the 200 went out: abort the connection so every
	// HTTP client sees an incomplete body, not a short result that looks
	// complete (many clients cannot read the X-Curral-Error trailer). The
	// row limit is not a failure; it ends cleanly.
	if started && run.err != nil && !errors.Is(run.err, engine.ErrMaxRows) {
		panic(http.ErrAbortHandler)
	}
}

// resultSink delivers an authorized statement's result to the client. Once
// the policy allowed the statement, the run calls records (Arrow, when set)
// or rows with the effective row limit; they report the rows and bytes
// sent. started tells afterwards whether any of the result reached the
// client: past that point an error can no longer change the response.
type resultSink struct {
	rows    func(insp engine.Inspection, maxRows int64, cols []engine.Column, rs engine.Rows) (rows, bytes int64, err error)
	records func(insp engine.Inspection, maxRows int64, rr array.RecordReader) (rows, bytes int64, err error)
	started func() bool
}

// queryCall is one statement to run for an authenticated caller.
type queryCall struct {
	sql       string
	params    []any
	database  string
	maxRows   int64  // the request's own row limit (0 = none); it only lowers the others
	dryRun    bool   // inspect and decide, never execute
	quotaHeld bool   // internal document validation runs under the write's existing quota
	format    string // for the log line
	// describe, when set, stops the statement right before it would run
	// and receives its description (engine.Request.Describe). Descriptions
	// are logged and audited but kept out of the query metrics.
	describe func(engine.Description) error
	sink     resultSink
}

// queryRun is how a statement ended, for the transport to answer with.
type queryRun struct {
	err     error
	status  int    // HTTP status, also in the audit event and metrics (unset for dry runs)
	refusal string // safe client message when the audit diagnostic contains catalog detail
	dryInsp engine.Inspection
	insp    engine.Inspection
	limits  policy.Limits
	maxRows int64 // effective row limit
	protect map[string]engine.Protection
	// The policy ran (policyCalled) and allowed the statement, or failed
	// (policyE).
	allowed, policyCalled bool
	policyE               error
}

// publicError is what the client may see of the run's error.
func (r *queryRun) publicError() string {
	if r.policyE != nil {
		return "policy evaluation failed"
	}
	if r.refusal != "" {
		return r.refusal
	}
	return engine.PublicError(r.err)
}

// recordUnfinished is deferred by requests that reserve room in the audit
// log. Every normal return has written its event by then, so one still pending
// means a panic is unwinding: the request may have run, so it is recorded, and
// its slot does not stay taken.
func recordUnfinished(r *audit.Reservation, ev *audit.Event) {
	if !r.Pending() {
		return
	}
	ev.Decision, ev.DecidedBy, ev.Status = "error", "engine", http.StatusInternalServerError
	ev.Error = "internal error before the request finished"
	r.Write(ev)
}

// runQuery inspects, authorizes and executes one statement for p, sending
// the result through q.sink, and records it: log, metrics and the audit
// event ev (dry runs are left to finishDryRun). Nothing executes without
// the policy's approval and, with an audit log, room to record it.
func (s *Server) runQuery(ctx context.Context, p *auth.Principal, ev *audit.Event, q queryCall) queryRun {
	ctx = s.pinConfig(ctx)
	start := time.Now()
	// One policy version for the whole request, recorded in its audit event.
	pol := s.policyFor(ctx)
	ev.PolicySHA256 = pol.SHA256

	var (
		run              queryRun
		rows, bytes      int64
		auditE           error
		reservation      *audit.Reservation
		throttled        bool
		protectionDenied bool
		heldGroup        string
		heldActorGroup   string
		heldLimit        int64
		execTimeout      time.Duration
		timing           engine.Timing
		decision         string
		decidedBy        string
		lifecycle        *queryLifecycle
		onQueued         func()
		onExecute        func()
	)
	finishLifecycle := func() {
		if lifecycle != nil {
			lifecycle.finish(ctx, run, rows, bytes, timing, time.Since(start), decision, decidedBy)
			lifecycle = nil
		}
	}
	if s.Events != nil && !q.dryRun && q.describe == nil {
		lifecycle = s.queryLifecycle(ev, q.sql, p.Caller == nil)
		if lifecycle.stream {
			onQueued = func() { lifecycle.phase("queued") }
		}
		onExecute = func() { lifecycle.start(run.insp) }
		defer finishLifecycle()
	}
	defer func() {
		if heldGroup != "" {
			s.groups.release(heldGroup)
		}
		if heldActorGroup != "" {
			s.groups.release(heldActorGroup)
		}
	}()
	defer func() { recordUnfinished(reservation, ev) }()
	throttle := func(group string, limit int64) queryRun {
		err := fmt.Errorf("%w (limit %d for %s)", errConcurrency, limit, group)
		run.err = err
		run.status = http.StatusTooManyRequests
		decision, decidedBy = "error", "concurrency"
		finishLifecycle()
		total := time.Since(start)
		logAttrs := []any{
			"request_id", ev.RequestID, "user", p.Name, "issuer", p.Issuer, "status", run.status,
			"format", q.format, "duration", total, "err", err,
		}
		if ev.Actor != "" {
			logAttrs = append(logAttrs, "actor", ev.Actor)
		}
		if ev.Agent != "" {
			logAttrs = append(logAttrs, "agent", ev.Agent)
		}
		if ev.RunID != "" {
			logAttrs = append(logAttrs, "run_id", ev.RunID)
		}
		if ev.ParentRunID != "" {
			logAttrs = append(logAttrs, "parent_run_id", ev.ParentRunID)
		}
		s.Log.Info(ev.Event, logAttrs...)
		s.Metrics.Throttled()
		if q.describe == nil && !q.dryRun {
			s.Metrics.ObserveQuery(metrics.Query{
				Status: strconv.Itoa(run.status), Decision: "error", DecidedBy: "concurrency",
				Roles: p.Roles, Stages: map[string]time.Duration{metrics.StageTotal: total},
			})
		}
		if s.Audit != nil && !q.dryRun {
			ev.Status, ev.Decision, ev.DecidedBy, ev.Error = run.status, "error", "concurrency", oneLine(err.Error())
			ev.TimingMS = map[string]float64{"total": ms(total)}
			s.recordRequest(ctx, ev)
		}
		return run
	}
	userLabel := "user:" + p.Name
	// Enforce actor (delegating key) and per-user/per-key concurrency quotas
	// before entering the global DuckDB queue, so a burst from one user or
	// agent fanning out across subjects cannot saturate global slots or EXPLAIN
	// workers. If the policy later sets a different limit or concurrency_group,
	// authorize reconciles heldGroup while heldActorGroup stays as the outer cap.
	pooled := workerOf(ctx).pooled()
	if !q.quotaHeld && !pooled {
		if p.Actor != "" {
			if actorLimit := minLimit(s.MaxConcurrencyPerActor, p.ActorMaxConcurrency); actorLimit > 0 {
				actorGroup := "actor:" + p.Actor
				if !s.groups.tryAcquire(actorGroup, actorLimit) {
					return throttle(actorGroup, actorLimit)
				}
				heldActorGroup = actorGroup
			}
		}
		limits, err := admissionLimits(ctx, pol, p, false)
		if err != nil {
			run.err, run.policyE = err, err
			run.status = http.StatusInternalServerError
			s.Log.Error("query admission limits failed", "request_id", ev.RequestID, "err", err)
			if s.Audit != nil && !q.dryRun {
				ev.Status, ev.Decision, ev.DecidedBy, ev.Error = run.status, "error", "policy", oneLine(err.Error())
				s.recordRequest(ctx, ev)
			}
			return run
		}
		if workerOf(ctx).unsupported(limits) {
			run.err, run.status = errWorkerQuota, http.StatusServiceUnavailable
			if !q.dryRun {
				ev.Status, ev.Decision, ev.DecidedBy, ev.Error = run.status, "error", "concurrency", run.err.Error()
				s.recordRequest(ctx, ev)
			}
			return run
		}
		if max := s.concurrencyLimit(p, limits); max > 0 {
			group, label := userGroup(p), userLabel
			if limits.ConcurrencyGroup != "" && !delegated(p) {
				group, label = policyGroup(limits.ConcurrencyGroup), limits.ConcurrencyGroup
			}
			if !s.groups.tryAcquire(group, max) {
				return throttle(label, max)
			}
			heldGroup, heldLimit = group, max
		}
	}
	// The strictest of the server's, the role's and the request's limits.
	rowLimit := func() int64 { return minLimit(minLimit(s.MaxRows, run.limits.MaxRows), q.maxRows) }
	var enforcement map[string]engine.Protection
	authorize := func(ctx context.Context, i engine.Inspection) error {
		run.insp = i
		if e := workerOf(ctx); e != nil && !e.worker.readable(i) {
			return engine.ErrForbidden
		}
		run.policyCalled = true
		input := map[string]any{
			"user":           p.Name,
			"roles":          p.Roles,
			"sql":            q.sql,
			"statement_type": i.StatementType,
			"database":       i.Database,
			"tables":         i.Tables,
			"targets":        i.Targets,
			"functions":      i.Functions,
			"databases":      i.Databases,
			"resolved":       i.Resolved,
			// Lake scans behind views/macros, whose tables are unknown.
			"hidden_remote_scans": i.HiddenRemoteScans,
		}
		queryPolicyIdentity(input, p)
		if delegated(p) && i.StatementType != "SELECT" {
			return engine.ErrForbidden
		}
		ok, err := pol.Allow(ctx, input)
		if err == nil && ok {
			// Limits are part of the decision: if they cannot be
			// computed, the request is not allowed.
			run.limits, err = pol.Limits(ctx, input)
			if err == nil && workerOf(ctx).unsupported(run.limits) {
				run.policyCalled = false
				return errWorkerQuota
			}
			execTimeout = run.limits.Timeout
			if err == nil {
				// Row filters and masks, like limits, are part of the
				// decision: failing to compute them refuses the request.
				run.protect, err = s.protections(ctx, pol, input, i, p, &enforcement)
				if errors.Is(err, engine.ErrForbidden) {
					protectionDenied = true
					return err
				}
			}
		}
		if err != nil {
			run.policyE = err
			return err
		}
		if !ok {
			return engine.ErrForbidden
		}
		if e := workerOf(ctx); e != nil && e.fragment != nil {
			if !s.authorizePartition(ctx, e, p, input, i, run.limits, enforcement) {
				return engine.ErrForbidden
			}
		}
		run.allowed = true
		// Reconcile with the limits of the resolved statement.
		if pooled {
			if err := workerOf(ctx).approve(ctx, run.limits); err != nil {
				throttled = errors.Is(err, errConcurrency)
				// A dry run must surface a failed handshake as an error,
				// even though the statement passed its access policy.
				run.policyCalled = false
				return err
			}
		} else if max := s.concurrencyLimit(p, run.limits); !q.quotaHeld && max > 0 {
			group, label := userGroup(p), userLabel
			if run.limits.ConcurrencyGroup != "" {
				group, label = policyGroup(run.limits.ConcurrencyGroup), run.limits.ConcurrencyGroup
			}
			switch {
			case heldGroup == "":
				if !s.groups.tryAcquire(group, max) {
					throttled = true
					return fmt.Errorf("%w (limit %d for %s)", errConcurrency, max, label)
				}
				heldGroup, heldLimit = group, max
			case heldGroup == group:
				if max < heldLimit && !s.groups.withinLimit(group, max) {
					heldGroup = ""
					throttled = true
					return fmt.Errorf("%w (limit %d for %s)", errConcurrency, max, label)
				}
				heldLimit = max
			default:
				s.groups.release(heldGroup)
				heldGroup = ""
				if !s.groups.tryAcquire(group, max) {
					throttled = true
					return fmt.Errorf("%w (limit %d for %s)", errConcurrency, max, label)
				}
				heldGroup, heldLimit = group, max
			}
		}
		if q.dryRun {
			return engine.ErrDryRun
		}
		// Fail closed: nothing executes without room to record it.
		if s.Audit != nil {
			if reservation, auditE = s.requestReservation(ctx, ev, false); auditE != nil {
				s.Log.Error("query refused: audit unavailable", "request_id", ev.RequestID, "err", auditE)
				return errAudit
			}
		}
		return nil
	}
	emit := func(cols []engine.Column, rs engine.Rows) error {
		var err error
		rows, bytes, err = q.sink.rows(run.insp, rowLimit(), cols, rs)
		return err
	}
	var emitArrow func(array.RecordReader) error
	if q.sink.records != nil {
		emitArrow = func(rr array.RecordReader) error {
			var err error
			rows, bytes, err = q.sink.records(run.insp, rowLimit(), rr)
			return err
		}
	}

	sqlRoles := p.Roles
	if p.RolesBeforeCeiling != nil {
		// SQL predicates retain the same role context as before the ceiling.
		sqlRoles = p.RolesBeforeCeiling
	}
	var dryRunNames *engine.NamedSources
	if q.dryRun && !q.quotaHeld {
		dryRunNames = &engine.NamedSources{}
	}
	err := func() error {
		if q.database != "" {
			err := s.checkQueryDatabase(ctx, pol, p, q.database)
			if err != nil {
				if errors.Is(err, engine.ErrForbidden) {
					run.refusal = "database unavailable; list databases to see available names"
				} else {
					run.refusal = "could not check database availability"
				}
				return err
			}
		}
		return s.Engine.Query(ctx, engine.Request{
			ReadOnly: workerOf(ctx) != nil,
			OnQueued: onQueued, OnExecute: onExecute, EmitArrow: emitArrow, Describe: q.describe,
			SQL: q.sql, Params: q.params, Database: q.database, Timing: &timing, ExecTimeout: &execTimeout,
			Protect: &enforcement, User: p.Name, Issuer: p.Issuer, Roles: sqlRoles, Identity: userGroup(p), IdentityJSON: identityJSON(p.Identity),
			MaskSalt: s.MaskSalt, DryRunNames: dryRunNames,
		}, authorize, emit)
	}()
	run.err, run.maxRows = err, rowLimit()
	if q.dryRun {
		if dryRunNames != nil {
			run.dryInsp = s.dryRunInspection(ctx, pol, p, q.database, run, *dryRunNames)
		}
		if throttled {
			s.Metrics.Throttled()
		}
		return run
	}

	run.status = http.StatusOK
	if err != nil && !q.sink.started() {
		run.status = statusOf(err, run.policyE)
	}
	decision, decidedBy = decisionOf(err, run.allowed, run.policyCalled, run.policyE, auditE)
	if throttled || errors.Is(err, errQuotaUnavailable) {
		decision, decidedBy = "error", "concurrency"
	}
	if throttled {
		s.Metrics.Throttled()
	}
	if protectionDenied {
		decision, decidedBy = "deny", "protection"
	}
	finishLifecycle()

	attrs := []any{
		"request_id", ev.RequestID, "user", p.Name, "issuer", p.Issuer, "status", run.status, "type", run.insp.StatementType,
		"databases", run.insp.Databases, "rows", rows, "format", q.format,
		"duration", time.Since(start),
	}
	if ev.Actor != "" {
		attrs = append(attrs, "actor", ev.Actor)
	}
	if ev.Agent != "" {
		attrs = append(attrs, "agent", ev.Agent)
	}
	if ev.RunID != "" {
		attrs = append(attrs, "run_id", ev.RunID)
	}
	if ev.ParentRunID != "" {
		attrs = append(attrs, "parent_run_id", ev.ParentRunID)
	}
	if err != nil {
		attrs = append(attrs, "err", s.queryLogError(err))
	}
	s.Log.Info(ev.Event, attrs...)

	policyResult := ""
	switch {
	case run.allowed:
		policyResult = "allow"
	case run.policyCalled && run.policyE == nil:
		policyResult = "deny"
	}
	total := time.Since(start)
	if q.describe == nil {
		s.Metrics.ObserveQuery(metrics.Query{
			Status: strconv.Itoa(run.status), Decision: decision, DecidedBy: decidedBy,
			StatementType: run.insp.StatementType, Roles: p.Roles, PolicyResult: policyResult,
			Rows: rows, Bytes: bytes,
			Stages: map[string]time.Duration{
				metrics.StageQueue: timing.Queue, metrics.StageInspect: timing.Inspect,
				metrics.StageAuthorize: timing.Authorize, metrics.StageExecute: timing.Execute,
				metrics.StageTotal: total,
			},
		})
	}

	if s.Audit == nil {
		return run
	}
	if insp := run.insp; insp.StatementType != "" {
		ev.StatementType = insp.StatementType
		ev.Database = insp.Database
		ev.Tables, ev.Targets, ev.Functions = insp.Tables, insp.Targets, insp.Functions
		resolved := insp.Resolved
		ev.Resolved = &resolved
		ev.HiddenRemoteScans = insp.HiddenRemoteScans
	}
	ev.Status, ev.Rows, ev.Bytes = run.status, rows, bytes
	ev.Limits = limitsJSON(run.limits)
	ev.RowFilters, ev.MaskedColumns = protectionSummary(run.protect)
	if len(run.protect) > 0 && err == nil && q.describe == nil {
		s.Metrics.Rewritten()
	}
	if err != nil {
		ev.Error = s.queryLogError(err)
		if run.refusal != "" && errors.Is(err, engine.ErrForbidden) {
			ev.Error = oneLine(err.Error())
		}
	}
	ev.Decision, ev.DecidedBy = decision, decidedBy
	ev.TimingMS = map[string]float64{
		"queue":     ms(timing.Queue),
		"inspect":   ms(timing.Inspect),
		"authorize": ms(timing.Authorize),
		"execute":   ms(timing.Execute),
		"total":     ms(total),
	}
	if reservation != nil {
		reservation.Write(ev)
	} else {
		s.recordRequest(ctx, ev)
	}
	return run
}

// writeIPC writes rr to w as an Arrow IPC stream, cut at maxRows rows (> 0).
func writeIPC(w io.Writer, rr array.RecordReader, maxRows int64) (int64, error) {
	iw := ipc.NewWriter(w, ipc.WithSchema(rr.Schema()))
	n, err := eachRecord(rr, maxRows, iw.Write)
	if cerr := iw.Close(); cerr != nil && err == nil {
		err = cerr
	}
	return n, err
}

// eachRecord hands rr's record batches to fn. With maxRows > 0 the result
// is cut there, and ErrMaxRows reports the cut when more rows existed.
func eachRecord(rr array.RecordReader, maxRows int64, fn func(arrow.RecordBatch) error) (int64, error) {
	var n int64
	for rr.Next() {
		rec := rr.RecordBatch()
		rows := rec.NumRows()
		if maxRows > 0 && n+rows > maxRows {
			if remaining := maxRows - n; remaining > 0 {
				if err := emitArrowBatch(rec, remaining, fn); err != nil {
					return n, err
				}
			}
			return maxRows, engine.ErrMaxRows
		}
		if err := emitArrowBatch(rec, rows, fn); err != nil {
			return n, err
		}
		n += rows
	}
	return n, rr.Err()
}

// DryRunForPrincipal evaluates a single dry-run query for principal p without
// executing it, returning the HTTP status code and JSON body. Used by
// `curral check --policy-tests`.
func (s *Server) DryRunForPrincipal(ctx context.Context, p *auth.Principal, sql, database string, maxRows int64) (int, []byte) {
	ev := s.event(caller{requestID: newRequestID(), addr: "policytest"}, "dry_run", p)
	s.setSQL(ev, sql)
	ev.Database = database
	run := s.runQuery(ctx, p, ev, queryCall{
		sql: sql, database: database, maxRows: maxRows, dryRun: true, format: "json",
		sink: resultSink{started: func() bool { return false }},
	})
	rec := &bufferResponseWriter{header: http.Header{}}
	s.finishDryRun(ctx, rec, ev, run)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.body
}

type bufferResponseWriter struct {
	header http.Header
	code   int
	body   []byte
}

func (b *bufferResponseWriter) Header() http.Header        { return b.header }
func (b *bufferResponseWriter) WriteHeader(statusCode int) { b.code = statusCode }
func (b *bufferResponseWriter) Write(p []byte) (int, error) {
	b.body = append(b.body, p...)
	return len(p), nil
}

// finishDryRun answers a dry run with the inspection and the decision. SQL
// errors and policy failures are reported as for a real query.
func (s *Server) finishDryRun(ctx context.Context, w http.ResponseWriter, ev *audit.Event, run queryRun) {
	insp, err := run.dryInsp, run.err
	resp := dryRunResponse{
		DryRun: true, PolicySHA256: ev.PolicySHA256,
		StatementType: insp.StatementType, Database: insp.Database,
		Tables: nonNil(insp.Tables), Targets: nonNil(insp.Targets),
		Functions: nonNil(insp.Functions), Databases: nonNil(insp.Databases),
		Resolved: insp.Resolved,
	}
	status := http.StatusOK
	var qe *engine.QueryError
	switch {
	case run.refusal != "":
		status = statusOf(err, nil)
		writeError(w, status, run.publicError())
	case errors.Is(err, errConcurrency):
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "1")
		writeError(w, status, run.publicError())
	case protectedQueryFailure(err):
		status = http.StatusBadRequest
		writeError(w, status, run.publicError())
	case errors.As(err, &qe) && run.policyE == nil && (run.allowed || !run.policyCalled):
		// A statement that failed to bind, which the policy would allow:
		// report the error (one it denies is reported as denied, below).
		status = http.StatusBadRequest
		writeError(w, status, engine.PublicError(err))
	case run.allowed && errors.Is(err, engine.ErrForbidden):
		// The policy allowed it, but its row filters or masks cannot be
		// applied to this statement; the run would refuse it the same way.
		resp.Decision, resp.DecidedBy, resp.Reason = "deny", "protection", run.publicError()
		resp.Limits = limitsJSON(run.limits)
		resp.RowFilters, resp.MaskedColumns = dryRunProtectionSummary(run.protect, insp)
	case run.policyCalled && run.policyE == nil:
		resp.DecidedBy = "policy"
		resp.Decision = "deny"
		if run.allowed {
			resp.Decision = "allow"
			resp.Limits = limitsJSON(run.limits)
			resp.MaxRows = run.maxRows
			ev.Limits = resp.Limits
			resp.RowFilters, resp.MaskedColumns = dryRunProtectionSummary(run.protect, insp)
		}
	case errors.Is(err, engine.ErrForbidden):
		resp.Decision, resp.DecidedBy, resp.Reason = "deny", "engine", err.Error()
	default:
		status = statusOf(err, run.policyE)
		writeError(w, status, run.publicError())
	}
	if status == http.StatusOK {
		writeJSON(w, status, resp)
	}
	if err != nil && !errors.Is(err, engine.ErrDryRun) {
		s.Log.Info("dry_run", "request_id", ev.RequestID, "status", status, "err", s.queryLogError(err))
	}
	if s.Audit != nil {
		insp := run.insp
		ev.Event, ev.Status = "dry_run", status
		if insp.StatementType != "" {
			ev.StatementType, ev.Database = insp.StatementType, insp.Database
			ev.Tables, ev.Targets, ev.Functions = insp.Tables, insp.Targets, insp.Functions
			ev.HiddenRemoteScans = insp.HiddenRemoteScans
			resolved := insp.Resolved
			ev.Resolved = &resolved
		}
		if resp.Decision != "" {
			ev.Decision, ev.DecidedBy = resp.Decision, resp.DecidedBy
			if !errors.Is(err, engine.ErrDryRun) && err != nil {
				ev.Error = s.queryLogError(err)
			}
			ev.Limits = limitsJSON(run.limits)
			ev.RowFilters, ev.MaskedColumns = protectionSummary(run.protect)
		} else {
			ev.Decision, ev.DecidedBy = "error", "engine"
			switch {
			case errors.Is(err, errConcurrency), errors.Is(err, errQuotaUnavailable):
				ev.DecidedBy = "concurrency"
			case run.policyE != nil:
				ev.DecidedBy = "policy"
			case protectedQueryFailure(err):
				ev.DecidedBy = "protection"
			}
			ev.Error = s.queryLogError(err)
			if run.refusal != "" && errors.Is(err, engine.ErrForbidden) {
				ev.Error = oneLine(err.Error())
			}
		}
		s.recordRequest(ctx, ev)
	}
}

// protectionSummary lists filtered tables and masked columns (names only)
// for audit events and dry runs.
func protectionSummary(prot map[string]engine.Protection) (filtered []string, masked map[string][]string) {
	for t, p := range prot {
		if p.Filter != "" {
			filtered = append(filtered, t)
		}
		if len(p.Masks) > 0 {
			if masked == nil {
				masked = map[string][]string{}
			}
			masked[t] = slices.Sorted(maps.Keys(p.Masks))
		}
	}
	slices.Sort(filtered)
	return filtered, masked
}

// limitsJSON renders policy limits for responses and audit events.
func limitsJSON(l policy.Limits) map[string]any {
	if l == (policy.Limits{}) {
		return nil
	}
	m := map[string]any{}
	if l.Timeout > 0 {
		m["timeout"] = l.Timeout.String()
	}
	if l.MaxRows > 0 {
		m["max_rows"] = l.MaxRows
	}
	if l.MaxConcurrency > 0 {
		m["max_concurrency"] = l.MaxConcurrency
	}
	if l.ConcurrencyGroup != "" {
		m["concurrency_group"] = l.ConcurrencyGroup
	}
	return m
}

// minLimit is the stricter of two limits where 0 means unlimited.
func minLimit(a, b int64) int64 {
	if a == 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// decisionOf classifies the outcome for the audit log: whether the request
// was allowed, denied or failed, and which component decided.
func decisionOf(err error, allowed, policyCalled bool, policyE, auditE error) (decision, by string) {
	switch {
	case auditE != nil:
		return "error", "audit"
	case protectedQueryFailure(err):
		return "error", "protection"
	case allowed && errors.Is(err, engine.ErrForbidden):
		return "deny", "protection" // filters/masks could not be applied safely
	case allowed:
		return "allow", "policy" // execution errors are in the error field
	case policyE != nil:
		return "error", "policy"
	case policyCalled:
		return "deny", "policy"
	case errors.Is(err, engine.ErrForbidden):
		return "deny", "engine"
	case errors.Is(err, engine.ErrBusy):
		return "error", "queue"
	}
	return "error", "engine"
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

func statusOf(err, policyErr error) int {
	var qe *engine.QueryError
	switch {
	case policyErr != nil:
		return http.StatusInternalServerError
	case errors.Is(err, engine.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, errConcurrency):
		return http.StatusTooManyRequests
	case errors.Is(err, engine.ErrBusy), errors.Is(err, errAudit), errors.Is(err, errWorkerQuota), errors.Is(err, errQuotaUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		return 499 // client closed request
	case protectedQueryFailure(err), errors.As(err, &qe):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func pickFormat(body string, r *http.Request) (encode.Format, bool) {
	if body != "" {
		return encode.ParseFormat(body)
	}
	if q := r.URL.Query().Get("format"); q != "" {
		return encode.ParseFormat(q)
	}
	for part := range strings.SplitSeq(r.Header.Get("Accept"), ",") {
		mt, _, _ := strings.Cut(part, ";")
		if f, ok := encode.ParseFormat(mt); ok {
			return f, true
		}
	}
	return encode.JSON, true
}

// convertParams maps JSON values to driver values. Numbers become int64 when
// integral, float64 otherwise.
func convertParams(in []any) ([]any, error) {
	out := make([]any, len(in))
	for i, v := range in {
		switch t := v.(type) {
		case nil, string, bool:
			out[i] = t
		case json.Number:
			if n, err := t.Int64(); err == nil {
				out[i] = n
			} else if f, err := t.Float64(); err == nil {
				out[i] = f
			} else {
				return nil, fmt.Errorf("params[%d]: invalid number %s", i, t)
			}
		default:
			return nil, fmt.Errorf("params[%d]: only scalar values are supported", i)
		}
	}
	return out, nil
}

func (s *Server) databases(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	dbs, status, msg := s.listDatabases(r.Context(), p, s.newEvent(r, "databases", p))
	if status != http.StatusOK {
		writeSchemaError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"databases": dbs})
}

// listDatabases returns only the attached databases that p can read at least
// one object in (or, when a database has no objects yet, that the policy
// allows p to access). When ev is non-nil the call is audited fail-closed.
func (s *Server) listDatabases(ctx context.Context, p *auth.Principal, ev *audit.Event) ([]engine.DatabaseInfo, int, string) {
	ctx = s.pinConfig(ctx)
	if s.Engine == nil {
		return []engine.DatabaseInfo{}, http.StatusOK, ""
	}
	start := time.Now()
	pol := s.policyFor(ctx)
	if ev != nil {
		ev.PolicySHA256 = pol.SHA256
	}
	fail := func(status int, msg, decidedBy string) ([]engine.DatabaseInfo, int, string) {
		if s.Audit != nil && ev != nil {
			ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "error", decidedBy, status, msg
			s.recordRequest(ctx, ev)
		}
		return nil, status, msg
	}
	release, status, msg, decidedBy := s.acquireListingSlot(ctx, pol, p)
	if status != http.StatusOK {
		return fail(status, msg, decidedBy)
	}
	defer release()

	dbs, err := s.visibleDatabases(ctx, pol, p, "")
	if err != nil {
		status, msg, decidedBy := statusOf(err, nil), "could not load catalog", "engine"
		if errors.Is(err, errMetadataPolicy) {
			status, msg, decidedBy = http.StatusInternalServerError, errMetadataPolicy.Error(), "policy"
		}
		s.Log.Info("databases", "user", p.Name, "status", status, "err", err)
		if ev != nil && s.Audit != nil {
			ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "error", decidedBy, status, oneLine(err.Error())
			s.recordRequest(ctx, ev)
		}
		return nil, status, msg
	}
	reservation, err := s.requestReservation(ctx, ev, true)
	if err != nil {
		return fail(http.StatusServiceUnavailable, errAudit.Error(), "audit")
	}
	defer recordUnfinished(reservation, ev)

	if s.Audit != nil && ev != nil {
		names := make([]string, len(dbs))
		for i, d := range dbs {
			names[i] = d.Name
		}
		ev.Decision, ev.DecidedBy, ev.Status = "allow", "policy", http.StatusOK
		ev.Tables, ev.Rows = names, int64(len(dbs))
		ev.TimingMS = map[string]float64{"total": ms(time.Since(start))}
		reservation.Write(ev)
	}
	return dbs, http.StatusOK, ""
}

// filterVisibleDatabases keeps each attached database that has a readable
// object for p, or, when the database is empty, that the policy allows p to
// read or create objects in.
func (s *Server) filterVisibleDatabases(ctx context.Context, pol *policy.Policy, p *auth.Principal,
	hasTables, readableDBs map[string]bool, database string,
) ([]engine.DatabaseInfo, error) {
	out := []engine.DatabaseInfo{}
	for _, d := range s.Engine.Databases() {
		if database != "" && !strings.EqualFold(database, d.Name) {
			continue
		}
		key := strings.ToLower(d.Name)
		if readableDBs[key] {
			out = append(out, d)
			continue
		}
		if hasTables[key] {
			continue
		}
		ok, err := s.canAccessEmptyDB(ctx, pol, p, d)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *Server) canAccessEmptyDB(ctx context.Context, pol *policy.Policy, p *auth.Principal, d engine.DatabaseInfo) (bool, error) {
	probe := d.Name + "." + d.Schema + ".__curral_probe__"
	selIn := map[string]any{
		"user": p.Name, "roles": p.Roles, "sql": "SELECT * FROM " + probe,
		"statement_type": "SELECT", "database": d.Name,
		"tables": []string{probe}, "targets": []string{}, "functions": []string{},
		"databases": []string{d.Name}, "resolved": true, "hidden_remote_scans": 0,
	}
	queryPolicyIdentity(selIn, p)
	if ok, err := pol.Allow(ctx, selIn); err != nil || ok {
		return ok, err
	}
	if delegated(p) || d.ReadOnly {
		return false, nil
	}
	creIn := map[string]any{
		"user": p.Name, "roles": p.Roles, "sql": "CREATE TABLE " + probe + "(id INT)",
		"statement_type": "CREATE", "database": d.Name,
		"tables": []string{}, "targets": []string{probe}, "functions": []string{},
		"databases": []string{d.Name}, "resolved": true, "hidden_remote_scans": 0,
	}
	queryPolicyIdentity(creIn, p)
	return pol.Allow(ctx, creIn)
}

func schemaPolicyInput(p *auth.Principal, t engine.TableSchema, i engine.Inspection) map[string]any {
	input := map[string]any{
		"user":                p.Name,
		"roles":               p.Roles,
		"sql":                 "SELECT * FROM " + t.Qualified(),
		"statement_type":      i.StatementType,
		"database":            i.Database,
		"tables":              i.Tables,
		"targets":             i.Targets,
		"functions":           i.Functions,
		"databases":           i.Databases,
		"resolved":            i.Resolved,
		"hidden_remote_scans": i.HiddenRemoteScans,
	}
	queryPolicyIdentity(input, p)
	return input
}

// acquireListingSlot enforces per-user / policy concurrency limits on
// metadata listings (/v1/schema, /v1/databases, docs_scope). Fails closed if
// policy limits evaluation errors.
func (s *Server) acquireListingSlot(ctx context.Context, pol *policy.Policy, p *auth.Principal) (func(), int, string, string) {
	if workerOf(ctx).pooled() {
		// The gateway already holds the listing's admission quotas.
		return func() {}, http.StatusOK, "", ""
	}
	var actorGroup string
	if p.Actor != "" {
		if actorLimit := minLimit(s.MaxConcurrencyPerActor, p.ActorMaxConcurrency); actorLimit > 0 {
			g := "actor:" + p.Actor
			if !s.groups.tryAcquire(g, actorLimit) {
				s.Metrics.Throttled()
				return nil, http.StatusTooManyRequests, fmt.Sprintf("%v (limit %d for %s)", errConcurrency, actorLimit, g), "concurrency"
			}
			actorGroup = g
		}
	}
	releaseActor := func() {
		if actorGroup != "" {
			s.groups.release(actorGroup)
		}
	}

	keepActor := false
	defer func() {
		if !keepActor {
			releaseActor()
		}
	}()

	lim, err := admissionLimits(ctx, pol, p, true)
	if err != nil {
		s.Log.Error("listing policy limits failed", "user", p.Name, "issuer", p.Issuer, "err", err)
		return nil, http.StatusInternalServerError, "policy evaluation failed", "policy"
	}
	if workerOf(ctx).unsupported(lim) {
		return nil, http.StatusServiceUnavailable, errWorkerQuota.Error(), "concurrency"
	}
	max := s.concurrencyLimit(p, lim)
	group, label := userGroup(p), "user:"+p.Name
	if lim.ConcurrencyGroup != "" && !delegated(p) {
		group, label = policyGroup(lim.ConcurrencyGroup), lim.ConcurrencyGroup
	}
	if max <= 0 {
		keepActor = true
		return releaseActor, http.StatusOK, "", ""
	}
	if !s.groups.tryAcquire(group, max) {
		s.Metrics.Throttled()
		return nil, http.StatusTooManyRequests, fmt.Sprintf("%v (limit %d for %s)", errConcurrency, max, label), "concurrency"
	}
	keepActor = true
	return func() {
		s.groups.release(group)
		releaseActor()
	}, http.StatusOK, "", ""
}

// schemaResponse lists what the caller may query, for clients (and AI
// agents) that need the structure before writing SQL.
type schemaResponse struct {
	DefaultDatabase string                `json:"default_database"`
	Databases       []engine.DatabaseInfo `json:"databases"`
	Tables          []engine.TableSchema  `json:"tables"`
}

// schema lists tables and views with their columns, keeping only those the
// caller could read; see listSchema. ?database=, ?schema= and ?table=
// narrow the listing. With semantic documents, each table says how many
// are about it; under --docs-scope schema that needs the caller's scope,
// which an unfiltered listing is, so it is listed once.
func (s *Server) schema(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	start := time.Now()
	if s.Docs != nil && len(p.Roles) == 0 {
		// countDocs would refuse too, but only after the whole listing.
		s.Metrics.ObserveSchema(strconv.Itoa(http.StatusForbidden), time.Since(start))
		writeSchemaError(w, http.StatusForbidden, docReadRoleRequired)
		return
	}
	q := r.URL.Query()
	f := engine.SchemaFilter{Database: q.Get("database"), Schema: q.Get("schema"), Table: q.Get("table")}
	var all []string
	var match func(engine.TableSchema) bool
	unfiltered := f == (engine.SchemaFilter{})
	whole := s.Docs != nil && s.docsScope() == DocsScopeSchema && unfiltered
	if unfiltered {
		match = func(t engine.TableSchema) bool { all = append(all, documentTableName(t)); return true }
	}
	tables, status, msg := s.listSchema(r.Context(), p, s.newEvent(r, "schema", p), f, match)
	if status == http.StatusOK && s.Docs != nil {
		var scope *docs.Scope
		if whole {
			scope = s.newDocsScope(p, all, qualifiedNames(tables), nil, nil)
		}
		status, msg = s.countDocs(r, p, tables, scope)
	}
	if status != http.StatusOK {
		s.Metrics.ObserveSchema(strconv.Itoa(status), time.Since(start))
		writeSchemaError(w, status, msg)
		return
	}
	var dbs []engine.DatabaseInfo
	if unfiltered {
		hasTables := map[string]bool{}
		for _, qn := range all {
			hasTables[strings.ToLower(strings.SplitN(qn, ".", 2)[0])] = true
		}
		readableDBs := map[string]bool{}
		for _, t := range tables {
			readableDBs[strings.ToLower(t.Database)] = true
		}
		var err error
		dbs, err = s.filterVisibleDatabases(r.Context(), s.policyFor(r.Context()), p, hasTables, readableDBs, "")
		if err != nil {
			s.Metrics.ObserveSchema(strconv.Itoa(http.StatusInternalServerError), time.Since(start))
			writeSchemaError(w, http.StatusInternalServerError, "policy evaluation failed")
			return
		}
	} else {
		dbs, status, msg = s.listDatabases(r.Context(), p, nil)
		if status != http.StatusOK {
			s.Metrics.ObserveSchema(strconv.Itoa(status), time.Since(start))
			writeSchemaError(w, status, msg)
			return
		}
	}
	defDB := ""
	for _, d := range dbs {
		if strings.EqualFold(d.Name, s.Engine.Default()) {
			defDB = s.Engine.Default()
			break
		}
	}
	s.Metrics.ObserveSchema(strconv.Itoa(http.StatusOK), time.Since(start))
	writeJSON(w, http.StatusOK, schemaResponse{
		DefaultDatabase: defDB, Databases: dbs, Tables: tables,
	})
}

// listSchema lists the tables and views matching f (and match, when set)
// that p could read with "SELECT * FROM object": each one goes through the
// same inspection, policy and protections as a query. Masked columns and
// row-filtered tables are flagged. The listing is logged and audited as ev.
// A status other than 200 comes with the message the client may see.
func (s *Server) listSchema(ctx context.Context, p *auth.Principal, ev *audit.Event, f engine.SchemaFilter,
	match func(engine.TableSchema) bool,
) (tables []engine.TableSchema, status int, msg string) {
	ctx = s.pinConfig(ctx)
	start := time.Now()
	ev.Database = f.Database
	pol := s.policyFor(ctx)
	ev.PolicySHA256 = pol.SHA256

	fail := func(status int, msg, decidedBy string) ([]engine.TableSchema, int, string) {
		if s.Audit != nil {
			ev.Decision, ev.DecidedBy, ev.Status, ev.Error = "error", decidedBy, status, msg
			s.recordRequest(ctx, ev)
		}
		return nil, status, msg
	}
	release, slotStatus, slotMsg, slotBy := s.acquireListingSlot(ctx, pol, p)
	if slotStatus != http.StatusOK {
		return fail(slotStatus, slotMsg, slotBy)
	}
	defer release()
	prot := map[string]map[string]engine.Protection{}
	var policyE error
	tables, err := s.Engine.Schema(ctx, f, func(ctx context.Context, t engine.TableSchema, i engine.Inspection) (bool, error) {
		if match != nil && !match(t) || t.Unavailable {
			return false, nil
		}
		input := schemaPolicyInput(p, t, i)
		ok, err := pol.Allow(ctx, input)
		if err == nil && ok {
			var pr map[string]engine.Protection
			pr, err = s.protections(ctx, pol, input, i, p, nil)
			if errors.Is(err, engine.ErrForbidden) {
				return false, nil // a query on it would be refused too
			}
			prot[t.Qualified()] = pr
		}
		if err != nil {
			policyE = err
		}
		return ok, err
	})
	if err != nil {
		status := statusOf(err, policyE)
		msg := "could not load schema"
		if policyE != nil {
			msg = "policy evaluation failed"
		}
		s.Log.Info("schema", "request_id", ev.RequestID, "user", p.Name, "issuer", p.Issuer, "status", status, "err", err)
		if s.Audit != nil {
			ev.Decision, ev.DecidedBy = decisionOf(err, false, false, policyE, nil)
			ev.Status, ev.Error = status, oneLine(err.Error())
			s.recordRequest(ctx, ev)
		}
		return nil, status, msg
	}

	reservation, err := s.requestReservation(ctx, ev, true)
	if err != nil {
		return fail(http.StatusServiceUnavailable, errAudit.Error(), "audit")
	}
	defer recordUnfinished(reservation, ev)

	listed := make([]string, len(tables))
	for i := range tables {
		t := &tables[i]
		listed[i] = t.Qualified()
		masked := map[string]bool{}
		// A view's protections are on its base tables: it is flagged when
		// any of them is filtered, and so are columns named like a masked one.
		for _, pr := range prot[t.Qualified()] {
			if pr.Filter != "" {
				t.RowFiltered = true
			}
			for c := range pr.Masks {
				masked[strings.ToLower(c)] = true
			}
		}
		for j := range t.Columns {
			t.Columns[j].Masked = masked[strings.ToLower(t.Columns[j].Name)]
		}
	}
	s.Log.Info("schema", "request_id", ev.RequestID, "user", p.Name, "issuer", p.Issuer, "status", http.StatusOK,
		"tables", len(tables), "duration", time.Since(start))
	if s.Audit != nil {
		ev.Decision, ev.DecidedBy, ev.Status = "allow", "policy", http.StatusOK
		ev.Tables, ev.Rows = listed, int64(len(tables))
		ev.TimingMS = map[string]float64{"total": ms(time.Since(start))}
		reservation.Write(ev)
	}
	return tables, http.StatusOK, ""
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Engine.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
