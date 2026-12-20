//go:build agent

package agent

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// lockedBuffer is a log sink safe for the goroutines writing to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The session tells a direct chat from a shared one, and an approval made
// in the conversation carries the same flag.
func TestSessionDirectFlag(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)

	m.OnMessage(bg, ch, dm(slackAna, "D-ana", "hello"))
	eventually(t, "direct answer", func() bool { return ch.has("send", agentapi.Target{Chat: "D-ana"}, "echo: hello") })
	m.OnMessage(bg, ch, inThread(slackAna, "C-shared", "t1", "hello"))
	shared := agentapi.Target{Chat: "C-shared", Thread: "t1"}
	eventually(t, "shared answer", func() bool { return ch.has("send", shared, "echo: hello") })

	var direct, group *agentapi.Session
	for _, s := range b.live() {
		s := s
		if s.Direct {
			direct = &s
		} else {
			group = &s
		}
	}
	if direct == nil || group == nil {
		t.Fatalf("sessions %+v: want one direct and one shared", b.live())
	}

	if _, err := m.ProposeDoc(bg, group.ID, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
		t.Fatal(err)
	}
	if _, settled := m.OnDecision(bg, ch, slackAna, lastProposal(t, ch).Proposal, true); !settled {
		t.Fatal("approval not settled")
	}
	if b.appliedCount() != 1 || b.applied[0].Approver.Direct {
		t.Fatalf("approval in a shared thread: %+v", b.applied)
	}
}

// Neither the chat tokens nor the variables they came from reach a Pi
// process, even through a name that would otherwise be passed.
func TestChatTokensNeverReachPi(t *testing.T) {
	const botToken = "xoxb-test-bot-token-value"
	cfg := testConfig(t)
	cfg.Slack.BotToken = botToken
	// A provider variable holding a chat token (passed by name otherwise),
	// and a variable the file used for a token (withheld by name).
	t.Setenv("GROQ_API_KEY", botToken)
	t.Setenv("OPENROUTER_API_KEY", "xapp-held-by-name")
	cfg.EnvRefs = []string{"OPENROUTER_API_KEY"}
	t.Setenv("EXTRA_SETTING", "passed")
	cfg.Env = []string{"EXTRA_SETTING"}
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "hello"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: hello") })

	var env map[string]string
	for _, rs := range fakeLogs(t, cfg) {
		env = rs[0].Env
	}
	if env["EXTRA_SETTING"] != "passed" {
		t.Fatalf("configured extra not passed: %v", env)
	}
	for _, name := range []string{"GROQ_API_KEY", "OPENROUTER_API_KEY"} {
		if _, ok := env[name]; ok {
			t.Errorf("%s reached pi", name)
		}
	}
	for k, v := range env {
		if strings.Contains(v, botToken) || strings.Contains(v, "xapp-held") {
			t.Errorf("%s holds a chat token", k)
		}
	}
}

// The agent token is redacted from everything logged from the child: its
// stderr tail when it exits and the notices it sends.
func TestChildOutputRedactsToken(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	logs := &lockedBuffer{}
	m, err := New(cfg, b, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "leak it"))
	eventually(t, "crash message", func() bool { return ch.has("send", to, msgCrashed) })
	eventually(t, "session dropped", func() bool { return m.liveSessions() == 0 })

	b.mu.Lock()
	var token string
	for tok := range b.issued {
		token = tok
	}
	b.mu.Unlock()
	out := logs.String()
	if token == "" || strings.Contains(out, token) {
		t.Fatalf("agent token %q in the log:\n%s", token, out)
	}
	for _, want := range []string{"pi notice", "pi failed during a turn", "CURRAL_AGENT_TOKEN=" + redactedToken, "Bearer " + redactedToken} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestRedact(t *testing.T) {
	p := &piProcess{token: "curral-agent.AAAABBBBCCCCDDDDEEEEFFFF"}
	got := p.redact("a curral-agent.AAAABBBBCCCCDDDDEEEEFFFF b AAAABBBBCCCCDDDDEEEEFFFF c")
	if got != "a "+redactedToken+" b "+redactedToken+" c" {
		t.Fatalf("redact = %q", got)
	}
	if (&piProcess{}).redact("x") != "x" || (*piProcess)(nil).redact("x") != "x" {
		t.Fatal("no token: text unchanged")
	}
}

