package rerank

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/docs"
)

func doc(title string) docs.Doc {
	return docs.Doc{
		Header:  docs.Header{Title: title},
		Context: docs.Context{Tables: []string{"sales.main.orders"}, Body: strings.Repeat("x", 5000)},
	}
}

// fake answers with the probability named in the document title.
func fake(t *testing.T, status func(n int64) int) (*httptest.Server, *atomic.Int64) {
	var calls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("authorization %q", got)
		}
		var req struct {
			Model string `json:"model"`
			State struct {
				Question string  `json:"question"`
				Document docView `json:"document"`
			} `json:"state"`
			Questions map[string]map[string]any `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Model != "jev-latest" || req.State.Question != "revenue?" || req.Questions["relevant"]["type"] != "noul" {
			t.Errorf("request %+v", req)
		}
		if n := len([]rune(req.State.Document.Body)); n != maxBody+1 {
			t.Errorf("body sent with %d characters", n)
		}
		if status != nil {
			if s := status(n); s != http.StatusOK {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(s)
				return
			}
		}
		if req.State.Document.Title == "broken" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"model":"jev-1","answers":{"relevant":{"type":"noul","noul":%s}}}`, req.State.Document.Title)
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

func TestJudge(t *testing.T) {
	ts, _ := fake(t, nil)
	j := &Jev{Key: "k", URL: ts.URL, Concurrency: 2}
	got := j.Judge(context.Background(), "revenue?", []docs.Doc{doc("0.9"), doc("broken"), doc("0.1")})
	if got[0].Err != nil || got[0].P != 0.9 || got[2].Err != nil || got[2].P != 0.1 {
		t.Fatalf("judgments %+v", got)
	}
	if got[1].Err == nil || !strings.Contains(got[1].Err.Error(), "500") {
		t.Fatalf("broken doc: %+v", got[1])
	}
}

func TestJevDocumentByteLimit(t *testing.T) {
	d := docs.Doc{
		Header: docs.Header{
			Title: "Revenue", Description: strings.Repeat("á", 2000),
			UsedFor: []string{strings.Repeat("<", 800)},
		},
		Context: docs.Context{
			Body: strings.Repeat("￥", 2000), Schemas: []string{strings.Repeat("z", 1000)},
			Tables: []string{strings.Repeat("f", 1000)},
			SQLs:   []docs.SQL{{SQL: "SELECT 1", Description: strings.Repeat(">", 1200)}},
		},
	}
	documents := make(chan json.RawMessage, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			State map[string]json.RawMessage `json:"state"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		documents <- request.State["document"]
		fmt.Fprint(w, `{"answers":{"relevant":{"noul":0.9}}}`)
	}))
	defer ts.Close()
	for _, limit := range []int{DefaultMaxDocumentBytes, 0} {
		j := &Jev{URL: ts.URL, MaxDocumentBytes: limit}
		if result := j.Judge(context.Background(), "revenue?", []docs.Doc{d}); result[0].Err != nil {
			t.Fatal(result[0].Err)
		}
		document := <-documents
		var v docView
		if err := json.Unmarshal(document, &v); err != nil {
			t.Fatal(err)
		}
		if !utf8.Valid(document) || strings.Contains(v.Body+v.Description, "\uFFFD") {
			t.Error("document was cut inside a Unicode character")
		}
		if limit == 0 {
			if len(document) <= DefaultMaxDocumentBytes || len(v.SQLs) != 1 || v.SQLs[0].Description != d.Context.SQLs[0].Description {
				t.Errorf("disabled total limit lost content, encoded length %d", len(document))
			}
		} else if len(document) > limit || v.Title != d.Header.Title {
			t.Errorf("encoded document length %d and title %q, limit %d", len(document), v.Title, limit)
		}
	}
}

func TestJevDocumentLimitCutsAtRuneBoundary(t *testing.T) {
	d := docs.Doc{Header: docs.Header{Title: "界界界"}}
	want := `{"title":"界界"}`
	for _, limit := range []int{len(want), len(want) + 1, len(want) + 2} {
		got, err := marshalDocument(d, limit)
		if err != nil || string(got) != want {
			t.Errorf("limit %d: got %s (%v), want %s", limit, got, err, want)
		}
	}
}

func TestJudgeSharesConcurrencyAcrossBatches(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
			fmt.Fprint(w, `{"answers":{"relevant":{"noul":0.9}}}`)
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	defer close(release)
	j := &Jev{Key: "k", URL: ts.URL, Concurrency: 1}
	done := make(chan []Judgment, 1)
	go func() { done <- j.Judge(context.Background(), "first", []docs.Doc{doc("one")}) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first batch never reached the service")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	second := j.Judge(ctx, "second", []docs.Doc{doc("two")})
	if second[0].Err == nil {
		t.Fatal("expected the second judgment to expire waiting for a slot")
	}
	select {
	case <-entered:
		t.Fatal("second batch sent a request while the only slot was held")
	default:
	}
	release <- struct{}{}
	if first := <-done; first[0].Err != nil {
		t.Fatalf("first judgment failed: %v", first[0].Err)
	}
}

func TestJudgeRetriesWhenRateLimited(t *testing.T) {
	ts, calls := fake(t, func(n int64) int {
		if n < 3 {
			return http.StatusTooManyRequests
		}
		return http.StatusOK
	})
	j := &Jev{Key: "k", URL: ts.URL}
	got := j.Judge(context.Background(), "revenue?", []docs.Doc{doc("0.8")})
	if got[0].Err != nil || got[0].P != 0.8 || calls.Load() != 3 {
		t.Fatalf("judgment %+v after %d calls", got[0], calls.Load())
	}

	// Still limited after the retries: an error, not a hang.
	ts, _ = fake(t, func(int64) int { return 529 })
	j = &Jev{Key: "k", URL: ts.URL}
	if got := j.Judge(context.Background(), "revenue?", []docs.Doc{doc("0.8")}); got[0].Err == nil {
		t.Fatal("expected an error")
	}
}

func TestJudgeTimeout(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer ts.Close()
	defer close(release)
	j := &Jev{Key: "k", URL: ts.URL, Timeout: 50 * time.Millisecond}
	start := time.Now()
	got := j.Judge(context.Background(), "revenue?", []docs.Doc{doc("0.8"), doc("0.7")})
	if time.Since(start) > 2*time.Second || got[0].Err == nil || got[1].Err == nil {
		t.Fatalf("judgments %+v after %v", got, time.Since(start))
	}
}
