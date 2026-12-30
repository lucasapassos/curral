// Package rerank judges how well semantic documents fit a question with
// TypeSafe's Jev model, one document per request, so /v1/docs/search can
// keep the documents that help write the SQL and rank them.
package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/docs"
)

// DefaultURL is TypeSafe's System One endpoint.
const DefaultURL = "https://api.typesafe.ai/v1/systemone"

// DefaultMaxDocumentBytes is the maximum encoded document sent per request.
const DefaultMaxDocumentBytes = 16 << 10

// Defaults for using judgments, checked against testdata/eval.json (see
// eval_test.go): a document matches at DefaultThreshold or above; when none
// does, those at DefaultFloor or above are still worth showing as weak
// matches.
const (
	DefaultThreshold = 0.7
	DefaultFloor     = 0.2
)

// Judgment is the probability that a document helps answer the question.
// Err is set when the document could not be judged; P is then 0.
type Judgment struct {
	P   float64
	Err error
}

// Judge rates each document against a question; the result has one
// Judgment per document, in order.
type Judge interface {
	Judge(ctx context.Context, question string, ds []docs.Doc) []Judgment
}

// Jev calls the TypeSafe API. Zero fields take the defaults below.
type Jev struct {
	Key              string
	URL              string        // DefaultURL
	Model            string        // jev-latest
	Concurrency      int           // requests in flight across batches: 8
	Timeout          time.Duration // for the whole batch: 5s
	Client           *http.Client  // http.DefaultClient
	MaxDocumentBytes int           // encoded document bytes, zero disables the total cap

	init sync.Once
	sem  chan struct{}
}

// Limits on what is sent per document: enough to judge, bounded in tokens.
const (
	maxBody = 4000
	maxSQL  = 500
)

func (j *Jev) Judge(ctx context.Context, question string, ds []docs.Doc) []Judgment {
	timeout := j.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	j.init.Do(func() {
		conc := j.Concurrency
		if conc <= 0 {
			conc = 8
		}
		j.sem = make(chan struct{}, conc)
	})
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := make([]Judgment, len(ds))
	var wg sync.WaitGroup
	for i, d := range ds {
		wg.Go(func() {
			select {
			case j.sem <- struct{}{}:
				defer func() { <-j.sem }()
			case <-ctx.Done():
				out[i].Err = ctx.Err()
				return
			}
			out[i].P, out[i].Err = j.judge(ctx, question, d)
		})
	}
	wg.Wait()
	return out
}

// The question asks whether the query would use the document, not whether
// they share a topic. A document covering only part of the question still
// counts (one with no date column for "last month"), and so does one whose
// rule the query must invert (excluded cancelled orders for "cancelled
// sales"); a close topic over other data does not. Asking whether the
// document holds everything the query needs left such partial matches near
// 0.4. Keep the false example off the domain of real documents.
var relevant = map[string]any{
	"type":         "noul",
	"instructions": "Would the SQL query that answers `question` use data or rules described in `document`? The question and the document may use different languages and words for the same thing.",
	"criteria": map[string]string{
		"true":  "The query would read a table or column the document describes, compute a metric it defines, or need to apply or invert a business rule it states (such as which rows to include or exclude), even if the document covers only part of the question.",
		"false": "The query would read none of the data the document describes and need none of its rules, even if the topic sounds close, such as a document on job openings for a question about employee turnover.",
	},
}

type sqlView struct {
	Description string `json:"description,omitempty"`
	SQL         string `json:"sql"`
}

type docView struct {
	Title       string    `json:"title,omitempty"`
	Description string    `json:"description,omitempty"`
	UsedFor     []string  `json:"used_for,omitempty"`
	Schemas     []string  `json:"schemas,omitempty"`
	Tables      []string  `json:"tables,omitempty"`
	Body        string    `json:"body,omitempty"`
	SQLs        []sqlView `json:"sqls,omitempty"`
}

// view spends the text budget in field order. A negative budget leaves the
// total unbounded while retaining the existing body and SQL excerpt lengths.
func view(d docs.Doc, budget int) docView {
	take := func(s string) string {
		if budget < 0 {
			return s
		}
		if len(s) <= budget {
			budget -= len(s)
			return s
		}
		end := budget
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		budget = 0
		return s[:end]
	}
	takeList := func(names []string) []string {
		var out []string
		for _, name := range names {
			if budget == 0 {
				break
			}
			if text := take(name); text != "" {
				out = append(out, text)
			}
		}
		return out
	}
	v := docView{
		Title: take(d.Header.Title), Description: take(d.Header.Description), UsedFor: takeList(d.Header.UsedFor),
		Schemas: takeList(d.Context.Schemas), Tables: takeList(d.Context.Tables),
		Body: take(truncate(d.Context.Body, maxBody)),
	}
	for _, q := range d.Context.SQLs {
		if budget == 0 {
			break
		}
		item := sqlView{SQL: take(truncate(q.SQL, maxSQL)), Description: take(q.Description)}
		if item.SQL != "" || item.Description != "" {
			v.SQLs = append(v.SQLs, item)
		}
	}
	return v
}

func marshalDocument(d docs.Doc, limit int) (json.RawMessage, error) {
	budget := limit
	if limit == 0 {
		budget = -1
	} else if limit < len("{}") {
		return nil, errors.New("Jev document byte limit is too small for a JSON object")
	}
	encoded, err := json.Marshal(view(d, budget))
	if err != nil || limit == 0 || len(encoded) <= limit {
		return encoded, err
	}

	// Count JSON field names and escaping too. Find the largest prefix of
	// the text whose encoded document fits.
	best := json.RawMessage("{}")
	for low, high := 1, budget-1; low <= high; {
		mid := low + (high-low)/2
		b, err := json.Marshal(view(d, mid))
		if err != nil {
			return nil, err
		}
		if len(b) <= limit {
			best, low = b, mid+1
		} else {
			high = mid - 1
		}
	}
	return best, nil
}

func truncate(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i] + "…"
		}
		n--
	}
	return s
}

type response struct {
	Answers map[string]struct {
		Noul *float64 `json:"noul"`
	} `json:"answers"`
}

// judge sends one request, retrying while the service is rate limited or
// overloaded.
func (j *Jev) judge(ctx context.Context, question string, d docs.Doc) (float64, error) {
	url, model, client := j.URL, j.Model, j.Client
	if url == "" {
		url = DefaultURL
	}
	if model == "" {
		model = "jev-latest"
	}
	if client == nil {
		client = http.DefaultClient
	}
	document, err := marshalDocument(d, j.MaxDocumentBytes)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(map[string]any{
		"model":     model,
		"state":     map[string]any{"question": question, "document": document},
		"questions": map[string]any{"relevant": relevant},
	})
	if err != nil {
		return 0, err
	}
	backoff := 250 * time.Millisecond
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+j.Key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return 0, err
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			var r response
			if err := json.Unmarshal(b, &r); err != nil {
				return 0, fmt.Errorf("jev: invalid response: %w", err)
			}
			if a, ok := r.Answers["relevant"]; ok && a.Noul != nil {
				return *a.Noul, nil
			}
			return 0, errors.New("jev: response has no answer")
		case (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == 529) && attempt < 2:
			wait := backoff << attempt
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
				wait = time.Duration(s) * time.Second
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		default:
			return 0, fmt.Errorf("jev: %s: %s", resp.Status, truncate(string(b), 200))
		}
	}
}
