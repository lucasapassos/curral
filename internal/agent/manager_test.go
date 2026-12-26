//go:build agent

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

var bg = context.Background()

func TestUnmappedUserRefusedOnce(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com") // ghost@example.com has no role
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)

	eve := agentapi.Target{Chat: "D-eve"}
	ghost := agentapi.Target{Chat: "D-ghost"}
	for range 3 {
		m.OnMessage(bg, ch, dm(slackEve, eve.Chat, "how much revenue last month?"))
		m.OnMessage(bg, ch, dm(slackGhost, ghost.Chat, "hi"))
	}
	eventually(t, "refusals", func() bool {
		return len(ch.texts("send", eve)) == 1 && len(ch.texts("send", ghost)) == 1
	})
	time.Sleep(100 * time.Millisecond)
	if n := len(ch.texts("send", eve)); n != 1 {
		t.Fatalf("unmapped user got %d messages, want exactly one refusal", n)
	}
	if got := ch.texts("send", eve)[0]; got != msgRefused {
		t.Fatalf("refusal = %q", got)
	}
	if len(ch.texts("send", ghost)) != 1 {
		t.Fatal("a subject without roles must be refused once too")
	}
	if b.issuedCount() != 0 || m.liveSessions() != 0 {
		t.Fatal("no session or token may be created for a refused sender")
	}
}

func TestDirectAnswerAndStatus(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "count rows with a tool"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: count rows with a tool") })
	// The status message was created for the tool call, then left as a summary.
	eventually(t, "status summary", func() bool { return ch.has("edit", to, "Done: ran a query.") })
	sends := ch.texts("send", to)
	if !strings.Contains(sends[0], "Running a query") && !strings.Contains(sends[0], "Thinking") {
		t.Fatalf("first message should be the status, got %q", sends[0])
	}
	var edits []sent
	for _, s := range ch.all() {
		if s.Kind == "edit" {
			edits = append(edits, s)
			if s.Ref != "m1" {
				t.Fatalf("only the status message may be edited, got ref %s", s.Ref)
			}
		}
	}
	if len(edits) > 4 {
		t.Fatalf("status edited %d times for one step", len(edits))
	}
	// A quick turn without tools leaves no status message behind.
	before := len(ch.texts("send", to))
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "hello"))
	eventually(t, "second answer", func() bool { return ch.has("send", to, "echo: hello") })
	if got := len(ch.texts("send", to)) - before; got != 1 {
		t.Fatalf("a quick answer took %d messages, want 1", got)
	}
}

func TestSharedThreadHasOneSessionPerPerson(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com", "bruno@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "C-analytics", Thread: "1700000000.0001"}

	m.OnMessage(bg, ch, inThread(slackAna, to.Chat, to.Thread, "ana asks"))
	m.OnMessage(bg, ch, inThread(slackBruno, to.Chat, to.Thread, "bruno asks"))
	eventually(t, "both answers", func() bool {
		return ch.has("send", to, "echo: ana asks") && ch.has("send", to, "echo: bruno asks")
	})
	live := b.live()
	if len(live) != 2 {
		t.Fatalf("live tokens = %d, want one per person", len(live))
	}
	subjects := map[string]bool{}
	for _, s := range live {
		subjects[s.Subject] = true
		if s.Channel != agentapi.ChannelSlack {
			t.Fatalf("session channel = %q", s.Channel)
		}
	}
	if !subjects["ana@example.com"] || !subjects["bruno@example.com"] || live[0].ID == live[1].ID {
		t.Fatalf("sessions = %+v", live)
	}
	logs := fakeLogs(t, cfg)
	if len(logs) != 2 {
		t.Fatalf("conversations on disk = %d, want 2", len(logs))
	}
	for dir, rs := range logs {
		var prompts []string
		for _, r := range rs {
			if r.Kind == "prompt" {
				prompts = append(prompts, r.Prompt)
			}
		}
		if len(prompts) != 1 {
			t.Fatalf("%s: prompts %v: each process must see only its own person", dir, prompts)
		}
	}

	// A direct chat is keyed by the chat (and a thread the person wrote
	// in, so the answer goes there); a shared one by thread and person.
	k1 := conversationKey("slack", dm(slackAna, "D1", "x"))
	k2 := conversationKey("slack", dm(slackAna, "D1", "y"))
	k3 := conversationKey("slack", inThread(slackAna, "C1", "t1", "x"))
	k4 := conversationKey("slack", inThread(slackBruno, "C1", "t1", "x"))
	k5 := conversationKey("slack", inThread(slackAna, "C1", "t2", "x"))
	inDMThread := dm(slackAna, "D1", "z")
	inDMThread.Reply.Thread = "1700000000.0002"
	k6 := conversationKey("slack", inDMThread)
	if k1 != k2 || k3 == k4 || k3 == k5 || k1 == k3 || k6 == k1 {
		t.Fatal("conversation keys do not separate as expected")
	}
	// The key of a plain DM is what it was before threads were keyed, so
	// conversations on disk resume.
	if k1 != "slack\x00d\x00D1" {
		t.Fatalf("plain DM key = %q", k1)
	}
}

