//go:build agent

// Package telegram is the Telegram channel of the built-in agent: it receives
// messages by long polling the Bot API (getUpdates) and answers with
// sendMessage, editMessageText, sendPhoto and inline keyboards. It only ever
// reaches out to api.telegram.org, so the server needs no public address and
// no webhook.
//
// The bot token is part of every request's URL path
// (https://api.telegram.org/bot<token>/<method>), which is exactly where Go's
// *url.Error puts it into error strings. Every error this package returns or
// logs goes through redaction, so the token never shows up in a log line or a
// message passed upwards.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// DefaultAPIBase is the Bot API's address; Config.APIBase overrides it.
const DefaultAPIBase = "https://api.telegram.org"

// Limits of the Bot API, counted by Telegram in UTF-16 code units of the text
// left after parsing the markup (tags weigh nothing, an entity one character).
const (
	maxText    = 4096
	maxCaption = 1024
	// maxCallbackData is the size limit of an inline button's callback_data.
	maxCallbackData = 64
	// maxAlert is the longest text answerCallbackQuery shows.
	maxAlert = 200
)

// Timing of the long poll and the backoff after failures.
const (
	pollTimeout  = 50 * time.Second // getUpdates timeout: Telegram holds the request this long when idle
	callTimeout  = 30 * time.Second // any other method
	photoTimeout = 90 * time.Second // sendPhoto uploads a file
	minBackoff   = time.Second
	maxBackoff   = time.Minute
	// maxRetryAfter caps how long a send waits on a 429 before giving up:
	// past it the answer is late anyway and the caller should hear so.
	maxRetryAfter = time.Minute
	// maxHandlers bounds the handler goroutines in flight; the poll loop
	// waits for a free slot rather than piling up work without end.
	maxHandlers = 32
	// ackAfter is how long a button press waits for the handler before its
	// spinner is stopped without a text (see onCallback).
	ackAfter = 5 * time.Second
	// decisionShowTimeout bounds showing a decision's outcome once made.
	decisionShowTimeout = 30 * time.Second
)

// Config configures a Channel.
type Config struct {
	Token   string       // the bot token from @BotFather
	APIBase string       // DefaultAPIBase when empty; overridden in tests
	HTTP    *http.Client // a client without Timeout is best: each call sets its own deadline
	Log     *slog.Logger // discarded when nil
}

// Channel is the Telegram implementation of agentapi.Channel.
type Channel struct {
	token string
	base  string
	http  *http.Client
	log   *slog.Logger

	// pollTimeout and sleep are fields so tests can shorten the long poll
	// and observe waits without spending them.
	pollTimeout time.Duration
	sleep       func(ctx context.Context, d time.Duration) error
	// ackAfter is the constant of the same name, shortened by tests.
	ackAfter time.Duration

	// botID and botUser come from getMe when Run starts.
	botID   int64
	botUser string

	// threads remembers the Target.Thread each bot message in a group was
	// sent with, so a person replying to the bot continues that conversation
	// (see thread.go); proposals remembers the id and text of each proposal
	// message, to verify the callback and keep the proposal's formatting.
	threads   *boundedMap[string]
	proposals *boundedMap[proposalMessage]
}

type proposalMessage struct {
	id, text string
}

var _ agentapi.Channel = (*Channel)(nil)

// New validates cfg and returns a Channel; it does not contact Telegram
// (Run does, starting with getMe).
func New(cfg Config) (*Channel, error) {
	tok := strings.TrimSpace(cfg.Token)
	if tok == "" {
		return nil, errors.New("telegram: token is required")
	}
	// A token is "<bot id>:<secret>"; anything that would change the
	// request path is surely a configuration mistake, and refusing it here
	// keeps it from being echoed in some later, less careful error.
	if strings.ContainsAny(tok, "/?#% \t\r\n") || !strings.Contains(tok, ":") {
		return nil, errors.New("telegram: token is malformed (expected <bot id>:<secret> from @BotFather)")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = DefaultAPIBase
	}
	if u, err := url.Parse(base); err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("telegram: invalid API base %q", base)
	}
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Channel{
		token:       tok,
		base:        base,
		http:        hc,
		log:         log.With("channel", agentapi.ChannelTelegram),
		pollTimeout: pollTimeout,
		sleep:       sleepCtx,
		ackAfter:    ackAfter,
		threads:     newBoundedMap[string](10000),
		proposals:   newBoundedMap[proposalMessage](1000),
	}, nil
}

// Name implements agentapi.Channel.
func (c *Channel) Name() string { return agentapi.ChannelTelegram }

