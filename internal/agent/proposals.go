//go:build agent

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/docs"
)

// Semantic document writes asked for by an agent session reach ProposeDoc
// instead of the store. Each is kept here for a while and shown to the
// person with Approve and Reject buttons; a press reaches OnDecision, and
// only an approval by a mapped person applies it, through Backend.ApplyDoc
// as that person, so the docs policy decides for whoever clicked. A
// rejection is open to the person who asked for the change and to anyone
// the docs policy would let make it (Backend.CanApplyDoc), and is recorded
// in the audit log (Backend.RejectDoc) before it takes effect. Every
// text handed to the channel here is formatted with its Markup: titles,
// bodies, summaries and error messages are escaped. The
// proposal outlives the Pi process that made it (an idle conversation may
// be stopped before anyone decides): it keeps the channel and the target.

const (
	proposalTTL        = time.Hour
	maxPendingProposal = 5 // per conversation
)

// Errors returned to the server (and so to the model) by ProposeDoc.
var (
	ErrUnknownSession   = errors.New("no live agent conversation for this session")
	ErrDocsWriteOff     = agentapi.ErrDocsWriteOff // the server answers it 403, so the model stops proposing
	ErrTooManyProposals = agentapi.ErrTooManyProposals
	ErrProposalTooLarge = agentapi.ErrProposalTooLarge
)

type proposal struct {
	id string
	// conv is the proposing conversation's convID: the conversation and its
	// subject, so the outcome is noted to that history alone.
	conv     string
	proposer agentapi.Session // for the audit of the write
	channel  string           // the channel name; decisions come from the same one
	direct   bool             // made in a direct chat, where it is also decided
	ch       agentapi.Channel
	target   agentapi.Target
	p        agentapi.DocProposal
	title    string
	created  time.Time
	// deciding is set (under Manager.mu) while a press is being handled,
	// so a second press at the same moment does not apply it twice.
	deciding bool
}

// ProposeDoc implements agentapi.Hooks. The proposal is rendered first: one
// that cannot be shown in full is refused before it is stored.
func (m *Manager) ProposeDoc(ctx context.Context, sessionID string, p agentapi.DocProposal) (string, error) {
	switch p.Action {
	case "create", "update", "delete":
	default:
		return "", fmt.Errorf("unknown document action %q", p.Action)
	}
	if p.Action != "create" && p.ID == "" {
		return "", fmt.Errorf("%s needs a document id", p.Action)
	}
	if p.Action != "delete" && len(p.Body) == 0 {
		return "", fmt.Errorf("%s needs a document", p.Action)
	}
	if p.Action == "update" && len(p.Current) == 0 {
		return "", fmt.Errorf("update needs the stored document")
	}
	p.ProposalID, p.Proposer = "", agentapi.Session{}
	m.mu.Lock()
	s := m.byID[sessionID]
	m.mu.Unlock()
	if s == nil {
		return "", ErrUnknownSession
	}
	text, err := renderProposal(p, s.ch.Markup())
	if err != nil {
		if errors.Is(err, agentapi.ErrProposalTooLarge) {
			m.log.Info("agent: document change refused: too large to review in the chat", "channel", s.api.Channel, "user", s.userID, "action", p.Action, "doc", p.ID)
		}
		return "", err
	}
	m.mu.Lock()
	if m.byID[sessionID] != s {
		m.mu.Unlock()
		return "", ErrUnknownSession
	}
	if !m.cfg.DocsWrite {
		m.mu.Unlock()
		return "", ErrDocsWriteOff
	}
	pending := 0
	for _, q := range m.proposals {
		if q.conv == s.convID {
			pending++
		}
	}
	if pending >= maxPendingProposal {
		m.mu.Unlock()
		return "", ErrTooManyProposals
	}
	pr := &proposal{
		id:       randomID(12),
		conv:     s.convID,
		proposer: s.api,
		channel:  s.api.Channel,
		direct:   s.api.Direct,
		ch:       s.ch,
		target:   s.target,
		p:        p,
		title:    proposalTitle(p),
		created:  time.Now(),
	}
	// Stored before it is posted, so a very quick press finds it.
	m.proposals[pr.id] = pr
	m.mu.Unlock()

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	if err := s.ch.SendProposal(sctx, s.target, pr.id, text); err != nil {
		m.mu.Lock()
		delete(m.proposals, pr.id)
		m.mu.Unlock()
		m.log.Warn("agent: posting a proposal", "channel", pr.channel, "err", err)
		return "", fmt.Errorf("could not show the proposal in the chat")
	}
	m.log.Info("agent: document change proposed", "channel", pr.channel, "user", s.userID, "action", p.Action, "doc", p.ID, "proposal", pr.id)
	return pr.id, nil
}

