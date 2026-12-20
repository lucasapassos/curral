//go:build agent

// Package agentapi holds the contracts between the three parts of the
// built-in agent (--agent): the chat channels (Slack, Telegram), the session
// manager that drives one Pi process per conversation, and the curral server
// those processes query. It has no logic (beyond the ErrFinal marker) and
// imports nothing of curral, so each part depends on it alone and never on
// another part.
package agentapi

import (
	"context"
	"encoding/json"
	"errors"
)

// Channel names, as used in Incoming.Channel, Session.Channel and the
// execution identity's "channel" field.
const (
	ChannelSlack    = "slack"
	ChannelTelegram = "telegram"
)

// Target is where a reply goes.
//
// Chat is the Telegram chat id or the Slack channel id.
//
// Thread names one conversation inside the chat, empty when the chat is the
// conversation. Its value belongs to the channel: the session manager only
// compares it (it is part of the conversation key, see Incoming) and hands
// it back verbatim with every message of that conversation, so a channel
// may encode in it whatever it needs to answer in the right place.
//   - Slack: the thread_ts of the thread.
//   - Telegram: "<topic>" for a forum topic, "<topic>:<message id>" or
//     ":<message id>" when answers are attached as replies to the question
//     that started the conversation (plain groups have no threads, only
//     replies). See internal/agent/telegram/thread.go.
//
// "Where to attach the answer" is part of Thread rather than a field of its
// own because, in a group, it is what tells two conversations of the same
// person apart: a separate field would have to join the key anyway.
type Target struct {
	Chat   string
	Thread string
}

// Incoming is one message a person addressed to the agent: every message of
// a direct chat, and in a shared channel or group only those mentioning the
// bot, with the mention stripped from Text.
//
// The manager keeps one session per conversation: per (Reply.Chat,
// Reply.Thread) in a direct chat, and per (Reply.Chat, Reply.Thread,
// UserID) in a shared one,
// so two people in the same thread never share a context or a token.
type Incoming struct {
	Channel string // ChannelSlack or ChannelTelegram
	UserID  string // the channel's own stable id of the sender, never a display name
	Direct  bool   // a one-to-one chat with the bot
	Text    string
	Reply   Target // where the answer goes (the thread of the message in a shared channel)
}

// Channel is a chat service. Implementations only reach out (Slack Socket
// Mode, Telegram long polling) and never listen. They do not decide who may
// talk to the agent: every sender's message is handed to the Handler, which
// maps UserID to an identity or refuses it.
//
// Every text the manager hands to a channel (Send, Edit, SendImage's
// caption, SendProposal, and the text OnDecision returns) is already
// written in that channel's Markup: the manager escapes whatever came from
// the model, a stored document or a person, so the channel posts it as it
// is and never escapes it again. A channel that must show such a text
// where its markup does not apply (a Telegram callback alert, say) strips
// the markup rather than showing it raw.
type Channel interface {
	// Name is ChannelSlack or ChannelTelegram.
	Name() string
	// Run receives messages and button presses until ctx ends, reconnecting
	// on its own. It returns ctx.Err() or a permanent error (bad token),
	// once the Handler calls it made have returned. Handler calls are made
	// from their own goroutines: Run never blocks on one.
	Run(ctx context.Context, h Handler) error
	// Send posts text and returns a reference Edit accepts. Text longer than
	// the channel allows is split; the reference is of the last part.
	Send(ctx context.Context, t Target, text string) (ref string, err error)
	// Edit replaces the text of a message this channel sent.
	Edit(ctx context.Context, t Target, ref, text string) error
	// SendImage posts a PNG with a caption.
	SendImage(ctx context.Context, t Target, png []byte, caption string) error
	// SendProposal posts text with Approve and Reject buttons carrying
	// proposalID. A press reaches Handler.OnDecision, which says what to do
	// with the buttons.
	SendProposal(ctx context.Context, t Target, proposalID, text string) error
	// Markup says how this channel writes bold and code blocks, so the
	// manager formats once for both.
	Markup() Markup
}

// Markup is the little formatting the agent's own messages use.
type Markup struct {
	// Escape makes arbitrary text safe to embed outside code blocks: once
	// escaped it can neither format nor notify (no Slack <!channel> or
	// <@U…>, no Telegram tag), and it shows as written.
	Escape func(string) string
	// Bold and Code wrap already-escaped text; Pre wraps raw text in a
	// monospaced block (escaping it as the channel requires).
	Bold func(string) string
	Code func(string) string
	Pre  func(string) string
	// MaxLen is the longest message, in bytes, Send posts without splitting.
	MaxLen int
}

// Handler is the session manager, as the channels see it.
type Handler interface {
	// OnMessage handles a message; it returns at once and answers through
	// the Channel.
	OnMessage(ctx context.Context, ch Channel, m Incoming)
	// OnDecision handles a press of Approve or Reject by userID on the
	// proposal with this id. It may take a while (an approval applies the
	// write, a rejection may ask the docs policy) and returns text to show
	// and whether the proposal is settled.
	//
	// settled true: the proposal is over for everyone (approved and
	// applied, rejected, expired, unknown, or refused for a reason no other
	// approver could overcome). The channel replaces the buttons with text,
	// keeping the proposal above it. A repeated press of an already settled
	// proposal returns the same text, so stale buttons pressed late never
	// overwrite the outcome.
	//
	// settled false: this press decided nothing (the presser may not decide,
	// someone else's press is being handled, or the write was refused for
	// this person only). The channel keeps the buttons for whoever may
	// decide and shows text to the presser alone (a Slack ephemeral
	// message, a Telegram callback alert), so bystanders in a shared chat
	// can neither remove the buttons nor spam the conversation.
	//
	// Two presses at the same moment apply the write at most once.
	OnDecision(ctx context.Context, ch Channel, userID, proposalID string, approve bool) (text string, settled bool)
}

