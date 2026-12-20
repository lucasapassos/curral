//go:build agent

package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// This file drives one Pi process in RPC mode (pi --mode rpc): JSON records,
// one per line, commands on stdin and responses and session events on
// stdout. What it relies on was checked against pi 1.10.0:
//
//   - commands: {"type":"prompt","message":...}, {"type":"follow_up",...},
//     {"type":"abort"}, each answered by {"type":"response","command":...,
//     "success":bool,"error":...}. A prompt sent while a run is active is
//     refused unless it names a streamingBehavior, hence follow_up. A
//     prompt's response carries data.disposition: "started" (a run began,
//     and ends with agent_settled), "queued", or "handled" (an extension
//     command such as /mcp, or an input handler, consumed it: no run, no
//     agent_settled). A message starting with "/" is such a command; a
//     follow_up starting with one is refused.
//   - events: message_update with assistantMessageEvent.text_delta,
//     tool_execution_start / tool_execution_end ({toolName, isError}),
//     message_end (the authoritative message: role, content, stopReason
//     "stop" | "toolUse" | "length" | "error" | "aborted", errorMessage),
//     and agent_settled ({aborted}), after which Pi does nothing more on its
//     own: retries, compaction and queued follow-ups all happen before it.
//   - extension_ui_request: dialog methods (select, confirm, input, editor)
//     block until answered, so they are cancelled at once; there is nobody
//     to ask.
//   - MCP servers come from <agent-dir>/mcp.json; header values expand
//     ${VAR} from Pi's environment, so the token is never written to disk.
//     Tools are named mcp__<server>__<tool>; "exposure": "direct" declares
//     them to the model as ordinary tools (the default, codemode, hides them
//     behind a JavaScript tool).
//   - --session-id <id> opens the session with that id for the current
//     directory or creates it, looking only in --session-dir when it is
//     given; the session records the working directory it was made in.
//   - The system prompt Pi sends ends with a <cwd> block holding the
//     process's working directory, even with --system-prompt; no option
//     leaves it out.
//
// A conversation therefore keeps its id and its --session-dir (its own
// directory under session_dir) to be resumed by a later process, while
// every process runs in the same neutral working directory, "/" (neutralCwd):
// the model provider is sent "/" rather than a path on the server, and the
// session is still found, its recorded directory being the same "/" each
// time. Nothing reads the working directory otherwise: no file or shell
// tools, no context files, skills, templates or project settings are
// loaded, and every path curral passes is absolute.

// neutralCwd is the working directory of every Pi process.
const neutralCwd = "/"

// mcpServerName is the name of the curral server in mcp.json, and so the
// prefix of its tools as the model sees them (mcp__curral__curral_query).
const mcpServerName = "curral"

// processEnv are not secrets but change how the process behaves: time zone
// and locale for dates in answers, proxies and private CAs to reach the
// model provider. Provider credentials are passed for the configured
// provider alone (Config.ProviderEnv); anything else only if env lists it.
var processEnv = []string{
	"TZ", "LANG", "LC_ALL",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
}

// proxyEnv are the variables that send a process's requests through a
// proxy. When any reaches a Pi process, so does a NO_PROXY naming the
// loopback addresses (noProxyLoopback): the agent token and the query
// results travel to 127.0.0.1 and must never go through a proxy.
var proxyEnv = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"}

var noProxyLoopback = []string{"127.0.0.1", "localhost", "::1"}

// Bounds on Pi's stdio. A record is one line of stdout; a longer one means
// a runaway process (or model), which is stopped rather than buffered. A
// command written to stdin that Pi does not take within stdinTimeout (it
// stopped reading) fails, so no goroutine waits on it for ever. Variables
// so tests can shorten them.
var (
	maxRecordBytes = 8 << 20
	stdinTimeout   = 10 * time.Second
)

