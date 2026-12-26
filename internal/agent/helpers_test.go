//go:build agent

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// ---- fake channel ----

type sent struct {
	Kind     string // send, edit, image, proposal
	Target   agentapi.Target
	Ref      string
	Text     string
	PNG      []byte
	Proposal string
}

type fakeChannel struct {
	name string
	mu   sync.Mutex
	log  []sent
	n    int
	fail bool
	mk   *agentapi.Markup // a real channel's Markup, instead of the plain one
}

func newFakeChannel(name string) *fakeChannel { return &fakeChannel{name: name} }

func (c *fakeChannel) Name() string { return c.name }
func (c *fakeChannel) Run(ctx context.Context, h agentapi.Handler) error {
	<-ctx.Done()
	return ctx.Err()
}

func (c *fakeChannel) Send(_ context.Context, t agentapi.Target, text string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return "", errors.New("send failed")
	}
	c.n++
	ref := fmt.Sprintf("m%d", c.n)
	c.log = append(c.log, sent{Kind: "send", Target: t, Ref: ref, Text: text})
	return ref, nil
}

func (c *fakeChannel) Edit(_ context.Context, t agentapi.Target, ref, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, sent{Kind: "edit", Target: t, Ref: ref, Text: text})
	return nil
}

func (c *fakeChannel) SendImage(_ context.Context, t agentapi.Target, png []byte, caption string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, sent{Kind: "image", Target: t, PNG: png, Text: caption})
	return nil
}

func (c *fakeChannel) SendProposal(_ context.Context, t agentapi.Target, id, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, sent{Kind: "proposal", Target: t, Proposal: id, Text: text})
	return nil
}

func (c *fakeChannel) Markup() agentapi.Markup {
	if c.mk != nil {
		return *c.mk
	}
	return agentapi.Markup{
		Escape: func(s string) string { return s },
		Bold:   func(s string) string { return "*" + s + "*" },
		Code:   func(s string) string { return "`" + s + "`" },
		Pre:    func(s string) string { return "```\n" + s + "\n```" },
		MaxLen: 4000,
	}
}

func (c *fakeChannel) all() []sent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]sent(nil), c.log...)
}

// texts returns the text of every message of kind sent to the target.
func (c *fakeChannel) texts(kind string, t agentapi.Target) []string {
	var out []string
	for _, s := range c.all() {
		if s.Kind == kind && s.Target == t {
			out = append(out, s.Text)
		}
	}
	return out
}

func (c *fakeChannel) has(kind string, t agentapi.Target, substr string) bool {
	for _, s := range c.texts(kind, t) {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

func (c *fakeChannel) count(kind string, t agentapi.Target, substr string) int {
	n := 0
	for _, s := range c.texts(kind, t) {
		if strings.Contains(s, substr) {
			n++
		}
	}
	return n
}

// ---- fake backend ----

type applied struct {
	Approver agentapi.Session
	P        agentapi.DocProposal
}

type fakeBackend struct {
	mu            sync.Mutex
	known         map[string]bool
	authorization map[string]string
	issued        map[string]agentapi.Session // token -> session
	revoked       map[string]bool
	applied       []applied
	applyErr      error            // returned to every approver
	deny          map[string]error // returned to these subjects only
	summary       string           // of a successful write; a default when empty
	calls         int              // ApplyDoc calls, applied or not
	gate          chan struct{}    // when set, ApplyDoc waits for it to close
	entered       chan struct{}    // when set, ApplyDoc signals here on entry

	// CanApplyDoc: may lists the subjects the docs policy allows (nil: as
	// ApplyDoc would decide, by applyErr and deny); checkErr is returned to
	// every check. checks counts them.
	may      map[string]bool
	checkErr error
	checks   int
	// RejectDoc: rejected records each rejection, rejectErr refuses them.
	rejected  []applied
	rejectErr error
}

func (b *fakeBackend) CanApplyDoc(_ context.Context, approver agentapi.Session, p agentapi.DocProposal) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checks++
	if b.checkErr != nil {
		return false, b.checkErr
	}
	if b.may != nil {
		return b.may[approver.Subject], nil
	}
	if errors.Is(b.applyErr, agentapi.ErrFinal) {
		return false, b.applyErr
	}
	_, denied := b.deny[approver.Subject]
	return b.applyErr == nil && !denied, nil
}

func (b *fakeBackend) RejectDoc(_ context.Context, rejecter agentapi.Session, p agentapi.DocProposal) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rejectErr != nil {
		return b.rejectErr
	}
	b.rejected = append(b.rejected, applied{rejecter, p})
	return nil
}

