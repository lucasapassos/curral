//go:build agent

package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

//go:embed prompt.md
var builtinPrompt string

// Messages the people talking to the agent may see. They say what happened
// and what to do, and nothing about the configuration behind it.
const (
	msgRefused   = "Sorry, I can't help you here. If you think you should have access, ask the person who runs this data server."
	msgFull      = "I'm handling as many conversations as I can right now. Please try again in a minute."
	msgUserFull  = "You have too many questions running. Please wait for one to finish."
	msgQueueFull = "Too many messages are waiting in this conversation. Please wait for an answer."
	msgNoStart   = "Sorry, I couldn't start working on that. Please try again in a few minutes."
	msgCrashed   = "Sorry, something went wrong on my side and I lost track of this conversation. Send your question again and I'll start over."
	msgTimeout   = "This was taking too long, so I stopped. Try asking for something narrower, or split the question into smaller steps."
	msgModelErr  = "Sorry, I couldn't reach the language model just now. Please try again in a moment."
	msgNoAnswer  = "I finished without an answer to show. Could you rephrase the question?"
	msgFlooded   = "Sorry, the agent produced more output than I can handle, so I stopped and set this conversation aside. Send your question again, narrower if you can."
)

// Timings that are not configurable; variables so tests can shorten them.
var (
	statusInterval = time.Second      // the most often the status message is edited
	statusDelay    = 2 * time.Second  // a turn this quick needs no status message at all
	abortGrace     = 15 * time.Second // after an abort, how long Pi has to settle
	stopGrace      = 3 * time.Second  // per step of stopping a process
	sendTimeout    = 20 * time.Second // per chat API call
	noteTTL        = 24 * time.Hour   // system notes waiting for the next message
	refusedCap     = 10000            // remembered refusals before the memory is reset
	retentionEvery = time.Minute      // how often stored conversations are checked against session_retention
)

// Bounds on what is kept of a turn's events, so a model (or a Pi) that
// floods its output cannot grow memory or the chat without limit.
const (
	maxAnswerBytes     = 64 << 10 // one answer posted to the chat; past it, cut with a note
	answerTooLong      = "(The rest of this answer was too long to show.)"
	maxModelError      = 2000 // a model error message kept for the log
	maxWaitingMessages = 20   // inbox and follow-ups already handed to Pi
)

// Manager runs the conversations. It implements agentapi.Handler (for the
// channels) and agentapi.Hooks (for the server).
type Manager struct {
	log     *slog.Logger
	backend authorizationBackend
	piPath  string
	runRoot string // per-process private directories, under session_dir

	mu        sync.Mutex
	cfg       *Config
	sessions  map[string]*session // live, by conversation key
	byID      map[string]*session // live, by agentapi.Session.ID
	proposals map[string]*proposal
	decided   map[string]decision // settled proposals, by id, for late presses
	notes     map[string][]note   // by conversation id (convID), for the next prompt
	refused   map[string]time.Time
	// inUse counts, by conversation id (its directory under session_dir),
	// the session goroutines that may still touch the directory: from the
	// session's creation until its process is reaped. session_retention
	// never deletes a directory in use.
	inUse map[string]int
	// reaped holds, by conversation id, a channel the latest session of
	// that conversation closes once its process is reaped. A session
	// started on the conversation waits for its predecessor's before
	// starting a process, so two never write the same history.
	reaped map[string]chan struct{}
	closed bool

	ctx    context.Context // ends at Close
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var (
	_ agentapi.Handler = (*Manager)(nil)
	_ agentapi.Hooks   = (*Manager)(nil)
)

type note struct {
	text string
	at   time.Time
}

type authorizationBackend interface {
	agentapi.Backend
	// AuthorizationFingerprint returns an empty string for a subject
	// without roles, or a stable identifier for their current access.
	AuthorizationFingerprint(subject string) string
}

// New checks that Pi can be run and prepares the session directory. No
// process starts until someone writes.
func New(cfg *Config, backend authorizationBackend, log *slog.Logger) (*Manager, error) {
	if cfg == nil || backend == nil {
		return nil, fmt.Errorf("agent: config and backend are required")
	}
	if log == nil {
		log = slog.Default()
	}
	piPath, err := exec.LookPath(cfg.PiBin)
	if err != nil {
		return nil, fmt.Errorf("agent: pi_bin %q: %w (the agent needs the Pi coding agent; see docs/agent.md)", cfg.PiBin, err)
	}
	if err := os.MkdirAll(cfg.SessionDir, 0o700); err != nil {
		return nil, fmt.Errorf("agent: session_dir: %w", err)
	}
	// Private directories of processes from a previous run (killed without
	// a chance to clean up) are removed; conversations themselves stay.
	runRoot := filepath.Join(cfg.SessionDir, ".run")
	if err := os.RemoveAll(runRoot); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	if _, reason := cfg.ChartExtensionPath(); reason != "" {
		log.Warn("agent: running without the chart tool", "reason", reason)
	}
	if w := cfg.CredentialWarning(); w != "" {
		log.Warn("agent: " + w)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		log:       log,
		backend:   backend,
		piPath:    piPath,
		runRoot:   runRoot,
		cfg:       cfg,
		sessions:  map[string]*session{},
		byID:      map[string]*session{},
		proposals: map[string]*proposal{},
		decided:   map[string]decision{},
		notes:     map[string][]note{},
		refused:   map[string]time.Time{},
		inUse:     map[string]int{},
		reaped:    map[string]chan struct{}{},
		ctx:       ctx,
		cancel:    cancel,
	}
	m.wg.Add(1)
	go m.janitor()
	return m, nil
}

// Reload applies a new configuration (SIGHUP): user mappings, limits and
// timeouts at once; model, prompt and extension for processes started from
// now on. Conversations whose subject or access changes are stopped.
// Channel tokens are not reloaded: the channels hold them.
func (m *Manager) Reload(cfg *Config) {
	if cfg == nil {
		return
	}
	if _, reason := cfg.ChartExtensionPath(); reason != "" {
		m.log.Warn("agent: running without the chart tool", "reason", reason)
	}
	if w := cfg.CredentialWarning(); w != "" {
		m.log.Warn("agent: " + w)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.cfg = cfg
	m.refused = map[string]time.Time{}
	for _, s := range m.sessions {
		if changed := !s.authorizationCurrent(); changed || cfg.Subject(s.api.Channel, s.userID) != s.api.Subject {
			s.discardOnExit.Store(changed)
			m.log.Info("agent: stopping conversation whose mapping or access changed", "channel", s.api.Channel, "user", s.userID)
			m.removeLocked(s)
		}
	}
	if limit := m.perUserLimitLocked(); limit > 0 {
		counts := map[string]int{}
		for _, s := range m.sessions {
			counts[s.api.Subject]++
		}
		for subject, count := range counts {
			m.trimIdleLocked(subject, count, limit)
		}
	}
	for len(m.sessions) > cfg.MaxSessions {
		victim := m.longestIdleLocked("")
		if victim == nil {
			break
		}
		m.removeLocked(victim)
	}
	m.log.Info("agent: configuration reloaded", "max_sessions", cfg.MaxSessions, "max_sessions_per_user", cfg.MaxSessionsPerUser, "idle_timeout", cfg.IdleTimeout,
		"docs_write", cfg.DocsWrite, "session_retention", cfg.SessionRetention)
}

// Close stops every conversation and waits for the processes to exit.
// Proposals still pending are dropped.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for _, s := range m.sessions {
		m.removeLocked(s)
	}
	m.proposals = map[string]*proposal{}
	m.decided = map[string]decision{}
	m.mu.Unlock()
	m.cancel()
	m.wg.Wait()
	_ = os.RemoveAll(m.runRoot)
}

