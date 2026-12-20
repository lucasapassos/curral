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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// Config is how the channel reaches Slack.
type Config struct {
	// AppToken is the app-level token (xapp-…) with connections:write, used
	// only to open Socket Mode connections.
	AppToken string
	// BotToken is the bot token (xoxb-…) every Web API call is made with.
	BotToken string
	// APIBase is the Web API root; https://slack.com/api by default, a test
	// server in tests.
	APIBase string
	// HTTP is the client for the Web API, uploads and the WebSocket dial;
	// a client with a 30-second timeout by default.
	HTTP *http.Client
	// Log receives connection events and errors; slog.Default() if nil.
	Log *slog.Logger
}

// Channel is the Slack implementation of agentapi.Channel.
type Channel struct {
	appToken string
	botToken string
	api      string
	http     *http.Client
	log      *slog.Logger

	// sleep waits between retries and reconnects; tests replace it to
	// observe the waits without spending them.
	sleep func(ctx context.Context, d time.Duration) error
	// minBackoff and maxBackoff bound the wait before reconnecting after
	// an error.
	minBackoff, maxBackoff time.Duration
	// pingEvery is how often an idle Socket Mode connection is probed.
	pingEvery time.Duration

	mu      sync.Mutex
	botUser string // the bot's own user id, from auth.test
	seen    recent // event ids and messages already handled
}

var _ agentapi.Channel = (*Channel)(nil)

// New checks the tokens' kind and returns a channel ready to Run. It makes
// no call to Slack: a bad token surfaces as Run's permanent error.
func New(cfg Config) (*Channel, error) {
	if !strings.HasPrefix(cfg.AppToken, "xapp-") {
		return nil, errors.New("slack: the app token must be an app-level token (xapp-…) with connections:write")
	}
	if !strings.HasPrefix(cfg.BotToken, "xoxb-") {
		return nil, errors.New("slack: the bot token must be a bot token (xoxb-…)")
	}
	c := &Channel{
		appToken:   cfg.AppToken,
		botToken:   cfg.BotToken,
		api:        strings.TrimRight(cfg.APIBase, "/"),
		http:       cfg.HTTP,
		log:        cfg.Log,
		sleep:      sleepCtx,
		minBackoff: time.Second,
		maxBackoff: time.Minute,
		pingEvery:  30 * time.Second,
		seen:       newRecent(1024),
	}
	if c.api == "" {
		c.api = "https://slack.com/api"
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: 30 * time.Second}
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	c.log = c.log.With("channel", agentapi.ChannelSlack)
	return c, nil
}

// Name implements agentapi.Channel.
func (c *Channel) Name() string { return agentapi.ChannelSlack }

// Markup implements agentapi.Channel: Slack mrkdwn.
func (c *Channel) Markup() agentapi.Markup { return markup() }

// APIError is a Web API call Slack refused: HTTP 200 with
// {"ok": false, "error": Code}. Code is Slack's error code, such as
// channel_not_found or invalid_auth.
type APIError struct {
	Method string
	Code   string
}

func (e *APIError) Error() string { return "slack: " + e.Method + ": " + e.Code }

// permanent reports whether err means the tokens or the app are wrong, so
// retrying cannot help.
func permanent(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case "invalid_auth", "not_authed", "not_allowed_token_type", "account_inactive",
		"token_revoked", "token_expired", "missing_scope", "no_permission", "invalid_token":
		return true
	}
	return false
}

// maxRetries bounds the retries of a rate-limited call.
const maxRetries = 3

// noUnfurl are the Web API methods that post or edit message text, which
// call sends with link and media previews turned off.
var noUnfurl = map[string]bool{
	"chat.postMessage":   true,
	"chat.update":        true,
	"chat.postEphemeral": true,
}

// call posts params, form-encoded, to a Web API method with token and
// decodes the response into out (which may be nil). Every method accepts
// form encoding (JSON bodies are not accepted by all of them), with JSON
// arguments such as blocks passed as strings. A 429 is retried after the
// Retry-After the response carries; {"ok": false} becomes an *APIError.
// The token goes in the Authorization header only, so it never reaches a
// URL, a log line or an error message.
func (c *Channel) call(ctx context.Context, token, method string, params url.Values, out any) error {
	if noUnfurl[method] {
		// Link previews are off for every message the channel posts or
		// edits: a message's text may come from the model, and a link a
		// prompt-injected model wrote (with data in its URL) must not be
		// fetched by Slack's unfurler, which would carry the data out.
		params.Set("unfurl_links", "false")
		params.Set("unfurl_media", "false")
	}
	body := params.Encode()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api+"/"+method, strings.NewReader(body))
		if err != nil {
			return fmt.Errorf("slack: %s: %w", method, err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("slack: %s: %w", method, scrub(err))
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("slack: %s: %w", method, err)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			if attempt >= maxRetries {
				return &APIError{Method: method, Code: "ratelimited"}
			}
			wait := retryAfter(resp.Header.Get("Retry-After"))
			c.log.Warn("slack rate limited", "method", method, "retry_after", wait)
			if err := c.sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("slack: %s: HTTP %d", method, resp.StatusCode)
		}
		var base struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(data, &base); err != nil {
			return fmt.Errorf("slack: %s: bad response: %w", method, err)
		}
		if !base.OK {
			if base.Error == "" {
				base.Error = "unknown_error"
			}
			return &APIError{Method: method, Code: base.Error}
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("slack: %s: bad response: %w", method, err)
			}
		}
		return nil
	}
}

