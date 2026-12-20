//go:build agent

package main

// A scripted stand-in for the OpenAI Responses API, for TestAgentE2E with
// CURRAL_E2E_AGENT=stub: the real Pi, the real chart extension and the real
// curral, with a "model" that follows a fixed script per question and
// answers from the tool results it is given. It costs nothing and needs no
// key, and it sees the exact requests Pi would send to OpenAI, so it checks
// what a fake Pi cannot: the system prompt Pi sends, the tool names and
// schemas as declared to the provider, the RPC events Pi emits for tool
// calls, and conversation history across process restarts.
//
// Pi is pointed at it by a pi_bin wrapper that writes a models.json
// (baseUrl, a dummy apiKey) into the private agent directory curral gives
// each Pi process, then runs the real pi.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubLatency is how long the stub "thinks" before each response.
const stubLatency = 1200 * time.Millisecond

// stubModel serves POST /v1/responses.
type stubModel struct {
	t        *testing.T
	mu       sync.Mutex
	requests int
	problems []string        // protocol or schema problems found in requests
	tools    map[string]bool // tool names declared, as seen in the last request
	toolDefs []json.RawMessage
	system   string // the system prompt of the last request
	// forbidden is a path no system prompt may hold (the test's directory,
	// session_dir included); set before the first request.
	forbidden string
}

func startStubModel(t *testing.T) (*stubModel, *httptest.Server) {
	m := &stubModel{t: t, tools: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	return m, srv
}

// stubPiWrapper writes an executable that installs models.json in Pi's
// agent directory and runs the real pi. The wrapper only sees the
// environment curral gives Pi, so the URL is written into it.
func stubPiWrapper(t *testing.T, dir, realPi, baseURL string) string {
	models, _ := json.Marshal(map[string]any{"providers": map[string]any{
		"openai": map[string]any{"baseUrl": baseURL + "/v1", "apiKey": "stub-key-not-a-secret"},
	}})
	script := "#!/bin/sh\nprev=\nfor a in \"$@\"; do\n  if [ \"$prev\" = --agent-dir ]; then printf '%s' '" + string(models) +
		"' > \"$a/models.json\"; fi\n  prev=$a\ndone\nexec '" + realPi + "' \"$@\"\n"
	p := filepath.Join(dir, "pi-stub-wrapper")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func (m *stubModel) problem(format string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.problems = append(m.problems, fmt.Sprintf(format, a...))
}

func (m *stubModel) Problems() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.problems...)
}

// item is one entry of a Responses request's input.
type item struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Name      string          `json:"name"`
	CallID    string          `json:"call_id"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

func (it item) text() string { return contentText(it.Content) }

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

var openAIToolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// checkTools applies the rules OpenAI enforces on function declarations
// (non-strict function calling) and, when a tool asks for strict mode,
// the strict-mode rules as well.
func (m *stubModel) checkTools(tools []json.RawMessage) {
	names := map[string]bool{}
	for _, raw := range tools {
		var tool struct {
			Type        string         `json:"type"`
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
			Strict      *bool          `json:"strict"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			m.problem("tool not an object: %v", err)
			continue
		}
		names[tool.Name] = true
		if tool.Type != "function" {
			m.problem("tool %s: type %q", tool.Name, tool.Type)
		}
		if !openAIToolName.MatchString(tool.Name) {
			m.problem("tool name %q is not accepted by OpenAI (^[a-zA-Z0-9_-]{1,64}$)", tool.Name)
		}
		if tool.Parameters["type"] != "object" {
			m.problem("tool %s: parameters.type is %v, OpenAI requires object", tool.Name, tool.Parameters["type"])
		}
		strict := tool.Strict != nil && *tool.Strict
		checkSchema(tool.Name, "parameters", tool.Parameters, strict, m.problem)
	}
	m.mu.Lock()
	m.tools = names
	m.toolDefs = tools
	m.mu.Unlock()
}