func TestFollowUpWhileBusy(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "a slow question"))
	eventually(t, "prompt to reach pi", func() bool { return countKind(fakeLogs(t, cfg), "prompt") == 1 })
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "and one more thing"))
	eventually(t, "both answers", func() bool {
		return ch.has("send", to, "echo: a slow question") && ch.has("send", to, "echo: and one more thing")
	})
	logs := fakeLogs(t, cfg)
	if p, f := countKind(logs, "prompt"), countKind(logs, "follow_up"); p != 1 || f != 1 {
		t.Fatalf("prompts=%d follow-ups=%d, want 1 and 1", p, f)
	}
	// After the run, the session is idle and takes a new prompt.
	eventually(t, "idle", func() bool {
		s := m.sessionFor(conversationKey("slack", dm(slackAna, to.Chat, "")))
		m.mu.Lock()
		defer m.mu.Unlock()
		return s != nil && !s.busy
	})
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "third"))
	eventually(t, "third answer", func() bool { return ch.has("send", to, "echo: third") })
	if p := countKind(fakeLogs(t, cfg), "prompt"); p != 2 {
		t.Fatalf("prompts = %d, want 2", p)
	}
}

func TestIdleStopAndResume(t *testing.T) {
	cfg := testConfig(t)
	cfg.IdleTimeout = 300 * time.Millisecond
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "first question"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: first question") })
	eventually(t, "idle stop", func() bool { return m.liveSessions() == 0 && len(b.live()) == 0 })

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "history?"))
	eventually(t, "resumed answer", func() bool { return ch.has("send", to, "history=1") })
	logs := fakeLogs(t, cfg)
	if len(logs) != 1 || countKind(logs, "start") != 2 {
		t.Fatalf("want one conversation started twice, got %d dirs and %d starts", len(logs), countKind(logs, "start"))
	}
	if b.issuedCount() != 2 {
		t.Fatalf("each process needs its own token; issued %d", b.issuedCount())
	}
}

func TestMaxSessionsEviction(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxSessions = 1
	b := newFakeBackend("ana@example.com", "bruno@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	ana, bruno := agentapi.Target{Chat: "D-ana"}, agentapi.Target{Chat: "D-bruno"}

	m.OnMessage(bg, ch, dm(slackAna, ana.Chat, "ana first"))
	eventually(t, "ana answered", func() bool { return ch.has("send", ana, "echo: ana first") })
	eventually(t, "ana idle", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, s := range m.sessions {
			return !s.busy
		}
		return false
	})
	m.OnMessage(bg, ch, dm(slackBruno, bruno.Chat, "bruno first"))
	eventually(t, "bruno answered", func() bool { return ch.has("send", bruno, "echo: bruno first") })
	eventually(t, "ana evicted", func() bool {
		live := b.live()
		return len(live) == 1 && live[0].Subject == "bruno@example.com"
	})

	// Bruno is busy: Ana is asked to retry rather than evicting him.
	m.OnMessage(bg, ch, dm(slackBruno, bruno.Chat, "please hang"))
	eventually(t, "bruno busy", func() bool { return countKind(fakeLogs(t, cfg), "prompt") == 3 })
	m.OnMessage(bg, ch, dm(slackAna, ana.Chat, "ana again"))
	eventually(t, "retry message", func() bool { return ch.has("send", ana, msgFull) })
	if m.liveSessions() != 1 {
		t.Fatal("a busy session must not be evicted")
	}
}

