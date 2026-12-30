//go:build agent

package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// Callback data of the proposal buttons: a one-letter decision, a colon and
// the proposal id. Telegram allows 64 bytes, so ids may be up to 62 bytes;
// the session manager's ids are random hex or base64 strings well under
// that (a 128-bit id is 32 hex characters). A longer id is refused by
// SendProposal rather than truncated, which would approve the wrong thing.
const (
	approvePrefix = "a:"
	rejectPrefix  = "r:"
)

type replyParameters struct {
	MessageID int64 `json:"message_id"`
	// The answer still goes out if the question was deleted meanwhile.
	AllowSendingWithoutReply bool `json:"allow_sending_without_reply"`
}

type button struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type inlineKeyboard struct {
	InlineKeyboard [][]button `json:"inline_keyboard"`
}

type linkPreview struct {
	IsDisabled bool `json:"is_disabled"`
}

// textParams are the fields of sendMessage and editMessageText.
type textParams struct {
	ChatID          string           `json:"chat_id"`
	MessageID       int64            `json:"message_id,omitempty"` // editMessageText only
	Text            string           `json:"text"`
	ParseMode       string           `json:"parse_mode,omitempty"`
	MessageThreadID int64            `json:"message_thread_id,omitempty"`
	ReplyParameters *replyParameters `json:"reply_parameters,omitempty"`
	ReplyMarkup     *inlineKeyboard  `json:"reply_markup,omitempty"`
	// Answers often name URLs (dashboards, docs); a preview card under each
	// would bury the answer. More to the point, Telegram fetches a link to
	// build its preview, and a link a prompt-injected model wrote may carry
	// data in its URL. Set on every sendMessage and editMessageText,
	// plain-text retries included; photo captions get no preview at all.
	LinkPreview *linkPreview `json:"link_preview_options,omitempty"`
}

type sentMessage struct {
	MessageID int64 `json:"message_id"`
}

// isParseError reports Telegram refusing the HTML ("Bad Request: can't parse
// entities: ...").
func isParseError(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(ae.Description), "can't parse entities")
}

// isNotModified reports an edit to the text the message already has, which
// a status message refreshed with the same words produces routinely.
func isNotModified(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(ae.Description), "message is not modified")
}

// target resolves t into the chat id, topic and message to reply to.
func target(t agentapi.Target) (chat string, topic, replyTo int64, err error) {
	if t.Chat == "" {
		return "", 0, 0, errors.New("telegram: target has no chat")
	}
	topic, replyTo, err = parseThread(t.Thread)
	return t.Chat, topic, replyTo, err
}

// sendText posts one part (already within the limit) and returns its id.
// When Telegram rejects the markup the part goes again as plain text.
func (c *Channel) sendText(ctx context.Context, t agentapi.Target, text string, kb *inlineKeyboard) (int64, error) {
	chat, topic, replyTo, err := target(t)
	if err != nil {
		return 0, err
	}
	p := textParams{
		ChatID: chat, Text: text, ParseMode: "HTML", MessageThreadID: topic,
		ReplyMarkup: kb, LinkPreview: &linkPreview{IsDisabled: true},
	}
	if replyTo != 0 {
		p.ReplyParameters = &replyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}
	var m sentMessage
	err = c.call(ctx, "sendMessage", jsonBody(p), callTimeout, &m)
	if isParseError(err) {
		c.log.Warn("telegram: markup rejected, sending as plain text", "err", err)
		p.Text, p.ParseMode = plainText(text), ""
		err = c.call(ctx, "sendMessage", jsonBody(p), callTimeout, &m)
	}
	if err != nil {
		return 0, err
	}
	if replyTo != 0 {
		c.threads.put(msgKey(chat, m.MessageID), t.Thread)
	}
	return m.MessageID, nil
}

// editText replaces the text of message id with one part. kb nil leaves no
// keyboard; Telegram drops one the message had when reply_markup is absent,
// but the decision edit passes an empty keyboard to say so outright.
func (c *Channel) editText(ctx context.Context, t agentapi.Target, id int64, text string, kb *inlineKeyboard) error {
	chat, _, _, err := target(t)
	if err != nil {
		return err
	}
	p := textParams{
		ChatID: chat, MessageID: id, Text: text, ParseMode: "HTML",
		ReplyMarkup: kb, LinkPreview: &linkPreview{IsDisabled: true},
	}
	err = c.call(ctx, "editMessageText", jsonBody(p), callTimeout, nil)
	if isParseError(err) {
		c.log.Warn("telegram: markup rejected, editing as plain text", "err", err)
		p.Text, p.ParseMode = plainText(text), ""
		err = c.call(ctx, "editMessageText", jsonBody(p), callTimeout, nil)
	}
	if isNotModified(err) {
		return nil
	}
	return err
}

