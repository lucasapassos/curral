//go:build agent

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeAgentFile(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validAgentFile = `
model: anthropic/claude-sonnet-4-5
session_dir: ./sessions
slack:
  app_token: ${TEST_SLACK_APP}
  bot_token: xoxb-123-456-abc
  users:
    U0ANA0001: ana@example.com
telegram:
  bot_token: "${TEST_TG_TOKEN:-123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ}"
  users:
    "987654321": bruno@example.com
`

func TestLoadValid(t *testing.T) {
	t.Setenv("TEST_SLACK_APP", "xapp-1-A0-123-abc")
	p := writeAgentFile(t, validAgentFile)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Slack.AppToken != "xapp-1-A0-123-abc" || c.Telegram.BotToken != "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
		t.Fatalf("tokens not expanded: %q %q", c.Slack.AppToken, c.Telegram.BotToken)
	}
	if c.PiBin != "pi" || c.IdleTimeout != 30*time.Minute || c.TurnTimeout != 10*time.Minute || c.MaxSessions != 8 ||
		c.MaxSessionsPerUser != 3 || c.DocsWrite {
		t.Fatalf("defaults = %+v", c)
	}
	if c.SessionDir != filepath.Join(filepath.Dir(p), "sessions") {
		t.Fatalf("session_dir not resolved against the file: %s", c.SessionDir)
	}
	if strings.Join(c.EnvRefs, ",") != "TEST_SLACK_APP,TEST_TG_TOKEN" {
		t.Fatalf("env refs = %v", c.EnvRefs)
	}
	if c.Subject("slack", "U0ANA0001") != "ana@example.com" || c.Subject("telegram", "987654321") != "bruno@example.com" ||
		c.Subject("slack", "U0NOBODY0") != "" || c.Subject("telegram", "U0ANA0001") != "" {
		t.Fatal("Subject mapping wrong")
	}
	if strings.Join(c.Subjects(), ",") != "ana@example.com,bruno@example.com" {
		t.Fatalf("subjects = %v", c.Subjects())
	}
	if _, reason := c.ChartExtensionPath(); reason == "" {
		t.Fatal("no chart extension configured: want a reason")
	}
}

func TestLoadPerUserSessionLimit(t *testing.T) {
	t.Setenv("TEST_SLACK_APP", "xapp-1-A0-123-abc")
	initial, err := Load(writeAgentFile(t, validAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		setting string
		want    int
	}{
		{"0", 0},
		{"1", 1},
		{"12", 12},
		{"-1", -1},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			cfg, err := LoadReload(writeAgentFile(t, validAgentFile+"\nmax_sessions_per_user: "+tc.setting+"\n"), initial)
			if tc.want < 0 {
				if err == nil || !strings.Contains(err.Error(), "max_sessions_per_user") {
					t.Fatalf("expected validation error, got %v", err)
				}
			} else if err != nil || cfg.MaxSessionsPerUser != tc.want {
				t.Fatalf("wanted limit %d, got %+v, %v", tc.want, cfg, err)
			}
		})
	}
}

func TestLoadOptionalFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("  The analytics schema is ours.\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "chart.ts"), []byte("export default 1"), 0o600)
	p := filepath.Join(dir, "agent.yaml")
	os.WriteFile(p, []byte(`
model: openai/gpt-5
provider: openai
session_dir: /var/lib/curral/agent
idle_timeout: 5m
turn_timeout: 2m
max_sessions: 3
docs_write: true
prompt_file: prompt.md
chart_extension: chart.ts
env: [HTTPS_PROXY]
telegram:
  bot_token: "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
  users: {"42": carla@example.com}
`), 0o600)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Prompt != "The analytics schema is ours." || c.IdleTimeout != 5*time.Minute || c.MaxSessions != 3 || !c.DocsWrite {
		t.Fatalf("config = %+v", c)
	}
	if path, reason := c.ChartExtensionPath(); path != filepath.Join(dir, "chart.ts") || reason != "" {
		t.Fatalf("chart extension = %q %q", path, reason)
	}
}

