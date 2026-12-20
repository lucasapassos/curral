//go:build agent

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/agent"
	"github.com/lucasapassos/curral/internal/agent/slack"
	"github.com/lucasapassos/curral/internal/agent/telegram"
	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/server"
)

// The built-in chat agent is compiled in only with the agent build tag:
// this file wires it into runServe, and agent_off.go stands in for it in a
// default build, where --agent is refused (agentBuilt) and nothing of
// internal/agent is linked.

// agentAvailable reports, in curral version, that the agent is compiled in.
const agentAvailable = true

// agentFlagNote ends the --agent usage line: nothing to add here.
const agentFlagNote = ""

// agentBuilt accepts any --agent: this build has the agent.
func agentBuilt(string) error { return nil }

// agentConfig is the agent file as runServe holds it.
type agentConfig = agent.Config

// newAgentChannels builds the chat channels an agent file configures. A
// variable so tests can run without reaching Slack or Telegram.
var newAgentChannels = func(cfg *agent.Config, log *slog.Logger) ([]agentapi.Channel, error) {
	var out []agentapi.Channel
	if s := cfg.Slack; s != nil {
		ch, err := slack.New(slack.Config{AppToken: s.AppToken, BotToken: s.BotToken, Log: log})
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	if t := cfg.Telegram; t != nil {
		ch, err := telegram.New(telegram.Config{Token: t.BotToken, Log: log})
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	if len(out) == 0 {
		return nil, errors.New("no chat channel configured: add a slack or a telegram section")
	}
	return out, nil
}

// agentRuntime is the built-in agent of a running server (--agent): the
// session manager, the chat channels feeding it and the loopback listener
// its Pi processes query.
type agentRuntime struct {
	path     string
	log      *slog.Logger
	srv      *server.Server
	backend  agentapi.Backend
	mgr      *agent.Manager
	channels []agentapi.Channel
	lis      net.Listener
	http     *http.Server
	addr     string

	cfg *agent.Config // the configuration in effect; touched only at boot and by the SIGHUP goroutine

	chanCtx    context.Context
	chanCancel context.CancelFunc
	chanWG     sync.WaitGroup
	stopOnce   sync.Once
}

// loadAgentFile reads the agent file. runServe calls it before removing
// the catalog's variables from the environment, since the file may name the
// same ones.
func loadAgentFile(path string) (*agent.Config, error) {
	cfg, err := agent.Load(path)
	if err != nil {
		return nil, fmt.Errorf("--agent: %w", err)
	}
	return cfg, nil
}

// startAgent prepares everything the agent needs from cfg, loaded from path
// by loadAgentFile, wiring the manager into srv. Nothing is served and no
// channel runs until serve: srv's agent fields are set here, before any
// listener (public or internal) can read them from a request handler.
func startAgent(path string, cfg *agent.Config, srv *server.Server, docsDir string, log *slog.Logger) (*agentRuntime, error) {
	if docsDir == "" {
		log.Warn("agent: --docs-dir is not set, so the agent has no semantic documents to read or improve")
	}
	if cfg.DocsWrite && docsDir == "" {
		log.Warn("agent: docs_write is on but --docs-dir is not set; document proposals cannot be applied")
	}
	channels, err := newAgentChannels(cfg, log)
	if err != nil {
		return nil, fmt.Errorf("--agent: %w", err)
	}
	// The manager needs the backend, which needs the listener's address,
	// so the listener is opened first and only served once the manager is
	// in place.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("agent internal listener: %w", err)
	}
	addr := lis.Addr().String()
	backend := srv.AgentBackend("http://" + addr)
	mgr, err := agent.New(cfg, backend, log)
	if err != nil {
		lis.Close()
		return nil, err
	}
	srv.AgentHooks = mgr
	srv.AgentDocsWrite.Store(cfg.DocsWrite)
	rt := &agentRuntime{
		path: path, log: log, srv: srv, backend: backend, mgr: mgr,
		channels: channels, lis: lis, addr: addr, cfg: cfg,
	}
	rt.warnUnknownSubjects(cfg)

	names := make([]string, len(channels))
	for i, ch := range channels {
		names[i] = ch.Name()
	}
	_, noChart := cfg.ChartExtensionPath()
	log.Info("agent enabled", "channels", names, "model", cfg.Model, "max_sessions", cfg.MaxSessions,
		"docs_write", cfg.DocsWrite, "chart_tool", noChart == "", "subjects", len(cfg.Subjects()), "internal_addr", addr)
	return rt, nil
}

// serve starts the internal listener and the channels. A failing listener
// is reported on errc; a channel stopping never is: the database server
// keeps running without it.
func (rt *agentRuntime) serve(errc chan<- error) {
	rt.http = &http.Server{
		Handler:           rt.srv.AgentHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: a query runs as long as --query-timeout lets it.
	}
	go func() {
		if err := rt.http.Serve(rt.lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("agent internal listener: %w", err)
		}
	}()
	rt.chanCtx, rt.chanCancel = context.WithCancel(context.Background())
	for _, ch := range rt.channels {
		rt.chanWG.Add(1)
		go func(ch agentapi.Channel) {
			defer rt.chanWG.Done()
			err := ch.Run(rt.chanCtx, rt.mgr)
			if rt.chanCtx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("returned without an error")
			}
			rt.log.Error("agent: chat channel stopped; the agent is unreachable on it until curral restarts (check its tokens)",
				"channel", ch.Name(), "err", err)
		}(ch)
	}
}