// APIError is an error the Bot API answered with (or an HTTP status without
// a Bot API body, such as a proxy's 502).
type APIError struct {
	Method      string
	Code        int // error_code, which mirrors the HTTP status
	Description string
	RetryAfter  time.Duration // set on 429 Too Many Requests
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

// permanent reports an error no retry will fix: Telegram answers 401 to a
// bad token and 404 to a token of a deleted bot (the path names no bot).
func (e *APIError) permanent() bool { return e.Code == 401 || e.Code == 404 }

// transportError is a failure to talk to the Bot API at all. Its message is
// redacted; Unwrap gives the cause without the *url.Error around it (whose
// message carries the URL, token included), so errors.Is still sees
// context.Canceled or a net.Error.
type transportError struct {
	msg string
	err error
}

func (e *transportError) Error() string { return e.msg }
func (e *transportError) Unwrap() error { return e.err }

func (c *Channel) transportErr(method string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &transportError{msg: "telegram " + method + ": " + c.redact(err.Error()), err: err}
}

// redact removes the token from s, in case some error message spelled out
// the URL anyway.
func (c *Channel) redact(s string) string {
	s = strings.ReplaceAll(s, c.token, "<token>")
	return strings.ReplaceAll(s, url.PathEscape(c.token), "<token>")
}

// apiResponse is the envelope of every Bot API answer.
type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// body builds a request body; it is a function so a retry can build it
// again (a multipart upload cannot be read twice).
type body func() (r io.Reader, contentType string, err error)

func jsonBody(params any) body {
	return func() (io.Reader, string, error) {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, "", err
		}
		return bytes.NewReader(b), "application/json", nil
	}
}

// request makes one Bot API call, with no retry, and decodes its result
// into out (when non-nil).
func (c *Channel) request(ctx context.Context, method string, b body, timeout time.Duration, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, ctype, err := b()
	if err != nil {
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, r)
	if err != nil {
		return c.transportErr(method, err)
	}
	req.Header.Set("Content-Type", ctype)
	resp, err := c.http.Do(req)
	if err != nil {
		return c.transportErr(method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return c.transportErr(method, err)
	}
	var ar apiResponse
	if jerr := json.Unmarshal(data, &ar); jerr != nil || (!ar.OK && ar.ErrorCode == 0) {
		if resp.StatusCode != http.StatusOK {
			return &APIError{Method: method, Code: resp.StatusCode, Description: http.StatusText(resp.StatusCode)}
		}
		return &transportError{msg: "telegram " + method + ": malformed response"}
	}
	if !ar.OK {
		e := &APIError{Method: method, Code: ar.ErrorCode, Description: c.redact(ar.Description)}
		if ar.Parameters != nil && ar.Parameters.RetryAfter > 0 {
			e.RetryAfter = time.Duration(ar.Parameters.RetryAfter) * time.Second
		}
		return e
	}
	if out != nil {
		if err := json.Unmarshal(ar.Result, out); err != nil {
			return &transportError{msg: "telegram " + method + ": malformed result", err: err}
		}
	}
	return nil
}

// call is request for the sending methods: it waits out a 429 (Telegram's
// flood control, common when editing a status message often) a couple of
// times before giving up. Other failures are not retried: a send that timed
// out may have been delivered, and a duplicate answer is worse than an error.
func (c *Channel) call(ctx context.Context, method string, b body, timeout time.Duration, out any) error {
	for attempt := 0; ; attempt++ {
		err := c.request(ctx, method, b, timeout, out)
		var ae *APIError
		if attempt >= 2 || !errors.As(err, &ae) || ae.Code != http.StatusTooManyRequests ||
			ae.RetryAfter <= 0 || ae.RetryAfter > maxRetryAfter {
			return err
		}
		c.log.Warn("telegram: rate limited, waiting", "method", method, "retry_after", ae.RetryAfter)
		if err := c.sleep(ctx, ae.RetryAfter); err != nil {
			return err
		}
	}
}

// multipartBody builds a form with text fields and one file.
func multipartBody(fields map[string]string, fileField, fileName string, file []byte) body {
	return func() (io.Reader, string, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			if err := w.WriteField(k, v); err != nil {
				return nil, "", err
			}
		}
		fw, err := w.CreateFormFile(fileField, fileName)
		if err != nil {
			return nil, "", err
		}
		if _, err := fw.Write(file); err != nil {
			return nil, "", err
		}
		if err := w.Close(); err != nil {
			return nil, "", err
		}
		return &buf, w.FormDataContentType(), nil
	}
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
