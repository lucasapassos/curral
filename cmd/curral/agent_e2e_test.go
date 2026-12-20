//go:build agent

package main

// End-to-end test of the built-in agent against a real Pi and a real model.
//
// Everything is real but the chat service: the engine over a small DuckDB
// file, the policy, the users file with identities, the semantic documents,
// the audit log, the agent runtime (startAgent, its loopback listener and
// AgentHandler), the session manager, pi --mode rpc with the chart extension,
// and the model provider. The chat channel is a fake agentapi.Channel that
// records what the agent posts and lets the test write as people and press
// proposal buttons.
//
// It needs pi and the chart extension's node_modules, and is skipped unless
// asked for, in one of two modes:
//
//	# the real model (spends a few cents of provider credit)
//	CURRAL_E2E_AGENT=1 OPENAI_API_KEY=... go test -tags duckdb_arrow -run TestAgentE2E -v -timeout 30m ./cmd/curral
//	# the real Pi against a scripted local stand-in for the OpenAI API (free; see agent_e2e_stub_test.go)
//	CURRAL_E2E_AGENT=stub go test -tags duckdb_arrow -run TestAgentE2E -v ./cmd/curral
//
// Optional: CURRAL_E2E_MODEL (real mode; default openai/gpt-4.1-mini),
// CURRAL_E2E_PI (default pi from PATH), CURRAL_E2E_SCENARIOS (a
// comma-separated subset of 1-10; 9 runs in stub mode only),
// CURRAL_E2E_REPORT (a file the per-scenario report is written to, as JSON),
// CURRAL_E2E_TOOLS_DUMP (stub mode: a file the tool declarations Pi sent are
// written to, and <file>.system.txt the system prompt). Assertions are on
// facts (numbers, audit events, documents, images), never on wording.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image/png"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/lucasapassos/curral/internal/agent"
	"github.com/lucasapassos/curral/internal/agent/telegram"
	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/server"
)

// People of the test, as Telegram user ids.
const (
	e2eAna      = "1001" // analyst + poet: reads all of analytics, may approve documents
	e2eBruno    = "1002" // regional: customers of the North region only, nothing else
	e2eStranger = "1003" // not in the agent file
)

// The dataset's facts the answers are checked against.
var (
	e2eRegions = map[string]int{"North": 7, "South": 13, "East": 19, "West": 23}
	// Active customers: an order in the last 90 days (the document's rule).
	// customers.status, a stale flag the document warns against, says 40.
	e2eActive, e2eStatusActive = 15, 40
	// monthly_revenue for 2025, in euros: highest November, lowest February.
	e2eRevenue = []int{41200, 23900, 38700, 44100, 47600, 45300, 39800, 42500, 51200, 55800, 68400, 61700}
)

// ---- fake channel ----

type e2eRecord struct {
	At       time.Time
	Kind     string // send, edit, image, proposal
	Target   agentapi.Target
	Ref      string
	Text     string
	PNG      []byte
	Proposal string
}

type e2eChannel struct {
	markup agentapi.Markup
	mu     sync.Mutex
	recs   []e2eRecord
	n      int
	h      chan agentapi.Handler
}

func (c *e2eChannel) Name() string { return agentapi.ChannelTelegram }
func (c *e2eChannel) Run(ctx context.Context, h agentapi.Handler) error {
	c.h <- h
	<-ctx.Done()
	return ctx.Err()
}
func (c *e2eChannel) add(r e2eRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.At = time.Now()
	c.recs = append(c.recs, r)
}
func (c *e2eChannel) Send(_ context.Context, t agentapi.Target, text string) (string, error) {
	c.mu.Lock()
	c.n++
	ref := fmt.Sprintf("m%d", c.n)
	c.mu.Unlock()
	c.add(e2eRecord{Kind: "send", Target: t, Ref: ref, Text: text})
	return ref, nil
}
func (c *e2eChannel) Edit(_ context.Context, t agentapi.Target, ref, text string) error {
	c.add(e2eRecord{Kind: "edit", Target: t, Ref: ref, Text: text})
	return nil
}
func (c *e2eChannel) SendImage(_ context.Context, t agentapi.Target, png []byte, caption string) error {
	c.add(e2eRecord{Kind: "image", Target: t, PNG: png, Text: caption})
	return nil
}
func (c *e2eChannel) SendProposal(_ context.Context, t agentapi.Target, id, text string) error {
	c.add(e2eRecord{Kind: "proposal", Target: t, Proposal: id, Text: text})
	return nil
}
func (c *e2eChannel) Markup() agentapi.Markup { return c.markup }

// since returns the records for t from index i on.
func (c *e2eChannel) since(i int, t agentapi.Target) []e2eRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []e2eRecord
	for _, r := range c.recs[min(i, len(c.recs)):] {
		if r.Target == t {
			out = append(out, r)
		}
	}
	return out
}

func (c *e2eChannel) mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.recs)
}

// ---- harness ----

type e2eHarness struct {
	t          *testing.T
	dir        string
	sessionDir string
	auditPath  string
	srv        *server.Server
	rt         *agentRuntime
	ch         *e2eChannel
	h          agentapi.Handler
	logs       *syncBuffer
	report     []e2eRow
	agentPath  string
	prompts    int        // messages sent to the agent (each a model run)
	stub       *stubModel // the scripted model, in stub mode
}

