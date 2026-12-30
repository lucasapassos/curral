package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func readEvents(t *testing.T, path string) []Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("invalid line %q: %v", sc.Text(), err)
		}
		out = append(out, ev)
	}
	return out
}

func TestWriteAndReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	w, err := Open(path, 8, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r, err := w.Reserve(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r.Write(&Event{Event: "query", User: "a", Decision: "allow", Status: 200})
	r.Write(&Event{Event: "query", User: "dup"}) // second use is ignored
	w.Record(&Event{Event: "auth_failure", User: "b", Decision: "deny"})

	// logrotate: move the file away, then reopen.
	time.Sleep(50 * time.Millisecond)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := w.Reopen(); err != nil {
		t.Fatal(err)
	}
	w.Record(&Event{Event: "query", User: "c"})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	old, cur := readEvents(t, path+".1"), readEvents(t, path)
	if len(old) != 2 || old[0].User != "a" || old[1].User != "b" {
		t.Fatalf("rotated file: %+v", old)
	}
	if len(cur) != 2 || cur[0].Event != "audit_reopened" || cur[1].User != "c" {
		t.Fatalf("new file: %+v", cur)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

func TestQueueFull(t *testing.T) {
	w, err := Open(filepath.Join(t.TempDir(), "a.jsonl"), 1, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	r, err := w.Reserve(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reserve(20 * time.Millisecond); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("err = %v", err)
	}
	w.Record(&Event{Event: "auth_failure"})
	if w.Dropped.Load() != 1 {
		t.Fatalf("dropped = %d", w.Dropped.Load())
	}
	r.Release()
	if _, err := w.Reserve(0); err != nil {
		t.Fatalf("slot not released: %v", err)
	}
}

func TestBoundsAuditMetadataWithoutCuttingSQL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	w, err := Open(path, 1, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("界", 1<<18)
	sql := "select '" + strings.Repeat("<", 4<<20) + "'"
	event := &Event{
		User: large, ForwardedFor: large, Error: large, SQL: sql,
		Caller:        map[string]any{"context": []any{large}},
		MaskedColumns: map[string][]string{"t": {large}},
		Tables:        make([]string, 1<<16),
	}
	r, err := w.Reserve(0)
	if err != nil {
		t.Fatal(err)
	}
	r.Write(event)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	tablesJSON, err := json.Marshal(event.Tables)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || got.SQL != sql || len(data)-len(tablesJSON) > len(sql)+2*maxMetadataBytes {
		t.Fatalf("truncated=%v sql bytes=%d event bytes=%d", got.Truncated, len(got.SQL), len(data))
	}
	if !slices.Equal(got.Tables, event.Tables) {
		t.Fatal("table evidence changed")
	}
	for _, v := range []string{got.User, got.ForwardedFor, got.Error, got.Caller.(map[string]any)["context"].([]any)[0].(string)} {
		if !utf8.ValidString(v) || len(v) > maxFieldBytes || !strings.HasSuffix(v, truncationMarker) {
			t.Fatalf("invalid truncated field of %d bytes", len(v))
		}
	}
	if event.User != large || event.Caller.(map[string]any)["context"].([]any)[0] != large {
		t.Fatal("event input modified")
	}
}

func TestAuditEvidenceSurvivesLargeCallerContext(t *testing.T) {
	// The identity decoder accepts up to 8 KiB of JSON. Many small values
	// exercise the audit budget for collection structure as well as text.
	const maxContextBytes = 8 << 10
	prefix := `{"subject":"alice","values":[`
	contextJSON := prefix + strings.Repeat("0,", (maxContextBytes-len(prefix)-3)/2) + "0]}"
	contextJSON += strings.Repeat(" ", maxContextBytes-len(contextJSON))
	var identity, caller map[string]any
	for _, dst := range []*map[string]any{&identity, &caller} {
		if err := json.Unmarshal([]byte(contextJSON), dst); err != nil {
			t.Fatal(err)
		}
	}
	ev := Event{
		Event: "query", RequestID: "request-id", Decision: "allow",
		User:         strings.Repeat("u", http.DefaultMaxHeaderBytes*3/4),
		Issuer:       "https://oidc.example/" + strings.Repeat("i", 2*maxFieldBytes),
		ForwardedFor: strings.Repeat("x", http.DefaultMaxHeaderBytes),
		Caller:       caller, Identity: identity,
		Tables: []string{"main.incoming"}, Targets: []string{"main.outgoing"},
		Functions: []string{"main.convert"}, RowFilters: []string{"main.incoming"},
		MaskedColumns: map[string][]string{"main.incoming": {"email"}},
		Limits:        map[string]any{"max_rows": 100},
	}
	got := boundedEvent(ev)
	if !got.Truncated || len(got.User) > maxFieldBytes || len(got.Issuer) > maxFieldBytes || len(got.ForwardedFor) > maxFieldBytes {
		t.Fatal("large metadata was not bounded")
	}
	if got.Event != ev.Event || got.RequestID != ev.RequestID || got.Decision != ev.Decision ||
		!slices.Equal(got.Tables, ev.Tables) || !slices.Equal(got.Targets, ev.Targets) ||
		!slices.Equal(got.Functions, ev.Functions) || !slices.Equal(got.RowFilters, ev.RowFilters) ||
		!slices.Equal(got.MaskedColumns["main.incoming"], ev.MaskedColumns["main.incoming"]) ||
		got.Limits["max_rows"] != ev.Limits["max_rows"] {
		t.Fatal("caller metadata displaced audit evidence")
	}
}

func TestAuditEvidenceKeepsWideStatementAndDistinctLongNames(t *testing.T) {
	ev := Event{Event: "query", Targets: []string{"main.destination"}}
	for i := range 500 {
		ev.Tables = append(ev.Tables, fmt.Sprintf("main.%s_%03d", strings.Repeat("source_", 10), i))
	}
	prefix := "main." + strings.Repeat("界", maxFieldBytes/3)
	ev.Tables = append(ev.Tables, prefix+"a", prefix+"b")
	ev.MaskedColumns = map[string][]string{prefix + "a": {"email"}, prefix + "b": {"name"}}
	relations := make([]string, len(ev.Tables))
	for i, table := range ev.Tables {
		relations[i] = `main."` + strings.TrimPrefix(table, "main.") + `"`
	}
	ev.SQL = "INSERT INTO main.destination SELECT * FROM " + strings.Join(relations, " CROSS JOIN ")
	got := boundedEvent(ev)
	if !slices.Equal(got.Targets, ev.Targets) || len(got.Tables) != len(ev.Tables) ||
		!slices.Equal(got.Tables[:500], ev.Tables[:500]) || got.SQL != ev.SQL {
		t.Fatal("wide statement lost table or target evidence")
	}
	a, b := got.Tables[500], got.Tables[501]
	if !got.Truncated || a == b || len(a) > maxFieldBytes || len(b) > maxFieldBytes ||
		!utf8.ValidString(a) || !utf8.ValidString(b) ||
		!slices.Equal(got.MaskedColumns[a], []string{"email"}) ||
		!slices.Equal(got.MaskedColumns[b], []string{"name"}) {
		t.Fatal("long identifiers are no longer distinguishable or do not match across fields")
	}

	ev.MaskedColumns[a] = []string{"literal"}
	got = boundedEvent(ev)
	if len(got.MaskedColumns) != len(ev.MaskedColumns) ||
		!slices.Equal(got.MaskedColumns[a], []string{"email"}) {
		t.Fatal("a literal identifier shadowed a shortened identifier")
	}
}

func TestFailClosedAndRecovery(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	w, err := Open("/dev/full", 8, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	r, _ := w.Reserve(0)
	r.Write(&Event{Event: "query"})
	deadline := time.Now().Add(2 * time.Second)
	for w.Healthy() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if w.Healthy() == nil {
		t.Fatal("write to a full disk not detected")
	}
	if _, err := w.Reserve(0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reserve on failed sink: %v", err)
	}
	// Reopening the same full device keeps it failed...
	if err := w.Reopen(); err == nil || w.Healthy() == nil {
		t.Fatal("reopen of a full device must stay failed")
	}
	// ...a working destination recovers it.
	path := filepath.Join(t.TempDir(), "ok.jsonl")
	w.setPath(path)
	if err := w.Reopen(); err != nil || w.Healthy() != nil {
		t.Fatalf("recovery: %v / %v", err, w.Healthy())
	}
	if _, err := w.Reserve(0); err != nil {
		t.Fatalf("reserve after recovery: %v", err)
	}
	events := readEvents(t, path)
	if len(events) != 2 || events[0].Event != "query" || events[1].Event != "audit_reopened" {
		t.Fatalf("recovered events: %+v", events)
	}
}

type partialBatchWriter struct {
	out io.Writer
}

func (w partialBatchWriter) Write(p []byte) (int, error) {
	// Accept one complete line and the beginning of the next line.
	cut := bytes.IndexByte(p, '\n') + 3
	n, err := w.out.Write(p[:min(cut, len(p))])
	if err != nil {
		return n, err
	}
	return n, io.ErrShortWrite
}

func TestReopenRepairsPartialBatchAndRetainsReservations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	w, err := Open(path, 3, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.mu.Lock()
	w.out = partialBatchWriter{out: w.f}
	w.Record(&Event{Event: "query", User: "first"})
	w.Record(&Event{Event: "query", User: "second"})
	r, err := w.Reserve(0)
	w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for w.Healthy() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if w.Healthy() == nil || w.Written.Load() != 0 || w.Dropped.Load() != 0 || len(w.slots) != 3 {
		t.Fatalf("after failure: %v, written=%d dropped=%d slots=%d", w.Healthy(), w.Written.Load(), w.Dropped.Load(), len(w.slots))
	}
	r.Write(&Event{Event: "query", User: "reserved"})
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := w.Reopen(); err != nil || w.Healthy() != nil {
		t.Fatalf("recovery: %v / %v", err, w.Healthy())
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if w.Written.Load() != 3 || len(w.slots) != 0 {
		t.Fatalf("after recovery: written=%d slots=%d", w.Written.Load(), len(w.slots))
	}
	old, cur := readEvents(t, path+".1"), readEvents(t, path)
	if len(old) != 1 || old[0].User != "first" || len(cur) != 4 ||
		cur[0].User != "first" || cur[1].User != "second" ||
		cur[2].Event != "audit_reopened" || cur[3].User != "reserved" {
		t.Fatalf("rotated: %+v, reopened: %+v", old, cur)
	}
}