func newFakeBackend(subjects ...string) *fakeBackend {
	b := &fakeBackend{known: map[string]bool{}, issued: map[string]agentapi.Session{}, revoked: map[string]bool{}}
	for _, s := range subjects {
		b.known[s] = true
	}
	return b
}

func (b *fakeBackend) InternalURL() string { return "http://127.0.0.1:9" }

func (b *fakeBackend) IssueToken(s agentapi.Session) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	tok := "tok-" + s.ID
	b.issued[tok] = s
	return tok
}

func (b *fakeBackend) RevokeToken(tok string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revoked[tok] = true
}

func (b *fakeBackend) Known(subject string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.known[subject]
}

func (b *fakeBackend) AuthorizationFingerprint(subject string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.known[subject] {
		return ""
	}
	if authz := b.authorization[subject]; authz != "" {
		return authz
	}
	return "initial-access"
}

func (b *fakeBackend) ApplyDoc(_ context.Context, approver agentapi.Session, p agentapi.DocProposal) (string, error) {
	b.mu.Lock()
	b.calls++
	err := b.applyErr
	if e, ok := b.deny[approver.Subject]; ok {
		err = e
	}
	gate, entered := b.gate, b.entered
	b.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if gate != nil {
		<-gate
	}
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.applied = append(b.applied, applied{approver, p})
	if b.summary != "" {
		return b.summary, nil
	}
	return "saved document d1 (Monthly revenue)", nil
}

func (b *fakeBackend) appliedCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.applied)
}

func (b *fakeBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// live returns the tokens issued and not revoked.
func (b *fakeBackend) live() []agentapi.Session {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []agentapi.Session
	for tok, s := range b.issued {
		if !b.revoked[tok] {
			out = append(out, s)
		}
	}
	return out
}

func (b *fakeBackend) issuedCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.issued)
}

// ---- set-up ----

const (
	slackAna   = "U0ANA0001"
	slackBruno = "U0BRUNO02"
	slackEve   = "U0EVE0003" // not mapped
	slackGhost = "U0GHOST04" // mapped to a subject without a role
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Config{
		Model:              "fake/model",
		PiBin:              exe,
		SessionDir:         filepath.Join(t.TempDir(), "sessions"),
		IdleTimeout:        time.Hour,
		TurnTimeout:        20 * time.Second,
		MaxSessions:        8,
		MaxSessionsPerUser: DefaultMaxSessionsPerUser,
		DocsWrite:          true,
		Slack: &SlackConfig{
			AppToken: "xapp-1", BotToken: "xoxb-1",
			Users: map[string]string{
				slackAna:   "ana@example.com",
				slackBruno: "bruno@example.com",
				slackGhost: "ghost@example.com",
			},
		},
	}
}

func newTestManager(t *testing.T, cfg *Config, b authorizationBackend) *Manager {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	m, err := New(cfg, b, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func dm(user, chat, text string) agentapi.Incoming {
	return agentapi.Incoming{Channel: agentapi.ChannelSlack, UserID: user, Direct: true, Text: text, Reply: agentapi.Target{Chat: chat}}
}

func inThread(user, chat, thread, text string) agentapi.Incoming {
	return agentapi.Incoming{Channel: agentapi.ChannelSlack, UserID: user, Text: text, Reply: agentapi.Target{Chat: chat, Thread: thread}}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// fakeLogs reads the fake pi log of every conversation under session_dir.
func fakeLogs(t *testing.T, cfg *Config) map[string][]fakeLog {
	t.Helper()
	out := map[string][]fakeLog{}
	files, _ := filepath.Glob(filepath.Join(cfg.SessionDir, "c*", "fakepi.log"))
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var r fakeLog
			if json.Unmarshal(sc.Bytes(), &r) == nil {
				out[filepath.Base(filepath.Dir(f))] = append(out[filepath.Base(filepath.Dir(f))], r)
			}
		}
		fh.Close()
	}
	return out
}

func countKind(logs map[string][]fakeLog, kind string) int {
	n := 0
	for _, rs := range logs {
		for _, r := range rs {
			if r.Kind == kind {
				n++
			}
		}
	}
	return n
}

func (m *Manager) liveSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

func (m *Manager) sessionFor(key string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[key]
}