// procSpec is everything needed to start one Pi process.
type procSpec struct {
	Bin          string
	Model        string
	Provider     string
	SystemPrompt string
	Extension    string // chart extension entry file, or ""
	WorkDir      string // the conversation's directory: --session-dir (never the cwd, see neutralCwd)
	SessionID    string // Pi's session id, stable per conversation
	RunDir       string // private, removed at stop: agent dir, HOME, TMPDIR
	MCPURL       string
	BaseURL      string // CURRAL_AGENT_URL
	Token        string
	ProviderEnv  []string // the configured provider's variables (Config.ProviderEnv)
	ExtraEnv     []string // names passed through from the environment
	// Withhold names variables never passed, whatever the lists above say,
	// and Secrets values no passed variable may hold: the chat tokens and
	// the variables they came from (Config.EnvRefs).
	Withhold []string
	Secrets  []string
}

// absolute makes every path of spec absolute: the process runs in
// neutralCwd, where a relative one would point elsewhere. A bare command
// name (looked up in PATH) is left alone.
func (spec *procSpec) absolute() error {
	for _, p := range []*string{&spec.WorkDir, &spec.RunDir, &spec.Extension} {
		if *p == "" || filepath.IsAbs(*p) {
			continue
		}
		a, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = a
	}
	if strings.ContainsRune(spec.Bin, '/') && !filepath.IsAbs(spec.Bin) {
		a, err := filepath.Abs(spec.Bin)
		if err != nil {
			return err
		}
		spec.Bin = a
	}
	return nil
}

// rpcEvent is one stdout record; only the fields the manager uses.
type rpcEvent struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Command string          `json:"command,omitempty"`
	Success *bool           `json:"success,omitempty"`
	Error   string          `json:"error,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`

	// extension_ui_request
	Method     string `json:"method,omitempty"`
	NotifyType string `json:"notifyType,omitempty"`

	// message_start / message_end; extension_ui_request notify carries a
	// string here instead, kept in Raw.
	Message json.RawMessage `json:"message,omitempty"`

	AssistantMessageEvent *struct {
		Type  string `json:"type"`
		Delta string `json:"delta,omitempty"`
	} `json:"assistantMessageEvent,omitempty"`

	// tool_execution_*
	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`
	IsError    bool   `json:"isError,omitempty"`

	// agent_settled
	Aborted bool `json:"aborted,omitempty"`

	// auto_retry_end
	FinalError string `json:"finalError,omitempty"`
}

// piMessage is an AgentMessage, reduced.
type piMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
}

// disposition is data.disposition of a response, "" when it has none.
func (e *rpcEvent) disposition() string {
	if len(e.Data) == 0 || e.Data[0] != '{' {
		return ""
	}
	var d struct {
		Disposition string `json:"disposition"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.Disposition
}

// message decodes Message as an AgentMessage; ok is false for other shapes.
func (e *rpcEvent) message() (m piMessage, ok bool) {
	if len(e.Message) == 0 || e.Message[0] != '{' {
		return m, false
	}
	return m, json.Unmarshal(e.Message, &m) == nil
}

