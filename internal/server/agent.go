//go:build agent

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/rls"
)

// The built-in agent (--agent) runs one process per conversation, each
// talking to the server over a loopback listener (AgentHandler) with a
// token of its own (IssueToken). The token stands for the person: requests
// run as their subject, delegated by the actor "agent", read-only, under
// the same policy, row filters, masks, limits and audit as anyone else.
// Agent tokens are refused everywhere but on that listener, and nothing but
// agent tokens is accepted there.
//
// All of it is built only with the agent build tag. The rest of the package
// reaches it through a few seams, each stubbed out in agent_off.go so a
// default build has no agent code on any request path: agentState in
// Server, agentCaller in caller, agentLogin in login, agentTokenElsewhere in
// authenticate, agentEvent in event and docAgent in docWriter.

// agentState is the agent's part of a Server.
type agentState struct {
	// AgentHooks is the built-in agent's session manager (--agent): it
	// receives the document writes agent sessions propose and the charts
	// they render. Nil refuses both.
	AgentHooks agentapi.Hooks
	// AgentDocsWrite lets agent sessions propose document writes, applied
	// by ApplyDoc for the person who approves them; off, they are refused.
	// Atomic: the agent file's docs_write, set at boot and by a SIGHUP
	// reload while requests read it.
	AgentDocsWrite atomic.Bool
	agentTokens    auth.AgentTokens
}

// agentCaller is the agent's part of a caller.
type agentCaller struct {
	agent bool // on the agent's internal listener: agent tokens only
}

func agentCallerOf(r *http.Request) agentCaller { return agentCaller{agent: onAgentListener(r)} }

// Errors of agent sessions' document writes (docAgent).
var (
	// errDocProposed stops an agent session's write once every check that
	// does not need the docs policy has passed: it becomes a proposal.
	errDocProposed = errors.New("document write proposed")
	// errDocChecked stops a write checked on behalf of a person deciding on
	// a proposal (CanApplyDoc) once the docs policy has allowed it: nothing
	// is written.
	errDocChecked = errors.New("document write allowed, not performed")
	// errAgentDocs refuses an agent session's write when the agent's
	// document writes are off. It is read by the model, so it says plainly
	// that trying again is pointless.
	errAgentDocs = errors.New("documentation changes are turned off for this agent: nothing was saved or shown to the person. " +
		"Do not propose document changes again; if something is worth recording, tell the person in your answer instead")
	// errAgentDocsApply is the same refusal for a person approving a
	// proposal made before the writes were turned off.
	errAgentDocsApply = errors.New("document changes from the chat agent are turned off on this server")
)

type agentListenerKey struct{}

// onAgentListener reports whether r came in through AgentHandler.
func onAgentListener(r *http.Request) bool {
	on, _ := r.Context().Value(agentListenerKey{}).(bool)
	return on
}

// AgentHandler serves the agent's internal listener: the usual API (POST
// /mcp whatever MCPEnabled says, /v1/query, /v1/schema, /v1/docs, ...) and
// POST /agent/chart, to agent tokens only. Bind it to loopback alone.
func (s *Server) AgentHandler() http.Handler {
	mux := http.NewServeMux()
	s.apiRoutes(mux)
	s.mcpRoute(mux)
	mux.HandleFunc("POST /agent/chart", s.authed(s.agentChart))
	h := withRequestID(withCompression(mux))
	return s.trackHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), agentListenerKey{}, true)))
	}))
}

// agentLogin authenticates a request on the internal listener (ok true,
// whatever the outcome; false elsewhere, for login to go on): a live
// agent token, nothing else. Failures are logged and audited but count
// towards no lockout: the listener is loopback only, the tokens cannot be
// guessed, and a conversation ending while its process still calls in must
// not lock 127.0.0.1 out of the public listener.
func (s *Server) agentLogin(c caller, header string) (_ *auth.Principal, ok bool) {
	if !c.agent {
		return nil, false
	}
	scheme, cred, _ := strings.Cut(header, " ")
	var p *auth.Principal
	reason := "not an agent token"
	if strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(strings.TrimSpace(cred), auth.AgentTokenPrefix) {
		reason = "unknown or revoked agent token"
		if sess, ok := s.agentTokens.Session(strings.TrimSpace(cred)); ok {
			if p = s.configFor(c.ctx).auth.AgentPrincipal(sess, s.AgentDocsWrite.Load()); p == nil {
				reason = "invalid agent session subject"
			}
		}
	}
	if p == nil {
		s.loginFailure(c, auth.MethodAgent, "", reason)
	}
	return p, true
}