// shutdown stops the agent: first the channels (no new message reaches the
// manager), then the internal listener (in-flight requests of the Pi
// processes finish while the manager is still open, new ones are refused),
// and last the manager, which kills every Pi process and waits for it. All
// waits but the last end with ctx; the manager's own stop is bounded by its
// grace periods.
func (rt *agentRuntime) shutdown(ctx context.Context) {
	rt.stopOnce.Do(func() { rt.stop(ctx) })
}

func (rt *agentRuntime) stop(ctx context.Context) {
	if rt.chanCancel != nil {
		rt.chanCancel()
		done := make(chan struct{})
		go func() { rt.chanWG.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			rt.log.Warn("agent: chat channels did not stop in time")
		}
	}
	if rt.http != nil {
		if err := rt.http.Shutdown(ctx); err != nil {
			rt.http.Close()
		}
	} else {
		rt.lis.Close()
	}
	rt.mgr.Close()
}

// reload re-reads the agent file (SIGHUP). A broken file keeps the current
// configuration, logged and audited like a failed users or policy reload.
// The chat tokens' variables are gone from the environment by now
// (unsetAgentEnv): LoadReload keeps the tokens already held for them.
// docs_write applies to the server and the manager alike, at once.
func (rt *agentRuntime) reload() {
	cfg, err := agent.LoadReload(rt.path, rt.cfg)
	if err != nil {
		rt.log.Error("agent reload failed; keeping the current configuration", "err", err)
		rt.srv.Metrics.Reload("error")
		if rt.srv.Audit != nil {
			rt.srv.Audit.Record(&audit.Event{
				TS: time.Now().UTC(), Event: "config_reload", Decision: "error",
				Error: "agent: " + oneLineErr(err), PolicySHA256: rt.srv.Policy().SHA256, Version: rt.srv.Version,
			})
		}
		return
	}
	if changed := agentRestartFields(rt.cfg, cfg); len(changed) > 0 {
		rt.log.Warn("agent: these settings changed but take effect only after a restart", "settings", changed)
	}
	rt.srv.AgentDocsWrite.Store(cfg.DocsWrite)
	rt.mgr.Reload(cfg)
	rt.cfg = cfg
	rt.warnUnknownSubjects(cfg)
}

func (rt *agentRuntime) warnUnknownSubjects(cfg *agent.Config) {
	for _, s := range unknownSubjects(cfg, rt.backend.Known) {
		rt.log.Warn("agent: mapped subject gets no role from the users file's identities; every request of theirs will be refused", "subject", s)
	}
}

func unknownSubjects(cfg *agent.Config, known func(string) bool) []string {
	var out []string
	for _, s := range cfg.Subjects() {
		if !known(s) {
			out = append(out, s)
		}
	}
	return out
}