// Texts of OnDecision, plain (escaped with the channel's Markup when used).
const (
	msgMayNotDecide = "Only people who can use the agent can decide on this proposal."
	msgUnavailable  = "This proposal is no longer available: it was already decided or it expired."
	msgExpired      = "This proposal expired before anyone decided; nothing was changed. Ask the agent again if it is still useful."
	msgDeciding     = "Someone else's decision on this proposal is being handled right now."
	msgRejected     = "Rejected: nothing was changed."
	msgMayNotReject = "Only the person who asked for this change, or someone allowed to make it, can reject it. The proposal stays open."
	msgCannotCheck  = "Your rejection could not be checked right now; the proposal stays open. Try again in a moment."
	msgNotRecorded  = "Your rejection could not be recorded right now; the proposal stays open. Try again in a moment."
)

// decision is how a settled proposal ended, kept for a while so a late
// press of the same buttons gets the same text back instead of a "no longer
// available" that would overwrite the outcome on screen.
type decision struct {
	channel string
	text    string // formatted for the channel
	at      time.Time
}

// OnDecision implements agentapi.Handler. A press decides only if the
// person is mapped to a known subject; the proposal is claimed (deciding)
// while it is handled, so a second press at the same moment cannot apply
// it again; and an approval the backend refuses for this person alone
// leaves it open for someone else: only an error matching agentapi.ErrFinal
// settles it. Anything else is taken to concern the approver, which costs
// at worst a pointless second try, where the other way round a bystander's
// refusal would burn the proposal for the person allowed to approve it.
// A rejection follows the same rule (see reject).
func (m *Manager) OnDecision(ctx context.Context, ch agentapi.Channel, userID, proposalID string, approve bool) (string, bool) {
	channel := ch.Name()
	esc := withDefaults(ch.Markup()).Escape
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return esc(msgUnavailable), false
	}
	subject := m.cfg.Subject(channel, userID)
	m.mu.Unlock()
	if subject == "" || !m.backend.Known(subject) {
		m.log.Warn("agent: decision refused", "channel", channel, "user", userID, "proposal", proposalID, "subject", subject)
		return esc(msgMayNotDecide), false
	}

	m.mu.Lock()
	if d, ok := m.decided[proposalID]; ok && d.channel == channel {
		m.mu.Unlock()
		return d.text, true
	}
	pr := m.proposals[proposalID]
	if pr == nil || pr.channel != channel {
		m.mu.Unlock()
		return esc(msgUnavailable), true
	}
	if pr.deciding {
		m.mu.Unlock()
		return esc(msgDeciding), false
	}
	if time.Since(pr.created) >= proposalTTL {
		text := esc(msgExpired)
		m.settleLocked(pr, text, "")
		m.mu.Unlock()
		return text, true
	}
	pr.deciding = true
	m.mu.Unlock()

	what := describeAction(pr)
	approver := agentapi.Session{ID: randomID(16), Subject: subject, Channel: channel, Direct: pr.direct, UserID: userID}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	p := pr.p
	p.ProposalID, p.Proposer = pr.id, pr.proposer
	if !approve {
		return m.reject(actx, pr, approver, p, esc, what)
	}
	summary, err := m.backend.ApplyDoc(actx, approver, p)
	switch {
	case err == nil:
		m.log.Info("agent: proposal applied", "channel", channel, "user", userID, "subject", subject, "proposal", proposalID, "summary", summary)
		text := esc("Approved: " + summary)
		m.settle(pr, text, fmt.Sprintf("the person approved your proposal to %s and it was applied (%s).", what, summary))
		return text, true
	case errors.Is(err, agentapi.ErrFinal):
		m.log.Warn("agent: an approved proposal cannot be applied", "channel", channel, "user", userID, "proposal", proposalID, "err", err)
		text := esc("Approved, but it could not be applied: " + err.Error())
		m.settle(pr, text, fmt.Sprintf("the person approved your proposal to %s, but it could not be applied: %s", what, err))
		return text, true
	default:
		m.log.Info("agent: approval refused for this person; the proposal stays open", "channel", channel, "user", userID, "subject", subject, "proposal", proposalID, "err", err)
		m.release(pr)
		return esc("Not applied: " + err.Error() + ". The proposal stays open: someone allowed to make this change can still approve it."), false
	}
}