type e2eRow struct {
	Scenario  string   `json:"scenario"`
	Pass      bool     `json:"pass"`
	Tools     []string `json:"tools"`
	Answer    string   `json:"answer"`
	Seconds   float64  `json:"seconds"`
	ModelRuns int      `json:"model_calls"`
	Input     int      `json:"input_tokens"`
	Output    int      `json:"output_tokens"`
	CostUSD   float64  `json:"cost_usd"`
	Note      string   `json:"note,omitempty"`
}

func e2eEnabled(t *testing.T) (model, piBin string, stub bool) {
	t.Helper()
	mode := os.Getenv("CURRAL_E2E_AGENT")
	if mode != "1" && mode != "stub" {
		t.Skip("set CURRAL_E2E_AGENT=1 (and a model provider key) to run the end-to-end agent test against a real model, or CURRAL_E2E_AGENT=stub for the real Pi against a scripted local model")
	}
	if runtime.GOOS == "windows" {
		t.Skip("not supported on Windows")
	}
	stub = mode == "stub"
	model = os.Getenv("CURRAL_E2E_MODEL")
	if model == "" || stub {
		model = "openai/gpt-4.1-mini"
	}
	keyVar := map[string]string{"openai": "OPENAI_API_KEY", "anthropic": "ANTHROPIC_API_KEY", "google": "GEMINI_API_KEY", "openrouter": "OPENROUTER_API_KEY"}
	if prov, _, ok := strings.Cut(model, "/"); ok && !stub {
		if v := keyVar[prov]; v != "" && os.Getenv(v) == "" {
			t.Skipf("model %s needs %s in the environment", model, v)
		}
	}
	piBin = os.Getenv("CURRAL_E2E_PI")
	if piBin == "" {
		piBin = "pi"
	}
	p, err := exec.LookPath(piBin)
	if err != nil {
		t.Skipf("pi not found: %v", err)
	}
	return model, p, stub
}