// agentRestartFields names the settings of the agent file that a reload
// cannot apply: the channels hold their tokens, the manager its pi binary
// and session directory.
func agentRestartFields(old, cur *agent.Config) []string {
	var out []string
	slackTok := func(c *agent.Config) string {
		if c.Slack == nil {
			return ""
		}
		return c.Slack.AppToken + "\x00" + c.Slack.BotToken
	}
	tgTok := func(c *agent.Config) string {
		if c.Telegram == nil {
			return ""
		}
		return c.Telegram.BotToken
	}
	switch {
	case (old.Slack == nil) != (cur.Slack == nil):
		out = append(out, "slack (channel added or removed)")
	case slackTok(old) != slackTok(cur):
		out = append(out, "slack tokens")
	}
	switch {
	case (old.Telegram == nil) != (cur.Telegram == nil):
		out = append(out, "telegram (channel added or removed)")
	case tgTok(old) != tgTok(cur):
		out = append(out, "telegram token")
	}
	if old.PiBin != cur.PiBin {
		out = append(out, "pi_bin")
	}
	if old.SessionDir != cur.SessionDir {
		out = append(out, "session_dir")
	}
	return out
}

// unsetAgentEnv removes the variables the agent file's chat tokens came
// from, once the channels hold the tokens, for the catalog's reason: nothing
// that reads the environment later (a Pi process, whatever the model makes
// it run) finds them.
func unsetAgentEnv(cfg *agent.Config) {
	for _, name := range cfg.EnvRefs {
		os.Unsetenv(name)
	}
}

// checkAgentWith is checkAgent with srv judging which subjects are known.
func checkAgentWith(cfg *agent.Config, srv *server.Server, docsDir string, w io.Writer) (string, error) {
	return checkAgent(cfg, srv.Known, docsDir, w)
}

// stopAgent shuts rt down in the background (within ctx, or within limit
// when it is not 0); the channel is closed once every Pi process is gone.
// A nil rt is already stopped.
func stopAgent(ctx context.Context, rt *agentRuntime, limit time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if rt == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if limit > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, limit)
			defer cancel()
		}
		rt.shutdown(ctx)
	}()
	return done
}

// checkAgent is curral check's part for --agent, given the file loadAgentFile
// read: pi must be found; subjects without a role, a missing chart
// extension and missing model credentials are warnings, written to w. It
// returns the summary line.
func checkAgent(cfg *agent.Config, known func(string) bool, docsDir string, w io.Writer) (string, error) {
	piPath, err := exec.LookPath(cfg.PiBin)
	if err != nil {
		return "", fmt.Errorf("--agent: pi_bin %q: %w (the agent needs the Pi coding agent; see docs/agent.md)", cfg.PiBin, err)
	}
	for _, s := range unknownSubjects(cfg, known) {
		fmt.Fprintf(w, "agent: warning: subject %q gets no role from the users file's identities\n", s)
	}
	chart := "on"
	if _, reason := cfg.ChartExtensionPath(); reason != "" {
		chart = "off"
		fmt.Fprintf(w, "agent: warning: no chart tool: %s\n", reason)
	}
	if docsDir == "" {
		fmt.Fprintln(w, "agent: warning: --docs-dir is not set, so the agent has no semantic documents to read or improve")
	}
	if warning := cfg.CredentialWarning(); warning != "" {
		fmt.Fprintf(w, "agent: warning: %s\n", warning)
	}
	var channels []string
	if cfg.Slack != nil {
		channels = append(channels, agentapi.ChannelSlack)
	}
	if cfg.Telegram != nil {
		channels = append(channels, agentapi.ChannelTelegram)
	}
	sort.Strings(channels)
	return fmt.Sprintf("agent: channels [%s], model %s, pi %s, %d subject(s), max_sessions %d, docs_write %v, chart tool %s",
		strings.Join(channels, ", "), cfg.Model, piPath, len(cfg.Subjects()), cfg.MaxSessions, cfg.DocsWrite, chart), nil
}

func oneLineErr(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
