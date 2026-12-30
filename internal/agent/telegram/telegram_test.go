//go:build agent

package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// testToken looks like a real token; every test checks it never reaches a
// log line, and the token tests check errors too.
const (
	testToken = "123456:SECRETtokenPART-abc_xyz"
	botID     = 999
)

// apiCall is one request the fake Bot API received.
type apiCall struct {
	Method   string
	JSON     map[string]any
	Form     map[string]string
	File     []byte
	FileName string
}

// fakeAPI emulates the Bot API methods the channel uses. respond, when set
// for a method, may answer instead of the default (status 0 falls through).
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	calls   []apiCall
	pending []map[string]any // updates not yet acknowledged
	history []map[string]any // every update ever pushed
	nextUID int64
	nextMID int64
	offsets []int64
	replay  bool // serve the whole history once, ignoring the offset
	respond map[string]func(c apiCall) (int, any)
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, nextUID: 100, nextMID: 1000, respond: map[string]func(apiCall) (int, any){}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	prefix := "/bot" + testToken + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeEnvelope(w, 404, map[string]any{"ok": false, "error_code": 404, "description": "Not Found"})
		return
	}
	c := apiCall{Method: strings.TrimPrefix(r.URL.Path, prefix)}
	mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch mt {
	case "application/json":
		_ = json.NewDecoder(r.Body).Decode(&c.JSON)
	case "multipart/form-data":
		c.Form = map[string]string{}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(p)
			if p.FileName() != "" {
				c.File, c.FileName = data, p.FileName()
				c.Form["file_field"] = p.FormName()
			} else {
				c.Form[p.FormName()] = string(data)
			}
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	fn := f.respond[c.Method]
	f.mu.Unlock()
	if fn != nil {
		if status, body := fn(c); status != 0 {
			writeEnvelope(w, status, body)
			return
		}
	}
	switch c.Method {
	case "getMe":
		writeOK(w, map[string]any{"id": botID, "is_bot": true, "username": "testbot"})
	case "getUpdates":
		writeOK(w, f.updates(r.Context(), int64(num(c.JSON["offset"]))))
	case "sendMessage", "sendPhoto":
		f.mu.Lock()
		f.nextMID++
		id := f.nextMID
		f.mu.Unlock()
		writeOK(w, map[string]any{"message_id": id})
	default:
		writeOK(w, true)
	}
}

// updates acknowledges everything below offset and returns the rest, after
// a short wait when there is nothing (a real long poll would wait longer).
func (f *fakeAPI) updates(ctx context.Context, offset int64) []map[string]any {
	f.mu.Lock()
	f.offsets = append(f.offsets, offset)
	if f.replay {
		f.replay = false
		out := append([]map[string]any(nil), f.history...)
		f.mu.Unlock()
		return out
	}
	var keep []map[string]any
	for _, u := range f.pending {
		if int64(num(u["update_id"])) >= offset {
			keep = append(keep, u)
		}
	}
	f.pending = keep
	out := append([]map[string]any(nil), keep...)
	f.mu.Unlock()
	if len(out) == 0 {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
		return []map[string]any{}
	}
	return out
}

// push queues updates (each a message or callback_query) and returns their
// ids.
func (f *fakeAPI) push(kind string, payloads ...map[string]any) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []int64
	for _, p := range payloads {
		f.nextUID++
		u := map[string]any{"update_id": float64(f.nextUID), kind: p}
		f.pending = append(f.pending, u)
		f.history = append(f.history, u)
		ids = append(ids, f.nextUID)
	}
	return ids
}

func (f *fakeAPI) callsOf(method string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeAPI) lastOffset() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.offsets) == 0 {
		return 0
	}
	return f.offsets[len(f.offsets)-1]
}

func (f *fakeAPI) setRespond(method string, fn func(apiCall) (int, any)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond[method] = fn
}

func writeOK(w http.ResponseWriter, result any) {
	writeEnvelope(w, 200, map[string]any{"ok": true, "result": result})
}