// Session is one conversation of one person with the agent.
type Session struct {
	ID      string // random, unique per live session; never shown to the model
	Subject string // the curral identity the person is mapped to
	Channel string
	// Direct is true for a one-to-one chat with the bot (Incoming.Direct),
	// false for a shared channel or group, where others read the answers.
	// The policy sees it as input.identity.direct.
	Direct bool
	// UserID is the channel's own id of the person (Incoming.UserID), so the
	// audit log tells apart several chat accounts mapped to one subject. It
	// is audit-only: never part of the identity the policy sees, never shown
	// to the model.
	UserID string
}

// DocProposal is a semantic document write the agent asked for. The agent
// never writes: the server hands every write of an agent session to
// Hooks.ProposeDoc, and it is applied only by Backend.ApplyDoc, on behalf of
// the person who approved it.
type DocProposal struct {
	Action string          // "create", "update" or "delete"
	ID     string          // the document id; empty for create
	Body   json.RawMessage // the document as sent to POST or PUT /v1/docs; nil for delete
	// Current is the stored document a update or delete would replace, for
	// showing what changes; nil for create.
	Current json.RawMessage

	// Set by the session manager for ApplyDoc, CanApplyDoc and RejectDoc
	// only, for the audit log: the id ProposeDoc returned and the session
	// that proposed the write.
	ProposalID string
	Proposer   Session
}

// Backend is the curral server, as the session manager sees it.
type Backend interface {
	// InternalURL is the base URL (http://127.0.0.1:port, no trailing slash)
	// of the loopback listener agent processes talk to. It serves the usual
	// API (POST /mcp, POST /v1/query, ...) and POST /agent/chart, and
	// accepts only tokens from IssueToken.
	InternalURL() string
	// IssueToken returns a bearer token standing for s: requests carrying it
	// run as s.Subject, delegated by the actor "agent", read-only. It lasts
	// until RevokeToken or a restart.
	IssueToken(s Session) string
	RevokeToken(token string)
	// Known reports whether subject gets any role from the users file's
	// identities; a subject without one could only be refused everything.
	Known(subject string) bool
	// ApplyDoc performs p as approver (their subject, the "agent" actor),
	// under the docs policy. The summary is one line for the chat, such as
	// "saved document 3f9a… (Monthly revenue)", and plain text (the manager
	// escapes it); err's message is safe to show too, also plain.
	//
	// An error that matches ErrFinal (errors.Is) means no approver could
	// ever apply p: the document changed or is gone, p is invalid or fails
	// validation, documents or the agent's document writes are off. Any
	// other error is taken to concern this approver or this moment (the
	// docs policy refused them, the audit log or the catalog is
	// unavailable, a server error), and the proposal stays open for someone
	// else or another try.
	ApplyDoc(ctx context.Context, approver Session, p DocProposal) (summary string, err error)
	// CanApplyDoc reports whether ApplyDoc would perform p for approver,
	// asking the docs policy (and the docs scope) exactly as the write would,
	// without writing anything. false with no error: this person may not
	// make the change. An error matching ErrFinal: no one could apply p (as
	// for ApplyDoc). Any other error: it cannot be decided now. The check is
	// audited.
	CanApplyDoc(ctx context.Context, approver Session, p DocProposal) (bool, error)
	// RejectDoc records that rejecter rejected p (ProposalID and Proposer set
	// as for ApplyDoc) in the audit log. It changes nothing else; an error
	// means the rejection could not be recorded and must not take effect.
	RejectDoc(ctx context.Context, rejecter Session, p DocProposal) error
}

// ErrFinal marks an ApplyDoc error after which the proposal cannot be
// applied by anyone. Wrap it with Final.
var ErrFinal = errors.New("final")

// Final returns an error whose message is msg (shown in the chat as it is)
// and which matches ErrFinal.
func Final(msg string) error { return finalError(msg) }

type finalError string

func (e finalError) Error() string        { return string(e) }
func (e finalError) Is(target error) bool { return target == ErrFinal }

// Refusals Hooks.ProposeDoc may return. The server answers each as a
// refusal addressed to the model (a 4xx carrying the error's text), never
// as a failure to reach the chat.
var (
	// ErrDocsWriteOff: document proposals are turned off for the agent
	// (docs_write).
	ErrDocsWriteOff = errors.New("document changes are turned off for this agent")
	// ErrProposalTooLarge: the change cannot be shown in full in one
	// proposal in the chat. A person may approve only what they were shown
	// in full, so it is refused rather than cut.
	ErrProposalTooLarge = errors.New("too large to review in chat; propose a smaller document or a smaller change")
	// ErrTooManyProposals: the conversation has as many proposals waiting
	// for a decision as it may.
	ErrTooManyProposals = errors.New("too many proposals are waiting for a decision in this conversation; wait for the person to decide on them")
)

// Hooks is the session manager, as the server sees it. sessionID is the
// Session.ID the request's token was issued for.
type Hooks interface {
	// ProposeDoc records a write the agent asked for and shows it to the
	// person for approval. It returns once the proposal is posted, not when
	// it is decided, with the proposal's id (the one ApplyDoc later receives
	// in DocProposal.ProposalID), so the audit log can tie the two together.
	ProposeDoc(ctx context.Context, sessionID string, p DocProposal) (proposalID string, err error)
	// SendChart posts a rendered chart to the session's conversation. The
	// caption is plain text from the model; the manager escapes it.
	SendChart(ctx context.Context, sessionID string, png []byte, caption string) error
}