func TestPerUserLimitAcrossChannels(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxSessionsPerUser = 1
	cfg.Telegram = &TelegramConfig{Users: map[string]string{"42": "ana@example.com"}}
	m := newTestManager(t, cfg, newFakeBackend("ana@example.com", "bruno@example.com"))
	slack, telegram := newFakeChannel(agentapi.ChannelSlack), newFakeChannel(agentapi.ChannelTelegram)
	bruno := dm(slackBruno, "D-bruno", "hello")
	m.OnMessage(bg, slack, bruno)
	eventually(t, "Bruno's answer", func() bool { return slack.has("send", bruno.Reply, "echo: hello") })
	ana := dm(slackAna, "D-ana", "hang")
	m.OnMessage(bg, slack, ana)
	eventually(t, "Ana's prompt", func() bool { return countKind(fakeLogs(t, cfg), "prompt") == 2 })
	other := agentapi.Incoming{UserID: "42", Direct: true, Text: "other question", Reply: agentapi.Target{Chat: "42"}}
	for range 4 {
		m.OnMessage(bg, telegram, other)
	}
	eventually(t, "personal capacity notice", func() bool { return telegram.has("send", other.Reply, msgUserFull) })
	ana.Text = "continue"
	m.OnMessage(bg, slack, ana)
	eventually(t, "existing conversation continued", func() bool { return countKind(fakeLogs(t, cfg), "follow_up") == 1 })
	if m.sessionFor(conversationKey(slack.Name(), bruno)) == nil || m.liveSessions() != 2 {
		t.Fatal("a blocked account evicted another subject or opened its own session")
	}
	m.Close()
	if n := telegram.count("send", other.Reply, msgUserFull); n != 1 {
		t.Fatalf("sent %d capacity notices, want 1", n)
	}
}

func TestPerUserLimitEvictsOnlyOwnLongestIdle(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxSessionsPerUser, cfg.MaxSessions = 2, 3
	m := newTestManager(t, cfg, newFakeBackend("ana@example.com", "bruno@example.com"))
	ch := newFakeChannel(agentapi.ChannelSlack)
	bruno := dm(slackBruno, "bruno", "hello")
	first, second := dm(slackAna, "first", "hello"), dm(slackAna, "second", "hello")
	for _, msg := range []agentapi.Incoming{bruno, first, second} {
		m.OnMessage(bg, ch, msg)
		s := m.sessionFor(conversationKey(ch.Name(), msg))
		eventually(t, msg.Reply.Chat+" idle", func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return !s.busy
		})
	}
	newChat := dm(slackAna, "third", "hello")
	m.OnMessage(bg, ch, newChat)
	if m.sessionFor(conversationKey(ch.Name(), first)) != nil || m.liveSessions() != 3 {
		t.Fatal("Ana's oldest session was not replaced")
	}
	for _, msg := range []agentapi.Incoming{bruno, second, newChat} {
		if m.sessionFor(conversationKey(ch.Name(), msg)) == nil {
			t.Fatalf("missing session for %s", msg.Reply.Chat)
		}
	}
}

func TestReloadLowerPerUserLimit(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxSessionsPerUser = 0
	m := newTestManager(t, cfg, newFakeBackend("ana@example.com"))
	ch := newFakeChannel(agentapi.ChannelSlack)
	idle := dm(slackAna, "idle", "hello")
	m.OnMessage(bg, ch, idle)
	s := m.sessionFor(conversationKey(ch.Name(), idle))
	eventually(t, "idle session", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return !s.busy
	})
	first, second := dm(slackAna, "busy-1", "hang"), dm(slackAna, "busy-2", "hang")
	m.OnMessage(bg, ch, first)
	m.OnMessage(bg, ch, second)
	eventually(t, "all prompts reached Pi", func() bool { return countKind(fakeLogs(t, cfg), "prompt") == 3 })
	next := *cfg
	next.MaxSessionsPerUser = 1
	m.Reload(&next)
	if m.liveSessions() != 2 || m.sessionFor(conversationKey(ch.Name(), idle)) != nil {
		t.Fatal("reload should evict the idle session and keep both running turns")
	}
	for _, msg := range []agentapi.Incoming{first, second} {
		msg.Text = "continue"
		m.OnMessage(bg, ch, msg)
	}
	eventually(t, "both conversations continued", func() bool { return countKind(fakeLogs(t, cfg), "follow_up") == 2 })
	blocked := dm(slackAna, "blocked", "hello")
	m.OnMessage(bg, ch, blocked)
	eventually(t, "reload takes effect on new sessions", func() bool { return ch.has("send", blocked.Reply, msgUserFull) })
}