// parts splits text for sending, refusing text with nothing to show
// (Telegram would answer "message text is empty").
func parts(text string, limit int) ([]string, error) {
	ps := splitHTML(text, limit)
	if len(ps) == 0 {
		return nil, errors.New("telegram: empty message")
	}
	return ps, nil
}

// Send implements agentapi.Channel. A long text goes out as several
// messages; the reference is the last one's id.
func (c *Channel) Send(ctx context.Context, t agentapi.Target, text string) (string, error) {
	ps, err := parts(text, maxText)
	if err != nil {
		return "", err
	}
	var id int64
	for _, p := range ps {
		if id, err = c.sendText(ctx, t, p, nil); err != nil {
			return "", err
		}
	}
	return strconv.FormatInt(id, 10), nil
}

// Edit implements agentapi.Channel. When the new text needs more than one
// message, the first part replaces the old text and the rest follow as new
// messages, so a status message can grow into a long answer.
func (c *Channel) Edit(ctx context.Context, t agentapi.Target, ref, text string) error {
	return c.edit(ctx, t, ref, text, nil)
}

func (c *Channel) edit(ctx context.Context, t agentapi.Target, ref, text string, kb *inlineKeyboard) error {
	id, err := strconv.ParseInt(ref, 10, 64)
	if err != nil {
		return fmt.Errorf("telegram: invalid message reference %q", ref)
	}
	ps, err := parts(text, maxText)
	if err != nil {
		return err
	}
	if err := c.editText(ctx, t, id, ps[0], kb); err != nil {
		return err
	}
	for _, p := range ps[1:] {
		if _, err := c.sendText(ctx, t, p, nil); err != nil {
			return err
		}
	}
	return nil
}

// SendImage implements agentapi.Channel with sendPhoto. A caption past
// Telegram's 1024 characters keeps what fits under the picture and posts
// the rest as a message right after it.
func (c *Channel) SendImage(ctx context.Context, t agentapi.Target, png []byte, caption string) error {
	chat, topic, replyTo, err := target(t)
	if err != nil {
		return err
	}
	if len(png) == 0 {
		return errors.New("telegram: empty image")
	}
	var first string
	var rest []string
	if ps := splitHTML(caption, maxCaption); len(ps) > 0 {
		first = ps[0]
		if len(ps) > 1 {
			// The overflow is split again at the message limit, which
			// usually joins what the caption limit had cut.
			rest = splitHTML(strings.Join(ps[1:], "\n"), maxText)
		}
	}
	fields := map[string]string{"chat_id": chat}
	if topic != 0 {
		fields["message_thread_id"] = strconv.FormatInt(topic, 10)
	}
	if replyTo != 0 {
		fields["reply_parameters"] = fmt.Sprintf(`{"message_id":%d,"allow_sending_without_reply":true}`, replyTo)
	}
	if first != "" {
		fields["caption"] = first
		fields["parse_mode"] = "HTML"
	}
	var m sentMessage
	err = c.call(ctx, "sendPhoto", multipartBody(fields, "photo", "chart.png", png), photoTimeout, &m)
	if isParseError(err) {
		c.log.Warn("telegram: caption markup rejected, sending as plain text", "err", err)
		fields["caption"] = plainText(first)
		delete(fields, "parse_mode")
		err = c.call(ctx, "sendPhoto", multipartBody(fields, "photo", "chart.png", png), photoTimeout, &m)
	}
	if err != nil {
		return err
	}
	if replyTo != 0 {
		c.threads.put(msgKey(chat, m.MessageID), t.Thread)
	}
	for _, p := range rest {
		if _, err := c.sendText(ctx, t, p, nil); err != nil {
			return err
		}
	}
	return nil
}

// SendProposal implements agentapi.Channel: text with an inline keyboard of
// Approve and Reject. A long text goes first in messages of its own and the
// buttons sit under the last part.
func (c *Channel) SendProposal(ctx context.Context, t agentapi.Target, proposalID, text string) error {
	if proposalID == "" || len(approvePrefix)+len(proposalID) > maxCallbackData {
		return fmt.Errorf("telegram: proposal id must be 1 to %d bytes", maxCallbackData-len(approvePrefix))
	}
	ps, err := parts(text, maxText)
	if err != nil {
		return err
	}
	for _, p := range ps[:len(ps)-1] {
		if _, err := c.sendText(ctx, t, p, nil); err != nil {
			return err
		}
	}
	last := ps[len(ps)-1]
	kb := &inlineKeyboard{InlineKeyboard: [][]button{{
		{Text: "Approve", CallbackData: approvePrefix + proposalID},
		{Text: "Reject", CallbackData: rejectPrefix + proposalID},
	}}}
	id, err := c.sendText(ctx, t, last, kb)
	if err != nil {
		return err
	}
	c.proposals.put(msgKey(t.Chat, id), proposalMessage{id: proposalID, text: last})
	return nil
}
