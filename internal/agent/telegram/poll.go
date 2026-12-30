//go:build agent

package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// Notes sent in private chats, which the session manager never sees.
const (
	greeting    = "Hi! Ask me anything about the data and I'll look it up."
	textOnlyMsg = "Sorry, I only understand text messages."
)

type user struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // private, group, supergroup or channel
}

type entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"` // in UTF-16 code units
	Length int    `json:"length"`
	User   *user  `json:"user"` // text_mention
}

type message struct {
	MessageID       int64           `json:"message_id"`
	MessageThreadID int64           `json:"message_thread_id"`
	IsTopicMessage  bool            `json:"is_topic_message"`
	From            *user           `json:"from"`
	Chat            chat            `json:"chat"`
	Text            string          `json:"text"`
	Entities        []entity        `json:"entities"`
	ReplyToMessage  *message        `json:"reply_to_message"`
	ReplyMarkup     *inlineKeyboard `json:"reply_markup"`
}

type callbackQuery struct {
	ID      string   `json:"id"`
	From    user     `json:"from"`
	Message *message `json:"message"` // nil, or with date 0, when too old to reach
	Data    string   `json:"data"`
}

type update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *message       `json:"message"`
	CallbackQuery *callbackQuery `json:"callback_query"`
}

// backoff doubles from minBackoff to maxBackoff across consecutive failures.
type backoff struct{ d time.Duration }

func (b *backoff) next() time.Duration {
	if b.d == 0 {
		b.d = minBackoff
	} else if b.d *= 2; b.d > maxBackoff {
		b.d = maxBackoff
	}
	return b.d
}

func (b *backoff) reset() { b.d = 0 }

// Run implements agentapi.Channel: getMe once, then getUpdates in a loop.
//
// Each update is acknowledged by the offset of the next getUpdates, and the
// offset moves past a batch before its updates are handed out, so nothing is
// handled twice; an update that comes again anyway (below the offset) is
// skipped. Handlers run in goroutines, at most maxHandlers at once.
//
// Failures: network errors and 5xx are retried with backoff, 429 waits the
// retry_after Telegram asks for, 401 and 404 (a bad token) end Run. A 409
// means someone else consumes this bot's updates: a webhook is deleted once,
// with a warning, since long polling cannot coexist with it (if it comes
// back, another deployment owns the bot and Run stops instead of fighting
// it); another getUpdates poller is logged as an error on every attempt,
// with growing backoff, and never pushed aside.
func (c *Channel) Run(ctx context.Context, h agentapi.Handler) error {
	if h == nil {
		return errors.New("telegram: nil handler")
	}
	me, err := c.getMe(ctx)
	if err != nil {
		return err
	}
	c.botID, c.botUser = me.ID, me.Username
	c.log.Info("telegram: connected", "bot", "@"+me.Username)

	sem := make(chan struct{}, maxHandlers)
	var wg sync.WaitGroup
	defer wg.Wait()
	noteCtx, cancelNotes := context.WithCancel(ctx)
	defer cancelNotes()
	notes := make(chan privateNote, maxHandlers)
	wg.Go(func() {
		for noteCtx.Err() == nil {
			select {
			case <-noteCtx.Done():
				return
			case note := <-notes:
				c.note(noteCtx, note)
			}
		}
	})

	var (
		offset         int64
		unconfirmed    bool // updates handed out but not yet acknowledged
		bo             backoff
		webhookDeleted bool
	)
	defer func() {
		// Acknowledge the last batch, so a restart does not handle it
		// again; best effort, as the context is already gone.
		if unconfirmed {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = c.request(cctx, "getUpdates", jsonBody(map[string]any{"offset": offset, "timeout": 0, "limit": 1}), 5*time.Second, nil)
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var ups []update
		err := c.request(ctx, "getUpdates", jsonBody(map[string]any{
			"offset":          offset,
			"timeout":         int(c.pollTimeout / time.Second),
			"allowed_updates": []string{"message", "callback_query"},
		}), c.pollTimeout+15*time.Second, &ups)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ae *APIError
			switch {
			case errors.As(err, &ae) && ae.permanent():
				return fmt.Errorf("telegram: the bot token was refused: %w", err)
			case errors.As(err, &ae) && ae.Code == http.StatusTooManyRequests && ae.RetryAfter > 0:
				c.log.Warn("telegram: rate limited, waiting", "retry_after", ae.RetryAfter)
				if err := c.sleep(ctx, ae.RetryAfter); err != nil {
					return err
				}
				continue
			case errors.As(err, &ae) && ae.Code == http.StatusConflict && strings.Contains(strings.ToLower(ae.Description), "webhook"):
				if webhookDeleted {
					return fmt.Errorf("telegram: a webhook was set again for this bot after it was deleted; another service is receiving its updates (%w)", err)
				}
				c.log.Warn("telegram: this bot had a webhook set, which rules out long polling; deleting it (any other service relying on it stops receiving updates)")
				if derr := c.request(ctx, "deleteWebhook", jsonBody(map[string]any{"drop_pending_updates": false}), callTimeout, nil); derr != nil {
					c.log.Warn("telegram: deleteWebhook failed", "err", derr)
				} else {
					webhookDeleted = true
					continue
				}
			case errors.As(err, &ae) && ae.Code == http.StatusConflict:
				c.log.Error("telegram: another process is polling updates for this bot (only one may); is a second curral running with the same token?", "err", err)
			default:
				c.log.Warn("telegram: getUpdates failed, retrying", "err", err)
			}
			if err := c.sleep(ctx, bo.next()); err != nil {
				return err
			}
			continue
		}
		bo.reset()
		unconfirmed = false
		for _, u := range ups {
			if u.UpdateID < offset {
				continue // already handled
			}
			offset = u.UpdateID + 1
			unconfirmed = true
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			wg.Add(1)
			go func(u update) {
				defer func() { <-sem; wg.Done() }()
				c.handle(ctx, h, u, notes)
			}(u)
		}
	}
}

