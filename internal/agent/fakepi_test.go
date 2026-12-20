//go:build agent

package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake pi: started with "--mode rpc" (as the
// manager starts pi) it speaks the RPC records documented in pirpc.go
// instead of running tests. What it does is chosen by words in the prompt:
//
//	tool        a curral_query tool call (with a narrated plan) before the answer
//	slow        takes 600ms, so follow-ups arrive during the run
//	hang        never answers; settles (aborted) on abort
//	ignoreabort never answers, not even to abort
//	crash       exits in the middle of the run
//	modelerror  the assistant message ends with stopReason "error"
//	badkey      the same, with OpenAI's answer to a wrong key, which quotes
//	            the end of OPENAI_API_KEY (and, for the test, a longer piece)
//	history?    answers how many earlier prompts the session file holds
//	stubborn    from now on ignores stdin EOF and SIGTERM
//	hostile     with tool, the narrated plan repeats the prompt
//	leak        writes its agent token to stderr and in a notice, then exits
//	flood       writes a 3 MiB stdout record
//	bigans      answers with 200 KiB of text
//	handled     answers the prompt with disposition "handled" and no run
//	deaf        starts a run that never ends and stops reading stdin
//
// As the real Pi does, a prompt starting with "/" is taken for an extension
// command: answered "handled", with no run and no agent_settled; a
// follow-up starting with "/" is refused. The line the manager puts before
// the person's words (personLead) is dropped before the words above are
// looked for, as a model would read past it.
//
// Anything else is answered with "echo: <prompt>". Each start, prompt and
// follow-up is logged as a JSON line to fakepi.log in its --session-dir (the
// conversation's directory; the working directory is "/", see neutralCwd).

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "--mode" && os.Args[2] == "rpc" {
		fakePi(os.Args[3:])
		os.Exit(0)
	}
	statusInterval = 50 * time.Millisecond
	statusDelay = 100 * time.Millisecond
	abortGrace = 500 * time.Millisecond
	stopGrace = 300 * time.Millisecond
	maxRecordBytes = 1 << 20
	os.Exit(m.Run())
}

type fakeLog struct {
	Kind     string            `json:"kind"`
	PID      int               `json:"pid,omitempty"`
	At       int64             `json:"at,omitempty"` // UnixNano, of a start
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	MCPMode  string            `json:"mcp_mode,omitempty"`
	MCPJSON  string            `json:"mcp_json,omitempty"`
	RunDir   string            `json:"run_dir,omitempty"`
	Cwd      string            `json:"cwd,omitempty"`
	Prompt   string            `json:"prompt,omitempty"`
	SysPromp string            `json:"system_prompt,omitempty"`
}

