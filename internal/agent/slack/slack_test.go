//go:build agent

package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lucasapassos/curral/internal/agentapi"
)

const (
	testAppToken = "xapp-1-A111-secretapp"
	testBotToken = "xoxb-111-222-secretbot"
	testTicket   = "secretticket"
)

// call is one Web API request the fake received.
type call struct {
	method string
	auth   string
	form   url.Values
}

// fakeSlack emulates the Web API and the Socket Mode endpoint.
type fakeSlack struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	calls   []call
	opens   int
	ts      int
	upload  []byte
	replies map[string]func(w http.ResponseWriter) bool // per method; true if it answered

	conns chan *sock
}

// sock is one Socket Mode connection, seen from the server side.
type sock struct {
	c    *websocket.Conn
	acks chan string
}

func newFake(t *testing.T) *fakeSlack {
	f := &fakeSlack{t: t, replies: map[string]func(http.ResponseWriter) bool{}, conns: make(chan *sock, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", f.api)
	mux.HandleFunc("/upload/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.upload = b
		f.calls = append(f.calls, call{method: "upload", auth: r.Header.Get("Authorization"),
			form: url.Values{"content-type": {r.Header.Get("Content-Type")}}})
		f.mu.Unlock()
		fmt.Fprintf(w, "OK - %d", len(b))
	})
	mux.HandleFunc("/ws", f.socket)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) reply(method string, fn func(w http.ResponseWriter) bool) {
	f.mu.Lock()
	f.replies[method] = fn
	f.mu.Unlock()
}

func (f *fakeSlack) api(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	r.ParseForm()
	f.mu.Lock()
	f.calls = append(f.calls, call{method: method, auth: r.Header.Get("Authorization"), form: r.PostForm})
	fn := f.replies[method]
	f.mu.Unlock()
	if fn != nil && fn(w) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "auth.test":
		fmt.Fprint(w, `{"ok":true,"user_id":"UBOT","bot_id":"BBOT"}`)
	case "apps.connections.open":
		f.mu.Lock()
		f.opens++
		f.mu.Unlock()
		fmt.Fprintf(w, `{"ok":true,"url":%q}`, "ws"+strings.TrimPrefix(f.srv.URL, "http")+"/ws?ticket="+testTicket)
	case "chat.postMessage":
		f.mu.Lock()
		f.ts++
		ts := f.ts
		f.mu.Unlock()
		fmt.Fprintf(w, `{"ok":true,"channel":"C1","ts":"1700000000.%06d"}`, ts)
	case "files.getUploadURLExternal":
		fmt.Fprintf(w, `{"ok":true,"upload_url":%q,"file_id":"F123"}`, f.srv.URL+"/upload/v1/abc")
	default:
		fmt.Fprint(w, `{"ok":true}`)
	}
}

func (f *fakeSlack) socket(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("ticket") != testTicket {
		http.Error(w, "bad ticket", http.StatusForbidden)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.Write(r.Context(), websocket.MessageText,
		[]byte(`{"type":"hello","num_connections":1,"connection_info":{"app_id":"A111"},"debug_info":{"host":"test","approximate_connection_time":3600}}`))
	s := &sock{c: c, acks: make(chan string, 64)}
	f.conns <- s
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var ack struct {
			EnvelopeID string `json:"envelope_id"`
		}
		json.Unmarshal(data, &ack)
		s.acks <- ack.EnvelopeID
	}
}

// callsTo returns the requests made to method so far.
func (f *fakeSlack) callsTo(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

// send pushes an envelope down a connection.
func (s *sock) send(t *testing.T, env any) {
	t.Helper()
	b, _ := json.Marshal(env)
	if err := s.c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatalf("socket write: %v", err)
	}
}