// text joins the text blocks of a message (content is a string or blocks).
func (m piMessage) text() string {
	if len(m.Content) == 0 {
		return ""
	}
	if m.Content[0] == '"' {
		var s string
		_ = json.Unmarshal(m.Content, &s)
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(m.Content, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// piProcess is one running pi --mode rpc.
type piProcess struct {
	cmd    *exec.Cmd
	runDir string
	log    *slog.Logger
	token  string // the session's agent token, redacted from what is logged
	// creds are the values of the credential variables the process was
	// given, redacted from what it writes (see redact).
	creds []string

	// stdin is the write end of Pi's stdin, a pipe with write deadlines
	// (see send). wmu orders whole records; Close needs no lock (closing
	// an os.File wakes a write blocked on it).
	wmu   sync.Mutex
	stdin *os.File

	events chan rpcEvent // closed when stdout ends
	done   chan struct{} // closed once the process has exited
	err    error         // exit status, valid after done
	stderr *tailBuffer   // the end of stderr, for the log
	stop   sync.Once
	// overflow is set when stdout carried a record over maxRecordBytes and
	// the process was killed for it; read before done is closed.
	overflow atomic.Bool
}

// startPi writes the private run directory and starts the process.
func startPi(spec procSpec, log *slog.Logger) (*piProcess, error) {
	if err := spec.absolute(); err != nil {
		return nil, err
	}
	agentDir := filepath.Join(spec.RunDir, "agent")
	home := filepath.Join(spec.RunDir, "home")
	tmp := filepath.Join(spec.RunDir, "tmp")
	for _, d := range []string{spec.RunDir, agentDir, home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(spec.WorkDir, 0o700); err != nil {
		return nil, err
	}
	if err := writeMCPConfig(agentDir, spec.MCPURL); err != nil {
		return nil, err
	}
	promptFile := filepath.Join(spec.RunDir, "system-prompt.md")
	if err := os.WriteFile(promptFile, []byte(spec.SystemPrompt), 0o600); err != nil {
		return nil, err
	}

	args := []string{
		"--mode", "rpc",
		"--agent-dir", agentDir,
		"--session-dir", spec.WorkDir,
		"--session-id", spec.SessionID,
		"--model", spec.Model,
	}
	if spec.Provider != "" {
		args = append(args, "--provider", spec.Provider)
	}
	// Nothing but the curral MCP tools and the chart tool: no shell or file
	// tools, no extensions, skills, templates or context files discovered
	// from the disk, no project-local configuration, no startup downloads.
	args = append(args,
		"--no-builtin-tools",
		"--no-extensions", "-e", "builtin:mcp",
	)
	if spec.Extension != "" {
		args = append(args, "-e", spec.Extension)
	}
	args = append(args,
		"--no-skills", "--no-prompt-templates", "--no-context-files", "--no-themes",
		"--no-approve", "--offline",
		"--system-prompt", promptFile,
	)

	cmd := exec.Command(spec.Bin, args...)
	cmd.Dir = neutralCwd
	env := childEnv(spec, home, tmp)
	cmd.Env = env
	setProcessGroup(cmd)
	// Stdin is a pipe of our own rather than cmd.StdinPipe, whose wrapper
	// hides the *os.File: its write end takes deadlines, so a Pi that stops
	// reading cannot block a write for ever.
	stdinR, stdin, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdin = stdinR
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdinR.Close()
		stdin.Close()
		return nil, err
	}
	p := &piProcess{
		cmd:    cmd,
		runDir: spec.RunDir,
		log:    log,
		token:  spec.Token,
		creds:  credentialValues(env),
		stdin:  stdin,
		events: make(chan rpcEvent, 64),
		done:   make(chan struct{}),
		stderr: &tailBuffer{max: 4096},
	}
	cmd.Stderr = p.stderr
	err = cmd.Start()
	stdinR.Close() // the child holds its own copy
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("start %s: %w", spec.Bin, err)
	}
	go p.read(stdout)
	return p, nil
}

// writeMCPConfig points Pi at curral's loopback listener. The bearer token
// stays in the environment (CURRAL_AGENT_TOKEN): Pi expands it into the
// header, so the file holds no secret; it is private all the same.
func writeMCPConfig(agentDir, url string) error {
	cfg := map[string]any{
		"autoEnableCodemode": false,
		"mcpServers": map[string]any{
			mcpServerName: map[string]any{
				"url":         url,
				"headers":     map[string]string{"Authorization": "Bearer ${CURRAL_AGENT_TOKEN}"},
				"exposure":    "direct",
				"description": "curral: SQL over the organization's data, with its semantic documents",
				"timeout":     300,
			},
		},
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(agentDir, "mcp.json"), b, 0o600)
}

// childEnv is a Pi process's whole environment: what curral sets, the
// configured provider's variables, processEnv and the operator's extra
// names, as far as they are set and hold no chat token. When a proxy
// variable is passed, NO_PROXY and no_proxy are set to the value passed (or
// nothing) plus the loopback addresses.
func childEnv(spec procSpec, home, tmp string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"PI_OFFLINE=1",
		"PI_SKIP_VERSION_CHECK=1",
		"CURRAL_AGENT_URL=" + spec.BaseURL,
		"CURRAL_AGENT_TOKEN=" + spec.Token,
	}
	pass := append(append(append([]string{}, spec.ProviderEnv...), processEnv...), spec.ExtraEnv...)
	seen := map[string]bool{}
	for _, name := range spec.Withhold {
		seen[name] = true
	}
	passed := map[string]string{}
	for _, name := range pass {
		if seen[name] {
			continue
		}
		seen[name] = true
		if v, ok := os.LookupEnv(name); ok && !holdsSecret(v, spec.Secrets) {
			passed[name] = v
			env = append(env, name+"="+v)
		}
	}
	proxied := false
	for _, name := range proxyEnv {
		if passed[name] != "" {
			proxied = true
		}
	}
	if !proxied {
		return env
	}
	var hosts []string
	for _, v := range []string{passed["NO_PROXY"], passed["no_proxy"]} {
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" && !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	for _, h := range noProxyLoopback {
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, "NO_PROXY=") && !strings.HasPrefix(kv, "no_proxy=") {
			out = append(out, kv)
		}
	}
	np := strings.Join(hosts, ",")
	return append(out, "NO_PROXY="+np, "no_proxy="+np)
}