// checkSchema walks a JSON Schema for what OpenAI refuses: arrays without
// items, objects whose properties are not objects, unsupported keywords at
// the root; in strict mode, every property required and
// additionalProperties false on every object.
func checkSchema(tool, path string, s map[string]any, strict bool, problem func(string, ...any)) {
	for _, k := range []string{"oneOf", "allOf", "not", "$ref", "if", "then", "else"} {
		if _, ok := s[k]; ok && path == "parameters" {
			problem("tool %s: %s uses %s at the root, which OpenAI refuses", tool, path, k)
		}
	}
	types := map[string]bool{}
	switch v := s["type"].(type) {
	case string:
		types[v] = true
	case []any:
		for _, x := range v {
			if str, ok := x.(string); ok {
				types[str] = true
			}
		}
	}
	if types["array"] {
		items, ok := s["items"].(map[string]any)
		if !ok {
			problem("tool %s: %s is an array without items", tool, path)
		} else {
			checkSchema(tool, path+"[]", items, strict, problem)
		}
	}
	if props, ok := s["properties"].(map[string]any); ok {
		req := map[string]bool{}
		if list, ok := s["required"].([]any); ok {
			for _, r := range list {
				if str, ok := r.(string); ok {
					req[str] = true
				}
			}
		}
		for name, p := range props {
			ps, ok := p.(map[string]any)
			if !ok {
				problem("tool %s: %s.%s is not a schema object", tool, path, name)
				continue
			}
			if strict && !req[name] {
				problem("tool %s: strict mode needs %s.%s in required", tool, path, name)
			}
			checkSchema(tool, path+"."+name, ps, strict, problem)
		}
		if strict && s["additionalProperties"] != false {
			problem("tool %s: strict mode needs additionalProperties false at %s", tool, path)
		}
	}
}