func TestLoadInvalid(t *testing.T) {
	base := func(extra string) string {
		return "model: m\nsession_dir: /tmp/s\n" + extra
	}
	tg := "telegram:\n  bot_token: \"123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ\"\n  users: {\"42\": a@example.com}\n"
	cases := map[string]struct{ body, want string }{
		"empty":            {"", "empty file"},
		"unknown key":      {base(tg + "modle: x\n"), "modle"},
		"no model":         {"session_dir: /tmp/s\n" + tg, "model is required"},
		"no session dir":   {"model: m\n" + tg, "session_dir is required"},
		"no channel":       {base(""), "no channel configured"},
		"missing env":      {base("slack:\n  app_token: ${TEST_UNSET_VAR_X}\n  bot_token: xoxb-1\n  users: {U0ANA0001: a}\n"), "TEST_UNSET_VAR_X"},
		"slack app token":  {base("slack:\n  app_token: xoxb-1\n  bot_token: xoxb-1\n  users: {U0ANA0001: a}\n"), "xapp-"},
		"slack bot token":  {base("slack:\n  app_token: xapp-1\n  bot_token: xoxp-1\n  users: {U0ANA0001: a}\n"), "xoxb-"},
		"slack no users":   {base("slack:\n  app_token: xapp-1\n  bot_token: xoxb-1\n"), "users is empty"},
		"slack bad user":   {base("slack:\n  app_token: xapp-1\n  bot_token: xoxb-1\n  users: {ana: a}\n"), "not a Slack user id"},
		"empty subject":    {base("slack:\n  app_token: xapp-1\n  bot_token: xoxb-1\n  users: {U0ANA0001: \"\"}\n"), "needs a subject"},
		"tg bad token":     {base("telegram:\n  bot_token: nope\n  users: {\"42\": a}\n"), "does not look like a bot token"},
		"tg bad user":      {base("telegram:\n  bot_token: \"123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ\"\n  users: {\"@ana\": a}\n"), "numeric Telegram user id"},
		"idle too short":   {base(tg + "idle_timeout: 1s\n"), "idle_timeout"},
		"bad duration":     {base(tg + "idle_timeout: soon\n"), "soon"},
		"turn too short":   {base(tg + "turn_timeout: 1s\n"), "turn_timeout"},
		"max sessions":     {base(tg + "max_sessions: -1\n"), "max_sessions"},
		"bad env":          {base(tg + "env: [\"A-B\"]\n"), "invalid variable name"},
		"reserved env":     {base(tg + "env: [CURRAL_TOKEN]\n"), "set by curral"},
		"missing prompt":   {base(tg + "prompt_file: /nonexistent/prompt.md\n"), "prompt_file"},
		"model with space": {"model: a b\nsession_dir: /tmp/s\n" + tg, "spaces"},
		"token in env": {base("telegram:\n  bot_token: \"${TEST_TG_TOKEN:-123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ}\"\n  users: {\"42\": a}\nenv: [TEST_TG_TOKEN]\n"),
			"holds a chat token"},
		"negative retention": {base(tg + "session_retention: -1h\n"), "negative"},
		"short retention":    {base(tg + "session_retention: 10s\n"), "session_retention"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeAgentFile(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestNewChecksPi(t *testing.T) {
	cfg := testConfig(t)
	cfg.PiBin = filepath.Join(t.TempDir(), "no-such-pi")
	if _, err := New(cfg, newFakeBackend(), nil); err == nil || !strings.Contains(err.Error(), "pi_bin") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRetention(t *testing.T) {
	t.Setenv("TEST_SLACK_APP", "xapp-1-A0-123-abc")
	c, err := Load(writeAgentFile(t, validAgentFile+"session_retention: 720h\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.SessionRetention != 720*time.Hour {
		t.Fatalf("session_retention = %s", c.SessionRetention)
	}
	if c, err = Load(writeAgentFile(t, validAgentFile)); err != nil || c.SessionRetention != 0 {
		t.Fatalf("default retention = %v %v (0 keeps forever)", c, err)
	}
}

// After startup the tokens' variables are removed from the environment; a
// reload keeps the tokens already held for them, and still sees a token
// changed to a literal or to another variable.
func TestLoadReloadKeepsHeldTokens(t *testing.T) {
	t.Setenv("TEST_SLACK_APP", "xapp-1-A0-123-abc")
	t.Setenv("TEST_TG_TOKEN", "123456:HELDHELDHELDHELDHELDHELD")
	p := writeAgentFile(t, validAgentFile)
	prev, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	os.Unsetenv("TEST_SLACK_APP")
	os.Unsetenv("TEST_TG_TOKEN")
	if _, err := Load(p); err == nil {
		t.Fatal("plain Load should miss the variable")
	}
	c, err := LoadReload(p, prev)
	if err != nil {
		t.Fatal(err)
	}
	// TEST_TG_TOKEN has a default, which must not replace the held token.
	if c.Slack.AppToken != prev.Slack.AppToken || c.Telegram.BotToken != "123456:HELDHELDHELDHELDHELDHELD" {
		t.Fatalf("tokens not kept: %q %q", c.Slack.AppToken, c.Telegram.BotToken)
	}
	if strings.Join(c.EnvRefs, ",") != "TEST_SLACK_APP,TEST_TG_TOKEN" {
		t.Fatalf("env refs = %v", c.EnvRefs)
	}
	// A variable the previous file did not use is required as usual.
	os.WriteFile(p, []byte(strings.Replace(validAgentFile, "${TEST_SLACK_APP}", "${TEST_OTHER_UNSET_VAR}", 1)), 0o600)
	if _, err := LoadReload(p, prev); err == nil || !strings.Contains(err.Error(), "TEST_OTHER_UNSET_VAR") {
		t.Fatalf("new variable: %v", err)
	}
	// A literal token is read as written.
	os.WriteFile(p, []byte(strings.Replace(validAgentFile, "${TEST_SLACK_APP}", "xapp-literal-new", 1)), 0o600)
	if c, err := LoadReload(p, prev); err != nil || c.Slack.AppToken != "xapp-literal-new" {
		t.Fatalf("literal token: %v %v", c, err)
	}
}