// getMe learns the bot's id and username (mentions name it), retrying like
// the poll loop until it succeeds, the token is refused or ctx ends.
func (c *Channel) getMe(ctx context.Context) (user, error) {
	var bo backoff
	for {
		var me user
		err := c.request(ctx, "getMe", jsonBody(struct{}{}), callTimeout, &me)
		if err == nil {
			if me.Username == "" {
				return me, errors.New("telegram: getMe returned no username")
			}
			return me, nil
		}
		if ctx.Err() != nil {
			return me, ctx.Err()
		}
		var ae *APIError
		wait := bo.next()
		switch {
		case errors.As(err, &ae) && ae.permanent():
			return me, fmt.Errorf("telegram: the bot token was refused: %w", err)
		case errors.As(err, &ae) && ae.Code == http.StatusTooManyRequests && ae.RetryAfter > 0:
			wait = ae.RetryAfter
		}
		c.log.Warn("telegram: getMe failed, retrying", "err", err, "in", wait)
		if err := c.sleep(ctx, wait); err != nil {
			return me, err
		}
	}
}

func (c *Channel) handle(ctx context.Context, h agentapi.Handler, u update, notes chan<- privateNote) {
	switch {
	case u.Message != nil:
		c.onMessage(ctx, h, u.Message, notes)
	case u.CallbackQuery != nil:
		c.onCallback(ctx, h, u.CallbackQuery)
	}
}

// onMessage applies the addressing rules and hands the message on.
func (c *Channel) onMessage(ctx context.Context, h agentapi.Handler, m *message, notes chan<- privateNote) {
	// Other bots (and anonymous admins or channels posting as the group,
	// which have no from) never start a conversation.
	if m.From == nil || m.From.IsBot {
		return
	}
	chatID := strconv.FormatInt(m.Chat.ID, 10)
	var topic int64
	if m.IsTopicMessage {
		topic = m.MessageThreadID
	}
	in := agentapi.Incoming{
		Channel: agentapi.ChannelTelegram,
		UserID:  strconv.FormatInt(m.From.ID, 10),
	}
	switch m.Chat.Type {
	case "private":
		reply := agentapi.Target{Chat: chatID, Thread: formatThread(topic, 0)}
		var note string
		switch {
		case m.Text == "":
			note = textOnlyMsg
		case c.isStart(m.Text):
			note = greeting
		}
		if note != "" {
			if gate, ok := h.(interface {
				AllowNotice(channel, userID string) bool
			}); ok &&
				gate.AllowNotice(in.Channel, in.UserID) {
				select {
				case notes <- privateNote{chatID, topic, note}:
				default: // A busy notice sender never holds up question or approval handlers.
				}
			}
			return
		}
		in.Direct, in.Text, in.Reply = true, m.Text, reply
	case "group", "supergroup":
		if m.Text == "" {
			return
		}
		text, addressed := c.addressed(m)
		if !addressed || text == "" {
			// A bare "@bot" asks nothing; staying quiet beats a reply
			// that would only say so.
			return
		}
		thread := formatThread(topic, m.MessageID)
		if r := m.ReplyToMessage; r != nil && c.isReplyToBot(m) {
			if t, ok := c.threads.get(msgKey(chatID, r.MessageID)); ok {
				thread = t
			}
		}
		in.Text, in.Reply = text, agentapi.Target{Chat: chatID, Thread: thread}
	default:
		return
	}
	h.OnMessage(ctx, c, in)
}