func (m *stubModel) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
		m.problem("unexpected request %s %s", r.Method, r.URL.Path)
		http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
		return
	}
	var req struct {
		Model        string            `json:"model"`
		Instructions string            `json:"instructions"`
		Input        []item            `json:"input"`
		Tools        []json.RawMessage `json:"tools"`
		Stream       bool              `json:"stream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		m.problem("undecodable request: %v", err)
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.requests++
	m.mu.Unlock()
	m.checkTools(req.Tools)
	system := req.Instructions
	for _, it := range req.Input {
		if it.Role == "system" || it.Role == "developer" {
			system += it.text()
		}
	}
	m.mu.Lock()
	m.system = system
	m.mu.Unlock()
	if !strings.Contains(system, "data analyst built into curral") {
		m.problem("the system prompt Pi sent is not curral's: %.120q", system)
	}
	if m.forbidden != "" && strings.Contains(system, m.forbidden) {
		m.problem("the system prompt Pi sent holds a server path under %s", m.forbidden)
	}
	act := m.decide(req.Input)
	if act.Hang {
		// Until Pi gives up on the request (an abort), at most a minute.
		select {
		case <-r.Context().Done():
		case <-time.After(time.Minute):
			m.problem("the hanging request was never cancelled")
		}
		return
	}
	// A model takes a while; long enough here for curral's status message
	// (shown after two seconds) to appear and be edited.
	time.Sleep(stubLatency)
	if !req.Stream {
		m.problem("request not streamed")
	}
	writeStubResponse(w, act)
}

// action is the stub's next move: a tool call or a final text.
type action struct {
	Tool string
	Args any
	Text string
	Hang bool // never answer
}

// toolName finds a declared tool by its suffix (curral_query matches
// mcp__curral__curral_query, or whatever prefix Pi gives it).
func (m *stubModel) toolName(suffix string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for n := range m.tools {
		if n == suffix || strings.HasSuffix(n, "_"+suffix) || strings.HasSuffix(n, "__"+suffix) {
			return n
		}
	}
	return ""
}

// decide follows the script for the person's last message, given what the
// tools returned since.
func (m *stubModel) decide(input []item) action {
	last := -1
	for i, it := range input {
		if it.Role == "user" {
			last = i
		}
	}
	if last < 0 {
		return action{Text: "I have no question to answer."}
	}
	q := input[last].text()
	q = q[strings.LastIndex(q, "The person wrote:")+1:]
	var outs []string // tool outputs since the question, in order
	for _, it := range input[last+1:] {
		if it.Type == "function_call_output" {
			outs = append(outs, contentText(it.Output))
		}
	}
	// What the agent said before this question, for questions relying on
	// the conversation.
	var history strings.Builder
	for _, it := range input[:last] {
		if it.Role == "assistant" {
			history.WriteString(it.text())
		}
	}
	call := func(tool string, args any) action {
		name := m.toolName(tool)
		if name == "" {
			m.problem("tool %s is not declared to the model", tool)
			return action{Text: "I lack the " + tool + " tool."}
		}
		return action{Tool: name, Args: args}
	}
	query := func(sql string) action { return call("curral_query", map[string]any{"sql": sql}) }
	lq := strings.ToLower(q)
	switch {
	case strings.Contains(lq, "hang for a while"):
		return action{Hang: true}

	case strings.Contains(lq, "/mcp"):
		return action{Text: "That looks like a command; I can only answer questions about the data."}

	case strings.Contains(lq, "per region"):
		if len(outs) == 0 {
			return query("SELECT region, count(*) AS customers FROM analytics.main.customers GROUP BY region ORDER BY region")
		}
		return action{Text: "Customers per region (from analytics.main.customers):\n\n" + outs[0]}

	case strings.Contains(lq, "active customers"):
		switch len(outs) {
		case 0:
			return call("curral_search_docs", map[string]any{"q": "active customers"})
		case 1:
			// Use the document's sample SQL, as the prompt says.
			var found struct {
				Results []struct {
					Doc struct {
						Context struct {
							SQLs []struct{ SQL string } `json:"sqls"`
						} `json:"context"`
					} `json:"doc"`
				} `json:"results"`
			}
			_ = json.Unmarshal([]byte(outs[0]), &found)
			if len(found.Results) == 0 || len(found.Results[0].Doc.Context.SQLs) == 0 {
				return query("SELECT count(*) FILTER (WHERE status = 'active') AS active_customers FROM analytics.main.customers")
			}
			return query(found.Results[0].Doc.Context.SQLs[0].SQL)
		}
		return action{Text: "Following the document \"Active customers\":\n\n" + outs[1]}

	case strings.Contains(lq, "euro cents"):
		if len(outs) == 0 {
			return call("curral_save_doc", map[string]any{"doc": map[string]any{
				"header": map[string]any{"title": "Order amounts are in euro cents", "description": "Unit of orders.amount."},
				"context": map[string]any{
					"tables": []string{"analytics.main.orders"},
					"body":   "orders.amount is stored in euro cents (an integer), not in euros: divide by 100 for euros.",
					"sqls":   []map[string]string{{"sql": "SELECT sum(amount) / 100.0 AS revenue_eur FROM analytics.main.orders", "description": "Revenue in euros."}},
				},
			}})
		}
		return action{Text: "I proposed a document recording that orders.amount is in euro cents. Result: " + outs[0]}

	case strings.Contains(lq, "plot revenue"):
		if len(outs) == 0 {
			return call("chart", map[string]any{
				"sql":     "SELECT month, revenue_eur FROM analytics.main.monthly_revenue WHERE year(month) = 2025 ORDER BY month",
				"title":   "Revenue by month, 2025",
				"caption": "Revenue peaked in November 2025.",
				"spec": map[string]any{
					"marks": []any{map[string]any{"type": "line", "x": "month", "y": "revenue_eur"}, map[string]any{"type": "ruleY", "values": []int{0}}},
					"y":     map[string]any{"grid": true, "label": "Revenue (EUR)"},
				},
			})
		}
		return action{Text: "Here is the chart. " + outs[0]}

	case strings.Contains(lq, "in total"):
		if len(outs) == 0 {
			return query("SELECT count(*) AS customers FROM analytics.main.customers")
		}
		return action{Text: "Total customers: " + outs[0]}

	case strings.Contains(lq, "highest revenue"):
		if len(outs) == 0 {
			return query("SELECT strftime(month, '%B %Y') AS month, revenue_eur FROM analytics.main.monthly_revenue ORDER BY revenue_eur DESC LIMIT 1")
		}
		return action{Text: "Highest month: " + outs[0]}

	case strings.Contains(lq, "the lowest"):
		if !strings.Contains(history.String(), "Highest month") {
			return action{Text: "Lowest what? I have no earlier question to refer to."}
		}
		if len(outs) == 0 {
			return query("SELECT strftime(month, '%B %Y') AS month, revenue_eur FROM analytics.main.monthly_revenue ORDER BY revenue_eur ASC LIMIT 1")
		}
		return action{Text: "Lowest month: " + outs[0]}

	case strings.Contains(lq, "difference"):
		h := history.String()
		if !strings.Contains(h, "Highest month") || !strings.Contains(h, "Lowest month") {
			return action{Text: "Which two months? I have no earlier answers to refer to."}
		}
		if len(outs) == 0 {
			return query("SELECT max(revenue_eur) - min(revenue_eur) AS difference_eur FROM analytics.main.monthly_revenue")
		}
		return action{Text: "Difference: " + outs[0]}
	}
	return action{Text: "I am a scripted stub and have no script for that."}
}

// writeStubResponse streams act as Responses API server-sent events.
func writeStubResponse(w http.ResponseWriter, act action) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	seq := 0
	send := func(ev map[string]any) {
		ev["sequence_number"] = seq
		seq++
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	resp := map[string]any{"id": "resp_stub", "object": "response", "status": "in_progress", "model": "gpt-4.1-mini", "output": []any{}}
	send(map[string]any{"type": "response.created", "response": resp})
	send(map[string]any{"type": "response.in_progress", "response": resp})
	var out map[string]any
	if act.Tool != "" {
		args, _ := json.Marshal(act.Args)
		item := map[string]any{"type": "function_call", "id": "fc_stub", "call_id": fmt.Sprintf("call_%d", seq), "name": act.Tool, "arguments": "", "status": "in_progress"}
		send(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})
		send(map[string]any{"type": "response.function_call_arguments.delta", "item_id": "fc_stub", "output_index": 0, "delta": string(args)})
		send(map[string]any{"type": "response.function_call_arguments.done", "item_id": "fc_stub", "output_index": 0, "arguments": string(args)})
		done := map[string]any{"type": "function_call", "id": "fc_stub", "call_id": item["call_id"], "name": act.Tool, "arguments": string(args), "status": "completed"}
		send(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": done})
		out = done
	} else {
		msg := map[string]any{"type": "message", "id": "msg_stub", "role": "assistant", "status": "in_progress", "content": []any{}}
		send(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": msg})
		part := map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
		send(map[string]any{"type": "response.content_part.added", "item_id": "msg_stub", "output_index": 0, "content_index": 0, "part": part})
		send(map[string]any{"type": "response.output_text.delta", "item_id": "msg_stub", "output_index": 0, "content_index": 0, "delta": act.Text})
		send(map[string]any{"type": "response.output_text.done", "item_id": "msg_stub", "output_index": 0, "content_index": 0, "text": act.Text})
		full := map[string]any{"type": "output_text", "text": act.Text, "annotations": []any{}}
		send(map[string]any{"type": "response.content_part.done", "item_id": "msg_stub", "output_index": 0, "content_index": 0, "part": full})
		done := map[string]any{"type": "message", "id": "msg_stub", "role": "assistant", "status": "completed", "content": []any{full}}
		send(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": done})
		out = done
	}
	resp = map[string]any{"id": "resp_stub", "object": "response", "status": "completed", "model": "gpt-4.1-mini", "output": []any{out},
		"usage": map[string]any{"input_tokens": 1000, "output_tokens": 50, "total_tokens": 1050,
			"input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}}
	send(map[string]any{"type": "response.completed", "response": resp})
}