func TestPerUserLimitDisabledOrAboveGlobal(t *testing.T) {
	for _, limit := range []int{0, 5} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			cfg := testConfig(t)
			cfg.MaxSessions, cfg.MaxSessionsPerUser = 4, limit
			m := newTestManager(t, cfg, newFakeBackend("ana@example.com"))
			ch := newFakeChannel(agentapi.ChannelSlack)
			for i := range cfg.MaxSessions {
				m.OnMessage(bg, ch, dm(slackAna, fmt.Sprint(i), "hang"))
			}
			if got := m.liveSessions(); got != cfg.MaxSessions {
				t.Fatalf("got %d sessions, want %d", got, cfg.MaxSessions)
			}
			blocked := dm(slackAna, "blocked", "hello")
			m.OnMessage(bg, ch, blocked)
			eventually(t, "global capacity notice", func() bool { return ch.has("send", blocked.Reply, msgFull) })
		})
	}
}

func TestConversationQueueBoundIncludesPiFollowUps(t *testing.T) {
	cfg := testConfig(t)
	cfg.TurnTimeout = 3 * time.Second
	m := newTestManager(t, cfg, newFakeBackend("ana@example.com"))
	ch := newFakeChannel(agentapi.ChannelSlack)
	msg := dm(slackAna, "D-ana", "hang")
	m.OnMessage(bg, ch, msg)
	eventually(t, "first prompt", func() bool { return countKind(fakeLogs(t, cfg), "prompt") == 1 })
	for i := range maxWaitingMessages {
		msg.Text = fmt.Sprintf("queued-%02d", i)
		m.OnMessage(bg, ch, msg)
		eventually(t, msg.Text+" sent to Pi", func() bool { return countKind(fakeLogs(t, cfg), "follow_up") == i+1 })
	}
	msg.Text = "overflow"
	for range 4 {
		m.OnMessage(bg, ch, msg)
	}
	eventually(t, "queue capacity notice", func() bool { return ch.has("send", msg.Reply, msgQueueFull) })
	eventually(t, "accepted messages processed after timeout", func() bool {
		return ch.has("send", msg.Reply, "queued-19")
	})
	m.Close()
	if ch.count("send", msg.Reply, msgQueueFull) != 1 || ch.has("send", msg.Reply, "overflow") {
		t.Fatal("overflow was processed or generated more than one notice")
	}
	if got := countKind(fakeLogs(t, cfg), "follow_up"); got != maxWaitingMessages {
		t.Fatalf("Pi got %d follow-ups, want %d", got, maxWaitingMessages)
	}
}

func TestTurnTimeout(t *testing.T) {
	cfg := testConfig(t)
	cfg.TurnTimeout = 300 * time.Millisecond
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "hang forever"))
	eventually(t, "timeout message", func() bool { return ch.has("send", to, msgTimeout) })
	// The abort settled the run: the same process answers the next message.
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "quick one"))
	eventually(t, "answer after timeout", func() bool { return ch.has("send", to, "echo: quick one") })
	if n := countKind(fakeLogs(t, cfg), "start"); n != 1 {
		t.Fatalf("starts = %d, want 1", n)
	}

	// A process that ignores the abort is stopped.
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "ignoreabort"))
	eventually(t, "second timeout", func() bool { return ch.count("send", to, msgTimeout) == 2 })
	eventually(t, "stuck process stopped", func() bool { return m.liveSessions() == 0 && len(b.live()) == 0 })
}

func TestCrashMidTurn(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "first"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: first") })
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "crash now"))
	eventually(t, "crash message", func() bool { return ch.has("send", to, msgCrashed) })
	eventually(t, "session dropped", func() bool { return m.liveSessions() == 0 && len(b.live()) == 0 })

	// The next message starts afresh: the old history was set aside.
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "history?"))
	eventually(t, "fresh answer", func() bool { return ch.has("send", to, "history=0") })
	aside, _ := filepath.Glob(filepath.Join(cfg.SessionDir, "c*", "discarded", "*", "*.jsonl"))
	if len(aside) != 1 {
		t.Fatalf("discarded history files = %v", aside)
	}
}

func TestModelErrorIsReported(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "modelerror please"))
	eventually(t, "error message", func() bool { return ch.has("send", to, msgModelErr) })
	for _, s := range ch.texts("send", to) {
		if strings.Contains(s, "429") {
			t.Fatal("provider details must stay in the log")
		}
	}
}