type privateNote struct {
	chat  string
	topic int64
	text  string
}

func (c *Channel) note(ctx context.Context, note privateNote) {
	p := textParams{
		ChatID: note.chat, MessageThreadID: note.topic, Text: note.text,
		LinkPreview: &linkPreview{IsDisabled: true},
	}
	if err := c.request(ctx, "sendMessage", jsonBody(p), 3*time.Second, nil); err != nil && ctx.Err() == nil {
		c.log.Warn("telegram: sending a note failed", "err", err)
	}
}

// isStart reports the /start command a private chat begins with (with or
// without a deep-link payload).
func (c *Channel) isStart(text string) bool {
	cmd, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	return strings.EqualFold(cmd, "/start") || strings.EqualFold(cmd, "/start@"+c.botUser)
}

// isReplyToBot reports a reply to one of the bot's messages. In a forum
// every message of a topic is technically a reply to the message that
// opened it, which is not the person replying to anything.
func (c *Channel) isReplyToBot(m *message) bool {
	r := m.ReplyToMessage
	if r == nil || r.From == nil || r.From.ID != c.botID {
		return false
	}
	return !(m.IsTopicMessage && r.MessageID == m.MessageThreadID)
}

// addressed reports whether a group message is meant for the bot, and
// returns its text without the mentions of the bot. It goes by Telegram's
// entities, not by searching the text: "@curral_bot" inside a code span or a
// longer handle is not a mention. A mention (@username), a text_mention (a
// link to the bot's user), a command addressed as /cmd@username, or a reply
// to the bot all count.
func (c *Channel) addressed(m *message) (string, bool) {
	u := utf16.Encode([]rune(m.Text))
	type span struct{ from, to int }
	var cuts []span
	addressed := c.isReplyToBot(m)
	for _, e := range m.Entities {
		if e.Offset < 0 || e.Length <= 0 || e.Offset+e.Length > len(u) {
			continue
		}
		s := string(utf16.Decode(u[e.Offset : e.Offset+e.Length]))
		switch e.Type {
		case "mention":
			if strings.EqualFold(s, "@"+c.botUser) {
				addressed = true
				cuts = append(cuts, span{e.Offset, e.Offset + e.Length})
			}
		case "text_mention":
			if e.User != nil && e.User.ID == c.botID {
				addressed = true
				cuts = append(cuts, span{e.Offset, e.Offset + e.Length})
			}
		case "bot_command":
			// Keep the command, drop its "@username".
			if i := strings.LastIndex(s, "@"); i >= 0 && strings.EqualFold(s[i+1:], c.botUser) {
				addressed = true
				cuts = append(cuts, span{e.Offset + utf16Len(s[:i]), e.Offset + e.Length})
			}
		}
	}
	if !addressed {
		return "", false
	}
	// Remove the cuts, each with the punctuation and space that addressed
	// it ("@bot, how many..." becomes "how many...").
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].from < cuts[j].from })
	var out []uint16
	next := 0
	for _, s := range cuts {
		if s.from < next {
			continue
		}
		out = append(out, u[next:s.from]...)
		next = s.to
		afterSpace := len(out) == 0 || out[len(out)-1] == ' ' || out[len(out)-1] == '\n'
		if afterSpace && next < len(u) && (u[next] == ',' || u[next] == ':') {
			next++
		}
		if next < len(u) && u[next] == ' ' && (len(out) == 0 || out[len(out)-1] == ' ' || out[len(out)-1] == '\n') {
			next++
		}
	}
	out = append(out, u[next:]...)
	return strings.TrimSpace(string(utf16.Decode(out))), true
}

