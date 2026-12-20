//go:build agent

package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// Socket Mode (docs.slack.dev/apis/events-api/using-socket-mode):
// apps.connections.open, called with the app token, returns a single-use
// wss:// URL. Slack greets the connection with {"type": "hello"} and then
// sends envelopes {"envelope_id", "type", "payload", ...}, each of which
// must be acknowledged by sending {"envelope_id": …} back, or Slack retries
// it (and shows the person an error for a button press). Connections are
// refreshed every few hours: Slack sends {"type": "disconnect", "reason":
// "warning" | "refresh_requested" | "link_disabled"} and closes, and the
// client opens a new one. WebSocket ping frames are answered by the
// library while reading; we send our own pings to notice a dead link.

// decisionShowTimeout bounds showing a decision's outcome once it is made.
const decisionShowTimeout = 30 * time.Second

// errReconnect ends a connection that Slack asked us to replace.
var errReconnect = errors.New("slack: reconnect requested")

// Run implements agentapi.Channel. It learns the bot's user id with
// auth.test, then keeps a Socket Mode connection open until ctx ends,
// reconnecting with exponential backoff after errors and at once when
// Slack asks. Bad tokens (invalid_auth, not_allowed_token_type, …) are
// returned as permanent errors. Events are handled in goroutines of their
// own, so a slow handler never holds up the acknowledgements; Run waits for
// them before it returns, so no Handler call outlives it.
func (c *Channel) Run(ctx context.Context, h agentapi.Handler) error {
	var handlers sync.WaitGroup
	defer handlers.Wait()
	backoff := c.minBackoff
	wait := func(err error) error {
		c.log.Warn("slack connection failed; retrying", "err", err, "in", backoff)
		if err := c.sleep(ctx, backoff); err != nil {
			return err
		}
		backoff = min(2*backoff, c.maxBackoff)
		return nil
	}

	for {
		var auth struct {
			UserID string `json:"user_id"`
		}
		err := c.call(ctx, c.botToken, "auth.test", nil, &auth)
		if err == nil {
			c.mu.Lock()
			c.botUser = auth.UserID
			c.mu.Unlock()
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if permanent(err) {
			return fmt.Errorf("slack: bot token refused: %w", err)
		}
		if err := wait(err); err != nil {
			return err
		}
	}

	for {
		greeted, err := c.connect(ctx, h, &handlers)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if permanent(err) {
			return fmt.Errorf("slack: app token refused: %w", err)
		}
		if greeted {
			backoff = c.minBackoff
		}
		if errors.Is(err, errReconnect) {
			continue
		}
		if err := wait(err); err != nil {
			return err
		}
	}
}

// connect runs one Socket Mode connection until it fails or Slack asks for
// a new one. greeted reports whether Slack said hello, so the backoff only
// resets for connections that actually worked.
func (c *Channel) connect(ctx context.Context, h agentapi.Handler, handlers *sync.WaitGroup) (greeted bool, err error) {
	var open struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, c.appToken, "apps.connections.open", nil, &open); err != nil {
		return false, err
	}
	// The URL carries a connection ticket: it is a secret too, so it is
	// neither logged nor left in errors.
	conn, _, err := websocket.Dial(ctx, open.URL, &websocket.DialOptions{HTTPClient: c.http})
	if err != nil {
		return false, fmt.Errorf("slack: socket dial: %w", scrub(err))
	}
	defer conn.CloseNow()
	// Interaction payloads carry the whole message with its blocks, which
	// can be far over the library's 32 KiB default.
	conn.SetReadLimit(8 << 20)

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go c.keepalive(cctx, conn, cancel)

	for {
		_, data, err := conn.Read(cctx)
		if err != nil {
			if ctx.Err() != nil {
				return greeted, ctx.Err()
			}
			return greeted, fmt.Errorf("slack: socket read: %w", err)
		}
		var env struct {
			Type       string          `json:"type"`
			EnvelopeID string          `json:"envelope_id"`
			Payload    json.RawMessage `json:"payload"`
			Reason     string          `json:"reason"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			c.log.Warn("slack: undecodable socket message", "err", err)
			continue
		}
		// Acknowledge first, whatever the envelope is: Slack only wants
		// to know it arrived, and a slow ack means retries and, for a
		// button, an error shown to the person.
		if env.EnvelopeID != "" {
			ack, _ := json.Marshal(map[string]string{"envelope_id": env.EnvelopeID})
			wctx, wcancel := context.WithTimeout(cctx, 5*time.Second)
			err := conn.Write(wctx, websocket.MessageText, ack)
			wcancel()
			if err != nil {
				return greeted, fmt.Errorf("slack: socket ack: %w", err)
			}
		}
		switch env.Type {
		case "hello":
			greeted = true
			c.log.Info("slack connected")
		case "disconnect":
			c.log.Info("slack asked to reconnect", "reason", env.Reason)
			return greeted, errReconnect
		case "events_api":
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				c.onEvent(ctx, h, env.Payload)
			}()
		case "interactive":
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				c.onInteractive(ctx, h, env.Payload)
			}()
		}
	}
}

// keepalive pings the connection and drops it when a pong is late, so a
// silently dead link is replaced instead of waited on forever.
func (c *Channel) keepalive(ctx context.Context, conn *websocket.Conn, drop context.CancelFunc) {
	t := time.NewTicker(c.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := conn.Ping(pctx)
			cancel()
			if err != nil && ctx.Err() == nil {
				c.log.Warn("slack ping failed; reconnecting", "err", err)
				drop()
				return
			}
		}
	}
}

// event is the part of a message or app_mention event the channel reads.
type event struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	Text        string `json:"text"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
}

// onEvent turns an events_api payload into an Incoming for the handler:
// every person-written message of a direct message, and mentions anywhere.
func (c *Channel) onEvent(ctx context.Context, h agentapi.Handler, payload json.RawMessage) {
	var cb struct {
		EventID string `json:"event_id"`
		Event   event  `json:"event"`
	}
	if err := json.Unmarshal(payload, &cb); err != nil {
		c.log.Warn("slack: undecodable event", "err", err)
		return
	}
	ev := cb.Event
	c.mu.Lock()
	self := c.botUser
	c.mu.Unlock()

	switch {
	case ev.Type != "message" && ev.Type != "app_mention":
		return
	case ev.Type == "message" && ev.ChannelType != "im":
		return
	// Edits, deletions, joins and bot posts arrive as subtypes; a reply
	// also sent to the channel and a message with a file attached are
	// still a person writing.
	case ev.Subtype != "" && ev.Subtype != "thread_broadcast" && ev.Subtype != "file_share":
		return
	case ev.BotID != "" || ev.User == "" || ev.User == self:
		return
	}

	// A DM channel id starts with D; app_mention events do not always say
	// channel_type, and a mention inside a DM is still a direct message.
	direct := ev.ChannelType == "im" || strings.HasPrefix(ev.Channel, "D")
	text := strings.TrimSpace(stripMention(ev.Text, self))
	if text == "" {
		return
	}

	// Slack retries an event it thinks was not received (same event_id),
	// and a mention in a DM arrives both as message.im and as app_mention
	// (different event_ids, same message): either way it is handled once.
	if !c.first(cb.EventID, ev.Channel+"/"+ev.TS) {
		return
	}

	reply := agentapi.Target{Chat: ev.Channel, Thread: ev.ThreadTS}
	if !direct && reply.Thread == "" {
		// In a shared channel the answer starts a thread under the question.
		reply.Thread = ev.TS
	}
	h.OnMessage(ctx, c, agentapi.Incoming{
		Channel: agentapi.ChannelSlack,
		UserID:  ev.User,
		Direct:  direct,
		Text:    text,
		Reply:   reply,
	})
}

// stripMention removes the mentions of the bot (<@U123> or <@U123|name>)
// from text.
func stripMention(text, self string) string {
	if self == "" {
		return text
	}
	re := regexp.MustCompile(`<@` + regexp.QuoteMeta(self) + `(\|[^>]*)?>`)
	return re.ReplaceAllString(text, "")
}

// first records the keys and reports whether none had been seen.
func (c *Channel) first(keys ...string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	fresh := true
	for _, k := range keys {
		if k != "" && c.seen.has(k) {
			fresh = false
		}
	}
	for _, k := range keys {
		if k != "" {
			c.seen.add(k)
		}
	}
	return fresh
}

// onInteractive handles a press of a proposal button. It asks the handler
// for the decision's outcome; a settled proposal has its buttons replaced
// by the outcome, keeping the proposal text, and a press that decided
// nothing (a bystander, a refusal for this person alone) leaves the buttons
// for whoever may decide and is answered to the presser alone, with an
// ephemeral message (chat.postEphemeral, which needs only chat:write).
func (c *Channel) onInteractive(ctx context.Context, h agentapi.Handler, payload json.RawMessage) {
	var p struct {
		Type string `json:"type"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
		Container struct {
			ChannelID string `json:"channel_id"`
			MessageTS string `json:"message_ts"`
			ThreadTS  string `json:"thread_ts"`
		} `json:"container"`
		Message struct {
			TS       string            `json:"ts"`
			ThreadTS string            `json:"thread_ts"`
			Text     string            `json:"text"`
			Blocks   []json.RawMessage `json:"blocks"`
		} `json:"message"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		c.log.Warn("slack: undecodable interaction", "err", err)
		return
	}
	if p.Type != "block_actions" || len(p.Actions) == 0 || p.User.ID == "" {
		return
	}
	a := p.Actions[0]
	var approve bool
	switch a.ActionID {
	case actionApprove:
		approve = true
	case actionReject:
	default:
		return
	}
	outcome, settled := h.OnDecision(ctx, c, p.User.ID, a.Value, approve)
	// The decision is made (a write may have been applied): its outcome is
	// shown even if Run is stopping meanwhile, within a bound Run waits on.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), decisionShowTimeout)
	defer cancel()

	chat, ts := p.Container.ChannelID, p.Container.MessageTS
	if chat == "" {
		chat = p.Channel.ID
	}
	if ts == "" {
		ts = p.Message.TS
	}
	if !settled {
		thread := p.Container.ThreadTS
		if thread == "" {
			thread = p.Message.ThreadTS
		}
		c.tellPresser(ctx, chat, thread, p.User.ID, outcome)
		return
	}
	if chat == "" || ts == "" {
		c.log.Warn("slack: button press without its message")
		return
	}

	// Keep every block but the buttons, as Slack sent them back; without
	// blocks, rebuild the sections from the fallback text.
	var blocks []any
	for _, raw := range p.Message.Blocks {
		var t struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &t) == nil && t.Type != "actions" {
			blocks = append(blocks, raw)
		}
	}
	if len(blocks) == 0 {
		for _, b := range sections(p.Message.Text) {
			blocks = append(blocks, b)
		}
	}
	if strings.TrimSpace(outcome) == "" {
		outcome = "-"
	}
	blocks = append(blocks, block{
		"type":     "context",
		"elements": []block{mrkdwn(truncate(outcome, sectionLen))},
	})
	bj, err := json.Marshal(blocks)
	if err != nil {
		c.log.Warn("slack: proposal update blocks", "err", err)
		return
	}
	text := p.Message.Text
	if text == "" {
		text = outcome
	}
	err = c.call(ctx, c.botToken, "chat.update", url.Values{
		"channel": {chat},
		"ts":      {ts},
		"text":    {text},
		"blocks":  {string(bj)},
	}, nil)
	if err != nil {
		c.log.Warn("slack: could not replace proposal buttons", "err", err)
	}
}

// recent is a fixed-size set of the last keys added, oldest evicted first.
type recent struct {
	keys []string
	next int
	set  map[string]struct{}
}

func newRecent(n int) recent {
	return recent{keys: make([]string, n), set: make(map[string]struct{}, n)}
}

func (r *recent) has(k string) bool { _, ok := r.set[k]; return ok }

func (r *recent) add(k string) {
	if r.has(k) {
		return
	}
	if old := r.keys[r.next]; old != "" {
		delete(r.set, old)
	}
	r.keys[r.next] = k
	r.set[k] = struct{}{}
	r.next = (r.next + 1) % len(r.keys)
}

// tellPresser shows text to one person only, in the conversation (and
// thread) of the proposal they pressed: chat.postEphemeral. Slack delivers
// it only to members of the conversation, which whoever saw the buttons
// almost always is; otherwise it is logged and dropped.
func (c *Channel) tellPresser(ctx context.Context, chat, thread, user, text string) {
	if chat == "" || strings.TrimSpace(text) == "" {
		return
	}
	p := url.Values{"channel": {chat}, "user": {user}, "text": {truncate(text, maxLen)}}
	if thread != "" {
		p.Set("thread_ts", thread)
	}
	if err := c.call(ctx, c.botToken, "chat.postEphemeral", p, nil); err != nil {
		c.log.Warn("slack: could not answer a button press privately", "err", err)
	}
}