// age sets the modification time of path and everything under it to d ago.
func age(t *testing.T, path string, d time.Duration) {
	t.Helper()
	when := time.Now().Add(-d)
	var paths []string
	filepath.Walk(path, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode()&os.ModeSymlink == 0 {
			paths = append(paths, p)
		}
		return nil
	})
	// Deepest first, so touching a file does not refresh its directory.
	for i := len(paths) - 1; i >= 0; i-- {
		if err := os.Chtimes(paths[i], when, when); err != nil {
			t.Fatal(err)
		}
	}
}

func mkfile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// session_retention deletes stored conversations idle past it, and old
// set-aside histories of younger ones; never a live conversation, nothing
// but conversation directories, and nothing outside session_dir.
func TestSessionRetention(t *testing.T) {
	cfg := testConfig(t)
	cfg.SessionRetention = time.Hour
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	root := cfg.SessionDir

	old := filepath.Join(root, "c"+strings.Repeat("a", 24))
	mkfile(t, filepath.Join(old, "c.jsonl"))
	mkfile(t, filepath.Join(old, "discarded", "20250101T000000", "c.jsonl"))
	age(t, old, 2*time.Hour)

	young := filepath.Join(root, "c"+strings.Repeat("b", 24))
	oldAside := filepath.Join(young, "discarded", "20250101T000000")
	youngAside := filepath.Join(young, "discarded", "20250102T000000")
	mkfile(t, filepath.Join(oldAside, "c.jsonl"))
	mkfile(t, filepath.Join(youngAside, "c.jsonl"))
	age(t, oldAside, 2*time.Hour)
	mkfile(t, filepath.Join(young, "c.jsonl"))

	// Not a conversation: another name, and a link named like one to a
	// directory outside session_dir.
	other := filepath.Join(root, "notes")
	mkfile(t, filepath.Join(other, "keep.txt"))
	age(t, other, 2*time.Hour)
	outside := t.TempDir()
	mkfile(t, filepath.Join(outside, "precious.jsonl"))
	age(t, outside, 2*time.Hour)
	link := filepath.Join(root, "c"+strings.Repeat("c", 24))
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	// A link inside an expired conversation is removed, not followed.
	outside2 := t.TempDir()
	mkfile(t, filepath.Join(outside2, "precious.jsonl"))
	if err := os.Symlink(outside2, filepath.Join(old, "link")); err != nil {
		t.Fatal(err)
	}
	age(t, old, 2*time.Hour)

	// A live conversation, however old its files.
	ch := newFakeChannel(agentapi.ChannelSlack)
	msg := dm(slackAna, "D-ana", "hello")
	m.OnMessage(bg, ch, msg)
	eventually(t, "answer", func() bool { return ch.has("send", msg.Reply, "echo: hello") })
	live := m.sessionFor(conversationKey(agentapi.ChannelSlack, msg))
	liveDir := filepath.Join(root, live.convID)
	age(t, liveDir, 2*time.Hour)

	m.expireConversations(time.Now())

	for path, want := range map[string]bool{
		old:                                      false,
		young:                                    true,
		oldAside:                                 false,
		youngAside:                               true,
		other:                                    true,
		link:                                     true,
		filepath.Join(outside, "precious.jsonl"): true,
		filepath.Join(outside2, "precious.jsonl"): true,
		liveDir:                     true,
		filepath.Join(root, ".run"): true,
	} {
		if exists(path) != want {
			t.Errorf("%s exists = %v, want %v", path, !want, want)
		}
	}

	// Once the conversation stops (its process reaped), it may go.
	m.mu.Lock()
	m.removeLocked(live)
	m.mu.Unlock()
	eventually(t, "conversation stopped", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.inUse) == 0
	})
	age(t, liveDir, 2*time.Hour)
	m.expireConversations(time.Now())
	if exists(liveDir) {
		t.Fatal("stopped conversation past retention kept")
	}

	// 0 keeps everything.
	m.mu.Lock()
	next := *m.cfg
	next.SessionRetention = 0
	m.mu.Unlock()
	m.Reload(&next)
	m.expireConversations(time.Now().Add(1000 * time.Hour))
	if !exists(young) {
		t.Fatal("session_retention 0 deleted a conversation")
	}
}