// onCallback handles a press of a proposal button. Telegram shows a spinner
// on the button until the press is answered (answerCallbackQuery), and that
// answer is also the only way to tell the presser something privately: a
// short alert. So the handler is asked first, and:
//
//   - a settled proposal has its buttons replaced by the outcome, keeping
//     the proposal's text above it;
//   - a press that decided nothing (a bystander, a refusal for this person
//     alone) leaves the buttons for whoever may decide, and the outcome is
//     shown to the presser alone as the alert.
//
// A handler slower than ackAfter (an approval applying a write) gets the
// spinner stopped meanwhile; should its press then decide nothing, the
// alert is no longer possible and the outcome goes to the chat as a reply
// naming the presser.
func (c *Channel) onCallback(ctx context.Context, h agentapi.Handler, q *callbackQuery) {
	var approve bool
	var id string
	switch {
	case strings.HasPrefix(q.Data, approvePrefix):
		approve, id = true, strings.TrimPrefix(q.Data, approvePrefix)
	case strings.HasPrefix(q.Data, rejectPrefix):
		id = strings.TrimPrefix(q.Data, rejectPrefix)
	}
	if id == "" || q.From.IsBot {
		c.answerCallback(ctx, q.ID, "") // not one of ours: just stop the spinner
		return
	}
	m := q.Message
	if m == nil || m.Chat.ID == 0 || m.MessageID == 0 {
		c.answerCallback(ctx, q.ID, "")
		return
	}
	chatID := strconv.FormatInt(m.Chat.ID, 10)
	key := msgKey(chatID, m.MessageID)
	sent, cached := c.proposals.get(key)
	if (cached && sent.id != id) || (!cached && !hasCallback(m.ReplyMarkup, q.Data)) {
		c.answerCallback(ctx, q.ID, "")
		return
	}

	type outcome struct {
		text    string
		settled bool
	}
	done := make(chan outcome, 1)
	go func() {
		text, settled := h.OnDecision(ctx, c, strconv.FormatInt(q.From.ID, 10), id, approve)
		done <- outcome{text, settled}
	}()
	var r outcome
	answered := false
	wait := time.NewTimer(c.ackAfter)
	select {
	case r = <-done:
		wait.Stop()
	case <-wait.C:
		c.answerCallback(ctx, q.ID, "")
		answered = true
		r = <-done
	}
	// The decision is made (a write may have been applied): its outcome is
	// shown even if Run is stopping meanwhile, within a bound Run waits on.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), decisionShowTimeout)
	defer cancel()

	t := agentapi.Target{Chat: chatID}
	if th, ok := c.threads.get(key); ok {
		t.Thread = th
	} else if m.IsTopicMessage {
		t.Thread = formatThread(m.MessageThreadID, 0)
	}

	if !r.settled {
		switch {
		case !answered:
			c.answerAlert(ctx, q.ID, r.text)
		case strings.TrimSpace(r.text) != "":
			text := mentionHTML(q.From) + ": " + r.text
			if _, err := c.sendText(ctx, t, text, nil); err != nil {
				c.log.Warn("telegram: telling the presser failed", "err", err)
			}
		}
		return
	}
	if !answered {
		c.answerCallback(ctx, q.ID, "")
	}
	text := sent.text
	if !cached {
		// After a restart only the plain text is left (the callback
		// carries the message without its markup).
		text = escape(m.Text)
	}
	if r.text != "" {
		text += "\n\n" + r.text
	}
	if err := c.edit(ctx, t, strconv.FormatInt(m.MessageID, 10), text, &inlineKeyboard{InlineKeyboard: [][]button{}}); err != nil {
		c.log.Warn("telegram: showing the decision failed", "err", err)
	}
}

func hasCallback(kb *inlineKeyboard, data string) bool {
	if kb != nil {
		for _, row := range kb.InlineKeyboard {
			for _, b := range row {
				if b.CallbackData == data {
					return true
				}
			}
		}
	}
	return false
}

// answerCallback answers a button press, stopping its spinner, with an
// optional notification text (plain).
func (c *Channel) answerCallback(ctx context.Context, queryID, text string) {
	p := map[string]any{"callback_query_id": queryID}
	if text != "" {
		p["text"] = text
	}
	if err := c.request(ctx, "answerCallbackQuery", jsonBody(p), callTimeout, nil); err != nil {
		c.log.Warn("telegram: answerCallbackQuery failed", "err", err)
	}
}

// answerAlert answers a button press with an alert the presser must
// dismiss. The text arrives in HTML, like everything the handler hands the
// channel; an alert shows no markup, so it is reduced to plain text and
// cut to Telegram's 200 characters.
func (c *Channel) answerAlert(ctx context.Context, queryID, html string) {
	text := cutUTF16(strings.TrimSpace(plainText(html)), maxAlert)
	p := map[string]any{"callback_query_id": queryID}
	if text != "" {
		p["text"], p["show_alert"] = text, true
	}
	if err := c.request(ctx, "answerCallbackQuery", jsonBody(p), callTimeout, nil); err != nil {
		c.log.Warn("telegram: answerCallbackQuery failed", "err", err)
	}
}

// cutUTF16 cuts s to at most n UTF-16 code units (how Telegram counts),
// marking the cut with an ellipsis.
func cutUTF16(s string, n int) string {
	if utf16Len(s) <= n {
		return s
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		w := utf16.RuneLen(r)
		if used+w > n-1 { // room for the ellipsis
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String() + "…"
}

// mentionHTML names u in an HTML message, linked so Telegram notifies them.
func mentionHTML(u user) string {
	name := u.FirstName
	if name == "" {
		name = u.Username
	}
	if name == "" {
		name = "you"
	}
	return `<a href="tg://user?id=` + strconv.FormatInt(u.ID, 10) + `">` + escape(name) + `</a>`
}