// reject handles a press of Reject on a claimed proposal. The person who
// asked for the change (the proposing conversation's chat user id and
// subject) may always reject it; anyone else only if the docs policy would
// let them make the change themselves (Backend.CanApplyDoc), since a
// rejection ends the proposal for everyone and a bystander must not burn it
// for the person allowed to approve it. A press that may not reject, or
// whose check or audit record failed, leaves the buttons for others (the
// text goes to the presser alone). A proposal no one could apply any more
// (a final error of the check) is settled as such, as an approval would
// settle it. The rejection takes effect once the audit log has it
// (Backend.RejectDoc).
func (m *Manager) reject(ctx context.Context, pr *proposal, rejecter agentapi.Session, p agentapi.DocProposal, esc func(string) string, what string) (string, bool) {
	log := m.log.With("channel", rejecter.Channel, "user", rejecter.UserID, "subject", rejecter.Subject, "proposal", pr.id)
	proposer := rejecter.UserID == pr.proposer.UserID && rejecter.Subject == pr.proposer.Subject
	if !proposer {
		ok, err := m.backend.CanApplyDoc(ctx, rejecter, p)
		switch {
		case errors.Is(err, agentapi.ErrFinal):
			log.Warn("agent: a proposal pressed for rejection can no longer be applied", "err", err)
			text := esc("This proposal can no longer be applied: " + err.Error() + ". Nothing was changed.")
			m.settle(pr, text, fmt.Sprintf("your proposal to %s can no longer be applied (%s); nothing was changed.", what, err))
			return text, true
		case err != nil:
			log.Warn("agent: could not check whether this person may reject the proposal; it stays open", "err", err)
			m.release(pr)
			return esc(msgCannotCheck), false
		case !ok:
			log.Info("agent: rejection refused: neither the proposer nor allowed to make the change; the proposal stays open")
			m.release(pr)
			return esc(msgMayNotReject), false
		}
	}
	if err := m.backend.RejectDoc(ctx, rejecter, p); err != nil {
		log.Warn("agent: rejection not recorded; the proposal stays open", "err", err)
		m.release(pr)
		return esc(msgNotRecorded), false
	}
	log.Info("agent: proposal rejected", "by_proposer", proposer)
	who := "the person"
	if !proposer {
		who = "someone allowed to make the change"
	}
	text := esc(msgRejected)
	m.settle(pr, text, fmt.Sprintf("%s rejected your proposal to %s; nothing was changed.", who, what))
	return text, true
}

// release gives up the claim on a proposal a press did not settle.
func (m *Manager) release(pr *proposal) {
	m.mu.Lock()
	pr.deciding = false
	m.mu.Unlock()
}

// settle ends a proposal: it is forgotten, its outcome remembered for late
// presses, and the conversation's model told (note) with its next prompt.
func (m *Manager) settle(pr *proposal, text, note string) {
	m.mu.Lock()
	m.settleLocked(pr, text, note)
	m.mu.Unlock()
}

func (m *Manager) settleLocked(pr *proposal, text, note string) {
	delete(m.proposals, pr.id)
	m.decided[pr.id] = decision{channel: pr.channel, text: text, at: time.Now()}
	if note != "" {
		m.addNoteLocked(pr.conv, note)
	}
}