// A provider's error that quotes the API key reaches neither the chat nor
// the log: the person gets the generic message, the log the status and the
// error type with the key redacted.
func TestModelErrorRedactsCredentials(t *testing.T) {
	const key = "sk-proj-Q7xLmN2pR9sT4vW8yZ1aB3cD5eF6gH0jK"
	t.Setenv("OPENAI_API_KEY", key)
	cfg := testConfig(t)
	cfg.Model = "openai/gpt-test"
	b := newFakeBackend("ana@example.com")
	logs := &lockedBuffer{}
	m, err := New(cfg, b, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "badkey please"))
	eventually(t, "error message", func() bool { return ch.has("send", to, msgModelErr) })
	eventually(t, "model error logged", func() bool { return strings.Contains(logs.String(), "agent: model error") })
	for _, s := range ch.texts("send", to) {
		if strings.Contains(s, "401") || strings.Contains(s, "API key") || strings.Contains(s, key[len(key)-4:]) {
			t.Fatalf("provider details reached the chat: %q", s)
		}
	}
	out := logs.String()
	for _, leak := range []string{key, key[len(key)-4:], key[3 : len(key)-2], key[10:30]} {
		if strings.Contains(out, leak) {
			t.Errorf("the log holds %q:\n%s", leak, out)
		}
	}
	for _, want := range []string{"401", "Incorrect API key provided: " + redacted, "invalid_request_error", "invalid_api_key"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
}

// Every Pi process runs in "/", never in the conversation's directory: Pi
// puts its working directory in the system prompt it sends the provider.
func TestProcessRunsInNeutralDirectory(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "hello"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: hello") })
	starts := 0
	for conv, rs := range fakeLogs(t, cfg) {
		for _, r := range rs {
			if r.Kind != "start" {
				continue
			}
			starts++
			if r.Cwd != neutralCwd {
				t.Errorf("pi ran in %q", r.Cwd)
			}
			dir := ""
			for i, a := range r.Args {
				if a == "--session-dir" && i+1 < len(r.Args) {
					dir = r.Args[i+1]
				}
			}
			if dir != filepath.Join(cfg.SessionDir, conv) {
				t.Errorf("--session-dir %q, want the conversation's directory", dir)
			}
		}
	}
	if starts != 1 {
		t.Fatalf("%d starts logged", starts)
	}
}

func TestProcessEnvironmentAndTokenFiles(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test-provider")
	t.Setenv("CATALOG_SECRET", "must-not-leak")
	t.Setenv("EXTRA_SETTING", "passed")
	// Another provider's key, and the AWS credentials a lake catalog uses:
	// none is the configured provider's, so none reaches pi.
	t.Setenv("ANTHROPIC_API_KEY", "sk-other-provider")
	t.Setenv("AWS_ACCESS_KEY_ID", "lake-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "lake-secret")
	t.Setenv("AWS_SESSION_TOKEN", "lake-session")
	t.Setenv("AWS_PROFILE", "lake")
	cfg := testConfig(t)
	cfg.Model = "openai/gpt-test"
	cfg.Env = []string{"EXTRA_SETTING"}
	cfg.Prompt = "The analytics database holds monthly_revenue."
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}

	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "hello"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: hello") })
	var start fakeLog
	for _, rs := range fakeLogs(t, cfg) {
		start = rs[0]
	}
	live := b.live()
	if len(live) != 1 {
		t.Fatal("want one live token")
	}
	token := "tok-" + live[0].ID
	env := start.Env
	if env["CURRAL_AGENT_TOKEN"] != token || env["CURRAL_AGENT_URL"] != "http://127.0.0.1:9" {
		t.Fatalf("agent variables = %q %q", env["CURRAL_AGENT_TOKEN"], env["CURRAL_AGENT_URL"])
	}
	if env["OPENAI_API_KEY"] != "sk-test-provider" || env["EXTRA_SETTING"] != "passed" {
		t.Fatal("provider key and configured extras must be passed")
	}
	for _, name := range []string{"CATALOG_SECRET", "ANTHROPIC_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE"} {
		if _, ok := env[name]; ok {
			t.Errorf("%s leaked to pi", name)
		}
	}
	if home := env["HOME"]; home == os.Getenv("HOME") || !strings.HasPrefix(home, start.RunDir) {
		t.Fatalf("HOME = %q, want a private directory under %s", home, start.RunDir)
	}
	if start.MCPMode != "600" {
		t.Fatalf("mcp.json mode = %s", start.MCPMode)
	}
	if strings.Contains(start.MCPJSON, token) || !strings.Contains(start.MCPJSON, "${CURRAL_AGENT_TOKEN}") ||
		!strings.Contains(start.MCPJSON, "http://127.0.0.1:9/mcp") || !strings.Contains(start.MCPJSON, `"direct"`) {
		t.Fatalf("mcp.json = %s", start.MCPJSON)
	}
	if !strings.Contains(start.SysPromp, "data analyst built into curral") || !strings.Contains(start.SysPromp, "monthly_revenue") {
		t.Fatal("system prompt must hold the built-in and the operator's prompt")
	}
	for _, want := range []string{"--no-builtin-tools", "--no-extensions", "builtin:mcp", "--no-context-files", "--session-id"} {
		found := false
		for _, a := range start.Args {
			found = found || a == want
		}
		if !found {
			t.Fatalf("pi args %v lack %s", start.Args, want)
		}
	}
	for _, a := range start.Args {
		if strings.Contains(a, token) {
			t.Fatal("the token must not appear in pi's arguments")
		}
	}
	if st, err := os.Stat(start.RunDir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("run dir: %v %v", st, err)
	}

	m.Close()
	if _, err := os.Stat(start.RunDir); !os.IsNotExist(err) {
		t.Fatalf("run dir left behind: %v", err)
	}
	if len(b.live()) != 0 {
		t.Fatal("token not revoked at close")
	}
}

