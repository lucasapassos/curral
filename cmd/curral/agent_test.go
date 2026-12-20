//go:build agent

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agent"
	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/server"
)

func TestParseFlagsAgent(t *testing.T) {
	base := []string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego"}
	if f, err := parseFlags(base); err != nil || f.agent != "" {
		t.Fatalf("default: %+v %v", f, err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--agent", "agent.yaml"})); err != nil || f.agent != "agent.yaml" {
		t.Fatalf("flag: %+v %v", f, err)
	}
	t.Setenv("CURRAL_AGENT", "env-agent.yaml")
	if f, err := parseFlags(base); err != nil || f.agent != "env-agent.yaml" {
		t.Fatalf("env: %+v %v", f, err)
	}
	if f, err := parseFlags(slices.Concat(base, []string{"--agent", "flag.yaml"})); err != nil || f.agent != "flag.yaml" {
		t.Fatalf("flag over env: %+v %v", f, err)
	}
}

// fakePiDir makes a directory holding an executable "pi" (never run by these
// tests: the manager only looks it up) and returns its path.
func fakePi(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake pi is a shell script")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "pi")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeAgentFile(t *testing.T, piBin, extra string) string {
	t.Helper()
	dir := t.TempDir()
	body := `model: provider/test-model
pi_bin: ` + piBin + `
session_dir: ./sessions
telegram:
  bot_token: "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
  users:
    "1001": ana@example.com
    "1002": nobody@other.org
` + extra
	p := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func knownExample(s string) bool { return strings.HasSuffix(s, "@example.com") }

func TestCheckAgent(t *testing.T) {
	pi := fakePi(t)
	var warn bytes.Buffer
	check := func(path string, docsDir string, w io.Writer) (string, error) {
		cfg, err := loadAgentFile(path)
		if err != nil {
			return "", err
		}
		return checkAgent(cfg, knownExample, docsDir, w)
	}
	summary, err := check(writeAgentFile(t, pi, ""), "", &warn)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"channels [telegram]", "model provider/test-model", "2 subject(s)", "chart tool off", "pi " + pi} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q lacks %q", summary, want)
		}
	}
	w := warn.String()
	for _, want := range []string{`subject "nobody@other.org"`, "no chart tool", "--docs-dir is not set"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings %q lack %q", w, want)
		}
	}
	if strings.Contains(w, "ana@example.com") || strings.Contains(summary+w, "ABCDEFGHIJ") {
		t.Errorf("known subject warned about, or token printed: %q %q", summary, w)
	}

	// Invalid: no model.
	bad := writeAgentFile(t, pi, "")
	b, _ := os.ReadFile(bad)
	os.WriteFile(bad, bytes.Replace(b, []byte("model: provider/test-model\n"), nil, 1), 0o600)
	if _, err := check(bad, "docs", io.Discard); err == nil || !strings.Contains(err.Error(), "model is required") {
		t.Fatalf("invalid file: %v", err)
	}
	// pi missing.
	if _, err := check(writeAgentFile(t, filepath.Join(t.TempDir(), "no-pi"), ""), "docs", io.Discard); err == nil || !strings.Contains(err.Error(), "pi_bin") {
		t.Fatalf("missing pi: %v", err)
	}
}

func TestAgentRestartFields(t *testing.T) {
	old := &agent.Config{PiBin: "pi", SessionDir: "/s", Telegram: &agent.TelegramConfig{BotToken: "1:a"}}
	same := *old
	same.Telegram = &agent.TelegramConfig{BotToken: "1:a", Users: map[string]string{"1": "x"}}
	if got := agentRestartFields(old, &same); len(got) != 0 {
		t.Fatalf("same tokens: %v", got)
	}
	cur := &agent.Config{PiBin: "pi2", SessionDir: "/s", DocsWrite: true,
		Telegram: &agent.TelegramConfig{BotToken: "1:b"}, Slack: &agent.SlackConfig{AppToken: "xapp-1", BotToken: "xoxb-1"}}
	got := strings.Join(agentRestartFields(old, cur), ",")
	// docs_write is applied by the reload: it is no restart setting.
	if got != "slack (channel added or removed),telegram token,pi_bin" {
		t.Fatalf("changed = %s", got)
	}
}

// fakeChannel blocks in Run until its context ends, or fails at once when
// fail is set.
type fakeChannel struct {
	name    string
	fail    error
	running chan struct{}
	stopped chan struct{}
}