// agentTokenElsewhere refuses an agent token in authenticate, which serves
// every listener but the internal one: agent tokens are good there only
// (agentLogin).
func agentTokenElsewhere(scheme, cred string) (method, reason string, ok bool) {
	if strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(cred, auth.AgentTokenPrefix) {
		return auth.MethodAgent, "agent token outside the internal listener", true
	}
	return "", "", false
}

// agentEvent writes an agent principal's audit-only context to ev's caller,
// unless a Caller of the principal's own is there already.
func agentEvent(ev *audit.Event, p *auth.Principal) {
	if p.Caller == nil && len(p.AuditContext) > 0 {
		// A copy: a handler may add to the event's (a proposal id).
		ev.Caller = maps.Clone(p.AuditContext)
	}
}

// docAgent is what docWriter does differently for the agent, for one
// request; nil (every method a no-op) for an ordinary write.
//
// A built-in agent session (p.AgentSession) never writes: its request goes
// through every check that changes nothing (id, body, scope, If-Match,
// names, SQL; a PATCH is merged) and is then handed to AgentHooks as a
// proposal, answered 202 and audited as doc_propose_<action>. The person
// approving it has it applied by ApplyDoc, under the docs policy. The
// policy is not asked here: it decides for whoever approves.
//
// A request whose context carries docCheckKey (set by CanApplyDoc only,
// never from HTTP) is checked and not performed: everything up to and
// including the docs policy runs as for the write, and an allowed one
// answers 200 with no body, changes nothing and is audited as
// doc_check_<action>.
type docAgent struct {
	s        *Server
	p        *auth.Principal
	action   string
	propose  bool
	dry      bool
	proposal agentapi.DocProposal
}

func (s *Server) docAgent(r *http.Request, p *auth.Principal, action string) *docAgent {
	propose := p.AgentSession != ""
	dry, _ := r.Context().Value(docCheckKey{}).(bool)
	if !propose && !dry {
		return nil
	}
	return &docAgent{s: s, p: p, action: action, propose: propose, dry: dry && !propose}
}

// event is the audit event's kind.
func (a *docAgent) event(action string) string {
	switch {
	case a == nil:
		return "doc_" + action
	case a.propose:
		return "doc_propose_" + action
	default:
		return "doc_check_" + action
	}
}

// refused returns the status and message of a proposal refused outright,
// or 0.
func (a *docAgent) refused() (int, string) {
	if a == nil || !a.propose {
		return 0, ""
	}
	if len(a.p.Roles) == 0 {
		return http.StatusForbidden, docReadRoleRequired // the answer can quote the document
	}
	// p.DocsWrite is the server's setting when the request came in; it is
	// checked again by the session manager, should a reload turn it off
	// meanwhile.
	if a.s.AgentHooks == nil || !a.p.DocsWrite || !a.s.AgentDocsWrite.Load() {
		return http.StatusForbidden, errAgentDocs.Error()
	}
	return 0, ""
}

// beforePolicy stops a proposal once the names are resolved: the SQL is
// validated and the proposal taken, and errDocProposed ends the store's
// write.
func (a *docAgent) beforePolicy(ctx context.Context, ev *audit.Event, old, next *docs.Doc) error {
	if a == nil || !a.propose {
		return nil
	}
	if next != nil {
		if err := a.s.validateDocSQLs(ctx, a.s.DocsValidateSQL, ev, next, a.p, true); err != nil {
			return err
		}
	}
	// Marshaled here, under the store's lock: old is the stored document
	// itself.
	a.proposal = agentapi.DocProposal{Action: a.action, ID: ev.Doc}
	if old != nil {
		a.proposal.Current, _ = json.Marshal(old)
	}
	if next != nil {
		a.proposal.Body = writerFields(next)
	}
	return errDocProposed
}

// afterPolicy stops a check once the docs policy has allowed it.
func (a *docAgent) afterPolicy() error {
	if a != nil && a.dry {
		return errDocChecked
	}
	return nil
}