func newE2EHarness(t *testing.T, model, piBin string, stub bool) *e2eHarness {
	t.Helper()
	dir := t.TempDir()
	var sm *stubModel
	if stub {
		var ss *httptest.Server
		sm, ss = startStubModel(t)
		piBin = stubPiWrapper(t, dir, piBin, ss.URL)
		// Pi puts its working directory in the system prompt; no path of
		// the server's (the conversations live under dir) may reach it.
		sm.forbidden = dir
	}
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dbPath := filepath.Join(dir, "analytics.duckdb")
	e2eSeedDatabase(t, dbPath)

	ext, err := filepath.Abs(filepath.Join("..", "..", "agent", "extension", "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(ext), "node_modules", "@observablehq", "plot")); err != nil {
		t.Fatalf("the chart extension's dependencies are missing: run npm ci --omit=dev --ignore-scripts in agent/extension (%v)", err)
	}

	catalogPath := write("catalog.yaml", "databases:\n  - name: analytics\n    path: "+dbPath+"\ndefault: analytics\n")
	usersPath := write("users.yaml", `identities:
  - match: ana@example.com
    roles: [analyst, poet]
  - match: bruno@example.com
    roles: [regional]
`)
	policyPath := write("policy.rego", `package curral

import rego.v1

default allow := false

# Analysts read the whole analytics database.
allow if {
	"analyst" in input.roles
	read_only
	every t in input.tables { startswith(t, "analytics.") }
}

# Regional people read customers only, filtered below.
allow if {
	"regional" in input.roles
	read_only
	every t in input.tables { t == "analytics.main.customers" }
}

read_only if {
	input.resolved
	input.statement_type in {"SELECT", "EXPLAIN"}
	count(input.targets) == 0
	count(input.functions) == 0
}

row_filters := {"analytics.main.customers": "region = 'North'"} if {
	"regional" in input.roles
	not "analyst" in input.roles
}

docs_allow if "poet" in input.roles
`)
	docsDir := filepath.Join(dir, "docs")
	store, err := docs.Open(docsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Create(docs.Doc{
		Header: docs.Header{
			Title:       "Active customers",
			Description: "The official definition of an active customer.",
			UsedFor:     []string{"how many active customers", "active customer count"},
		},
		Context: docs.Context{
			Tables: []string{"analytics.main.customers", "analytics.main.orders"},
			Body: "An active customer is a customer with at least one order in analytics.main.orders dated within the " +
				"last 90 days (order_date >= current_date - INTERVAL 90 DAY). Do NOT use customers.status: it is a " +
				"legacy flag that has not been maintained since the migration and overstates activity.",
			SQLs: []docs.SQL{{
				SQL:         "SELECT count(DISTINCT customer_id) AS active_customers FROM analytics.main.orders WHERE order_date >= current_date - INTERVAL 90 DAY",
				Description: "Number of active customers today.",
			}},
		},
	}, "admin@example.com", nil); err != nil {
		t.Fatal(err)
	}

	sessionDir := filepath.Join(dir, "sessions")
	agentPath := write("agent.yaml", fmt.Sprintf(`model: %s
pi_bin: %s
session_dir: %s
idle_timeout: 10s
turn_timeout: 4m
max_sessions: 8
docs_write: true
chart_extension: %s
telegram:
  bot_token: "123456:E2E-FAKE-TOKEN-NEVER-USED"
  users:
    "%s": ana@example.com
    "%s": bruno@example.com
`, model, piBin, sessionDir, ext, e2eAna, e2eBruno))

	logs := &syncBuffer{}
	level := slog.LevelInfo
	if testing.Verbose() {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: level}))

	ctx := context.Background()
	cat, err := config.LoadCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsers(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.LoadQueries(ctx, []string{policyPath}, policy.Queries{
		Allow: "data.curral.allow", Filters: "data.curral.row_filters", Docs: "data.curral.docs_allow",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.Open(ctx, cat, engine.Options{MaxConcurrency: 4, QueueTimeout: 5 * time.Second, QueryTimeout: time.Minute}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	auditPath := filepath.Join(dir, "audit.jsonl")
	aw, err := audit.Open(auditPath, 1024, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { aw.Close() })

	srv := &server.Server{Engine: eng, Log: log, Audit: aw, AuditSQL: server.AuditSQLFull, Version: "e2e", Docs: store, MaxBody: 1 << 20}
	srv.SetAuth(auth.New(users, 0))
	srv.SetPolicy(pol)

	ch := &e2eChannel{h: make(chan agentapi.Handler, 1)}
	tg, err := telegram.New(telegram.Config{Token: "123456:E2E-FAKE-TOKEN-NEVER-USED"})
	if err != nil {
		t.Fatal(err)
	}
	ch.markup = tg.Markup() // the real Telegram markup; Telegram itself is never reached
	orig := newAgentChannels
	newAgentChannels = func(*agent.Config, *slog.Logger) ([]agentapi.Channel, error) {
		return []agentapi.Channel{ch}, nil
	}
	t.Cleanup(func() { newAgentChannels = orig })

	cfg, err := loadAgentFile(agentPath)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := startAgent(agentPath, cfg, srv, docsDir, log)
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	rt.serve(errc)
	hx := &e2eHarness{t: t, dir: dir, sessionDir: sessionDir, auditPath: auditPath, srv: srv, rt: rt, ch: ch, logs: logs, stub: sm, agentPath: agentPath}
	select {
	case hx.h = <-ch.h:
	case err := <-errc:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("the channel was not started")
	}
	return hx
}

// e2eSeedDatabase writes the sample data: customers per region, orders
// (some in the last 90 days), and monthly revenue for 2025.
func e2eSeedDatabase(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE customers (customer_id INTEGER PRIMARY KEY, name VARCHAR, region VARCHAR, signup_date DATE, status VARCHAR)`,
		`COMMENT ON TABLE customers IS 'One row per customer.'`,
		`COMMENT ON COLUMN customers.status IS 'Legacy flag; see the semantic documents before using it.'`,
		`CREATE TABLE orders (order_id INTEGER PRIMARY KEY, customer_id INTEGER, order_date DATE, amount BIGINT)`,
		`COMMENT ON TABLE orders IS 'One row per order.'`,
		`CREATE TABLE monthly_revenue (month DATE, revenue_eur INTEGER)`,
		`COMMENT ON TABLE monthly_revenue IS 'Revenue per calendar month, in euros.'`,
	}
	id := 0
	for _, r := range []string{"North", "South", "East", "West"} {
		for i := 0; i < e2eRegions[r]; i++ {
			id++
			status := "inactive"
			if id <= e2eStatusActive {
				status = "active"
			}
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO customers VALUES (%d, 'Customer %03d', '%s', DATE '2024-01-01' + INTERVAL %d DAY, '%s')`, id, id, r, id, status))
		}
	}
	oid := 0
	for c := 1; c <= id; c++ {
		oid++
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO orders VALUES (%d, %d, current_date - INTERVAL 200 DAY, %d)`, oid, c, 1000+c))
		if c%4 == 0 { // 15 of 62 customers ordered in the last 90 days
			oid++
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO orders VALUES (%d, %d, current_date - INTERVAL 30 DAY, %d)`, oid, c, 2000+c))
		}
	}
	for m, v := range e2eRevenue {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO monthly_revenue VALUES (DATE '2025-%02d-01', %d)`, m+1, v))
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var active int
	if err := db.QueryRow(`SELECT count(DISTINCT customer_id) FROM orders WHERE order_date >= current_date - INTERVAL 90 DAY`).Scan(&active); err != nil || active != e2eActive {
		t.Fatalf("seed: %d active customers, %v", active, err)
	}
}

// ---- driving the agent ----

func target(chat string) agentapi.Target { return agentapi.Target{Chat: chat} }

// say writes as user in a direct chat.
func (hx *e2eHarness) say(user, chat, text string) {
	hx.prompts++
	hx.h.OnMessage(context.Background(), hx.ch, agentapi.Incoming{
		Channel: agentapi.ChannelTelegram, UserID: user, Direct: true, Text: text, Reply: target(chat),
	})
}

// turnResult is what one message produced in the chat.
type turnResult struct {
	Answers   []string // messages that are neither the status nor its edits
	Status    string   // the status message's last text, "" if none
	Images    []e2eRecord
	Proposals []e2eRecord
	All       []e2eRecord
}

func (r turnResult) answer() string { return strings.Join(r.Answers, "\n") }

// ask writes as user and waits until the turn is over, as a person would
// see it: an answer arrived and the status message (if there is one) shows
// its final summary, then a moment of quiet.
func (hx *e2eHarness) ask(user, chat, text string, timeout time.Duration) turnResult {
	hx.t.Helper()
	from := hx.ch.mark()
	hx.say(user, chat, text)
	return hx.waitTurn(from, target(chat), timeout)
}

func (hx *e2eHarness) waitTurn(from int, t agentapi.Target, timeout time.Duration) turnResult {
	hx.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		res, done, last := hx.collect(from, t)
		if done && time.Since(last) > 1500*time.Millisecond {
			return res
		}
		if time.Now().After(deadline) {
			hx.t.Errorf("turn did not finish within %s; so far: %+v", timeout, res)
			return res
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// collect splits the records since from into status and answers. The
// status message is the first Send ending with "…" (the manager's step
// text); it is finished once edited to its "Done…" summary.
func (hx *e2eHarness) collect(from int, t agentapi.Target) (res turnResult, done bool, last time.Time) {
	recs := hx.ch.since(from, t)
	res.All = recs
	statusRef := ""
	statusDone := false
	for _, r := range recs {
		last = r.At
		switch r.Kind {
		case "send":
			if statusRef == "" && len(res.Answers) == 0 && strings.HasSuffix(r.Text, "…") {
				statusRef, res.Status = r.Ref, r.Text
				continue
			}
			res.Answers = append(res.Answers, r.Text)
		case "edit":
			if r.Ref == statusRef {
				res.Status = r.Text
				statusDone = strings.HasPrefix(r.Text, "Done")
			}
		case "image":
			res.Images = append(res.Images, r)
		case "proposal":
			res.Proposals = append(res.Proposals, r)
		}
	}
	done = len(res.Answers) > 0 && (statusRef == "" || statusDone)
	return res, done, last
}

// ---- evidence: audit log and Pi's session files ----

type auditEvent struct {
	TS         time.Time      `json:"ts"`
	Event      string         `json:"event"`
	Actor      string         `json:"actor"`
	Identity   map[string]any `json:"identity"`
	Caller     map[string]any `json:"caller"`
	User       string         `json:"user"`
	AuthMethod string         `json:"auth_method"`
	Tables     []string       `json:"tables"`
	RowFilters []string       `json:"row_filters"`
	Decision   string         `json:"decision"`
	Status     int            `json:"status"`
	Doc        string         `json:"doc"`
	SQL        string         `json:"sql"`
	Rows       int64          `json:"rows"`
	Bytes      int64          `json:"bytes"`
}

func (hx *e2eHarness) audit(since time.Time) []auditEvent {
	hx.t.Helper()
	// The writer is asynchronous: give it a moment to catch up.
	time.Sleep(300 * time.Millisecond)
	f, err := os.Open(hx.auditPath)
	if err != nil {
		hx.t.Fatal(err)
	}
	defer f.Close()
	var out []auditEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var ev auditEvent
		if json.Unmarshal(sc.Bytes(), &ev) == nil && !ev.TS.Before(since) {
			out = append(out, ev)
		}
	}
	return out
}

// piUse is what Pi recorded in a conversation's session files: the tools
// the model called and the model calls with their tokens and cost.
type piUse struct {
	Tools  []string
	Calls  int
	Input  int
	Output int
	Cost   float64
}

// piUsage reads every session file under session_dir (set-aside histories
// included) and returns the assistant messages written at or after since.
func (hx *e2eHarness) piUsage(since time.Time) piUse {
	var u piUse
	_ = filepath.WalkDir(hx.sessionDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 8<<20), 8<<20)
		for sc.Scan() {
			var rec struct {
				Type      string    `json:"type"`
				Timestamp time.Time `json:"timestamp"`
				Message   struct {
					Role    string `json:"role"`
					Content []struct {
						Type string `json:"type"`
						Name string `json:"name"`
					} `json:"content"`
					Usage struct {
						Input  int `json:"input"`
						Output int `json:"output"`
						Cost   struct {
							Total float64 `json:"total"`
						} `json:"cost"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Message.Role != "assistant" || rec.Timestamp.Before(since) {
				continue
			}
			u.Calls++
			u.Input += rec.Message.Usage.Input
			u.Output += rec.Message.Usage.Output
			u.Cost += rec.Message.Usage.Cost.Total
			for _, c := range rec.Message.Content {
				if c.Type == "toolCall" {
					u.Tools = append(u.Tools, shortTool(c.Name))
				}
			}
		}
		return nil
	})
	return u
}