// AllowNotice checks whether a channel may send a private help notice.
func (m *Manager) AllowNotice(channel, userID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	subject := m.cfg.Subject(channel, userID)
	return !m.closed && subject != "" && m.backend.Known(subject)
}

// OnMessage implements agentapi.Handler.
func (m *Manager) OnMessage(_ context.Context, ch agentapi.Channel, msg agentapi.Incoming) {
	text := strings.TrimSpace(msg.Text)
	if text == "" || msg.UserID == "" {
		return
	}
	channel := ch.Name()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	subject := m.cfg.Subject(channel, msg.UserID)
	m.mu.Unlock()
	if subject == "" || !m.backend.Known(subject) {
		m.refuse(ch, msg, subject)
		return
	}

	key := conversationKey(channel, msg)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.cfg.Subject(channel, msg.UserID) != subject {
		return
	}
	s := m.sessions[key]
	authorization := m.backend.AuthorizationFingerprint(subject)
	if s != nil && (s.api.Subject != subject || s.authorization != authorization) {
		if s.api.Subject == subject {
			s.discardOnExit.Store(true)
		}
		m.removeLocked(s)
		s = nil
	}
	if authorization == "" {
		return
	}
	if s == nil {
		var victim *session
		if limit := m.perUserLimitLocked(); limit > 0 && m.subjectSessionsLocked(subject) >= limit {
			victim = m.longestIdleLocked(subject)
			if victim == nil {
				m.capacityRefusalLocked(ch, msg.Reply, subject, msgUserFull)
				return
			}
		} else if len(m.sessions) >= m.cfg.MaxSessions {
			victim = m.longestIdleLocked("")
			if victim == nil {
				m.capacityRefusalLocked(ch, msg.Reply, subject, msgFull)
				return
			}
		}
		if victim != nil {
			m.log.Info("agent: stopping the longest idle conversation to make room", "channel", victim.api.Channel, "user", victim.userID)
			m.removeLocked(victim)
		}
		s = m.newSessionLocked(key, subject, authorization, msg.UserID, msg.Direct, ch, msg.Reply)
	}
	if len(s.inbox)+s.pendingFollowUps >= maxWaitingMessages {
		m.capacityRefusalLocked(ch, msg.Reply, subject, msgQueueFull)
		return
	}
	s.inbox = append(s.inbox, text)
	s.busy = true
	s.lastUsed = time.Now()
	s.signal()
}

// conversationKey identifies a conversation: the chat (and thread, if the
// person wrote in one) for a direct chat; in a shared channel or group, the
// thread and the person, so each person has their own session, context and
// token. Thread is opaque here, as agentapi.Target says: for a Telegram
// group it names the question being answered, which is what tells one
// conversation from the next. A session answers where its conversation is
// (session.target is fixed when it starts), so the thread must be part of
// every key: a direct-chat key without it sent the answer to a question
// asked in a Slack DM thread wherever that DM's session had started.
func conversationKey(channel string, msg agentapi.Incoming) string {
	if msg.Direct {
		k := channel + "\x00d\x00" + msg.Reply.Chat
		if msg.Reply.Thread != "" {
			k += "\x00" + msg.Reply.Thread
		}
		return k
	}
	return channel + "\x00g\x00" + msg.Reply.Chat + "\x00" + msg.Reply.Thread + "\x00" + msg.UserID
}