func (c *fakeChannel) Name() string { return c.name }
func (c *fakeChannel) Run(ctx context.Context, h agentapi.Handler) error {
	defer close(c.stopped)
	if c.fail != nil {
		return c.fail
	}
	close(c.running)
	<-ctx.Done()
	return ctx.Err()
}
func (c *fakeChannel) Send(context.Context, agentapi.Target, string) (string, error) { return "", nil }
func (c *fakeChannel) Edit(context.Context, agentapi.Target, string, string) error   { return nil }
func (c *fakeChannel) SendImage(context.Context, agentapi.Target, []byte, string) error {
	return nil
}
func (c *fakeChannel) SendProposal(context.Context, agentapi.Target, string, string) error {
	return nil
}
func (c *fakeChannel) Markup() agentapi.Markup { return agentapi.Markup{MaxLen: 4096} }

// syncBuffer is a log sink safe for the goroutines writing to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestAgentRuntimeServeAndShutdown(t *testing.T) {
	pi := fakePi(t)
	good := &fakeChannel{name: "telegram", running: make(chan struct{}), stopped: make(chan struct{})}
	broken := &fakeChannel{name: "slack", fail: errors.New("invalid_auth"), stopped: make(chan struct{})}
	orig := newAgentChannels
	newAgentChannels = func(*agent.Config, *slog.Logger) ([]agentapi.Channel, error) {
		return []agentapi.Channel{good, broken}, nil
	}
	t.Cleanup(func() { newAgentChannels = orig })

	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	hash, err := auth.Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	users := &config.Users{
		Users:      []config.User{{Name: "admin", PasswordHash: hash, Roles: []string{"admin"}}},
		Identities: []config.Identity{{Match: "*@example.com", Roles: []string{"analyst"}}},
	}
	srv := &server.Server{Log: log, Version: "test"}
	srv.SetAuth(auth.New(users, 0))

	path := writeAgentFile(t, pi, "")
	cfg, err := loadAgentFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := startAgent(path, cfg, srv, "", log)
	if err != nil {
		t.Fatal(err)
	}
	if srv.AgentHooks == nil || srv.AgentDocsWrite.Load() {
		t.Fatalf("server not wired: hooks %v docs_write %v", srv.AgentHooks, srv.AgentDocsWrite.Load())
	}
	errc := make(chan error, 1)
	rt.serve(errc)
	<-good.running
	<-broken.stopped

	if !strings.HasPrefix(rt.addr, "127.0.0.1:") {
		t.Fatalf("internal listener not on loopback: %s", rt.addr)
	}
	// A user's password and an unknown agent token are both refused there.
	for _, set := range []func(*http.Request){
		func(r *http.Request) { r.SetBasicAuth("admin", "pw") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+auth.AgentTokenPrefix+"bogus") },
	} {
		req, _ := http.NewRequest(http.MethodPost, "http://"+rt.addr+"/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
		req.Header.Set("Content-Type", "application/json")
		set(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("non-agent credential: status %d", resp.StatusCode)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rt.shutdown(ctx)
	rt.shutdown(ctx) // idempotent
	select {
	case <-good.stopped:
	default:
		t.Fatal("channel still running after shutdown")
	}
	if _, err := http.Get("http://" + rt.addr + "/healthz"); err == nil {
		t.Fatal("internal listener still serving after shutdown")
	}
	select {
	case err := <-errc:
		t.Fatalf("listener reported %v", err)
	default:
	}
	out := logs.String()
	for _, want := range []string{"agent enabled", "chat channel stopped", "channel=slack", "invalid_auth",
		"subject=nobody@other.org", "--docs-dir is not set"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ABCDEFGHIJ") {
		t.Error("token in the log")
	}
	if strings.Count(out, "chat channel stopped") != 1 {
		t.Error("the channel stopped by shutdown was reported as failing")
	}
}

func TestAgentRuntimeReload(t *testing.T) {
	pi := fakePi(t)
	orig := newAgentChannels
	newAgentChannels = func(*agent.Config, *slog.Logger) ([]agentapi.Channel, error) {
		return []agentapi.Channel{&fakeChannel{name: "telegram", running: make(chan struct{}), stopped: make(chan struct{})}}, nil
	}
	t.Cleanup(func() { newAgentChannels = orig })
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	srv := &server.Server{Log: log, Version: "test"}
	srv.SetAuth(auth.New(&config.Users{}, 0))

	// The token comes from the environment, as in production: once the
	// agent has started its variable is removed, and reloads still work.
	const tokVar, tok = "CURRAL_TEST_AGENT_TG_TOKEN", "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	t.Setenv(tokVar, tok)
	path := writeAgentFile(t, pi, "")
	b, _ := os.ReadFile(path)
	b = bytes.Replace(b, []byte(`"`+tok+`"`), []byte(`"${`+tokVar+`}"`), 1)
	os.WriteFile(path, b, 0o600)
	cfg, err := loadAgentFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := startAgent(path, cfg, srv, "docs", log)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.shutdown(context.Background())
	unsetAgentEnv(cfg)
	if _, set := os.LookupEnv(tokVar); set {
		t.Fatal("the token's variable is still in the environment after startup")
	}

	os.WriteFile(path, []byte("model: [broken"), 0o600)
	rt.reload()
	if !strings.Contains(logs.String(), "agent reload failed; keeping the current configuration") || rt.cfg.Model != "provider/test-model" {
		t.Fatalf("broken reload not kept:\n%s", logs.String())
	}

	// docs_write is applied at once, to the server as to the manager, and
	// the token whose variable is gone is kept, not reported as changed.
	os.WriteFile(path, append(append([]byte(nil), b...), "docs_write: true\n"...), 0o600)
	rt.reload()
	if !srv.AgentDocsWrite.Load() || !rt.cfg.DocsWrite || rt.cfg.Telegram.BotToken != tok {
		t.Fatalf("reload: docs_write server %v file %v, token kept %v:\n%s",
			srv.AgentDocsWrite.Load(), rt.cfg.DocsWrite, rt.cfg.Telegram.BotToken == tok, logs.String())
	}
	if strings.Contains(logs.String(), "take effect only after a restart") {
		t.Fatalf("a reload without token changes asked for a restart:\n%s", logs.String())
	}
	os.WriteFile(path, b, 0o600)
	rt.reload()
	if srv.AgentDocsWrite.Load() {
		t.Fatal("docs_write turned off by the reload is still on in the server")
	}

	os.WriteFile(path, bytes.Replace(b, []byte(`"${`+tokVar+`}"`), []byte(`"123456:ZYXWVUTSRQPONMLKJIHGFEDCBA"`), 1), 0o600)
	rt.reload()
	if !strings.Contains(logs.String(), "take effect only after a restart") || !strings.Contains(logs.String(), "telegram token") {
		t.Fatalf("token change not reported:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "ABCDEFGHIJ") || strings.Contains(logs.String(), "ZYXWVUTSRQ") {
		t.Fatal("token in the log")
	}
}

func TestCheckModeAgent(t *testing.T) {
	pi := fakePi(t)
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	hash, err := auth.Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{
		"--catalog", write("catalog.yaml", "databases:\n  - name: db\n    path: "+filepath.Join(dir, "db.duckdb")+"\n"),
		"--users", write("users.yaml", "users:\n  - name: admin\n    password_hash: \""+hash+"\"\n    roles: [admin]\nidentities:\n  - match: \"*@example.com\"\n    roles: [analyst]\n"),
		"--policy", write("policy.rego", "package curral\n\nimport rego.v1\n\ndefault allow := false\n"),
		"--log-level", "error",
	}
	if err := runServe(slices.Concat(args, []string{"--agent", writeAgentFile(t, pi, "")}), true); err != nil {
		t.Fatalf("valid agent file: %v", err)
	}
	bad := writeAgentFile(t, pi, "bogus_key: 1\n")
	if err := runServe(slices.Concat(args, []string{"--agent", bad}), true); err == nil || !strings.Contains(err.Error(), "bogus_key") {
		t.Fatalf("invalid agent file: %v", err)
	}

	// The catalog and the agent file reference the same variable: the
	// catalog's are removed from the environment once the engine has them,
	// and the agent file is read before that.
	const shared = "CURRAL_TEST_SHARED_VAR"
	t.Setenv(shared, "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	sharedArgs := slices.Clone(args)
	sharedArgs[1] = write("catalog-shared.yaml", "databases:\n  - name: db\n    path: "+filepath.Join(dir, "db.duckdb")+
		"\ninit_sql:\n  - \"SELECT length('${"+shared+"}') AS n\"\n")
	agentFile := writeAgentFile(t, pi, "")
	ab, _ := os.ReadFile(agentFile)
	os.WriteFile(agentFile, bytes.Replace(ab, []byte(`"123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"`), []byte(`"${`+shared+`}"`), 1), 0o600)
	if err := runServe(slices.Concat(sharedArgs, []string{"--agent", agentFile}), true); err != nil {
		t.Fatalf("agent file sharing a variable with the catalog: %v", err)
	}
	if _, set := os.LookupEnv(shared); set {
		t.Fatal("the catalog's variable is still set after the engine opened")
	}
}