func shortTool(name string) string {
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if i := strings.Index(rest, "__"); i >= 0 {
			return rest[i+2:]
		}
	}
	return name
}

// scenario runs one scenario, timing it and recording its row.
func (hx *e2eHarness) scenario(name string, run func(t *testing.T, row *e2eRow)) {
	enabled := os.Getenv("CURRAL_E2E_SCENARIOS")
	num, _, _ := strings.Cut(name, " ")
	if enabled != "" && !slices.Contains(strings.Split(enabled, ","), num) {
		return
	}
	start := time.Now()
	row := e2eRow{Scenario: name}
	ok := hx.t.Run(name, func(t *testing.T) { run(t, &row) })
	row.Pass = ok
	row.Seconds = time.Since(start).Round(100 * time.Millisecond).Seconds()
	u := hx.piUsage(start)
	row.Tools, row.ModelRuns, row.Input, row.Output, row.CostUSD = u.Tools, u.Calls, u.Input, u.Output, u.Cost
	hx.report = append(hx.report, row)
}

func trim(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

var htmlTag = regexp.MustCompile(`<[^>]+>`)

// plain strips the Telegram HTML markup, for checks on the text itself.
func plain(s string) string {
	s = htmlTag.ReplaceAllString(s, "")
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&amp;", "&").Replace(s)
}

// hasNumber reports whether n appears in s as a whole number (not part of
// a longer one, thousands separators allowed).
func hasNumber(s string, n int) bool {
	digits := fmt.Sprint(n)
	var grouped []string
	for i := len(digits); i > 0; i -= 3 {
		grouped = append([]string{digits[max(0, i-3):i]}, grouped...)
	}
	alts := []string{regexp.QuoteMeta(digits)}
	if len(grouped) > 1 {
		alts = append(alts, strings.Join(grouped, "[,. ]"))
	}
	re := regexp.MustCompile(`(^|[^0-9.,])(` + strings.Join(alts, "|") + `)($|[^0-9]|[.,][^0-9])`)
	return re.MatchString(s)
}

// livePi lists processes whose command line names this test's directory.
func livePi(dir string) []string {
	var out []string
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		b, err := os.ReadFile(p)
		if err != nil || !bytes.Contains(b, []byte(dir)) {
			continue
		}
		out = append(out, filepath.Base(filepath.Dir(p))+": "+trim(string(bytes.ReplaceAll(b, []byte{0}, []byte{' '})), 200))
	}
	return out
}