// handled answers the outcomes of a proposal or a check, reporting whether
// it did.
func (a *docAgent) handled(w http.ResponseWriter, r *http.Request, ev *audit.Event, err error, finish func(status int, decision, decidedBy, msg string)) bool {
	if a == nil {
		return false
	}
	switch {
	case errors.Is(err, errDocProposed):
		proposalID, err := a.s.AgentHooks.ProposeDoc(r.Context(), a.p.AgentSession, a.proposal)
		if err != nil {
			// The session manager's refusals are addressed to the model,
			// which must change what it asks rather than retry; only a
			// failure to reach the person is a 503. docs_write is applied
			// there too: a reload that turned it off between the check
			// above and here is the same refusal.
			switch {
			case errors.Is(err, agentapi.ErrDocsWriteOff):
				finish(http.StatusForbidden, "deny", "agent", errAgentDocs.Error())
			case errors.Is(err, agentapi.ErrProposalTooLarge):
				finish(http.StatusRequestEntityTooLarge, "deny", "agent", agentapi.ErrProposalTooLarge.Error())
			case errors.Is(err, agentapi.ErrTooManyProposals):
				finish(http.StatusTooManyRequests, "deny", "agent", agentapi.ErrTooManyProposals.Error())
			default:
				a.s.Log.Error("document proposal failed", "request_id", ev.RequestID, "err", err)
				finish(http.StatusServiceUnavailable, "error", "agent", "could not show the proposal to the person: nothing was saved")
			}
			return true
		}
		// The proposal id ties this event to the write's, should the
		// proposal be approved (ApplyDoc).
		auditCaller(ev)["proposal_id"] = proposalID
		out := map[string]any{"status": "pending_approval", "saved": false, "action": a.action,
			"message": "Not saved: the change was shown to the person in the chat and is applied only if they approve it. " +
				"Do not send it again; tell them it awaits their approval."}
		if a.proposal.ID != "" {
			out["id"] = a.proposal.ID
		}
		writeJSON(w, http.StatusAccepted, out)
		finish(http.StatusAccepted, "propose", "agent", "")
		return true
	case errors.Is(err, errDocChecked):
		w.WriteHeader(http.StatusOK)
		finish(http.StatusOK, "allow", "policy", "")
		return true
	}
	return false
}

// docCheckKey marks the context of a write CanApplyDoc checks without
// performing it (see docWriter).
type docCheckKey struct{}

// auditCaller returns the audit-only context of ev, to add to, creating it
// if need be; a copy, so the principal's own map is never changed.
func auditCaller(ev *audit.Event) map[string]any {
	m, _ := ev.Caller.(map[string]any)
	m = maps.Clone(m)
	if m == nil {
		m = map[string]any{}
	}
	ev.Caller = m
	return m
}

// writerFields is what a writer sends of d (POST or PUT /v1/docs): the
// fields the server sets left out.
func writerFields(d *docs.Doc) json.RawMessage {
	var v struct {
		Header struct {
			Title       string   `json:"title"`
			Description string   `json:"description,omitempty"`
			UsedFor     []string `json:"used_for,omitempty"`
		} `json:"header"`
		Context docs.Context `json:"context"`
	}
	v.Header.Title, v.Header.Description, v.Header.UsedFor = d.Header.Title, d.Header.Description, d.Header.UsedFor
	v.Context = d.Context
	b, _ := json.Marshal(v)
	return b
}

// IssueToken returns a bearer token for sess, good on AgentHandler until
// RevokeToken or a restart.
func (s *Server) IssueToken(sess agentapi.Session) string { return s.agentTokens.Issue(sess) }

// RevokeToken voids a token IssueToken returned.
func (s *Server) RevokeToken(token string) { s.agentTokens.Revoke(token) }

// Known reports whether the users file's identities give subject any role.
func (s *Server) Known(subject string) bool { return s.currentConfig().auth.HasIdentityRoles(subject) }