func writeEnvelope(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func apiErr(code int, desc string) map[string]any {
	return map[string]any{"ok": false, "error_code": code, "description": desc}
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

// syncBuffer collects log output from concurrent goroutines.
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

// recorder is a Handler that records what reaches it.
type recorder struct {
	msgs      chan agentapi.Incoming
	decisions chan decision
}

type decision struct {
	user, proposal string
	approve        bool
}

func newRecorder() *recorder {
	return &recorder{msgs: make(chan agentapi.Incoming, 100), decisions: make(chan decision, 100)}
}

func (r *recorder) AllowNotice(_, userID string) bool { return userID == "7" }

func (r *recorder) OnMessage(_ context.Context, _ agentapi.Channel, m agentapi.Incoming) {
	r.msgs <- m
}

// Users whose presses decide nothing: bystander at once, slowBystander
// only after slowDecision (an approval the backend then refuses).
const (
	bystander     = 66
	slowBystander = 77
	slowDecision  = 150 * time.Millisecond
)

// refusal is what a press that decides nothing gets back: HTML, like every
// text the handler hands a channel, and longer than an alert allows.
var refusal = "<b>Not applied</b>: not allowed &amp; " + strings.Repeat("ü", 300)

func (r *recorder) OnDecision(_ context.Context, _ agentapi.Channel, user, proposal string, approve bool) (string, bool) {
	r.decisions <- decision{user, proposal, approve}
	switch user {
	case fmt.Sprint(bystander):
		return refusal, false
	case fmt.Sprint(slowBystander):
		time.Sleep(slowDecision)
		return "Not applied: not allowed.", false
	}
	if approve {
		return "<b>Approved.</b>", true
	}
	return "Rejected.", true
}

// harness ties a Channel to a fake API, a captured log and a recorder of
// the sleeps Run asks for (which return at once).
type harness struct {
	f      *fakeAPI
	c      *Channel
	rec    *recorder
	log    *syncBuffer
	mu     sync.Mutex
	sleeps []time.Duration
	done   chan error
	cancel context.CancelFunc
}

func newHarness(t *testing.T, hc *http.Client) *harness {
	t.Helper()
	h := &harness{f: newFakeAPI(t), rec: newRecorder(), log: &syncBuffer{}}
	c, err := New(Config{
		Token:   testToken,
		APIBase: h.f.srv.URL,
		HTTP:    hc,
		Log:     slog.New(slog.NewTextHandler(h.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.pollTimeout = 0
	c.sleep = func(ctx context.Context, d time.Duration) error {
		h.mu.Lock()
		h.sleeps = append(h.sleeps, d)
		h.mu.Unlock()
		return ctx.Err()
	}
	h.c = c
	t.Cleanup(func() {
		if h.cancel != nil {
			h.cancel()
			<-h.done
		}
		if out := h.log.String(); strings.Contains(out, testToken) || strings.Contains(out, "SECRET") {
			t.Errorf("token in log output:\n%s", out)
		}
	})
	return h
}

// run starts Run in the background, as the Channel's user does.
func (h *harness) run() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan error, 1)
	go func() { h.done <- h.c.Run(ctx, h.rec) }()
}

func (h *harness) sleepsSeen() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]time.Duration(nil), h.sleeps...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func receive(t *testing.T, r *recorder) agentapi.Incoming {
	t.Helper()
	select {
	case m := <-r.msgs:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no message reached the handler")
		return agentapi.Incoming{}
	}
}

// waitPast waits until the channel acknowledged the update with this id,
// that is, has handled (or dropped) it.
func (h *harness) waitPast(t *testing.T, id int64) {
	t.Helper()
	waitFor(t, fmt.Sprintf("offset past update %d", id), func() bool { return h.f.lastOffset() > id })
}

func (h *harness) noMessage(t *testing.T) {
	t.Helper()
	select {
	case m := <-h.rec.msgs:
		t.Fatalf("unexpected message reached the handler: %+v", m)
	case <-time.After(20 * time.Millisecond):
	}
}

func privateMsg(id, from int64, text string) map[string]any {
	return map[string]any{
		"message_id": id, "from": map[string]any{"id": from, "is_bot": false, "first_name": "Someone"},
		"chat": map[string]any{"id": from, "type": "private"}, "text": text,
	}
}

func groupMsg(id, from int64, text string, entities ...map[string]any) map[string]any {
	m := map[string]any{
		"message_id": id, "from": map[string]any{"id": from, "is_bot": false, "first_name": "Someone"},
		"chat": map[string]any{"id": -100500, "type": "supergroup"}, "text": text,
	}
	if len(entities) > 0 {
		m["entities"] = entities
	}
	return m
}

func ent(typ string, offset, length int) map[string]any {
	return map[string]any{"type": typ, "offset": offset, "length": length}
}

func TestPrivateMessageDelivered(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	h.f.push("message", privateMsg(1, 7, "how many rows are there?"))
	got := receive(t, h.rec)
	want := agentapi.Incoming{
		Channel: agentapi.ChannelTelegram, UserID: "7", Direct: true,
		Text: "how many rows are there?", Reply: agentapi.Target{Chat: "7"},
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// allowed_updates asks for messages and button presses only.
	gu := h.f.callsOf("getUpdates")[0].JSON
	if fmt.Sprint(gu["allowed_updates"]) != "[message callback_query]" {
		t.Errorf("allowed_updates = %v", gu["allowed_updates"])
	}
}

func TestPrivateStartAndNonText(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	photo := privateMsg(2, 7, "")
	delete(photo, "text")
	photo["photo"] = []any{map[string]any{"file_id": "x"}}
	bot := privateMsg(3, 8, "hello")
	bot["from"].(map[string]any)["is_bot"] = true
	ids := h.f.push("message", privateMsg(1, 7, "/start"), photo, bot)
	h.waitPast(t, ids[2])
	waitFor(t, "two notes", func() bool { return len(h.f.callsOf("sendMessage")) == 2 })
	h.noMessage(t)
	texts := map[string]bool{}
	for _, c := range h.f.callsOf("sendMessage") {
		texts[c.JSON["text"].(string)] = true
		if c.JSON["chat_id"] != "7" {
			t.Errorf("note sent to %v", c.JSON["chat_id"])
		}
	}
	if !texts[escape(greeting)] || !texts[escape(textOnlyMsg)] {
		t.Errorf("notes = %v", texts)
	}
	// Other commands pass through as text.
	h.f.push("message", privateMsg(4, 7, "/help"))
	if got := receive(t, h.rec); got.Text != "/help" {
		t.Errorf("got %q", got.Text)
	}
}

func TestPrivateNoticesRequireMappingAndDoNotRetry(t *testing.T) {
	h := newHarness(t, nil)
	h.f.setRespond("sendMessage", func(apiCall) (int, any) {
		return 429, map[string]any{
			"ok": false, "error_code": 429, "parameters": map[string]any{"retry_after": 60},
		}
	})
	h.run()
	ids := h.f.push("message", privateMsg(1, 8, "/start"), privateMsg(2, 8, ""), privateMsg(3, 7, "/start"))
	h.waitPast(t, ids[2])
	waitFor(t, "rate-limited notice", func() bool { return len(h.f.callsOf("sendMessage")) >= 1 })
	h.noMessage(t)
	calls := h.f.callsOf("sendMessage")
	if len(calls) != 1 || calls[0].JSON["chat_id"] != "7" || len(h.sleepsSeen()) != 0 {
		t.Fatalf("unexpected notice requests or retries: %v, %v", calls, h.sleepsSeen())
	}
}

func TestGroupMention(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	ids := h.f.push("message",
		groupMsg(1, 7, "hello everyone"),
		groupMsg(2, 7, "ask @otherbot please", ent("mention", 4, 9)),
		// The name in the text without a mention entity (a URL, an email)
		// is not a mention.
		groupMsg(3, 7, "write to ops@testbot.example", ent("email", 9, 19)),
	)
	h.waitPast(t, ids[2])
	h.noMessage(t)

	// "😀" is two UTF-16 code units: the entity offsets count those.
	h.f.push("message", groupMsg(4, 7, "😀 @TestBot, count the rows", ent("mention", 3, 8)))
	got := receive(t, h.rec)
	want := agentapi.Incoming{
		Channel: agentapi.ChannelTelegram, UserID: "7", Direct: false,
		Text: "😀 count the rows", Reply: agentapi.Target{Chat: "-100500", Thread: ":4"},
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	h.f.push("message", groupMsg(5, 7, "@testbot count the rows", ent("mention", 0, 8)))
	if got := receive(t, h.rec); got.Text != "count the rows" {
		t.Errorf("got %q", got.Text)
	}
	h.f.push("message", groupMsg(6, 7, "/report@testbot weekly", ent("bot_command", 0, 15)))
	if got := receive(t, h.rec); got.Text != "/report weekly" {
		t.Errorf("got %q", got.Text)
	}
}

func TestGroupTextMentionAndReplyToBot(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	tm := ent("text_mention", 0, 6)
	tm["user"] = map[string]any{"id": botID, "is_bot": true, "first_name": "Helper"}
	h.f.push("message", groupMsg(1, 7, "Helper, what changed?", tm))
	if got := receive(t, h.rec); got.Text != "what changed?" || got.Reply.Thread != ":1" {
		t.Fatalf("got %+v", got)
	}

	// The bot answers in the chain of message 1; a reply to that answer
	// continues the same chain.
	ref, err := h.c.Send(context.Background(), agentapi.Target{Chat: "-100500", Thread: ":1"}, "the answer")
	if err != nil {
		t.Fatal(err)
	}
	sm := h.f.callsOf("sendMessage")[0].JSON
	if rp, _ := sm["reply_parameters"].(map[string]any); num(rp["message_id"]) != 1 {
		t.Errorf("answer not attached to the question: %v", sm["reply_parameters"])
	}
	var refID int64
	fmt.Sscan(ref, &refID)
	reply := groupMsg(2, 8, "and last week?")
	reply["reply_to_message"] = map[string]any{
		"message_id": refID, "from": map[string]any{"id": botID, "is_bot": true}, "chat": map[string]any{"id": -100500, "type": "supergroup"},
	}
	h.f.push("message", reply)
	if got := receive(t, h.rec); got.Text != "and last week?" || got.UserID != "8" || got.Reply.Thread != ":1" {
		t.Fatalf("got %+v", got)
	}

	// A reply to another person is not for the bot.
	other := groupMsg(3, 8, "agreed")
	other["reply_to_message"] = map[string]any{"message_id": 1, "from": map[string]any{"id": 7}}
	ids := h.f.push("message", other)
	h.waitPast(t, ids[0])
	h.noMessage(t)
}

func TestForumTopic(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	// Messages in a topic reply to the topic's first message, which the
	// bot created here: that is not a reply to the bot.
	m := groupMsg(20, 7, "just chatting")
	m["is_topic_message"], m["message_thread_id"] = true, 10
	m["reply_to_message"] = map[string]any{"message_id": 10, "from": map[string]any{"id": botID, "is_bot": true}}
	ids := h.f.push("message", m)
	h.waitPast(t, ids[0])
	h.noMessage(t)

	m = groupMsg(21, 7, "@testbot hi", ent("mention", 0, 8))
	m["is_topic_message"], m["message_thread_id"] = true, 10
	h.f.push("message", m)
	got := receive(t, h.rec)
	if got.Reply.Thread != "10:21" {
		t.Fatalf("thread = %q", got.Reply.Thread)
	}
	if _, err := h.c.Send(context.Background(), got.Reply, "hello"); err != nil {
		t.Fatal(err)
	}
	sm := h.f.callsOf("sendMessage")[0].JSON
	if num(sm["message_thread_id"]) != 10 {
		t.Errorf("message_thread_id = %v", sm["message_thread_id"])
	}
}

func TestOffsetAdvancesNoRedelivery(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	ids := h.f.push("message", privateMsg(1, 7, "one"), privateMsg(2, 7, "two"), privateMsg(3, 7, "three"))
	for range 3 {
		receive(t, h.rec)
	}
	h.waitPast(t, ids[2])
	if got := h.f.lastOffset(); got != ids[2]+1 {
		t.Errorf("offset = %d, want %d", got, ids[2]+1)
	}
	// A misbehaving server sending everything again is ignored.
	h.f.mu.Lock()
	h.f.replay = true
	n := len(h.f.offsets)
	h.f.mu.Unlock()
	waitFor(t, "two more polls", func() bool {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		return len(h.f.offsets) >= n+2
	})
	h.noMessage(t)
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	for i := 1; i < len(h.f.offsets); i++ {
		if h.f.offsets[i] < h.f.offsets[i-1] {
			t.Fatalf("offset went back: %v", h.f.offsets)
		}
	}
}

func TestRetryAfterHonoured(t *testing.T) {
	h := newHarness(t, nil)
	var once sync.Once
	h.f.setRespond("getUpdates", func(apiCall) (int, any) {
		status := 0
		once.Do(func() { status = 429 })
		if status == 0 {
			return 0, nil
		}
		e := apiErr(429, "Too Many Requests: retry after 7")
		e["parameters"] = map[string]any{"retry_after": 7}
		return 429, e
	})
	h.run()
	h.f.push("message", privateMsg(1, 7, "hi"))
	receive(t, h.rec)
	if s := h.sleepsSeen(); len(s) == 0 || s[0] != 7*time.Second {
		t.Fatalf("sleeps = %v, want 7s first", s)
	}

	// Sends wait it out too.
	var sendOnce sync.Once
	h.f.setRespond("sendMessage", func(apiCall) (int, any) {
		status := 0
		sendOnce.Do(func() { status = 429 })
		if status == 0 {
			return 0, nil
		}
		e := apiErr(429, "Too Many Requests: retry after 3")
		e["parameters"] = map[string]any{"retry_after": 3}
		return 429, e
	})
	if _, err := h.c.Send(context.Background(), agentapi.Target{Chat: "7"}, "answer"); err != nil {
		t.Fatal(err)
	}
	if s := h.sleepsSeen(); s[len(s)-1] != 3*time.Second {
		t.Errorf("sleeps = %v", s)
	}
}

func TestUnauthorizedIsPermanent(t *testing.T) {
	for _, method := range []string{"getMe", "getUpdates"} {
		t.Run(method, func(t *testing.T) {
			h := newHarness(t, nil)
			h.f.setRespond(method, func(apiCall) (int, any) { return 401, apiErr(401, "Unauthorized") })
			err := h.c.Run(context.Background(), h.rec)
			var ae *APIError
			if !errors.As(err, &ae) || ae.Code != 401 {
				t.Fatalf("err = %v, want a 401 APIError", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("token in error: %v", err)
			}
			if n := len(h.f.callsOf(method)); n != 1 {
				t.Errorf("%s called %d times", method, n)
			}
		})
	}
}

// flakyTransport fails its first n requests as a refused connection would.
type flakyTransport struct {
	mu sync.Mutex
	n  int
}

func (f *flakyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	fail := f.n > 0
	f.n--
	f.mu.Unlock()
	if fail {
		return nil, errors.New("dial tcp: connect: connection refused")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestNetworkErrorRetried(t *testing.T) {
	h := newHarness(t, &http.Client{Transport: &flakyTransport{n: 3}})
	h.run()
	h.f.push("message", privateMsg(1, 7, "hi"))
	receive(t, h.rec)
	s := h.sleepsSeen()
	if len(s) != 3 || s[0] != time.Second || s[1] != 2*time.Second || s[2] != 4*time.Second {
		t.Errorf("backoff = %v, want 1s 2s 4s", s)
	}
	if out := h.log.String(); !strings.Contains(out, "connection refused") {
		t.Errorf("failure not logged:\n%s", out)
	}
}

func TestServerErrorRetried(t *testing.T) {
	h := newHarness(t, nil)
	var n int
	var mu sync.Mutex
	h.f.setRespond("getUpdates", func(apiCall) (int, any) {
		mu.Lock()
		defer mu.Unlock()
		if n++; n <= 2 {
			return 502, "<html>bad gateway</html>"
		}
		return 0, nil
	})
	h.run()
	h.f.push("message", privateMsg(1, 7, "hi"))
	receive(t, h.rec)
	if s := h.sleepsSeen(); len(s) < 2 {
		t.Errorf("sleeps = %v", s)
	}
}

func TestWebhookConflict(t *testing.T) {
	h := newHarness(t, nil)
	var once sync.Once
	h.f.setRespond("getUpdates", func(apiCall) (int, any) {
		status := 0
		once.Do(func() { status = 409 })
		if status == 0 {
			return 0, nil
		}
		return 409, apiErr(409, "Conflict: can't use getUpdates method while webhook is active; use deleteWebhook to delete the webhook first")
	})
	h.run()
	h.f.push("message", privateMsg(1, 7, "hi"))
	receive(t, h.rec)
	if n := len(h.f.callsOf("deleteWebhook")); n != 1 {
		t.Errorf("deleteWebhook called %d times", n)
	}
	if !strings.Contains(h.log.String(), "webhook") {
		t.Error("webhook deletion not reported")
	}

	// Without a webhook conflict, deleteWebhook is never called.
	h2 := newHarness(t, nil)
	h2.run()
	h2.f.push("message", privateMsg(1, 7, "hi"))
	receive(t, h2.rec)
	if n := len(h2.f.callsOf("deleteWebhook")); n != 0 {
		t.Errorf("deleteWebhook called %d times", n)
	}
}

func TestWebhookComesBackIsPermanent(t *testing.T) {
	h := newHarness(t, nil)
	h.f.setRespond("getUpdates", func(apiCall) (int, any) {
		return 409, apiErr(409, "Conflict: can't use getUpdates method while webhook is active")
	})
	err := h.c.Run(context.Background(), h.rec)
	if err == nil || !strings.Contains(err.Error(), "webhook") {
		t.Fatalf("err = %v", err)
	}
	if n := len(h.f.callsOf("deleteWebhook")); n != 1 {
		t.Errorf("deleteWebhook called %d times", n)
	}
}

// balanced reports whether every tag opened in s is closed, in order.
func balanced(s string) bool {
	var stack []string
	for _, t := range tokenize(s) {
		switch {
		case t.tag == "":
		case !t.end:
			stack = append(stack, t.tag)
		case len(stack) == 0 || stack[len(stack)-1] != t.tag:
			return false
		default:
			stack = stack[:len(stack)-1]
		}
	}
	return len(stack) == 0
}

func TestSplitHTMLAroundPre(t *testing.T) {
	var rows strings.Builder
	for i := range 30 {
		fmt.Fprintf(&rows, "row %02d & value\n", i)
	}
	m := (&Channel{}).Markup()
	src := "Result:\n" + m.Pre(rows.String()) + "\n" + m.Bold("done")
	parts := splitHTML(src, 80)
	if len(parts) < 3 {
		t.Fatalf("got %d parts", len(parts))
	}
	var joined strings.Builder
	for i, p := range parts {
		if n := visibleLen(p); n > 80 {
			t.Errorf("part %d has %d characters", i, n)
		}
		if !balanced(p) {
			t.Errorf("part %d unbalanced: %q", i, p)
		}
		if i > 0 && i < len(parts)-1 && !strings.HasPrefix(p, "<pre>") {
			t.Errorf("part %d does not reopen the block: %q", i, p)
		}
		// Every cut is at a line break, inside the block too.
		if i < len(parts)-1 && !strings.HasSuffix(strings.TrimSuffix(p, "</pre>"), "\n") {
			t.Errorf("part %d not cut at a line: %q", i, p)
		}
		joined.WriteString(plainText(p))
	}
	if joined.String() != plainText(src) {
		t.Errorf("text changed by splitting:\n%q\n%q", joined.String(), plainText(src))
	}
}

func TestSplitHTMLLongLineAndUTF16(t *testing.T) {
	// 3000 emoji: 3000 runes, 6000 UTF-16 units, the length Telegram counts.
	src := strings.Repeat("😀", 3000)
	parts := splitHTML(src, maxText)
	if len(parts) != 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	for _, p := range parts {
		if utf16Len(p) > maxText {
			t.Errorf("part of %d units", utf16Len(p))
		}
	}
	// A long line with entities is never cut inside one.
	src = strings.Repeat("a&amp;", 50)
	for _, p := range splitHTML(src, 7) {
		if plainText(p) == p && strings.Contains(p, "&") {
			t.Errorf("entity cut: %q", p)
		}
		if visibleLen(p) > 7 {
			t.Errorf("part too long: %q", p)
		}
	}
	if splitHTML("  \n <b> </b>", 10) != nil {
		t.Error("blank text should give no parts")
	}
}

func TestSendLongTextSplitsAroundPre(t *testing.T) {
	h := newHarness(t, nil)
	var rows strings.Builder
	for i := range 400 {
		fmt.Fprintf(&rows, "%04d | some <value> here\n", i)
	}
	m := h.c.Markup()
	text := m.Bold("Rows") + "\n" + m.Pre(rows.String()) + "\nThat is all."
	ref, err := h.c.Send(context.Background(), agentapi.Target{Chat: "7"}, text)
	if err != nil {
		t.Fatal(err)
	}
	calls := h.f.callsOf("sendMessage")
	if len(calls) < 2 {
		t.Fatalf("sent %d messages", len(calls))
	}
	for i, c := range calls {
		p := c.JSON["text"].(string)
		if visibleLen(p) > maxText || !balanced(p) || c.JSON["parse_mode"] != "HTML" {
			t.Errorf("message %d: %d characters, balanced %v, parse_mode %v", i, visibleLen(p), balanced(p), c.JSON["parse_mode"])
		}
		if i > 0 && !strings.HasPrefix(p, "<pre>") {
			t.Errorf("message %d does not reopen the block", i)
		}
	}
	if ref != fmt.Sprint(1000+len(calls)) {
		t.Errorf("ref = %q, want the last message", ref)
	}
}

func TestMarkupRejectedFallsBackToPlainText(t *testing.T) {
	h := newHarness(t, nil)
	reject := func(c apiCall) (int, any) {
		if c.JSON["parse_mode"] == "HTML" {
			return 400, apiErr(400, `Bad Request: can't parse entities: Unsupported start tag "foo" at byte offset 22`)
		}
		return 0, nil
	}
	h.f.setRespond("sendMessage", reject)
	h.f.setRespond("editMessageText", reject)
	ref, err := h.c.Send(context.Background(), agentapi.Target{Chat: "7"}, "<b>Total</b> &amp; <foo>rest")
	if err != nil {
		t.Fatal(err)
	}
	calls := h.f.callsOf("sendMessage")
	if len(calls) != 2 {
		t.Fatalf("sent %d times", len(calls))
	}
	if _, has := calls[1].JSON["parse_mode"]; has || calls[1].JSON["text"] != "Total & rest" {
		t.Errorf("fallback = %v", calls[1].JSON)
	}
	if err := h.c.Edit(context.Background(), agentapi.Target{Chat: "7"}, ref, "<i>x</i> <foo>"); err != nil {
		t.Fatal(err)
	}
	if e := h.f.callsOf("editMessageText"); len(e) != 2 || e[1].JSON["text"] != "x " {
		t.Errorf("edit fallback = %v", e)
	}
	// Link previews stay off on the plain-text retries too: a link the
	// model wrote must never be fetched by Telegram.
	for _, c := range append(h.f.callsOf("sendMessage"), h.f.callsOf("editMessageText")...) {
		lp, _ := c.JSON["link_preview_options"].(map[string]any)
		if lp["is_disabled"] != true {
			t.Errorf("%s without link previews disabled: %v", c.Method, c.JSON)
		}
	}
}

func TestEdit(t *testing.T) {
	h := newHarness(t, nil)
	h.f.setRespond("editMessageText", func(apiCall) (int, any) {
		return 400, apiErr(400, "Bad Request: message is not modified: specified new message content and reply markup are exactly the same")
	})
	if err := h.c.Edit(context.Background(), agentapi.Target{Chat: "7"}, "55", "same"); err != nil {
		t.Errorf("not modified is not an error: %v", err)
	}
	if err := h.c.Edit(context.Background(), agentapi.Target{Chat: "7"}, "abc", "x"); err == nil {
		t.Error("bad ref accepted")
	}
	h.f.setRespond("editMessageText", nil)
	long := strings.Repeat("line of text\n", 500)
	if err := h.c.Edit(context.Background(), agentapi.Target{Chat: "7"}, "55", long); err != nil {
		t.Fatal(err)
	}
	e := h.f.callsOf("editMessageText")
	if last := e[len(e)-1].JSON; num(last["message_id"]) != 55 {
		t.Errorf("edit = %v", last)
	}
	if n := len(h.f.callsOf("sendMessage")); n == 0 {
		t.Error("the overflow of a long edit was not sent")
	}
}

func TestSendImage(t *testing.T) {
	h := newHarness(t, nil)
	png := []byte("\x89PNG\r\n\x1a\nfake image bytes")
	err := h.c.SendImage(context.Background(), agentapi.Target{Chat: "-100500", Thread: "5:77"}, png, "<b>Revenue</b> by month")
	if err != nil {
		t.Fatal(err)
	}
	c := h.f.callsOf("sendPhoto")[0]
	if !bytes.Equal(c.File, png) || c.FileName != "chart.png" || c.Form["file_field"] != "photo" {
		t.Errorf("file = %q %q %q", c.File, c.FileName, c.Form["file_field"])
	}
	if c.Form["chat_id"] != "-100500" || c.Form["message_thread_id"] != "5" ||
		c.Form["caption"] != "<b>Revenue</b> by month" || c.Form["parse_mode"] != "HTML" ||
		!strings.Contains(c.Form["reply_parameters"], `"message_id":77`) {
		t.Errorf("form = %v", c.Form)
	}

	// A caption past 1024 characters continues in a message.
	caption := strings.Repeat("a long explanation line\n", 80) // 1920 characters
	if err := h.c.SendImage(context.Background(), agentapi.Target{Chat: "7"}, png, caption); err != nil {
		t.Fatal(err)
	}
	c = h.f.callsOf("sendPhoto")[1]
	if n := utf16Len(c.Form["caption"]); n > maxCaption || n < 900 {
		t.Errorf("caption of %d characters", n)
	}
	sm := h.f.callsOf("sendMessage")
	if len(sm) != 1 || c.Form["caption"]+sm[0].JSON["text"].(string) != caption {
		t.Errorf("overflow not sent intact (%d messages)", len(sm))
	}
}

func TestProposalAndDecisions(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	ctx := context.Background()
	if err := h.c.SendProposal(ctx, agentapi.Target{Chat: "7"}, strings.Repeat("x", 63), "too long"); err == nil {
		t.Error("an id past the callback_data limit was accepted")
	}
	for i, approve := range []bool{true, false} {
		id := fmt.Sprintf("prop%d", i)
		if err := h.c.SendProposal(ctx, agentapi.Target{Chat: "7"}, id, "<b>Save</b> document"); err != nil {
			t.Fatal(err)
		}
		sm := h.f.callsOf("sendMessage")
		kb := sm[len(sm)-1].JSON["reply_markup"].(map[string]any)["inline_keyboard"].([]any)
		row := kb[0].([]any)
		if len(kb) != 1 || len(row) != 2 ||
			row[0].(map[string]any)["callback_data"] != "a:"+id || row[0].(map[string]any)["text"] != "Approve" ||
			row[1].(map[string]any)["callback_data"] != "r:"+id || row[1].(map[string]any)["text"] != "Reject" {
			t.Fatalf("keyboard = %v", kb)
		}
		msgID := 1000 + len(sm)
		data := "r:" + id
		if approve {
			data = "a:" + id
		}
		h.f.push("callback_query", map[string]any{
			"id": fmt.Sprint("cb", i), "from": map[string]any{"id": 7, "is_bot": false}, "data": data,
			"message": map[string]any{"message_id": msgID, "chat": map[string]any{"id": 7, "type": "private"}, "text": "Save document"},
		})
		select {
		case d := <-h.rec.decisions:
			if d != (decision{"7", id, approve}) {
				t.Errorf("decision = %+v", d)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no decision")
		}
		waitFor(t, "the decision edit", func() bool { return len(h.f.callsOf("editMessageText")) == i+1 })
		ans := h.f.callsOf("answerCallbackQuery")
		if len(ans) != i+1 || ans[i].JSON["callback_query_id"] != fmt.Sprint("cb", i) {
			t.Errorf("answerCallbackQuery = %v", ans)
		}
		e := h.f.callsOf("editMessageText")[i].JSON
		want := "<b>Save</b> document\n\nRejected."
		if approve {
			want = "<b>Save</b> document\n\n<b>Approved.</b>"
		}
		kbAfter, _ := e["reply_markup"].(map[string]any)
		if num(e["message_id"]) != float64(msgID) || e["text"] != want || kbAfter == nil || len(kbAfter["inline_keyboard"].([]any)) != 0 {
			t.Errorf("edit = %v", e)
		}
	}
}

func TestProposalCallbackMatchesItsMessage(t *testing.T) {
	h := newHarness(t, nil)
	h.run()
	if err := h.c.SendProposal(context.Background(), agentapi.Target{Chat: "7"}, "current", "Current proposal"); err != nil {
		t.Fatal(err)
	}
	press := func(query, data string, msgID int64, id string) {
		h.f.push("callback_query", map[string]any{
			"id": query, "from": map[string]any{"id": 7}, "data": data,
			"message": map[string]any{
				"message_id": msgID, "chat": map[string]any{"id": 7, "type": "private"}, "text": "Proposal",
				"reply_markup": inlineKeyboard{InlineKeyboard: [][]button{{{Text: "Approve", CallbackData: "a:" + id}}}},
			},
		})
	}
	press("wrong-cached", "a:other", 1001, "current")
	press("wrong-uncached", "a:other", 1002, "previous")
	waitFor(t, "both callbacks acknowledged", func() bool { return len(h.f.callsOf("answerCallbackQuery")) == 2 })
	select {
	case d := <-h.rec.decisions:
		t.Fatalf("mismatched callback reached the handler: %+v", d)
	default:
	}
	if edits := h.f.callsOf("editMessageText"); len(edits) != 0 {
		t.Fatalf("mismatched callback edited a proposal: %v", edits)
	}
	press("valid-uncached", "a:previous", 1002, "previous")
	select {
	case d := <-h.rec.decisions:
		if d != (decision{"7", "previous", true}) {
			t.Fatalf("wrong decision: %+v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("uncached matching callback did not reach the handler")
	}
	waitFor(t, "matching callback edit", func() bool { return len(h.f.callsOf("editMessageText")) == 1 })
}

// A press that decides nothing keeps the buttons and is shown to the
// presser alone, as an alert: plain text within Telegram's 200 characters.
func TestBystanderPressKeepsButtons(t *testing.T) {
	h := newHarness(t, nil)
	h.c.ackAfter = 30 * time.Millisecond
	h.run()
	ctx := context.Background()
	if err := h.c.SendProposal(ctx, agentapi.Target{Chat: "-100500"}, "prop", "<b>Save</b> document"); err != nil {
		t.Fatal(err)
	}
	msg := map[string]any{"message_id": 1001, "chat": map[string]any{"id": -100500, "type": "supergroup"}, "text": "Save document"}
	h.f.push("callback_query", map[string]any{
		"id": "cb-b", "from": map[string]any{"id": bystander, "is_bot": false, "first_name": "Bo"}, "data": "a:prop", "message": msg,
	})
	<-h.rec.decisions
	waitFor(t, "the alert", func() bool { return len(h.f.callsOf("answerCallbackQuery")) == 1 })
	a := h.f.callsOf("answerCallbackQuery")[0].JSON
	text, _ := a["text"].(string)
	if a["callback_query_id"] != "cb-b" || a["show_alert"] != true || !strings.HasPrefix(text, "Not applied: not allowed & üü") ||
		!strings.HasSuffix(text, "…") || utf16Len(text) > maxAlert {
		t.Errorf("answerCallbackQuery = %v (%d UTF-16 units)", a, utf16Len(text))
	}

	// Slower than ackAfter: the spinner is stopped first, and the outcome,
	// too late for an alert, goes to the chat naming the presser.
	h.f.push("callback_query", map[string]any{
		"id": "cb-s", "from": map[string]any{"id": slowBystander, "is_bot": false, "first_name": "<Sam>"}, "data": "a:prop", "message": msg,
	})
	<-h.rec.decisions
	waitFor(t, "the reply", func() bool { return len(h.f.callsOf("sendMessage")) == 2 })
	ans := h.f.callsOf("answerCallbackQuery")
	if len(ans) != 2 || ans[1].JSON["callback_query_id"] != "cb-s" || ans[1].JSON["text"] != nil {
		t.Errorf("answerCallbackQuery = %v", ans)
	}
	reply := h.f.callsOf("sendMessage")[1].JSON
	if reply["text"] != `<a href="tg://user?id=77">&lt;Sam&gt;</a>: Not applied: not allowed.` || reply["parse_mode"] != "HTML" {
		t.Errorf("reply = %v", reply)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(h.f.callsOf("editMessageText")); n != 0 {
		t.Fatalf("a press that decided nothing replaced the buttons (%d edits)", n)
	}
}

func TestTokenNeverLeaks(t *testing.T) {
	// A refused connection (whose *url.Error spells out the URL), a proxy
	// error page, then a refused token.
	h := newHarness(t, &http.Client{Transport: &flakyTransport{n: 1}})
	var n int
	var mu sync.Mutex
	h.f.setRespond("getMe", func(apiCall) (int, any) {
		mu.Lock()
		defer mu.Unlock()
		if n++; n == 1 {
			return 500, "oops"
		}
		return 401, apiErr(401, "Unauthorized")
	})
	err := h.c.Run(context.Background(), h.rec)
	if err == nil {
		t.Fatal("Run succeeded")
	}
	if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("token in error: %v", err)
	}
	if !strings.Contains(h.log.String(), "connection refused") {
		t.Errorf("expected the network failure in the log:\n%s", h.log.String())
	}

	// Send failures, network and API alike.
	h2 := newHarness(t, &http.Client{Transport: &flakyTransport{n: 1}})
	_, err = h2.c.Send(context.Background(), agentapi.Target{Chat: "7"}, "x")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
	// A server timing out the request.
	h3 := newHarness(t, &http.Client{Timeout: time.Nanosecond})
	err = h3.c.SendImage(context.Background(), agentapi.Target{Chat: "7"}, []byte("png"), "c")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

func TestNewValidates(t *testing.T) {
	for _, cfg := range []Config{
		{},
		{Token: "no-colon"},
		{Token: "1:abc/def"},
		{Token: "1:abc", APIBase: "not a url"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) accepted", cfg)
		}
	}
	c, err := New(Config{Token: "1:abc"})
	if err != nil || c.base != DefaultAPIBase || c.Name() != agentapi.ChannelTelegram {
		t.Errorf("New = %v, %v", c, err)
	}
}

func TestThreadFormat(t *testing.T) {
	for _, tc := range []struct {
		topic, reply int64
		s            string
	}{{0, 0, ""}, {42, 0, "42"}, {0, 7, ":7"}, {42, 7, "42:7"}} {
		if got := formatThread(tc.topic, tc.reply); got != tc.s {
			t.Errorf("formatThread(%d, %d) = %q", tc.topic, tc.reply, got)
		}
		topic, reply, err := parseThread(tc.s)
		if err != nil || topic != tc.topic || reply != tc.reply {
			t.Errorf("parseThread(%q) = %d, %d, %v", tc.s, topic, reply, err)
		}
	}
	if _, _, err := parseThread("x:1"); err == nil {
		t.Error("bad thread accepted")
	}
}