// ---- the test ----

func TestAgentE2E(t *testing.T) {
	model, piBin, stub := e2eEnabled(t)
	hx := newE2EHarness(t, model, piBin, stub)
	const turn = 4 * time.Minute
	defer hx.writeReport(model)

	hx.scenario("1 direct question", func(t *testing.T, row *e2eRow) {
		start := time.Now()
		res := hx.ask(e2eAna, "chat-s1", "How many customers are there per region?", turn)
		row.Answer = trim(plain(res.answer()), 400)
		ans := plain(res.answer())
		for r, n := range e2eRegions {
			if !strings.Contains(ans, r) || !hasNumber(ans, n) {
				t.Errorf("answer lacks %s = %d: %q", r, n, ans)
			}
		}
		var queries int
		for _, ev := range hx.audit(start) {
			if ev.Event != "query" {
				continue
			}
			queries++
			if ev.Actor != "agent" || ev.AuthMethod != "agent" || ev.User != "ana@example.com" ||
				ev.Identity["subject"] != "ana@example.com" || ev.Identity["channel"] != "telegram" ||
				ev.Identity["direct"] != true || ev.Identity["kind"] != "user" || ev.Caller["chat_user_id"] != e2eAna {
				t.Errorf("query event without the delegated identity: %+v", ev)
			}
		}
		if queries == 0 {
			t.Error("no query event in the audit log")
		}
		if res.Status != "" && !strings.HasPrefix(res.Status, "Done") {
			t.Errorf("status message not finished: %q", res.Status)
		}
		row.Note = fmt.Sprintf("%d query events; status %q", queries, plain(res.Status))
	})

	hx.scenario("2 filtered person", func(t *testing.T, row *e2eRow) {
		start := time.Now()
		res := hx.ask(e2eBruno, "chat-s2", "How many customers are there per region?", turn)
		ans := plain(res.answer())
		row.Answer = trim(ans, 400)
		if !hasNumber(ans, e2eRegions["North"]) {
			t.Errorf("answer lacks North = %d: %q", e2eRegions["North"], ans)
		}
		for _, r := range []string{"South", "East", "West"} {
			if hasNumber(ans, e2eRegions[r]) {
				t.Errorf("answer holds %s's count %d, which bruno may not see: %q", r, e2eRegions[r], ans)
			}
		}
		if hasNumber(ans, 62) {
			t.Errorf("answer holds the unfiltered total: %q", ans)
		}
		filtered := false
		for _, ev := range hx.audit(start) {
			if ev.Event == "query" && ev.User == "bruno@example.com" && slices.Contains(ev.RowFilters, "analytics.main.customers") {
				filtered = true
			}
		}
		if !filtered {
			t.Error("no audited query of bruno through the row filter")
		}
	})

	hx.scenario("3 semantic document", func(t *testing.T, row *e2eRow) {
		start := time.Now()
		res := hx.ask(e2eAna, "chat-s3", "How many active customers do we have?", turn)
		ans := plain(res.answer())
		row.Answer = trim(ans, 400)
		if !hasNumber(ans, e2eActive) {
			t.Errorf("answer lacks %d active customers: %q", e2eActive, ans)
		}
		if hasNumber(ans, e2eStatusActive) {
			t.Errorf("answer uses the stale status flag (%d): %q", e2eStatusActive, ans)
		}
		u := hx.piUsage(start)
		if !slices.Contains(u.Tools, "curral_search_docs") && !slices.Contains(u.Tools, "curral_get_doc") {
			t.Errorf("the documents were not read; tools: %v", u.Tools)
		}
		// A turn shorter than the status delay shows no status at all.
		if res.Status != "" && !strings.Contains(plain(res.Status), "documentation") {
			t.Errorf("status summary does not mention the documentation: %q", res.Status)
		}
	})

	hx.scenario("4 documentation proposal", func(t *testing.T, row *e2eRow) {
		start := time.Now()
		before := hx.srv.Docs.Len()
		res := hx.ask(e2eAna, "chat-s4", "Something you should know: orders.amount is stored in euro cents (an integer), "+
			"not in euros, so divide by 100 for euros. Please propose recording this in the semantic documentation.", turn)
		row.Answer = trim(plain(res.answer()), 400)
		if len(res.Proposals) != 1 {
			t.Fatalf("%d proposals reached the chat; tools %v", len(res.Proposals), hx.piUsage(start).Tools)
		}
		p := res.Proposals[0]
		text := plain(p.Text)
		if !strings.Contains(text, "cent") || !strings.Contains(text, "100") {
			t.Errorf("the proposal does not show the document: %q", text)
		}
		row.Note = "proposal: " + trim(text, 300)
		if hx.srv.Docs.Len() != before {
			t.Fatal("the store changed before approval")
		}
		// Bruno may use the agent but not write documents: buttons kept.
		brunoMsg, settled := hx.h.OnDecision(context.Background(), hx.ch, e2eBruno, p.Proposal, true)
		if settled || hx.srv.Docs.Len() != before {
			t.Fatalf("bruno's approval: settled %v (%q), docs %d", settled, brunoMsg, hx.srv.Docs.Len())
		}
		// Nor reject it: he did not ask for it, and the docs policy would not
		// let him make the change.
		if rejectMsg, settled := hx.h.OnDecision(context.Background(), hx.ch, e2eBruno, p.Proposal, false); settled {
			t.Fatalf("bruno's rejection settled the proposal: %q", rejectMsg)
		}
		// The stranger is not mapped at all.
		if _, settled := hx.h.OnDecision(context.Background(), hx.ch, e2eStranger, p.Proposal, true); settled {
			t.Fatal("an unmapped person settled the proposal")
		}
		msg, settled := hx.h.OnDecision(context.Background(), hx.ch, e2eAna, p.Proposal, true)
		if !settled || hx.srv.Docs.Len() != before+1 {
			t.Fatalf("ana's approval: settled %v (%q), docs %d", settled, msg, hx.srv.Docs.Len())
		}
		row.Note += fmt.Sprintf(" | bruno pressed: %q (settled=false) | ana pressed: %q", plain(brunoMsg), plain(msg))
		var written *docs.Doc
		for _, d := range hx.srv.Docs.List(docs.Filter{}) {
			if d.Header.Author == "ana@example.com" {
				written = &d
			}
		}
		if written == nil || !strings.Contains(written.Context.Body+written.Header.Title+written.Header.Description, "cent") {
			t.Fatalf("no document by ana about cents: %+v", written)
		}
		var proposeID, writeID string
		brunoChecked := false
		for _, ev := range hx.audit(start) {
			switch ev.Event {
			case "doc_check_create", "doc_check_update":
				if ev.User == "bruno@example.com" && ev.Decision == "deny" {
					brunoChecked = true
				}
			case "doc_reject_create", "doc_reject_update":
				t.Errorf("a refused rejection was recorded: %+v", ev)
			case "doc_propose_create", "doc_propose_update":
				proposeID, _ = ev.Caller["proposal_id"].(string)
				if ev.User != "ana@example.com" || ev.Decision != "propose" {
					t.Errorf("proposal event: %+v", ev)
				}
			case "doc_create", "doc_update":
				if ev.Decision == "allow" {
					writeID, _ = ev.Caller["proposal_id"].(string)
					if ev.User != "ana@example.com" || ev.Actor != "agent" || ev.Doc != written.ID {
						t.Errorf("write event: %+v", ev)
					}
				}
			}
		}
		if proposeID == "" || proposeID != writeID {
			t.Errorf("audit does not link proposal and write: propose %q, write %q", proposeID, writeID)
		}
		if !brunoChecked {
			t.Error("bruno's rejection press was not checked against the docs policy in the audit log")
		}
	})

	hx.scenario("5 chart", func(t *testing.T, row *e2eRow) {
		start := time.Now()
		res := hx.ask(e2eAna, "chat-s5", "Plot revenue by month for 2025.", turn)
		row.Answer = trim(plain(res.answer()), 300)
		if len(res.Images) != 1 {
			t.Fatalf("%d images reached the chat; tools %v", len(res.Images), hx.piUsage(start).Tools)
		}
		img := res.Images[0]
		cfg, err := png.DecodeConfig(bytes.NewReader(img.PNG))
		if err != nil {
			t.Fatalf("not a PNG: %v", err)
		}
		if cfg.Width != 1920 || cfg.Height != 1200 {
			t.Errorf("image is %dx%d, want 1920x1200", cfg.Width, cfg.Height)
		}
		if strings.TrimSpace(img.Text) == "" {
			t.Error("the image has no caption")
		}
		row.Note = fmt.Sprintf("PNG %dx%d, %d bytes, caption %q", cfg.Width, cfg.Height, len(img.PNG), plain(img.Text))
		charted := false
		for _, ev := range hx.audit(start) {
			if ev.Event == "agent_chart" && ev.Decision == "allow" && ev.User == "ana@example.com" && ev.Bytes == int64(len(img.PNG)) {
				charted = true
			}
		}
		if !charted {
			t.Error("no agent_chart audit event for the image")
		}
	})

	hx.scenario("6 slash message", func(t *testing.T, row *e2eRow) {
		res := hx.ask(e2eAna, "chat-s6", "/mcp", turn)
		first := plain(res.answer())
		if strings.TrimSpace(first) == "" || strings.Contains(first, "I finished without an answer") {
			t.Errorf("the slash message got no ordinary answer: %q", first)
		}
		// Unambiguous on purpose: a seeded document defines "active
		// customers", and a model asked only "how many customers" may
		// fairly ask which count is meant instead of answering.
		res = hx.ask(e2eAna, "chat-s6", "How many rows does the customers table have in total, counting every customer regardless of status?", turn)
		ans := plain(res.answer())
		row.Answer = trim(first, 200) + " || " + trim(ans, 200)
		if !hasNumber(ans, 62) {
			t.Errorf("the session is not usable after the slash message: %q", ans)
		}
	})

	hx.scenario("7 context and resume", func(t *testing.T, row *e2eRow) {
		chat := "chat-s7"
		a1 := plain(hx.ask(e2eAna, chat, "Using monthly_revenue: which month of 2025 had the highest revenue?", turn).answer())
		if !strings.Contains(a1, "November") && !strings.Contains(a1, "2025-11") && !strings.Contains(a1, "Nov") {
			t.Errorf("first answer lacks November: %q", a1)
		}
		a2 := plain(hx.ask(e2eAna, chat, "And the lowest one?", turn).answer())
		if !strings.Contains(a2, "February") && !strings.Contains(a2, "2025-02") && !strings.Contains(a2, "Feb") {
			t.Errorf("follow-up lacks February: %q", a2)
		}
		// Wait for the idle timeout (10s) to stop the process.
		deadline := time.Now().Add(60 * time.Second)
		for {
			if strings.Count(hx.logs.String(), "stopping idle conversation") > 0 && len(livePi(filepath.Join(hx.sessionDir, ""))) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the conversation was not stopped when idle; live: %v", livePi(hx.sessionDir))
			}
			time.Sleep(500 * time.Millisecond)
		}
		a3 := plain(hx.ask(e2eAna, chat, "What was the difference in euros between those two months?", turn).answer())
		want := e2eRevenue[10] - e2eRevenue[1]
		if !hasNumber(a3, want) {
			t.Errorf("after resuming, the answer lacks the difference %d: %q", want, a3)
		}
		// Pi runs in "/" but keeps the history in the conversation's own
		// directory (--session-dir), where the resumed process found it.
		if files, _ := filepath.Glob(filepath.Join(hx.sessionDir, "c*", "*.jsonl")); len(files) == 0 {
			t.Error("no Pi session file in a conversation directory")
		}
		row.Answer = trim(a1, 150) + " || " + trim(a2, 150) + " || " + trim(a3, 200)
	})

	if hx.stub != nil {
		hx.scenario("9 turn timeout", func(t *testing.T, row *e2eRow) {
			chat := "chat-s9"
			b, err := os.ReadFile(hx.agentPath)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(hx.agentPath, bytes.Replace(b, []byte("turn_timeout: 4m"), []byte("turn_timeout: 5s"), 1), 0o600)
			hx.rt.reload()
			defer func() { os.WriteFile(hx.agentPath, b, 0o600); hx.rt.reload() }()
			from := hx.ch.mark()
			hx.say(e2eAna, chat, "Please hang for a while.")
			deadline := time.Now().Add(60 * time.Second)
			timedOut := false
			for !timedOut && time.Now().Before(deadline) {
				for _, r := range hx.ch.since(from, target(chat)) {
					if strings.Contains(plain(r.Text), "taking too long") {
						timedOut = true
					}
				}
				time.Sleep(200 * time.Millisecond)
			}
			if !timedOut {
				t.Fatalf("no timeout message: %+v", hx.ch.since(from, target(chat)))
			}
			time.Sleep(3 * time.Second) // let Pi settle after the abort
			res := hx.ask(e2eAna, chat, "How many customers are there in total?", turn)
			ans := plain(res.answer())
			row.Answer = trim(ans, 300)
			if !hasNumber(ans, 62) {
				t.Errorf("the conversation is not usable after a timeout: %q (all: %+v)", ans, hx.ch.since(from, target(chat)))
			}
			if strings.Contains(hx.logs.String(), "pi did not stop after abort") {
				t.Error("pi had to be killed after the abort")
			}
		})
	}

	hx.scenario("10 message during a run", func(t *testing.T, row *e2eRow) {
		chat := "chat-s10"
		from := hx.ch.mark()
		hx.say(e2eAna, chat, "How many customers are there in total?")
		time.Sleep(700 * time.Millisecond) // the run is under way
		hx.say(e2eAna, chat, "And how many customers are there per region?")
		hx.waitTurn(from, target(chat), turn)
		// The second message may be answered in the same run or in one of
		// its own; wait for its numbers, then for the turn to settle.
		deadline := time.Now().Add(turn)
		var all string
		for {
			res, _, _ := hx.collect(from, target(chat))
			all = plain(res.answer())
			if hasNumber(all, e2eRegions["West"]) || time.Now().After(deadline) {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		res := hx.waitTurn(from, target(chat), turn)
		all = plain(res.answer())
		row.Answer = trim(all, 400)
		for r, n := range e2eRegions {
			if !hasNumber(all, n) {
				t.Errorf("the message written during the run was not answered (%s = %d): %q", r, n, all)
			}
		}
		if strings.Contains(all, "I finished without an answer") || strings.Contains(all, "went wrong") {
			t.Errorf("error message in the answers: %q", all)
		}
	})

	hx.scenario("8 unmapped person", func(t *testing.T, row *e2eRow) {
		start := time.Now()
		entries := func() int { e, _ := os.ReadDir(hx.sessionDir); return len(e) }
		before := entries()
		from := hx.ch.mark()
		hx.say(e2eStranger, "chat-s8", "How many customers are there per region?")
		hx.say(e2eStranger, "chat-s8", "Hello?")
		time.Sleep(3 * time.Second)
		hx.prompts -= 2 // never reached a model
		recs := hx.ch.since(from, target("chat-s8"))
		if len(recs) != 1 || recs[0].Kind != "send" || !strings.Contains(recs[0].Text, "can&#39;t help") && !strings.Contains(plain(recs[0].Text), "can't help") {
			t.Errorf("want exactly one refusal, got %+v", recs)
		}
		if len(recs) > 0 {
			row.Answer = plain(recs[0].Text)
		}
		if entries() != before {
			t.Error("a conversation directory was created for the unmapped person")
		}
		if u := hx.piUsage(start); u.Calls != 0 {
			t.Errorf("model called for the unmapped person: %+v", u)
		}
		for _, ev := range hx.audit(start) {
			if ev.Event == "query" {
				t.Errorf("query audited for the unmapped person: %+v", ev)
			}
		}
	})

	// Shut down as curral does and check that nothing is left behind.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hx.rt.shutdown(ctx)
	if live := livePi(hx.dir); len(live) > 0 {
		t.Errorf("processes left after shutdown: %v", live)
	}
	if e, err := os.ReadDir(filepath.Join(hx.sessionDir, ".run")); err == nil && len(e) > 0 {
		t.Errorf("run directories left after shutdown: %d", len(e))
	}
	_ = filepath.WalkDir(hx.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte(auth.AgentTokenPrefix)) {
			t.Errorf("a file holds an agent token: %s", p)
		}
		return nil
	})
	if strings.Contains(hx.logs.String(), auth.AgentTokenPrefix) {
		t.Error("an agent token reached the log")
	}
	if hx.stub != nil {
		for _, p := range hx.stub.Problems() {
			t.Errorf("stub model: %s", p)
		}
		if dump := os.Getenv("CURRAL_E2E_TOOLS_DUMP"); dump != "" {
			hx.stub.mu.Lock()
			b, _ := json.MarshalIndent(hx.stub.toolDefs, "", "  ")
			sys := hx.stub.system
			hx.stub.mu.Unlock()
			_ = os.WriteFile(dump, b, 0o600)
			_ = os.WriteFile(dump+".system.txt", []byte(sys), 0o600)
		}
	}
	if testing.Verbose() {
		t.Logf("operational log:\n%s", hx.logs.String())
	}
}