// holdsSecret reports whether v contains any of secrets. The chat tokens
// never reach a Pi process: it runs what the model decides, and a token in
// its environment would let a prompt-injected model act as the bot. Config
// validation refuses their variables in env and curral removes them from
// its own environment after startup; this catches a token that reached a
// passed variable any other way.
func holdsSecret(v string, secrets []string) bool {
	for _, s := range secrets {
		if s != "" && strings.Contains(v, s) {
			return true
		}
	}
	return false
}

// read parses stdout records until it ends, then reaps the process.
// Records are split on LF only (a JSON string may hold U+2028). A record
// longer than maxRecordBytes is never buffered whole: the process group is
// killed, overflow set, and reading stops. Of each event only what the
// manager uses is kept: the message of a message_end, the data of a
// response, so the events queued for the session hold little.
func (p *piProcess) read(stdout io.Reader) {
	r := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := readRecord(r, maxRecordBytes)
		if errors.Is(err, errRecordTooLong) {
			p.overflow.Store(true)
			p.log.Error("agent: pi wrote an output record over the size limit; killing it", "limit_bytes", maxRecordBytes)
			signalGroup(p.cmd, true)
			// Drain what is left (unread), so the process is not left
			// blocked on a full pipe while it dies.
			_, _ = io.Copy(io.Discard, stdout)
			break
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 {
			var ev rpcEvent
			if jerr := json.Unmarshal(line, &ev); jerr != nil {
				p.log.Debug("agent: unparsable pi record", "err", p.redact(jerr.Error()))
			} else if ev.Type == "extension_ui_request" {
				p.answerUI(ev, line)
			} else {
				if ev.Type != "message_end" {
					ev.Message = nil
				}
				if ev.Type != "response" {
					ev.Data = nil
				}
				p.events <- ev
			}
		}
		if err != nil {
			break
		}
	}
	close(p.events)
	p.err = p.cmd.Wait()
	close(p.done)
}

// errRecordTooLong is a stdout record over the limit.
var errRecordTooLong = errors.New("pi output record too long")