// scrub drops the URL from a transport error: our URLs carry no secret,
// but an upload URL is a bearer capability of its own.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// retryAfter reads a Retry-After header in seconds, as Slack sends it,
// defaulting to one second.
func retryAfter(h string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Send implements agentapi.Channel: chat.postMessage, once per part of a
// text longer than maxLen. The reference is the ts of the last part.
func (c *Channel) Send(ctx context.Context, t agentapi.Target, text string) (string, error) {
	var ref string
	for _, part := range split(text, maxLen) {
		p := url.Values{"channel": {t.Chat}, "text": {part}}
		if t.Thread != "" {
			p.Set("thread_ts", t.Thread)
		}
		var out struct {
			TS string `json:"ts"`
		}
		if err := c.call(ctx, c.botToken, "chat.postMessage", p, &out); err != nil {
			return ref, err
		}
		ref = out.TS
	}
	return ref, nil
}

// Edit implements agentapi.Channel: chat.update. A message cannot grow into
// several, so text longer than maxLen keeps its first part, marked as cut.
func (c *Channel) Edit(ctx context.Context, t agentapi.Target, ref, text string) error {
	if parts := split(text, maxLen-len("\n…")); len(parts) > 1 {
		text = parts[0] + "\n…"
	}
	p := url.Values{"channel": {t.Chat}, "ts": {ref}, "text": {text}}
	return c.call(ctx, c.botToken, "chat.update", p, nil)
}

// SendImage implements agentapi.Channel with the external upload flow
// (docs.slack.dev/messaging/working-with-files): files.getUploadURLExternal
// reserves a file and returns where to send it, the bytes are POSTed there
// raw, and files.completeUploadExternal shares the file in the conversation.
// Needs files:write.
//
// The caption is not the share's initial_comment: completeUploadExternal has
// no unfurl option, and a caption comes from the model, so a link a
// prompt-injected model put in it would be previewed (fetched by Slack, with
// whatever data its URL carries). It is posted with Send instead, previews
// off, in the same conversation and thread, after the bytes are uploaded and
// before the file is shared. Slack documents neither when the share message
// of a completed upload appears nor where it falls among messages posted
// around it, so the caption goes first, while the call that shares the file
// has not been made: caption and chart then follow each other in that order
// (the caption reading as the chart's heading), whatever delay the share
// takes. A caption that cannot be posted fails the whole image, and the
// reserved file is never shared (Slack discards it).
func (c *Channel) SendImage(ctx context.Context, t agentapi.Target, png []byte, caption string) error {
	var up struct {
		UploadURL string `json:"upload_url"`
		FileID    string `json:"file_id"`
	}
	err := c.call(ctx, c.botToken, "files.getUploadURLExternal", url.Values{
		"filename": {"chart.png"},
		"length":   {strconv.Itoa(len(png))},
	}, &up)
	if err != nil {
		return err
	}
	if up.UploadURL == "" || up.FileID == "" {
		return errors.New("slack: files.getUploadURLExternal: no upload_url or file_id")
	}

	// The upload URL is presigned: it needs no token, and none is sent to it.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.UploadURL, bytes.NewReader(png))
	if err != nil {
		return fmt.Errorf("slack: upload: %w", scrub(err))
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("slack: upload: %w", scrub(err))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack: upload: HTTP %d", resp.StatusCode)
	}

	if strings.TrimSpace(caption) != "" {
		if _, err := c.Send(ctx, t, truncate(caption, maxLen)); err != nil {
			return err
		}
	}

	files, _ := json.Marshal([]map[string]string{{"id": up.FileID, "title": "chart"}})
	p := url.Values{"files": {string(files)}, "channel_id": {t.Chat}}
	if t.Thread != "" {
		p.Set("thread_ts", t.Thread)
	}
	return c.call(ctx, c.botToken, "files.completeUploadExternal", p, nil)
}

// Action ids of the proposal buttons; the button's value is the proposal id.
const (
	actionApprove = "proposal_approve"
	actionReject  = "proposal_reject"
)

// maxBlocks is the most blocks a message may carry (50), less the actions
// block.
const maxBlocks = 49

// block is a Block Kit block, built and edited as plain JSON.
type block = map[string]any

func mrkdwn(s string) block { return block{"type": "mrkdwn", "text": s} }

// sections lays text out as section blocks of at most sectionLen bytes each,
// split as Send splits messages.
func sections(text string) []block {
	parts := split(text, sectionLen)
	if len(parts) > maxBlocks {
		parts = parts[:maxBlocks]
		parts[maxBlocks-1] = truncate(parts[maxBlocks-1], sectionLen-len("\n…")) + "\n…"
	}
	var bs []block
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		bs = append(bs, block{"type": "section", "text": mrkdwn(p)})
	}
	return bs
}

// SendProposal implements agentapi.Channel: the text in section blocks and
// an actions block with Approve and Reject buttons whose action_id is the
// decision and whose value is the proposal id. The text field is the
// fallback notifications show.
func (c *Channel) SendProposal(ctx context.Context, t agentapi.Target, proposalID, text string) error {
	button := func(label, style, action string) block {
		return block{
			"type":      "button",
			"text":      block{"type": "plain_text", "text": label},
			"style":     style,
			"action_id": action,
			"value":     proposalID,
		}
	}
	blocks := append(sections(text), block{
		"type": "actions",
		"elements": []block{
			button("Approve", "primary", actionApprove),
			button("Reject", "danger", actionReject),
		},
	})
	bj, err := json.Marshal(blocks)
	if err != nil {
		return fmt.Errorf("slack: proposal blocks: %w", err)
	}
	p := url.Values{
		"channel": {t.Chat},
		"text":    {truncate(text, maxLen)},
		"blocks":  {string(bj)},
	}
	if t.Thread != "" {
		p.Set("thread_ts", t.Thread)
	}
	return c.call(ctx, c.botToken, "chat.postMessage", p, nil)
}