// refuse answers a sender who may not use the agent, once.
func (m *Manager) refuse(ch agentapi.Channel, msg agentapi.Incoming, subject string) {
	reason := "not mapped in the agent file"
	if subject != "" {
		reason = "subject has no role in the users file"
	}
	k := ch.Name() + "\x00" + msg.UserID
	m.mu.Lock()
	first := m.recordRefusalLocked(k, 0)
	m.mu.Unlock()
	m.log.Warn("agent: refused a message", "channel", ch.Name(), "user", msg.UserID, "subject", subject, "reason", reason, "answered", first)
	if first {
		m.goSend(ch, msg.Reply, ch.Markup().Escape(msgRefused))
	}
}

// Capacity notices use the once-per-sender refusal pattern with a retry
// interval, shared by all chat accounts mapped to the same subject.
func (m *Manager) capacityRefusalLocked(ch agentapi.Channel, t agentapi.Target, subject, text string) {
	if m.recordRefusalLocked("capacity\x00"+text+"\x00"+subject, time.Minute) {
		m.log.Warn("agent: conversation capacity reached", "subject", subject, "channel", ch.Name(), "notice", text)
		m.goSendLocked(ch, t, ch.Markup().Escape(text))
	}
}

func (m *Manager) recordRefusalLocked(key string, interval time.Duration) bool {
	now := time.Now()
	if last, seen := m.refused[key]; seen && (interval == 0 || now.Sub(last) < interval) {
		return false
	}
	if len(m.refused) >= refusedCap {
		m.refused = map[string]time.Time{}
	}
	m.refused[key] = now
	return true
}

// goSend posts text without holding up the caller.
func (m *Manager) goSend(ch agentapi.Channel, t agentapi.Target, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.goSendLocked(ch, t, text)
}

// goSendLocked is goSend with m.mu held. Nothing is sent once Close has
// begun: Close waits on m.wg, and an Add racing that Wait would be a misuse
// of the WaitGroup (and a send after shutdown).
func (m *Manager) goSendLocked(ch agentapi.Channel, t agentapi.Target, text string) {
	if m.closed {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), sendTimeout)
		defer cancel()
		if _, err := ch.Send(ctx, t, text); err != nil {
			m.log.Warn("agent: sending a message", "channel", ch.Name(), "err", err)
		}
	}()
}

// longestIdleLocked finds the least recently used idle conversation for
// subject. An empty subject searches across all conversations.
func (m *Manager) longestIdleLocked(subject string) *session {
	var victim *session
	for _, s := range m.sessions {
		if s.busy || (subject != "" && s.api.Subject != subject) {
			continue
		}
		if victim == nil || s.lastUsed.Before(victim.lastUsed) {
			victim = s
		}
	}
	return victim
}

func (m *Manager) perUserLimitLocked() int {
	if m.cfg.MaxSessionsPerUser > m.cfg.MaxSessions {
		return 0
	}
	return m.cfg.MaxSessionsPerUser
}

func (m *Manager) subjectSessionsLocked(subject string) int {
	count := 0
	for _, s := range m.sessions {
		if s.api.Subject == subject {
			count++
		}
	}
	return count
}

func (m *Manager) trimIdleLocked(subject string, count, limit int) {
	for count > limit {
		victim := m.longestIdleLocked(subject)
		if victim == nil {
			return
		}
		m.removeLocked(victim)
		count--
	}
}

// removeLocked forgets a conversation and tells its goroutine to stop the
// process; the conversation stays on disk to be resumed. The process's
// stdin is closed here, not by the goroutine: a write to a Pi that stopped
// reading returns at once instead of holding the goroutine (and Close,
// which waits for it) until its deadline. Closing stdin is also how the
// goroutine's shutdown begins, so nothing is lost.
func (m *Manager) removeLocked(s *session) {
	if m.sessions[s.key] == s {
		delete(m.sessions, s.key)
	}
	if m.byID[s.api.ID] == s {
		delete(m.byID, s.api.ID)
	}
	s.stopOnce.Do(func() {
		s.cancel()
		if p := s.live.Load(); p != nil {
			p.closeStdin()
		}
	})
}

// janitor stops idle conversations, drops expired proposals and notes and,
// with session_retention, deletes stored conversations idle past it.
func (m *Manager) janitor() {
	defer m.wg.Done()
	var lastExpiry time.Time
	for {
		m.mu.Lock()
		every := min(max(m.cfg.IdleTimeout/4, 50*time.Millisecond), 30*time.Second)
		m.mu.Unlock()
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(every):
		}
		now := time.Now()
		m.mu.Lock()
		for _, s := range m.sessions {
			if !s.busy && now.Sub(s.lastUsed) >= m.cfg.IdleTimeout {
				m.log.Info("agent: stopping idle conversation", "channel", s.api.Channel, "user", s.userID)
				m.removeLocked(s)
			}
		}
		for id, p := range m.proposals {
			if !p.deciding && now.Sub(p.created) >= proposalTTL {
				delete(m.proposals, id)
			}
		}
		for id, d := range m.decided {
			if now.Sub(d.at) >= proposalTTL {
				delete(m.decided, id)
			}
		}
		for k, ns := range m.notes {
			if len(ns) == 0 || now.Sub(ns[len(ns)-1].at) >= noteTTL {
				delete(m.notes, k)
			}
		}
		m.mu.Unlock()
		if now.Sub(lastExpiry) >= retentionEvery {
			lastExpiry = now
			m.expireConversations(now)
		}
	}
}