// readRecord reads one line of at most max bytes (newline included);
// longer, it returns errRecordTooLong having read past only max bytes of
// it. At the end of the stream it returns what is left with io.EOF.
func readRecord(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > max {
			return nil, errRecordTooLong
		}
		line = append(line, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

// answerUI cancels dialogs (nobody can answer them) and logs notifications.
func (p *piProcess) answerUI(ev rpcEvent, raw []byte) {
	switch ev.Method {
	case "select", "confirm", "input", "editor":
		_ = p.send(map[string]any{"type": "extension_ui_response", "id": ev.ID, "cancelled": true})
	case "notify":
		var n struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &n)
		level := slog.LevelInfo
		if ev.NotifyType == "warning" || ev.NotifyType == "error" {
			level = slog.LevelWarn
		}
		p.log.Log(context.Background(), level, "agent: pi notice", "message", truncate(p.redact(n.Message), 500))
	}
}

// send writes one command record. A record Pi does not take within
// stdinTimeout fails (Pi stopped reading), as does any write once
// closeStdin was called, a write already blocked included.
func (p *piProcess) send(cmd any) error {
	b, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if err := p.stdin.SetWriteDeadline(time.Now().Add(stdinTimeout)); err != nil {
		return err
	}
	_, err = p.stdin.Write(b)
	return err
}

// closeStdin closes Pi's stdin, which Pi takes as the request to exit, and
// makes every pending and later send fail at once. Safe from any goroutine
// and more than once.
func (p *piProcess) closeStdin() { _ = p.stdin.Close() }

// flooded reports whether the process was killed for an output record over
// maxRecordBytes. Valid once events is closed.
func (p *piProcess) flooded() bool { return p.overflow.Load() }

// exited reports whether the process is gone.
func (p *piProcess) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// shutdown stops the process and its children and removes the run
// directory: stdin closed (Pi's orderly exit), then SIGTERM and SIGKILL to
// the whole process group. It returns once the process is reaped. Safe to
// call more than once and from any goroutine.
func (p *piProcess) shutdown(grace time.Duration) {
	p.stop.Do(func() {
		// Without wmu: a send blocked on a Pi that stopped reading must not
		// hold up its own shutdown; the close wakes it.
		p.closeStdin()
		if !p.waitDone(grace) {
			signalGroup(p.cmd, false)
			if !p.waitDone(grace) {
				signalGroup(p.cmd, true)
				p.waitDone(10 * time.Second)
			}
		}
		// The leader may exit on its own while a child it started holds on;
		// the group is killed regardless.
		signalGroup(p.cmd, true)
		// Drain what is left so read() can finish.
		go func() {
			for range p.events {
			}
		}()
		<-p.done
		if err := os.RemoveAll(p.runDir); err != nil {
			p.log.Warn("agent: removing run directory", "dir", p.runDir, "err", err)
		}
	})
}

func (p *piProcess) waitDone(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return true
		case <-t.C:
			return false
		case _, ok := <-p.events:
			// Keep stdout flowing while waiting, or Pi can stall on a full pipe.
			if !ok {
				select {
				case <-p.done:
					return true
				case <-t.C:
					return false
				}
			}
		}
	}
}

// exitDetail describes how the process ended, for the log.
func (p *piProcess) exitDetail() string {
	var msg string
	if p.err != nil {
		msg = p.err.Error()
	} else {
		msg = "exit status 0"
	}
	if tail := strings.TrimSpace(p.stderr.String()); tail != "" {
		msg += ": " + truncate(tail, 1000)
	}
	return p.redact(msg)
}

// redactedToken replaces the agent token in text logged from the child.
const redactedToken = "[agent token]"

// redact removes credentials from text the process wrote (stderr, notices,
// a model's error message) before it reaches the log: Pi or an extension
// may print its environment or a failed request's headers, and a provider
// quotes part of a rejected key in its error ("Incorrect API key provided:
// sk-proj-****abcd"). The session's agent token goes first, as a whole and
// by its random part alone, in case the prefix was cut off or the text was
// re-encoded around it: it is good on the loopback listener until the
// session ends. Then the credential values the process was given and
// whatever looks like a key or a token (redactCredentials).
func (p *piProcess) redact(text string) string {
	if p == nil {
		return redactCredentials(text, nil)
	}
	if p.token != "" {
		text = strings.ReplaceAll(text, p.token, redactedToken)
		if _, secret, ok := strings.Cut(p.token, "."); ok && len(secret) >= 16 {
			text = strings.ReplaceAll(text, secret, redactedToken)
		}
	}
	return redactCredentials(text, p.creds)
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// errProcessExited reports a Pi process gone in the middle of a turn.
var errProcessExited = errors.New("agent process exited")

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