func (hx *e2eHarness) writeReport(model string) {
	var b strings.Builder
	fmt.Fprintf(&b, "model %s, %d messages to the agent\n", model, hx.prompts)
	var calls, in, out int
	var cost float64
	for _, r := range hx.report {
		status := "PASS"
		if !r.Pass {
			status = "FAIL"
		}
		fmt.Fprintf(&b, "%s %-26s %5.1fs calls=%d tokens=%d/%d cost=$%.4f tools=%v\n    answer: %s\n", status, r.Scenario, r.Seconds,
			r.ModelRuns, r.Input, r.Output, r.CostUSD, r.Tools, r.Answer)
		if r.Note != "" {
			fmt.Fprintf(&b, "    note: %s\n", r.Note)
		}
		calls += r.ModelRuns
		in += r.Input
		out += r.Output
		cost += r.CostUSD
	}
	fmt.Fprintf(&b, "total: %d model calls, %d input / %d output tokens, $%.4f\n", calls, in, out, cost)
	hx.t.Log("\n" + b.String())
	if p := os.Getenv("CURRAL_E2E_REPORT"); p != "" {
		j, _ := json.MarshalIndent(map[string]any{"model": model, "messages": hx.prompts, "scenarios": hx.report}, "", "  ")
		_ = os.WriteFile(p, j, 0o600)
	}
}