// SendChart implements agentapi.Hooks.
func (m *Manager) SendChart(ctx context.Context, sessionID string, png []byte, caption string) error {
	m.mu.Lock()
	s := m.byID[sessionID]
	m.mu.Unlock()
	if s == nil {
		return ErrUnknownSession
	}
	caption = truncate(strings.TrimSpace(caption), 900)
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	if err := s.ch.SendImage(sctx, s.target, png, s.ch.Markup().Escape(caption)); err != nil {
		m.log.Warn("agent: posting a chart", "channel", s.api.Channel, "err", err)
		return fmt.Errorf("could not post the chart in the chat")
	}
	return nil
}

// ---- rendering ----

// parseDoc decodes a document as the server sends it in a proposal.
func parseDoc(raw json.RawMessage) (docs.Doc, bool) {
	var d docs.Doc
	if len(raw) == 0 || json.Unmarshal(raw, &d) != nil {
		return d, false
	}
	return d, true
}

func proposalTitle(p agentapi.DocProposal) string {
	if d, ok := parseDoc(p.Body); ok && d.Header.Title != "" {
		return d.Header.Title
	}
	if d, ok := parseDoc(p.Current); ok && d.Header.Title != "" {
		return d.Header.Title
	}
	return ""
}

func describeAction(pr *proposal) string {
	t := ""
	if pr.title != "" {
		t = fmt.Sprintf(" %q", oneLine(pr.title))
	}
	switch pr.p.Action {
	case "create":
		return "create the document" + t
	case "update":
		return fmt.Sprintf("update the document %s%s", pr.p.ID, t)
	default:
		return fmt.Sprintf("delete the document %s%s", pr.p.ID, t)
	}
}

// oneLine collapses the line breaks of a text that goes into a note to the
// model, so a title cannot start a line of its own there.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// renderProposal writes a proposal for the chat: what would change, which
// document, and the change itself in full (see review.go): the whole
// document for a create, a diff of every written field for an update, and
// what identifies the document for a delete. It fails with
// agentapi.ErrProposalTooLarge when that does not fit proposalBudget; it
// never cuts.
func renderProposal(p agentapi.DocProposal, mk agentapi.Markup) (string, error) {
	mk = withDefaults(mk)
	var heading string
	switch p.Action {
	case "create":
		heading = "The agent proposes a new semantic document"
	case "update":
		heading = "The agent proposes to change a semantic document"
	default:
		heading = "The agent proposes to delete a semantic document"
	}
	parts := []string{mk.Bold(mk.Escape(heading))}
	if p.ID != "" {
		parts = append(parts, mk.Escape("Document: ")+mk.Code(mk.Escape(reveal(p.ID, true))))
	}
	next, nextOK := parseDoc(p.Body)
	cur, curOK := parseDoc(p.Current)
	switch p.Action {
	case "create":
		if !nextOK {
			return "", errUnreadableProposal
		}
		parts = append(parts, mk.Escape("Title: ")+mk.Bold(mk.Escape(reveal(next.Header.Title, true))),
			mk.Escape("The complete document:"), mk.Pre(documentView(next)))
	case "update":
		if !nextOK || !curOK {
			return "", errUnreadableProposal
		}
		diff, ok := diffView(cur, next)
		if !ok {
			return "", agentapi.ErrProposalTooLarge
		}
		parts = append(parts, mk.Escape("Title now: ")+mk.Bold(mk.Escape(reveal(cur.Header.Title, true))),
			mk.Escape("Every change (- now, + proposed; unchanged lines left out are marked @@):"), mk.Pre(diff))
	default:
		if curOK {
			parts = append(parts, mk.Escape("Title: ")+mk.Bold(mk.Escape(reveal(cur.Header.Title, true))),
				mk.Escape("Document to delete:"), mk.Pre(deleteView(cur)))
		}
	}
	parts = append(parts, mk.Escape("Nothing is saved unless someone approves. The change is made as the person who approves it, under their permissions."))
	text := strings.Join(parts, "\n\n")
	if len(text) > proposalBudget(mk) {
		return "", agentapi.ErrProposalTooLarge
	}
	return text, nil
}

// errUnreadableProposal is a proposal whose document does not decode; the
// server never sends one.
var errUnreadableProposal = errors.New("the proposed document could not be read")