// AuthorizationFingerprint describes the permissions under which an agent
// may fill a conversation history. An empty fingerprint means no roles.
func (s *Server) AuthorizationFingerprint(subject string) string {
	cfg := s.currentConfig()
	roles := cfg.auth.MapIdentity(&auth.Principal{Name: subject}).Roles
	if len(roles) == 0 {
		return ""
	}
	scope := struct {
		Roles   []string
		Policy  string
		Filters map[string]string
	}{Roles: roles, Filters: map[string]string{}}
	if p := cfg.policy; p != nil {
		scope.Policy = p.SHA256
	}
	rules := cfg.rules
	identity := rls.Subject{Name: subject, Roles: roles}
	for _, table := range rules.TablesFor(identity) {
		where, _ := rules.Filter(table, identity)
		scope.Filters[strings.ToLower(table)] = where
	}
	b, _ := json.Marshal(scope)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// AgentBackend is s as the agent's session manager sees it, with the base
// URL its internal listener ended up on.
func (s *Server) AgentBackend(internalURL string) agentBackend {
	return agentBackend{s, strings.TrimRight(internalURL, "/")}
}

type agentBackend struct {
	*Server
	url string
}

func (b agentBackend) InternalURL() string { return b.url }

// ApplyDoc performs a document write an agent session proposed, on behalf
// of approver: as their subject, delegated by the actor "agent", through
// docWriter like any write, so validation, the docs policy (which sees
// input.actor and input.identity) and the audit all apply. A document
// changed since it was proposed is not overwritten: the write insists on
// the version the person was shown. Errors are fit for the chat.
//
// An outcome no approver could get past is an agentapi.Final error, which
// settles the proposal: documents or the agent's document writes are off,
// the proposal is malformed, the document is gone or changed (412 included),
// or the write itself is invalid (400, 404, 413: validation, names, SQL).
// Anything that concerns this approver or this moment is a plain error and
// leaves the proposal open for someone else or another try: the docs policy
// refused them (403), they have no valid identity, a document out of their
// --docs-scope, or the server could not do it now (5xx: policy evaluation,
// audit log or catalog unavailable).
func (s *Server) ApplyDoc(ctx context.Context, approver agentapi.Session, prop agentapi.DocProposal) (string, error) {
	rec, err := s.agentDocWrite(ctx, approver, prop, false)
	if err != nil {
		return "", err
	}
	var out struct {
		Error  string `json:"error"`
		ID     string `json:"id"`
		Header struct {
			Title string `json:"title"`
		} `json:"header"`
	}
	json.Unmarshal(rec.body, &out)
	switch rec.code {
	case http.StatusNoContent:
		return "deleted document " + prop.ID, nil
	case http.StatusOK, http.StatusCreated:
		verb := "saved"
		if rec.code == http.StatusCreated {
			verb = "created"
		}
		return fmt.Sprintf("%s document %s (%s)", verb, out.ID, oneLine(out.Header.Title)), nil
	}
	return "", s.agentDocError(prop, rec)
}

// CanApplyDoc reports whether ApplyDoc would perform prop for approver,
// without performing it: the same preconditions, the same docWriter run as
// approver up to and including the docs policy decision (scope, If-Match,
// names and the policy's input are those of the write), stopped there.
// Nothing is written and no document changes. The check is audited once, as
// doc_check_<action>, with the decision the write would get (allow by the
// policy; deny by the policy, 403; not found in the approver's scope, 404)
// and the same proposal_id and proposer as the write, like a dry run of a
// query; it is refused, as the write would be, while the audit log cannot
// record it.
//
// false with no error: the policy refuses the write for approver, or the
// document is out of their --docs-scope. An agentapi.Final error: no one
// could apply prop (see ApplyDoc). Any other error: it could not be decided
// now (policy evaluation failed, audit log or catalog unavailable).
func (s *Server) CanApplyDoc(ctx context.Context, approver agentapi.Session, prop agentapi.DocProposal) (bool, error) {
	rec, err := s.agentDocWrite(ctx, approver, prop, true)
	if err != nil {
		return false, err
	}
	switch rec.code {
	case http.StatusOK:
		return true, nil
	case http.StatusForbidden:
		return false, nil
	}
	err = s.agentDocError(prop, rec)
	if rec.code == http.StatusNotFound && !errors.Is(err, agentapi.ErrFinal) {
		return false, nil // stored, but out of the approver's scope
	}
	return false, err
}

// RejectDoc records in the audit log that rejecter rejected prop: a
// doc_reject_<action> event as rejecter (their subject, the actor "agent",
// their chat user id) with the document, the proposal_id and the proposer,
// decision "reject", decided_by "proposer" when rejecter is the person who
// asked for it (same channel, chat user id and subject) and "policy"
// otherwise (the session manager lets anyone else reject only when
// CanApplyDoc said the docs policy would let them make the change). Nothing
// else happens here: the proposal lives in the session manager. An error
// (the audit log cannot record it now, an invalid identity) means the
// rejection must not take effect.
func (s *Server) RejectDoc(ctx context.Context, rejecter agentapi.Session, prop agentapi.DocProposal) error {
	ctx = s.pinConfig(ctx)
	p := s.configFor(ctx).auth.AgentPrincipal(rejecter, true)
	if p == nil {
		return errors.New("the person has no valid identity")
	}
	p.AgentSession = ""
	p.AuditContext = proposalAudit(p.AuditContext, prop)
	ev := s.event(caller{requestID: newRequestID(), agentCaller: agentCaller{agent: true}}, "doc_reject_"+prop.Action, p)
	ev.Doc = prop.ID
	ev.Decision, ev.DecidedBy, ev.Status = "reject", "policy", http.StatusOK
	if prop.Proposer.UserID != "" && rejecter.UserID == prop.Proposer.UserID &&
		rejecter.Channel == prop.Proposer.Channel && rejecter.Subject == prop.Proposer.Subject {
		ev.DecidedBy = "proposer"
	}
	if s.Audit == nil {
		return nil
	}
	res, err := s.Audit.Reserve(time.Second)
	if err != nil {
		s.Log.Error("rejection refused: audit unavailable", "request_id", ev.RequestID, "err", err)
		return errors.New("the audit log cannot record the rejection right now")
	}
	res.Write(ev)
	return nil
}

// proposalAudit adds to an approver's audit-only context the proposal and
// who proposed it, so the write's (or the check's, or the rejection's)
// event can be tied to the doc_propose_* event carrying the same
// proposal_id. A copy: the principal's map is never changed.
func proposalAudit(ac map[string]any, prop agentapi.DocProposal) map[string]any {
	ac = maps.Clone(ac)
	if ac == nil {
		ac = map[string]any{}
	}
	if prop.ProposalID != "" {
		ac["proposal_id"] = prop.ProposalID
	}
	if prop.Proposer.Subject != "" {
		ac["proposed_by"] = prop.Proposer.Subject
	}
	if prop.Proposer.UserID != "" {
		ac["proposed_by_chat_user_id"] = prop.Proposer.UserID
	}
	return ac
}

// agentDocWrite runs prop through docWriter as approver (checked only, with
// dry) and returns the response. Preconditions no approver could get past
// are agentapi.Final errors; an approver without a valid identity a plain
// one.
func (s *Server) agentDocWrite(ctx context.Context, approver agentapi.Session, prop agentapi.DocProposal, dry bool) (*bufferResponseWriter, error) {
	if s.Docs == nil {
		return nil, agentapi.Final("semantic documents are not enabled on this server")
	}
	if !s.AgentDocsWrite.Load() {
		return nil, agentapi.Final(errAgentDocsApply.Error())
	}
	ctx = s.pinConfig(ctx)
	p := s.configFor(ctx).auth.AgentPrincipal(approver, true)
	if p == nil {
		return nil, errors.New("the approver has no valid identity")
	}
	if len(p.Roles) == 0 {
		// Before the stored document is compared: the answer tells whether
		// it changed.
		return nil, errors.New("the approver no longer has a role")
	}
	// Written as the approver, not proposed again.
	p.AgentSession = ""
	// The write's audit event names the proposal and who proposed it, next
	// to the approver's own chat user id.
	p.AuditContext = proposalAudit(p.AuditContext, prop)

	var method, path string
	var body []byte
	switch prop.Action {
	case "create":
		method, path, body = http.MethodPost, "/v1/docs", prop.Body
	case "update":
		method, path, body = http.MethodPut, "/v1/docs/"+prop.ID, prop.Body
	case "delete":
		method, path = http.MethodDelete, "/v1/docs/"+prop.ID
	default:
		return nil, agentapi.Final(fmt.Sprintf("unknown document action %q", prop.Action))
	}
	if prop.Action != "create" && !docs.ValidID(prop.ID) {
		return nil, agentapi.Final("invalid document id")
	}
	ifMatch := ""
	if prop.Current != nil {
		var shown docs.Doc
		if err := json.Unmarshal(prop.Current, &shown); err != nil {
			return nil, agentapi.Final("invalid proposal")
		}
		cur, tag, err := s.Docs.Get(prop.ID)
		if err != nil {
			return nil, agentapi.Final("the document no longer exists")
		}
		a, _ := json.Marshal(shown)
		b, _ := json.Marshal(cur)
		if !bytes.Equal(a, b) {
			return nil, agentapi.Final(msgDocChanged)
		}
		ifMatch = tag
	}

	ctx = context.WithValue(ctx, ctxKey{}, newRequestID())
	if dry {
		ctx = context.WithValue(ctx, docCheckKey{}, true)
	}
	r, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return nil, agentapi.Final("invalid proposal")
	}
	r.Header.Set("Content-Type", "application/json")
	if ifMatch != "" {
		r.Header.Set("If-Match", ifMatch)
	}
	if prop.ID != "" {
		r.SetPathValue("id", prop.ID)
	}
	rec := &bufferResponseWriter{header: http.Header{}, code: http.StatusOK}
	s.docWriter(prop.Action, false)(rec, r, p)
	return rec, nil
}