func fakePi(args []string) {
	flags := map[string]string{}
	var exts []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			if args[i] == "-e" {
				exts = append(exts, args[i+1])
			}
			flags[args[i]] = args[i+1]
			i++
		}
	}
	_ = exts
	cwd, _ := os.Getwd()
	lf, _ := os.OpenFile(filepath.Join(flags["--session-dir"], "fakepi.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	var lmu sync.Mutex
	logRec := func(r fakeLog) {
		lmu.Lock()
		defer lmu.Unlock()
		b, _ := json.Marshal(r)
		_, _ = lf.Write(append(b, '\n'))
	}
	agentDir := flags["--agent-dir"]
	start := fakeLog{Kind: "start", PID: os.Getpid(), At: time.Now().UnixNano(), Args: args, Env: map[string]string{}, RunDir: filepath.Dir(agentDir), Cwd: cwd}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		start.Env[k] = v
	}
	if st, err := os.Stat(filepath.Join(agentDir, "mcp.json")); err == nil {
		start.MCPMode = fmt.Sprintf("%o", st.Mode().Perm())
		b, _ := os.ReadFile(filepath.Join(agentDir, "mcp.json"))
		start.MCPJSON = string(b)
	}
	if b, err := os.ReadFile(flags["--system-prompt"]); err == nil {
		start.SysPromp = string(b)
	}
	logRec(start)

	hist := filepath.Join(flags["--session-dir"], flags["--session-id"]+".jsonl")

	var omu sync.Mutex
	emit := func(v any) {
		omu.Lock()
		defer omu.Unlock()
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}
	assistant := func(text, stop, errMsg string) map[string]any {
		m := map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}, "stopReason": stop}
		if errMsg != "" {
			m["errorMessage"] = errMsg
		}
		return m
	}

	var (
		mu       sync.Mutex
		running  bool
		queue    []string
		abortCh  chan struct{}
		runDone  chan struct{}
		stubborn bool
	)

	// process answers one message; false means the run was aborted.
	process := func(msg string, abort chan struct{}) bool {
		msg = strings.ReplaceAll(msg, personLead, "")
		prev := 0
		if b, err := os.ReadFile(hist); err == nil {
			prev = strings.Count(string(b), "\n")
		}
		hf, _ := os.OpenFile(hist, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		b, _ := json.Marshal(msg)
		hf.Write(append(b, '\n'))
		hf.Close()
		emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "user", "content": msg}})
		if strings.Contains(msg, "stubborn") {
			mu.Lock()
			stubborn = true
			mu.Unlock()
			signal.Ignore(syscall.SIGTERM)
		}
		switch {
		case strings.Contains(msg, "leak"):
			tok := os.Getenv("CURRAL_AGENT_TOKEN")
			emit(map[string]any{"type": "extension_ui_request", "id": "ui-1", "method": "notify", "notifyType": "error",
				"message": "request failed: Authorization: Bearer " + tok})
			fmt.Fprintln(os.Stderr, "fatal: CURRAL_AGENT_TOKEN="+tok)
			time.Sleep(100 * time.Millisecond)
			os.Exit(3)
		case strings.Contains(msg, "crash"):
			os.Exit(3)
		case strings.Contains(msg, "flood"):
			emit(map[string]any{"type": "message_update", "delta": strings.Repeat("x", 3<<20)})
			time.Sleep(10 * time.Second)
		case strings.Contains(msg, "deaf"):
			select {}
		case strings.Contains(msg, "ignoreabort"):
			select {}
		case strings.Contains(msg, "hang"):
			<-abort
			emit(map[string]any{"type": "message_end", "message": assistant("", "aborted", "")})
			return false
		}
		if strings.Contains(msg, "tool") {
			narration := "Plan: count the rows."
			if strings.Contains(msg, "hostile") {
				narration += " " + msg
			}
			emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "toolUse",
				"content": []any{map[string]any{"type": "text", "text": narration}, map[string]any{"type": "toolCall", "id": "call_1", "name": "mcp__curral__curral_query"}}}})
			emit(map[string]any{"type": "tool_execution_start", "toolCallId": "call_1", "toolName": "mcp__curral__curral_query", "args": map[string]any{"sql": "SELECT 1"}})
			time.Sleep(200 * time.Millisecond)
			emit(map[string]any{"type": "tool_execution_end", "toolCallId": "call_1", "toolName": "mcp__curral__curral_query", "isError": false})
		}
		if strings.Contains(msg, "slow") {
			select {
			case <-time.After(600 * time.Millisecond):
			case <-abort:
				return false
			}
		}
		switch {
		case strings.Contains(msg, "badkey"):
			key := os.Getenv("OPENAI_API_KEY")
			emit(map[string]any{"type": "message_end", "message": assistant("", "error",
				`401 {"error":{"message":"Incorrect API key provided: sk-proj-****`+key[len(key)-4:]+
					`. You can find your API key at https://platform.openai.com/account/api-keys.","type":"invalid_request_error","param":null,"code":"invalid_api_key"}} (sent `+key[3:len(key)-2]+`)`)})
		case strings.Contains(msg, "modelerror"):
			emit(map[string]any{"type": "message_end", "message": assistant("", "error", "429 rate limited")})
		case strings.Contains(msg, "history?"):
			emit(map[string]any{"type": "message_end", "message": assistant(fmt.Sprintf("history=%d", prev), "stop", "")})
		case strings.Contains(msg, "bigans"):
			emit(map[string]any{"type": "message_end", "message": assistant("big: "+strings.Repeat("y", 200<<10), "stop", "")})
		default:
			emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "echo"}})
			emit(map[string]any{"type": "message_end", "message": assistant("echo: "+msg, "stop", "")})
		}
		return true
	}

	run := func(msg string, abort, done chan struct{}) {
		defer close(done)
		emit(map[string]any{"type": "agent_start"})
		ok := process(msg, abort)
		for ok {
			mu.Lock()
			if len(queue) == 0 {
				running = false
				mu.Unlock()
				break
			}
			next := queue[0]
			queue = queue[1:]
			mu.Unlock()
			emit(map[string]any{"type": "queue_update", "followUp": []string{}})
			ok = process(next, abort)
		}
		mu.Lock()
		running = false
		mu.Unlock()
		emit(map[string]any{"type": "agent_end"})
		emit(map[string]any{"type": "agent_settled", "aborted": !ok})
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	deaf := false
	for !deaf && sc.Scan() {
		var c struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &c) != nil {
			emit(map[string]any{"type": "response", "command": "parse", "success": false, "error": "bad json"})
			continue
		}
		respond := func(ok bool, extra map[string]any) {
			r := map[string]any{"type": "response", "id": c.ID, "command": c.Type, "success": ok}
			for k, v := range extra {
				r[k] = v
			}
			emit(r)
		}
		switch c.Type {
		case "prompt":
			logRec(fakeLog{Kind: "prompt", Prompt: c.Message})
			if strings.HasPrefix(c.Message, "/") || strings.Contains(c.Message, "handled") {
				respond(true, map[string]any{"data": map[string]any{"disposition": "handled"}})
				continue
			}
			mu.Lock()
			if running {
				mu.Unlock()
				respond(false, map[string]any{"error": "Agent is already processing."})
				continue
			}
			running = true
			abortCh = make(chan struct{})
			runDone = make(chan struct{})
			a, d := abortCh, runDone
			mu.Unlock()
			respond(true, map[string]any{"data": map[string]any{"disposition": "started"}})
			go run(c.Message, a, d)
			if strings.Contains(c.Message, "deaf") {
				deaf = true
			}
		case "follow_up":
			logRec(fakeLog{Kind: "follow_up", Prompt: c.Message})
			if strings.HasPrefix(c.Message, "/") {
				respond(false, map[string]any{"error": "Extension command cannot be queued."})
				continue
			}
			mu.Lock()
			queue = append(queue, c.Message)
			q := append([]string(nil), queue...)
			mu.Unlock()
			emit(map[string]any{"type": "queue_update", "followUp": q})
			respond(true, map[string]any{"data": map[string]any{"disposition": "queued"}})
		case "clear_queue":
			mu.Lock()
			q := queue
			queue = nil
			mu.Unlock()
			respond(true, map[string]any{"data": map[string]any{"steering": []string{}, "followUp": q}})
		case "abort":
			mu.Lock()
			a, d := abortCh, runDone
			mu.Unlock()
			if a != nil {
				select {
				case <-a:
				default:
					close(a)
				}
				<-d
			}
			respond(true, nil)
		case "extension_ui_response":
		default:
			respond(false, map[string]any{"error": "Unknown command: " + c.Type})
		}
	}
	mu.Lock()
	s := stubborn
	mu.Unlock()
	if s || deaf {
		select {}
	}
}