// Names of what expireConversations may delete: a conversation directory
// (convID) right under session_dir, and a set-aside history (discardHistory)
// right under its discarded/. Anything else, .run included, is left alone.
var (
	convDirRe   = regexp.MustCompile(`^c[0-9a-f]{24}$`)
	discardedRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}$`)
)

// expireConversations applies session_retention: a conversation directory
// whose newest file is older than the retention is deleted whole; in a
// younger one, so is each set-aside history under discarded/ that old. A
// conversation in use (inUse) is never touched. Only real directories with
// the names above, found by listing session_dir, are removed, so nothing
// outside session_dir can be: symbolic links are neither followed nor
// matched, and RemoveAll deletes a link inside a tree, not its target.
func (m *Manager) expireConversations(now time.Time) {
	m.mu.Lock()
	root, keep := m.cfg.SessionDir, m.cfg.SessionRetention
	m.mu.Unlock()
	if keep <= 0 || root == "" {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		m.log.Warn("agent: listing session_dir for session_retention", "err", err)
		return
	}
	for _, e := range entries {
		// ReadDir's types come from lstat: a link to a directory is no dir.
		if !e.IsDir() || !convDirRe.MatchString(e.Name()) {
			continue
		}
		conv := filepath.Join(root, e.Name())
		if newest, ok := newestModTime(conv); ok && now.Sub(newest) >= keep {
			m.removeUnused(e.Name(), conv, "conversation")
			continue
		}
		aside := filepath.Join(conv, "discarded")
		if st, err := os.Lstat(aside); err != nil || !st.IsDir() {
			continue
		}
		subs, _ := os.ReadDir(aside)
		for _, d := range subs {
			if !d.IsDir() || !discardedRe.MatchString(d.Name()) {
				continue
			}
			p := filepath.Join(aside, d.Name())
			if newest, ok := newestModTime(p); ok && now.Sub(newest) >= keep {
				m.removeUnused(e.Name(), p, "discarded history")
			}
		}
	}
}

// removeUnused deletes path, which belongs to conversation conv, unless a
// session of conv is in use. The check and the removal hold m.mu, so a
// session cannot start on the conversation in between: one that starts
// after finds its directory gone and begins afresh.
func (m *Manager) removeUnused(conv, path, what string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inUse[conv] > 0 || m.closed {
		return
	}
	if err := os.RemoveAll(path); err != nil {
		m.log.Warn("agent: deleting a stored "+what+" past session_retention", "conversation", conv, "err", err)
		return
	}
	m.log.Info("agent: deleted a stored "+what+" past session_retention", "conversation", conv)
}

// newestModTime is the latest modification time of dir and everything
// under it (links neither followed nor counted); ok is false if any of it cannot be read,
// so a tree that cannot be judged is kept.
func newestModTime(dir string) (newest time.Time, ok bool) {
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil // nothing Pi writes; and its time is the link's own
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if t := info.ModTime(); t.After(newest) {
			newest = t
		}
		return nil
	})
	return newest, err == nil
}

// addNoteLocked queues a system note for the next prompt of the
// conversation conv (a convID, so a note never reaches the history of
// another subject). Notes are not sent on their own: that would make the
// model answer them, in a message nobody asked for. A note is one line.
func (m *Manager) addNoteLocked(conv, text string) {
	ns := append(m.notes[conv], note{text: oneLine(text), at: time.Now()})
	if len(ns) > 10 {
		ns = ns[len(ns)-10:]
	}
	m.notes[conv] = ns
}

func randomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// convID names a conversation's history on disk and in Pi (its session
// id): stable, so the next process resumes it, and opaque, so ids of people
// and chats do not show up in file names. Bind the transcript to the
// subject and the access under which the model retrieved its data.
func convID(key, subject, authorization string) string {
	sum := sha256.Sum256([]byte(key + "\x00" + subject + "\x00" + authorization))
	return "c" + hex.EncodeToString(sum[:12])
}

// systemPrompt is the built-in prompt followed by the operator's.
func systemPrompt(cfg *Config) string {
	p := strings.TrimSpace(builtinPrompt)
	if cfg.Prompt != "" {
		p += "\n\n## About this server\n\n" + cfg.Prompt
	}
	return p + "\n"
}

// ---- one conversation ----

type session struct {
	m             *Manager
	key           string
	convID        string
	api           agentapi.Session
	userID        string
	ch            agentapi.Channel
	target        agentapi.Target
	authorization string

	// Guarded by m.mu.
	inbox            []string
	pendingFollowUps int // handed to Pi and awaiting consumption
	busy             bool
	lastUsed         time.Time

	wake     chan struct{}   // buffered: something is in the inbox
	ctx      context.Context // canceled by removeLocked
	cancel   context.CancelFunc
	stopOnce sync.Once
	// Requests already in flight at reload can straddle authorization
	// changes. Set aside that live transcript before its ID can be reused.
	discardOnExit atomic.Bool
	// prev is closed once the previous session of the same conversation
	// has its process reaped (nil if there is none); done is this one's.
	prev, done chan struct{}
	// live is proc as removeLocked sees it, to close its stdin.
	live atomic.Pointer[piProcess]

	// Owned by the session goroutine.
	proc    *piProcess
	token   string
	workDir string
	seq     int
}

func (m *Manager) newSessionLocked(key, subject, authorization, userID string, direct bool, ch agentapi.Channel, t agentapi.Target) *session {
	ctx, cancel := context.WithCancel(m.ctx)
	s := &session{
		m:             m,
		key:           key,
		convID:        convID(key, subject, authorization),
		authorization: authorization,
		// Direct is part of the key (conversationKey), so it is fixed for
		// the session's life, as the identity the policy sees must be.
		api:    agentapi.Session{ID: randomID(16), Subject: subject, Channel: ch.Name(), Direct: direct, UserID: userID},
		userID: userID,
		ch:     ch,
		target: t,
		wake:   make(chan struct{}, 1),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	s.prev = m.reaped[s.convID]
	m.reaped[s.convID] = s.done
	m.sessions[key] = s
	m.byID[s.api.ID] = s
	m.inUse[s.convID]++
	m.wg.Add(1)
	go s.run()
	return s
}

func (s *session) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *session) log() *slog.Logger {
	return s.m.log.With("channel", s.api.Channel, "user", s.userID, "conversation", s.convID)
}

func (s *session) authorizationCurrent() bool {
	return s.authorization == s.m.backend.AuthorizationFingerprint(s.api.Subject)
}

// run owns the process: it starts it, runs turns as messages arrive and
// stops it when told to or when it dies.
func (s *session) run() {
	m := s.m
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		if m.inUse[s.convID]--; m.inUse[s.convID] <= 0 {
			delete(m.inUse, s.convID)
		}
		if m.reaped[s.convID] == s.done {
			delete(m.reaped, s.convID)
		}
		m.mu.Unlock()
		close(s.done)
	}()
	defer func() {
		s.cleanup()
		if s.proc != nil && (s.discardOnExit.Load() || !s.authorizationCurrent()) {
			s.discard()
		}
	}()
	// A conversation stopped a moment ago (evicted, idle, or its person
	// remapped) may still have its process exiting: wait until it is
	// reaped, without holding m.mu, so two processes never write one
	// history. Its shutdown is bounded by its grace periods.
	if s.prev != nil {
		select {
		case <-s.prev:
		case <-s.ctx.Done():
			return
		}
	}
	if s.ctx.Err() != nil || !s.authorizationCurrent() {
		s.forget()
		return
	}
	if err := s.start(); err != nil {
		s.log().Error("agent: starting pi", "err", err)
		s.say(msgNoStart)
		s.forget()
		return
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
			if !s.turns() {
				return
			}
		case _, ok := <-s.proc.events:
			if !ok {
				<-s.proc.done
				s.log().Warn("agent: pi exited while idle", "detail", s.proc.exitDetail())
				s.forget()
				return
			}
		}
	}
}

func (s *session) start() error {
	m := s.m
	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()
	ext, _ := cfg.ChartExtensionPath()
	base := m.backend.InternalURL()
	s.token = m.backend.IssueToken(s.api)
	s.workDir = filepath.Join(cfg.SessionDir, s.convID)
	spec := procSpec{
		Bin:          m.piPath,
		Model:        cfg.Model,
		Provider:     cfg.Provider,
		SystemPrompt: systemPrompt(cfg),
		Extension:    ext,
		WorkDir:      s.workDir,
		SessionID:    s.convID,
		RunDir:       filepath.Join(m.runRoot, randomID(8)),
		MCPURL:       base + "/mcp",
		BaseURL:      base,
		Token:        s.token,
		ProviderEnv:  cfg.ProviderEnv(),
		ExtraEnv:     cfg.Env,
		Withhold:     cfg.EnvRefs,
		Secrets:      cfg.chatTokens(),
	}
	p, err := startPi(spec, s.log())
	if err != nil {
		_ = os.RemoveAll(spec.RunDir)
		return err
	}
	s.proc = p
	s.live.Store(p)
	// Stopped while starting: removeLocked found no process to close.
	select {
	case <-s.ctx.Done():
		p.closeStdin()
	default:
	}
	s.log().Info("agent: conversation started", "subject", s.api.Subject)
	return nil
}

// cleanup stops the process, revokes the token and forgets the session.
func (s *session) cleanup() {
	s.forget()
	if s.proc != nil {
		s.proc.shutdown(stopGrace)
	}
	if s.token != "" {
		s.m.backend.RevokeToken(s.token)
	}
}

// forget removes the session from the manager if it is still there.
func (s *session) forget() {
	s.m.mu.Lock()
	s.m.removeLocked(s)
	s.m.mu.Unlock()
}

// say posts a plain message to the conversation.
func (s *session) say(text string) {
	s.post(s.ctx, s.ch.Markup().Escape(text))
}

// post sends already formatted text.
func (s *session) post(ctx context.Context, text string) (ref string) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	ref, err := s.ch.Send(ctx, s.target, text)
	if err != nil {
		s.log().Warn("agent: sending a message", "err", err)
	}
	return ref
}

// postAnswer formats a model answer for the channel and sends it.
func (s *session) postAnswer(ctx context.Context, md string) {
	for _, part := range Format(md, s.ch.Markup()) {
		if ctx.Err() != nil {
			return
		}
		if !s.authorizationCurrent() {
			s.discardOnExit.Store(true)
			s.forget()
			return
		}
		s.post(ctx, part)
	}
}

// turns runs prompts until the inbox is empty. It returns false when the
// session must end (stopped, process dead or stuck).
func (s *session) turns() bool {
	for {
		m := s.m
		m.mu.Lock()
		msgs := s.inbox
		s.inbox = nil
		var notes []note
		if len(msgs) > 0 {
			notes = m.notes[s.convID]
			delete(m.notes, s.convID)
		} else {
			s.busy = false
			s.lastUsed = time.Now()
			if limit := m.perUserLimitLocked(); limit > 0 {
				m.trimIdleLocked(s.api.Subject, m.subjectSessionsLocked(s.api.Subject), limit)
			}
		}
		cfg := m.cfg
		m.mu.Unlock()
		if len(msgs) == 0 {
			return true
		}
		if !s.turn(buildPrompt(notes, msgs), cfg.TurnTimeout) {
			return false
		}
	}
}

// personLead opens the person's words in every prompt and follow-up sent to
// Pi. Pi reads a message starting with "/" as a command (an extension's, a
// skill's, a prompt template's: "/mcp disable curral" turns the curral
// tools off, and a handled command never ends the run), so nothing the
// person writes may come first. With a fixed line of text before it, the
// message starts with a letter whatever it holds; checked against pi
// 1.10.0, which interprets only a "/" at the very start of the message (not
// after whitespace, and nothing for "!", "@file" or "$VAR" in RPC prompts).
const personLead = "The person wrote:\n"

// buildPrompt joins the messages that arrived before the turn started,
// after any system notes, as one prompt that starts with neither the
// person's words nor anything Pi could interpret.
func buildPrompt(notes []note, msgs []string) string {
	var b strings.Builder
	for _, n := range notes {
		b.WriteString("[Note from curral, not written by the person: " + oneLine(n.text) + "]\n\n")
	}
	b.WriteString(personLead)
	b.WriteString(strings.Join(msgs, "\n\n"))
	return b.String()
}

// followUpText is a message passed to a run in progress, framed as prompts
// are (buildPrompt).
func followUpText(msg string) string { return personLead + msg }

func (s *session) nextID(kind string) string {
	s.seq++
	return fmt.Sprintf("%s-%d", kind, s.seq)
}

// turn sends one prompt and relays the run until Pi settles.
func (s *session) turn(prompt string, timeout time.Duration) bool {
	if !s.authorizationCurrent() {
		s.discardOnExit.Store(true)
		s.forget()
		return false
	}
	log := s.log()
	turnCtx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	st := newStatus(s, turnCtx)
	defer st.finish()

	promptID := s.nextID("prompt")
	if err := s.proc.send(map[string]any{"id": promptID, "type": "prompt", "message": prompt}); err != nil {
		return s.crashedWrite(fmt.Errorf("writing prompt: %w", err))
	}
	accepted := false
	var followUps []string
	promptSeen := false
	answered := false
	modelErr := ""
	timedOut := false

	deadline := turnCtx.Done()
	var abortDeadline <-chan time.Time
	tick := time.NewTicker(statusInterval)
	defer tick.Stop()
	wake := s.wake

	for {
		select {
		case <-s.ctx.Done():
			return false

		case <-wake:
			// Messages written while the run is active go to Pi as
			// follow-ups, answered within the same run. Before the prompt
			// is accepted they wait, as a follow-up sent to an idle Pi
			// would only be queued.
			if !accepted || timedOut {
				wake = nil
				continue
			}
			for _, text := range s.takeInbox() {
				message := followUpText(text)
				if err := s.proc.send(map[string]any{"id": s.nextID("follow"), "type": "follow_up", "message": message}); err != nil {
					return s.crashedWrite(fmt.Errorf("writing follow-up: %w", err))
				}
				followUps = append(followUps, message)
			}

		case <-tick.C:
			st.flush(false)

		case <-deadline:
			if s.ctx.Err() != nil {
				return false
			}
			deadline = nil
			timedOut = true
			log.Warn("agent: turn timed out; aborting", "timeout", timeout)
			s.say(msgTimeout)
			if err := s.proc.send(map[string]any{"id": s.nextID("abort"), "type": "abort"}); err != nil {
				log.Error("agent: could not send the abort; stopping pi", "err", err)
				return false
			}
			abortDeadline = time.After(abortGrace)

		case <-abortDeadline:
			log.Error("agent: pi did not stop after abort; killing it")
			return false

		case ev, ok := <-s.proc.events:
			if !ok {
				<-s.proc.done
				if s.proc.flooded() {
					return s.flooded()
				}
				if timedOut {
					return false
				}
				return s.crashed(fmt.Errorf("%w: %s", errProcessExited, s.proc.exitDetail()))
			}
			switch ev.Type {
			case "response":
				if ev.ID == promptID {
					if ev.Success != nil && !*ev.Success {
						log.Error("agent: pi refused the prompt", "err", s.proc.redact(ev.Error))
						s.say(msgNoStart)
						return true
					}
					// Only a prompt that started a run (or, in principle,
					// was queued behind one) is followed by agent_settled.
					// Anything else, such as "handled" (an extension command
					// or input handler consumed it), ends the turn here:
					// waiting for a settle that never comes would hold the
					// conversation busy, and its slot, until turn_timeout.
					if d := ev.disposition(); d != "" && d != "started" && d != "queued" {
						log.Warn("agent: pi did not start a run for the prompt", "disposition", truncate(d, 40))
						if !timedOut {
							s.say(msgNoAnswer)
						}
						return true
					}
					accepted = true
					wake = s.wake
					s.signal() // pick up messages that arrived meanwhile
				} else if strings.HasPrefix(ev.ID, "follow-") {
					if ev.Success != nil && !*ev.Success {
						log.Warn("agent: pi refused a follow-up", "err", s.proc.redact(ev.Error))
					} else if d := ev.disposition(); d != "" && d != "queued" {
						log.Warn("agent: pi did not queue a follow-up", "disposition", truncate(d, 40))
					}
				}
			case "tool_execution_start":
				st.step(ev.ToolName)
			case "auto_retry_start":
				st.retrying()
			case "message_end":
				msg, ok := ev.message()
				if ok && msg.Role == "user" {
					// The first user event is the prompt. Only a
					// confirmed follow-up frees a slot before settle.
					if promptSeen && len(followUps) > 0 && msg.text() == followUps[0] {
						followUps[0] = ""
						followUps = followUps[1:]
						s.m.mu.Lock()
						s.pendingFollowUps--
						s.m.mu.Unlock()
					}
					promptSeen = true
				}
				if !ok || msg.Role != "assistant" {
					continue
				}
				text := strings.TrimSpace(msg.text())
				if len(text) > maxAnswerBytes {
					text = truncate(text, maxAnswerBytes) + "\n\n" + answerTooLong
				}
				switch msg.StopReason {
				case "stop", "length":
					if text != "" && !timedOut {
						st.flush(true)
						s.postAnswer(turnCtx, text)
						answered = true
					}
				case "toolUse":
					if text != "" {
						st.narrate(text)
					}
				case "error":
					modelErr = truncate(msg.ErrorMessage, maxModelError)
				}
			case "agent_settled":
				if !timedOut {
					if !answered && modelErr != "" {
						log.Error("agent: model error", "err", truncate(s.proc.redact(modelErr), 500))
						s.say(msgModelErr)
					} else if !answered && !ev.Aborted {
						s.say(msgNoAnswer)
					}
				}
				if len(followUps) > 0 && !s.recoverQueue() {
					return false
				}
				return true
			}
		}
	}
}

// takeInbox moves queued messages into Pi's portion of the waiting budget.
func (s *session) takeInbox() []string {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	msgs := s.inbox
	s.inbox = nil
	s.pendingFollowUps += len(msgs)
	return msgs
}

// recoverQueue takes back follow-ups Pi queued after its run settled (a
// message that arrived in the last instant): Pi keeps them for the next
// prompt instead of answering, so they go back to the inbox for a new turn.
func (s *session) recoverQueue() bool {
	id := s.nextID("clear")
	if err := s.proc.send(map[string]any{"id": id, "type": "clear_queue"}); err != nil {
		return false
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-s.ctx.Done():
			return false
		case <-timeout:
			return s.crashed(fmt.Errorf("timed out clearing Pi's follow-up queue"))
		case ev, ok := <-s.proc.events:
			if !ok {
				return false
			}
			if ev.Type != "response" || ev.ID != id {
				continue
			}
			var data struct {
				Steering []string `json:"steering"`
				FollowUp []string `json:"followUp"`
			}
			if (ev.Success != nil && !*ev.Success) || json.Unmarshal(ev.Data, &data) != nil {
				return s.crashed(fmt.Errorf("could not clear Pi's follow-up queue"))
			}
			back := append(data.Steering, data.FollowUp...)
			s.m.mu.Lock()
			s.inbox = append(back[:min(len(back), s.pendingFollowUps)], s.inbox...)
			s.pendingFollowUps = 0
			s.m.mu.Unlock()
			return true
		}
	}
}

// crashed handles a process lost in the middle of a turn: the person is
// told, the session is dropped and its history set aside, so the next
// message starts afresh rather than tripping on whatever broke it.
func (s *session) crashed(err error) bool {
	s.log().Error("agent: pi failed during a turn", "err", err)
	s.say(msgCrashed)
	s.discard()
	return false
}

// crashedWrite handles a command that could not be written to Pi: the
// session was stopped meanwhile (its stdin closed by removeLocked), which
// needs no message, or Pi stopped reading or exited, which is a crash.
func (s *session) crashedWrite(err error) bool {
	select {
	case <-s.ctx.Done():
		return false
	default:
	}
	return s.crashed(err)
}

// flooded handles a process stopped for writing a record longer than
// maxRecordBytes: the person is told and the history set aside, as for a
// crash.
func (s *session) flooded() bool {
	s.log().Error("agent: pi wrote an output record over the size limit; it was stopped", "limit_bytes", maxRecordBytes)
	s.say(msgFlooded)
	s.discard()
	return false
}

// discard sets the conversation's history aside.
func (s *session) discard() {
	discardHistory(s.workDir)
}

// discardHistory moves a conversation's Pi session files aside.
func discardHistory(dir string) {
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) == 0 {
		return
	}
	aside := filepath.Join(dir, "discarded", time.Now().UTC().Format("20060102T150405"))
	if err := os.MkdirAll(aside, 0o700); err != nil {
		return
	}
	for _, f := range files {
		_ = os.Rename(f, filepath.Join(aside, filepath.Base(f)))
	}
}

// ---- the status message ----

// toolSteps names, in plain words, what a tool call is doing and, for the
// summary at the end, what it did.
var toolSteps = map[string][2]string{
	"curral_capabilities": {"Checking what I can access", "checked access"},
	"curral_schema":       {"Inspecting the tables", "inspected the tables"},
	"curral_search_docs":  {"Searching the documentation", "searched the documentation"},
	"curral_get_doc":      {"Reading the documentation", "read the documentation"},
	"curral_dry_run":      {"Checking the query", "checked the query"},
	"curral_query":        {"Running a query", "ran a query"},
	"curral_save_doc":     {"Preparing a documentation proposal", "proposed a documentation change"},
	"curral_delete_doc":   {"Preparing a documentation proposal", "proposed a documentation change"},
	"chart":               {"Drawing a chart", "drew a chart"},
}

// stepOf maps a tool name as Pi reports it (mcp__curral__curral_query) to
// its step.
func stepOf(tool string) (doing, done string) {
	name := tool
	if rest, ok := strings.CutPrefix(tool, "mcp__"); ok {
		if i := strings.Index(rest, "__"); i >= 0 {
			name = rest[i+2:]
		}
	}
	if s, ok := toolSteps[name]; ok {
		return s[0], s[1]
	}
	return "Working", ""
}

// status keeps one message up to date with the step in progress. It is
// created only once a turn has lasted statusDelay or used a tool, edited
// at most once per statusInterval, and left as a one-line summary.
type status struct {
	s       *session
	ctx     context.Context
	started time.Time
	ref     string
	failed  bool   // Send or Edit failed: give up on the status
	shown   string // text on screen
	doing   string
	narr    string
	// done lists the past-tense steps once each, in the order first seen,
	// and counts counts them: the names are a fixed set (toolSteps), so a
	// flood of tool calls costs no memory.
	done   []string
	counts map[string]int
	edited time.Time
}

func newStatus(s *session, ctx context.Context) *status {
	return &status{s: s, ctx: ctx, started: time.Now(), doing: "Thinking", counts: map[string]int{}}
}

func (st *status) step(tool string) {
	doing, done := stepOf(tool)
	st.doing = doing
	if done != "" {
		if st.counts[done] == 0 {
			st.done = append(st.done, done)
		}
		st.counts[done]++
	}
}

func (st *status) narrate(text string) { st.narr = truncate(strings.TrimSpace(text), 300) }
func (st *status) retrying()           { st.doing = "The model is busy; retrying" }

func (st *status) text() string {
	mk := st.s.ch.Markup()
	t := mk.Escape(st.doing + "…")
	if st.narr != "" {
		t = mk.Escape(st.narr) + "\n\n" + t
	}
	return t
}

// flush shows the current step if it changed. Before an answer is posted
// (final) the status is brought up to date regardless of the interval.
func (st *status) flush(final bool) {
	if st.failed || !st.s.authorizationCurrent() {
		return
	}
	if st.ref == "" {
		if final || (len(st.done) == 0 && time.Since(st.started) < statusDelay) {
			return
		}
		t := st.text()
		ctx, cancel := context.WithTimeout(st.ctx, sendTimeout)
		ref, err := st.s.ch.Send(ctx, st.s.target, t)
		cancel()
		if err != nil || ref == "" {
			st.failed = true
			return
		}
		st.ref, st.shown, st.edited = ref, t, time.Now()
		return
	}
	if final {
		return
	}
	t := st.text()
	if t == st.shown || time.Since(st.edited) < statusInterval {
		return
	}
	st.edit(t)
}

func (st *status) edit(t string) {
	ctx, cancel := context.WithTimeout(st.ctx, sendTimeout)
	defer cancel()
	if err := st.s.ch.Edit(ctx, st.s.target, st.ref, t); err != nil {
		st.s.log().Debug("agent: editing the status message", "err", err)
		st.failed = true
		return
	}
	st.shown, st.edited = t, time.Now()
}

// finish leaves the status message as a summary of what was done.
func (st *status) finish() {
	if st.ref == "" || st.failed {
		return
	}
	st.edit(st.s.ch.Markup().Escape(summarizeCounts(st.done, st.counts)))
}

// summarizeSteps turns ["ran a query", "ran a query", "read ..."] into
// "Done: ran 2 queries, read the documentation."
func summarizeSteps(done []string) string {
	count := map[string]int{}
	var order []string
	for _, d := range done {
		if count[d] == 0 {
			order = append(order, d)
		}
		count[d]++
	}
	return summarizeCounts(order, count)
}

// summarizeCounts is summarizeSteps for steps already counted: order lists
// each once, as first seen.
func summarizeCounts(order []string, count map[string]int) string {
	if len(order) == 0 {
		return "Done."
	}
	parts := make([]string, len(order))
	for i, d := range order {
		parts[i] = d
		if n := count[d]; n > 1 {
			switch d {
			case "ran a query":
				parts[i] = fmt.Sprintf("ran %d queries", n)
			case "checked the query":
				parts[i] = fmt.Sprintf("checked %d queries", n)
			case "drew a chart":
				parts[i] = fmt.Sprintf("drew %d charts", n)
			case "proposed a documentation change":
				parts[i] = fmt.Sprintf("proposed %d documentation changes", n)
			}
		}
	}
	return "Done: " + strings.Join(parts, ", ") + "."
}