// agentDocError is the error of a docWriter response that is not a
// success, final or not as ApplyDoc documents.
func (s *Server) agentDocError(prop agentapi.DocProposal, rec *bufferResponseWriter) error {
	var out struct {
		Error string `json:"error"`
	}
	json.Unmarshal(rec.body, &out)
	msg := out.Error
	if msg == "" {
		msg = fmt.Sprintf("document write failed (HTTP %d)", rec.code)
	}
	switch rec.code {
	case http.StatusPreconditionFailed:
		return agentapi.Final(msgDocChanged)
	case http.StatusNotFound:
		// Under --docs-scope schema a document about tables the approver
		// cannot read is "not found" to them alone: still stored, another
		// approver may reach it. Otherwise it went away in the meantime.
		if prop.Action != "create" {
			if _, _, err := s.Docs.Get(prop.ID); err == nil {
				return errors.New("the document is about tables you may not read")
			}
		}
		return agentapi.Final(msg)
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return agentapi.Final(msg)
	}
	return errors.New(msg)
}

// msgDocChanged is the final ApplyDoc error for a document changed since
// the person was shown it.
const msgDocChanged = "the document changed since it was proposed; ask the agent again"

// Limits of POST /agent/chart.
const (
	maxChartBytes   = 5 << 20
	maxChartCaption = 1024
)

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// agentChart posts a chart an agent session rendered (a PNG body, the
// caption in ?caption=) to the session's conversation.
func (s *Server) agentChart(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	start := time.Now()
	ev := s.newEvent(r, "agent_chart", p)
	finish := func(status int, decision, msg string) {
		if msg != "" {
			writeError(w, status, msg)
		} else {
			w.WriteHeader(status)
		}
		if s.Audit != nil {
			ev.Decision, ev.DecidedBy, ev.Status, ev.Error = decision, "agent", status, msg
			ev.TimingMS = map[string]float64{"total": ms(time.Since(start))}
			s.Audit.Record(ev)
		}
	}
	if p.AgentSession == "" {
		finish(http.StatusForbidden, "deny", "agent sessions only")
		return
	}
	if s.AgentHooks == nil {
		finish(http.StatusServiceUnavailable, "error", "charts are not available")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "image/png" {
		finish(http.StatusUnsupportedMediaType, "error", "the body must be image/png")
		return
	}
	caption := r.URL.Query().Get("caption")
	if len(caption) > maxChartCaption || !utf8.ValidString(caption) {
		finish(http.StatusBadRequest, "error", fmt.Sprintf("caption must be UTF-8 of at most %d bytes", maxChartCaption))
		return
	}
	png, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChartBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			finish(http.StatusRequestEntityTooLarge, "error", fmt.Sprintf("chart larger than %d bytes", maxChartBytes))
			return
		}
		finish(http.StatusBadRequest, "error", "invalid request body: "+err.Error())
		return
	}
	if !bytes.HasPrefix(png, pngMagic) {
		finish(http.StatusBadRequest, "error", "the body is not a PNG image")
		return
	}
	r, p = s.refreshHTTPPrincipal(w, r, p, surfaceRead)
	if p == nil {
		return
	}
	ev = s.newEvent(r, "agent_chart", p)
	ev.Bytes = int64(len(png))
	if err := s.AgentHooks.SendChart(r.Context(), p.AgentSession, png, caption); err != nil {
		s.Log.Error("chart post failed", "request_id", ev.RequestID, "err", err)
		finish(http.StatusBadGateway, "error", "could not post the chart to the conversation")
		return
	}
	finish(http.StatusNoContent, "allow", "")
}