type blockedLookupBackend struct {
	*fakeBackend
	entered, release chan struct{}
}

func (b *blockedLookupBackend) Known(subject string) bool {
	close(b.entered)
	<-b.release
	return b.fakeBackend.Known(subject)
}

func TestReloadDuringMessageLookup(t *testing.T) {
	cfg := testConfig(t)
	b := &blockedLookupBackend{newFakeBackend("ana@example.com"), make(chan struct{}), make(chan struct{})}
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.OnMessage(bg, ch, dm(slackAna, "D-ana", "question"))
	}()
	<-b.entered
	next := *cfg
	next.Slack = &SlackConfig{AppToken: cfg.Slack.AppToken, BotToken: cfg.Slack.BotToken}
	m.Reload(&next)
	close(b.release)
	<-done
	if m.liveSessions() != 0 {
		t.Fatal("the old mapping was used after reload")
	}
}

func TestReloadStopsRemappedConversations(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com", "other@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "hello"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: hello") })

	next := *cfg
	next.Slack = &SlackConfig{AppToken: "xapp-1", BotToken: "xoxb-1", Users: map[string]string{slackAna: "other@example.com"}}
	m.Reload(&next)
	eventually(t, "old conversation stopped", func() bool { return m.liveSessions() == 0 && len(b.live()) == 0 })
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "again"))
	eventually(t, "answer as new subject", func() bool {
		live := b.live()
		return len(live) == 1 && live[0].Subject == "other@example.com"
	})
}

func TestChartForwarding(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "C-analytics", Thread: "t1"}
	m.OnMessage(bg, ch, inThread(slackAna, to.Chat, to.Thread, "hello"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: hello") })

	id := b.live()[0].ID
	png := []byte("\x89PNG\r\n\x1a\nfake")
	if err := m.SendChart(bg, id, png, "Monthly revenue, 2025"); err != nil {
		t.Fatal(err)
	}
	var got []sent
	for _, s := range ch.all() {
		if s.Kind == "image" {
			got = append(got, s)
		}
	}
	if len(got) != 1 || got[0].Target != to || string(got[0].PNG) != string(png) || got[0].Text != "Monthly revenue, 2025" {
		t.Fatalf("images = %+v", got)
	}
	if err := m.SendChart(bg, "unknown", png, "x"); err != ErrUnknownSession {
		t.Fatalf("unknown session: %v", err)
	}
}

func TestCloseStopsStubbornProcesses(t *testing.T) {
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "D-ana"}
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "stubborn"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: stubborn") })
	m.OnMessage(bg, ch, dm(slackAna, to.Chat, "now hang"))
	eventually(t, "second prompt", func() bool { return countKind(fakeLogs(t, cfg), "prompt") == 2 })
	var pid int
	for _, rs := range fakeLogs(t, cfg) {
		pid = rs[0].PID
	}
	done := make(chan struct{})
	go func() { m.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	if processAlive(pid) {
		t.Fatalf("pi process %d survived Close", pid)
	}
}