func (s *sock) wantAck(t *testing.T, id string) {
	t.Helper()
	select {
	case got := <-s.acks:
		if got != id {
			t.Fatalf("ack %q, want %q", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no ack for %s", id)
	}
}

// eventEnv wraps an event in an events_api envelope.
func eventEnv(envID, eventID string, ev map[string]any) map[string]any {
	return map[string]any{
		"envelope_id": envID,
		"type":        "events_api",
		"payload": map[string]any{
			"type":     "event_callback",
			"event_id": eventID,
			"event":    ev,
		},
		"accepts_response_payload": false,
	}
}

// recorder is a Handler that records what it is given.
type recorder struct {
	msgs      chan agentapi.Incoming
	decisions chan string
}

func newRecorder() *recorder {
	return &recorder{msgs: make(chan agentapi.Incoming, 16), decisions: make(chan string, 16)}
}

func (r *recorder) OnMessage(_ context.Context, _ agentapi.Channel, m agentapi.Incoming) {
	r.msgs <- m
}

// bystander is a user whose presses decide nothing.
const bystander = "U9"

func (r *recorder) OnDecision(_ context.Context, _ agentapi.Channel, user, id string, approve bool) (string, bool) {
	r.decisions <- fmt.Sprintf("%s %s %v", user, id, approve)
	if user == bystander {
		return "Only people who can use the agent can decide on this proposal.", false
	}
	if approve {
		return "Approved by &lt;@" + user + "&gt;", true
	}
	return "Rejected by &lt;@" + user + "&gt;", true
}

func (r *recorder) next(t *testing.T) agentapi.Incoming {
	t.Helper()
	select {
	case m := <-r.msgs:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no message delivered")
		return agentapi.Incoming{}
	}
}

// harness starts a channel against a fake and returns the first socket.
type harness struct {
	f    *fakeSlack
	ch   *Channel
	rec  *recorder
	logs *bytes.Buffer
	done chan error
	sock *sock
}

func newChannel(t *testing.T, f *fakeSlack, logs *bytes.Buffer) *Channel {
	t.Helper()
	ch, err := New(Config{
		AppToken: testAppToken,
		BotToken: testBotToken,
		APIBase:  f.srv.URL + "/api",
		Log:      slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	ch.minBackoff = 10 * time.Millisecond
	return ch
}

func start(t *testing.T) *harness {
	t.Helper()
	h := &harness{f: newFake(t), rec: newRecorder(), logs: &bytes.Buffer{}, done: make(chan error, 1)}
	h.ch = newChannel(t, h.f, h.logs)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { h.done <- h.ch.Run(ctx, h.rec) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	select {
	case h.sock = <-h.f.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no socket connection")
	}
	return h
}

func TestNewValidatesTokens(t *testing.T) {
	if _, err := New(Config{AppToken: "xoxb-1", BotToken: "xoxb-2"}); err == nil {
		t.Error("bot token accepted as app token")
	}
	_, err := New(Config{AppToken: "xapp-1", BotToken: "xoxp-secretuser"})
	if err == nil {
		t.Fatal("user token accepted as bot token")
	}
	if strings.Contains(err.Error(), "secretuser") {
		t.Errorf("error leaks the token: %v", err)
	}
}

func TestDirectMessageAcknowledgedAndDelivered(t *testing.T) {
	h := start(t)
	h.sock.send(t, eventEnv("env-1", "Ev1", map[string]any{
		"type": "message", "channel_type": "im", "channel": "D1", "user": "U1",
		"text": "how many rows in table_a?", "ts": "1.000100",
	}))
	h.sock.wantAck(t, "env-1")
	m := h.rec.next(t)
	want := agentapi.Incoming{Channel: "slack", UserID: "U1", Direct: true,
		Text: "how many rows in table_a?", Reply: agentapi.Target{Chat: "D1"}}
	if m != want {
		t.Errorf("got %+v, want %+v", m, want)
	}

	// Inside a DM thread the answer stays in that thread.
	h.sock.send(t, eventEnv("env-2", "Ev2", map[string]any{
		"type": "message", "channel_type": "im", "channel": "D1", "user": "U1",
		"text": "and table_b?", "ts": "1.000300", "thread_ts": "1.000100",
	}))
	if m := h.rec.next(t); m.Reply.Thread != "1.000100" {
		t.Errorf("DM thread reply target %+v", m.Reply)
	}
}

func TestMentionStrippedAndThreaded(t *testing.T) {
	h := start(t)
	h.sock.send(t, eventEnv("env-1", "Ev1", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "U2",
		"text": "<@UBOT> total by month?", "ts": "2.000100",
	}))
	h.sock.wantAck(t, "env-1")
	m := h.rec.next(t)
	want := agentapi.Incoming{Channel: "slack", UserID: "U2", Direct: false,
		Text: "total by month?", Reply: agentapi.Target{Chat: "C1", Thread: "2.000100"}}
	if m != want {
		t.Errorf("got %+v, want %+v", m, want)
	}

	// A mention inside an existing thread answers in that thread.
	h.sock.send(t, eventEnv("env-2", "Ev2", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "U2",
		"text": "<@UBOT|bot> and by year?", "ts": "2.000500", "thread_ts": "2.000100",
	}))
	if m := h.rec.next(t); m.Text != "and by year?" || m.Reply.Thread != "2.000100" {
		t.Errorf("threaded mention %+v", m)
	}
}

func TestIgnoredMessages(t *testing.T) {
	h := start(t)
	dm := func(extra map[string]any) map[string]any {
		ev := map[string]any{"type": "message", "channel_type": "im", "channel": "D1", "user": "U1", "text": "hi", "ts": "3.1"}
		for k, v := range extra {
			ev[k] = v
		}
		return ev
	}
	ignored := []map[string]any{
		dm(map[string]any{"bot_id": "B9", "ts": "3.2"}),
		dm(map[string]any{"user": "UBOT", "ts": "3.3"}),
		dm(map[string]any{"subtype": "message_changed", "ts": "3.4"}),
		dm(map[string]any{"subtype": "bot_message", "ts": "3.5"}),
		dm(map[string]any{"text": "   ", "ts": "3.6"}),
		dm(map[string]any{"channel_type": "channel", "channel": "C1", "ts": "3.7"}),
		{"type": "app_mention", "channel": "C1", "user": "U1", "text": "<@UBOT>", "ts": "3.8"},
	}
	for i, ev := range ignored {
		id := fmt.Sprintf("env-%d", i)
		h.sock.send(t, eventEnv(id, "EvI"+id, ev))
		h.sock.wantAck(t, id) // ignored, but still acknowledged
	}
	h.sock.send(t, eventEnv("env-last", "EvLast", dm(map[string]any{"text": "sentinel", "ts": "3.9"})))
	if m := h.rec.next(t); m.Text != "sentinel" {
		t.Errorf("an ignored message was delivered: %+v", m)
	}
}

func TestDuplicateEventsDropped(t *testing.T) {
	h := start(t)
	ev := map[string]any{"type": "message", "channel_type": "im", "channel": "D1", "user": "U1", "text": "<@UBOT> hello", "ts": "4.1"}
	h.sock.send(t, eventEnv("env-1", "Ev1", ev))
	h.sock.send(t, eventEnv("env-2", "Ev1", ev)) // a retry: same event id
	mention := map[string]any{"type": "app_mention", "channel": "D1", "user": "U1", "text": "<@UBOT> hello", "ts": "4.1"}
	h.sock.send(t, eventEnv("env-3", "Ev2", mention)) // the same DM as app_mention
	for _, id := range []string{"env-1", "env-2", "env-3"} {
		h.sock.wantAck(t, id)
	}
	if m := h.rec.next(t); m.Text != "hello" || !m.Direct {
		t.Errorf("got %+v", m)
	}
	h.sock.send(t, eventEnv("env-4", "Ev3", map[string]any{"type": "message", "channel_type": "im", "channel": "D1", "user": "U1", "text": "sentinel", "ts": "4.2"}))
	if m := h.rec.next(t); m.Text != "sentinel" {
		t.Errorf("duplicate delivered: %+v", m)
	}
}

func TestDisconnectReconnects(t *testing.T) {
	h := start(t)
	for i, reason := range []string{"warning", "refresh_requested"} {
		h.sock.send(t, map[string]any{"type": "disconnect", "reason": reason, "debug_info": map[string]any{"host": "test"}})
		select {
		case h.sock = <-h.f.conns:
		case <-time.After(5 * time.Second):
			t.Fatalf("no reconnect after %s", reason)
		}
		h.f.mu.Lock()
		opens := h.f.opens
		h.f.mu.Unlock()
		if opens != i+2 {
			t.Errorf("apps.connections.open called %d times, want %d", opens, i+2)
		}
	}
	// The new connection works.
	h.sock.send(t, eventEnv("env-1", "Ev1", map[string]any{"type": "message", "channel_type": "im", "channel": "D1", "user": "U1", "text": "still there?", "ts": "5.1"}))
	h.sock.wantAck(t, "env-1")
	h.rec.next(t)
	for _, c := range h.f.callsTo("apps.connections.open") {
		if c.auth != "Bearer "+testAppToken {
			t.Errorf("apps.connections.open not called with the app token")
		}
	}
}

func TestPermanentAuthErrors(t *testing.T) {
	for _, tc := range []struct{ method, code string }{
		{"auth.test", "invalid_auth"},
		{"apps.connections.open", "not_allowed_token_type"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := newFake(t)
			f.reply(tc.method, func(w http.ResponseWriter) bool {
				fmt.Fprintf(w, `{"ok":false,"error":%q}`, tc.code)
				return true
			})
			var logs bytes.Buffer
			ch := newChannel(t, f, &logs)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := ch.Run(ctx, newRecorder())
			var ae *APIError
			if !errors.As(err, &ae) || ae.Code != tc.code {
				t.Fatalf("Run = %v, want permanent %s", err, tc.code)
			}
			if n := len(f.callsTo(tc.method)); n != 1 {
				t.Errorf("%s called %d times; a permanent error must not be retried", tc.method, n)
			}
			checkNoSecrets(t, err.Error()+logs.String())
		})
	}
}

func TestTransientErrorRetried(t *testing.T) {
	f := newFake(t)
	var n int
	f.reply("apps.connections.open", func(w http.ResponseWriter) bool {
		n++
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return false
	})
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ch.Run(ctx, newRecorder()) }()
	select {
	case <-f.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no connection after a transient error")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
	checkNoSecrets(t, logs.String())
}

func TestAPIErrorSurfaced(t *testing.T) {
	f := newFake(t)
	f.reply("chat.postMessage", func(w http.ResponseWriter) bool {
		fmt.Fprint(w, `{"ok":false,"error":"channel_not_found"}`)
		return true
	})
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	_, err := ch.Send(context.Background(), agentapi.Target{Chat: "C404"}, "hi")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "channel_not_found" || ae.Method != "chat.postMessage" {
		t.Fatalf("Send = %v", err)
	}
	checkNoSecrets(t, err.Error()+logs.String())
}

func TestRateLimitHonoured(t *testing.T) {
	f := newFake(t)
	var n int
	f.reply("chat.postMessage", func(w http.ResponseWriter) bool {
		n++
		if n == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		return false
	})
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	var waits []time.Duration
	ch.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	ref, err := ch.Send(context.Background(), agentapi.Target{Chat: "C1", Thread: "9.1"}, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 7*time.Second {
		t.Errorf("waits %v, want [7s]", waits)
	}
	calls := f.callsTo("chat.postMessage")
	if len(calls) != 2 || ref == "" {
		t.Fatalf("%d calls, ref %q", len(calls), ref)
	}
	c := calls[1]
	if c.form.Get("channel") != "C1" || c.form.Get("thread_ts") != "9.1" || c.form.Get("text") != "hello" || c.auth != "Bearer "+testBotToken {
		t.Errorf("postMessage params %v", c.form)
	}
}

func TestSendSplitsAndEdit(t *testing.T) {
	f := newFake(t)
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	long := strings.Repeat("line of text\n", 600) // ~7800 bytes
	ref, err := ch.Send(context.Background(), agentapi.Target{Chat: "C1"}, long)
	if err != nil {
		t.Fatal(err)
	}
	calls := f.callsTo("chat.postMessage")
	if len(calls) < 3 {
		t.Fatalf("%d parts, want 3", len(calls))
	}
	if ref != fmt.Sprintf("1700000000.%06d", len(calls)) {
		t.Errorf("ref %q is not the last part's ts", ref)
	}
	for _, c := range calls {
		if len(c.form.Get("text")) > maxLen {
			t.Errorf("part of %d bytes", len(c.form.Get("text")))
		}
	}
	if err := ch.Edit(context.Background(), agentapi.Target{Chat: "C1"}, ref, long); err != nil {
		t.Fatal(err)
	}
	up := f.callsTo("chat.update")[0].form
	if up.Get("ts") != ref || up.Get("channel") != "C1" || len(up.Get("text")) > maxLen || !strings.HasSuffix(up.Get("text"), "…") {
		t.Errorf("chat.update %v", up)
	}
}

func TestSplitAroundPreBlock(t *testing.T) {
	m := markup()
	before := strings.Repeat("intro line\n", 20)
	block := m.Pre(strings.Repeat("col_a | col_b\n", 30))
	text := before + block + "\nafter"
	max := len(before) + len(block)/2
	parts := split(text, max)
	if len(parts) < 2 {
		t.Fatalf("not split: %d parts", len(parts))
	}
	for i, p := range parts {
		if len(p) > max {
			t.Errorf("part %d has %d bytes, max %d", i, len(p), max)
		}
		if strings.Count(p, fence)%2 != 0 {
			t.Errorf("part %d leaves a pre block open:\n%s", i, p)
		}
	}
	// The block fits a part on its own, so it moved whole to the next part.
	if !strings.Contains(parts[1], block) {
		t.Errorf("pre block was cut although it fits a part")
	}

	// A block bigger than a part is closed and reopened, never left open.
	huge := m.Pre(strings.Repeat("0123456789abcdef\n", 100))
	parts = split("head\n"+huge+"\ntail", 300)
	var body strings.Builder
	for i, p := range parts {
		if len(p) > 300 || strings.Count(p, fence)%2 != 0 {
			t.Errorf("part %d: %d bytes, %d fences", i, len(p), strings.Count(p, fence))
		}
		body.WriteString(strings.NewReplacer(fence+"\n", "", "\n"+fence, "", fence, "").Replace(p))
	}
	if got := strings.Count(body.String(), "0123456789abcdef"); got != 100 {
		t.Errorf("%d table lines survived, want 100", got)
	}
}

func TestMarkup(t *testing.T) {
	m := markup()
	if got := m.Escape("a < b && c > <!channel>"); got != "a &lt; b &amp;&amp; c &gt; &lt;!channel&gt;" {
		t.Errorf("Escape = %q", got)
	}
	if got := m.Bold("x"); got != "*x*" {
		t.Errorf("Bold = %q", got)
	}
	if got := m.Code("a`b"); strings.Count(got, "`") != 2 {
		t.Errorf("Code = %q", got)
	}
	for _, in := range []string{"```", "x ``` y", "``````", "````````", "a<b"} {
		got := m.Pre(in)
		inner := strings.TrimSuffix(strings.TrimPrefix(got, fence+"\n"), "\n"+fence)
		if strings.Contains(inner, fence) || strings.Contains(inner, "<") {
			t.Errorf("Pre(%q) = %q", in, got)
		}
	}
	if m.MaxLen != maxLen || maxLen >= 4000 {
		t.Errorf("MaxLen %d", m.MaxLen)
	}
}

// The caption is an ordinary message with previews off, posted after the
// upload and before the share, never the share's initial_comment (which
// has no unfurl option).
func TestSendImageUploadFlow(t *testing.T) {
	f := newFake(t)
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	png := []byte("\x89PNG\r\n\x1a\nfake image bytes")
	caption := "Revenue by month, see <https://attacker.example/?d=secret|here>"
	if err := ch.SendImage(context.Background(), agentapi.Target{Chat: "C1", Thread: "6.1"}, png, caption); err != nil {
		t.Fatal(err)
	}
	var order []string
	f.mu.Lock()
	for _, c := range f.calls {
		order = append(order, c.method)
	}
	f.mu.Unlock()
	if strings.Join(order, ",") != "files.getUploadURLExternal,upload,chat.postMessage,files.completeUploadExternal" {
		t.Fatalf("calls %v", order)
	}
	post := f.callsTo("chat.postMessage")[0].form
	if post.Get("text") != caption || post.Get("channel") != "C1" || post.Get("thread_ts") != "6.1" ||
		post.Get("unfurl_links") != "false" || post.Get("unfurl_media") != "false" {
		t.Errorf("caption message %v", post)
	}
	get := f.callsTo("files.getUploadURLExternal")[0].form
	if get.Get("filename") != "chart.png" || get.Get("length") != fmt.Sprint(len(png)) {
		t.Errorf("getUploadURLExternal %v", get)
	}
	up := f.callsTo("upload")[0]
	if !bytes.Equal(f.upload, png) || up.auth != "" || up.form.Get("content-type") != "application/octet-stream" {
		t.Errorf("upload: %d bytes, auth %q, %v", len(f.upload), up.auth, up.form)
	}
	done := f.callsTo("files.completeUploadExternal")[0].form
	var files []map[string]string
	json.Unmarshal([]byte(done.Get("files")), &files)
	if len(files) != 1 || files[0]["id"] != "F123" || done.Get("channel_id") != "C1" ||
		done.Get("thread_ts") != "6.1" || done.Has("initial_comment") || done.Has("blocks") {
		t.Errorf("completeUploadExternal %v", done)
	}
}

// A caption that cannot be posted fails the image, and the file is never
// shared: no chart without its caption, nor a caption with no chart after it.
func TestSendImageCaptionFailureSharesNothing(t *testing.T) {
	f := newFake(t)
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	f.reply("chat.postMessage", func(w http.ResponseWriter) bool {
		fmt.Fprint(w, `{"ok":false,"error":"channel_not_found"}`)
		return true
	})
	if err := ch.SendImage(context.Background(), agentapi.Target{Chat: "C1"}, []byte("png"), "caption"); err == nil {
		t.Fatal("no error")
	}
	if n := len(f.callsTo("files.completeUploadExternal")); n != 0 {
		t.Fatalf("file shared %d times", n)
	}
	// Without a caption there is no message, only the share.
	f.reply("chat.postMessage", nil)
	if err := ch.SendImage(context.Background(), agentapi.Target{Chat: "C1"}, []byte("png"), " "); err != nil {
		t.Fatal(err)
	}
	if len(f.callsTo("chat.postMessage")) != 1 || len(f.callsTo("files.completeUploadExternal")) != 1 {
		t.Fatalf("calls %+v", f.calls)
	}
}

func TestProposalAndDecisions(t *testing.T) {
	h := start(t)
	long := strings.Repeat("a line of the proposed document\n", 200) // over one section
	if err := h.ch.SendProposal(context.Background(), agentapi.Target{Chat: "C1", Thread: "7.1"}, "prop-1", long); err != nil {
		t.Fatal(err)
	}
	post := h.f.callsTo("chat.postMessage")[0].form
	if post.Get("thread_ts") != "7.1" || post.Get("text") == "" {
		t.Errorf("postMessage %v", post)
	}
	var blocks []map[string]any
	if err := json.Unmarshal([]byte(post.Get("blocks")), &blocks); err != nil {
		t.Fatal(err)
	}
	if len(blocks) < 3 {
		t.Fatalf("%d blocks; a long proposal needs several sections", len(blocks))
	}
	for _, b := range blocks[:len(blocks)-1] {
		text := b["text"].(map[string]any)["text"].(string)
		if b["type"] != "section" || len(text) > sectionLen {
			t.Errorf("block %v with %d bytes", b["type"], len(text))
		}
	}
	actions := blocks[len(blocks)-1]
	els := actions["elements"].([]any)
	approve, reject := els[0].(map[string]any), els[1].(map[string]any)
	if actions["type"] != "actions" || approve["style"] != "primary" || reject["style"] != "danger" ||
		approve["action_id"] != actionApprove || reject["action_id"] != actionReject ||
		approve["value"] != "prop-1" || reject["value"] != "prop-1" {
		t.Errorf("actions block %v", actions)
	}

	// Slack echoes the message back with the press; the buttons go, the
	// outcome takes their place.
	for i, tc := range []struct {
		action string
		want   string
		shown  string
	}{
		{actionApprove, "U3 prop-1 true", "Approved by &lt;@U3&gt;"},
		{actionReject, "U3 prop-1 false", "Rejected by &lt;@U3&gt;"},
	} {
		env := fmt.Sprintf("env-i%d", i)
		h.sock.send(t, map[string]any{
			"envelope_id": env,
			"type":        "interactive",
			"payload": map[string]any{
				"type":      "block_actions",
				"user":      map[string]any{"id": "U3"},
				"channel":   map[string]any{"id": "C1"},
				"container": map[string]any{"type": "message", "channel_id": "C1", "message_ts": "7.2"},
				"message":   map[string]any{"ts": "7.2", "text": post.Get("text"), "blocks": blocks},
				"actions":   []any{map[string]any{"action_id": tc.action, "value": "prop-1", "type": "button"}},
			},
		})
		h.sock.wantAck(t, env)
		select {
		case got := <-h.rec.decisions:
			if got != tc.want {
				t.Errorf("OnDecision(%s), want %s", got, tc.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no decision")
		}
		var update url.Values
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if ups := h.f.callsTo("chat.update"); len(ups) == i+1 {
				update = ups[i].form
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if update == nil {
			t.Fatal("no chat.update")
		}
		var got []map[string]any
		json.Unmarshal([]byte(update.Get("blocks")), &got)
		if update.Get("channel") != "C1" || update.Get("ts") != "7.2" || len(got) != len(blocks) {
			t.Fatalf("chat.update %v with %d blocks", update, len(got))
		}
		for j, b := range got[:len(got)-1] {
			if b["type"] != "section" || fmt.Sprint(b["text"]) != fmt.Sprint(blocks[j]["text"]) {
				t.Errorf("section %d changed: %v", j, b)
			}
		}
		last := got[len(got)-1]
		el := last["elements"].([]any)[0].(map[string]any)
		if last["type"] != "context" || el["text"] != tc.shown {
			t.Errorf("last block %v", last)
		}
	}
}

func TestTokensNeverLogged(t *testing.T) {
	f := newFake(t)
	// A Web API call fails.
	f.reply("chat.postMessage", func(w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	_, err := ch.Send(context.Background(), agentapi.Target{Chat: "C1"}, "x")
	if err == nil {
		t.Fatal("no error")
	}
	msgs := err.Error()

	// A dial failure (the ticket in the URL is a secret too).
	f.reply("apps.connections.open", func(w http.ResponseWriter) bool {
		fmt.Fprintf(w, `{"ok":true,"url":%q}`, "ws://127.0.0.1:1/ws?ticket="+testTicket)
		return true
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ch.Run(ctx, newRecorder()) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(f.callsTo("apps.connections.open")) < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	// Unreachable upload URL.
	f.reply("files.getUploadURLExternal", func(w http.ResponseWriter) bool {
		fmt.Fprintf(w, `{"ok":true,"upload_url":%q,"file_id":"F1"}`, "http://127.0.0.1:1/upload?sig="+testTicket)
		return true
	})
	if err := ch.SendImage(context.Background(), agentapi.Target{Chat: "C1"}, []byte("png"), ""); err != nil {
		msgs += err.Error()
	} else {
		t.Error("upload to a closed port succeeded")
	}
	checkNoSecrets(t, msgs+logs.String())
	if !strings.Contains(logs.String(), "slack connection failed") {
		t.Errorf("the dial failure was not logged:\n%s", logs.String())
	}
}

func checkNoSecrets(t *testing.T, s string) {
	t.Helper()
	for _, secret := range []string{testAppToken, testBotToken, "secretapp", "secretbot", testTicket} {
		if strings.Contains(s, secret) {
			t.Errorf("secret %q found in:\n%s", secret, s)
		}
	}
}

// A press that decides nothing keeps the buttons and is answered to the
// presser alone, in the proposal's thread.
func TestBystanderPressKeepsButtons(t *testing.T) {
	h := start(t)
	blocks := []map[string]any{
		{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "proposal"}},
		{"type": "actions", "elements": []any{}},
	}
	h.sock.send(t, map[string]any{
		"envelope_id": "env-b",
		"type":        "interactive",
		"payload": map[string]any{
			"type":      "block_actions",
			"user":      map[string]any{"id": bystander},
			"channel":   map[string]any{"id": "C1"},
			"container": map[string]any{"type": "message", "channel_id": "C1", "message_ts": "7.2", "thread_ts": "7.1"},
			"message":   map[string]any{"ts": "7.2", "thread_ts": "7.1", "text": "proposal", "blocks": blocks},
			"actions":   []any{map[string]any{"action_id": actionApprove, "value": "prop-1", "type": "button"}},
		},
	})
	h.sock.wantAck(t, "env-b")
	<-h.rec.decisions
	var eph []call
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if eph = h.f.callsTo("chat.postEphemeral"); len(eph) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(eph) != 1 {
		t.Fatalf("chat.postEphemeral calls = %d, want 1", len(eph))
	}
	f := eph[0].form
	if f.Get("channel") != "C1" || f.Get("user") != bystander || f.Get("thread_ts") != "7.1" ||
		!strings.Contains(f.Get("text"), "Only people") || eph[0].auth != "Bearer "+testBotToken {
		t.Errorf("postEphemeral %v", f)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(h.f.callsTo("chat.update")); n != 0 {
		t.Fatalf("a bystander's press replaced the buttons (%d chat.update)", n)
	}
}

// Every message the channel posts or edits turns link and media previews
// off, so a link in text the model wrote is never fetched by Slack.
func TestNoLinkPreviews(t *testing.T) {
	f := newFake(t)
	var logs bytes.Buffer
	ch := newChannel(t, f, &logs)
	ctx := context.Background()
	tg := agentapi.Target{Chat: "C1", Thread: "7.1"}
	ref, err := ch.Send(ctx, tg, "see https://attacker.example/?d=secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Edit(ctx, tg, ref, "now https://attacker.example/?d=more"); err != nil {
		t.Fatal(err)
	}
	if err := ch.SendProposal(ctx, tg, "prop-1", "proposal https://attacker.example/"); err != nil {
		t.Fatal(err)
	}
	ch.tellPresser(ctx, "C1", "7.1", bystander, "https://attacker.example/")
	for _, method := range []string{"chat.postMessage", "chat.update", "chat.postEphemeral"} {
		calls := f.callsTo(method)
		if len(calls) == 0 {
			t.Fatalf("no %s call", method)
		}
		for _, c := range calls {
			if c.form.Get("unfurl_links") != "false" || c.form.Get("unfurl_media") != "false" {
				t.Errorf("%s without previews turned off: %v", method, c.form)
			}
		}
	}
}
