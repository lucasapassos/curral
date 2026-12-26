package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPExportRetriesAndFlushesOnClose(t *testing.T) {
	type received struct {
		id, token, contentType, body string
	}
	requests := make(chan received, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- received{r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)}
		if len(requests) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	w, err := OpenWithSinks("", 8, slog.New(slog.DiscardHandler), []SinkConfig{
		{Type: "http", URL: server.URL, Token: "token", BatchSize: 5, FlushInterval: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.Record(&Event{Event: "query", RequestID: "req-1"})
	w.Record(&Event{Event: "auth_failure", RequestID: "req-2", Error: "secret error text"})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("HTTP requests = %d, want 2", len(requests))
	}
	first, second := <-requests, <-requests
	if strings.Contains(first.body, "secret error text") || first != second || first.id == "" || first.token != "Bearer token" || first.contentType != "application/x-ndjson" {
		t.Fatalf("unexpected retry: %#v / %#v", first, second)
	}
	var ids []string
	decoder := json.NewDecoder(strings.NewReader(first.body))
	for decoder.More() {
		var event Event
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, event.RequestID)
	}
	if fmt.Sprint(ids) != "[req-1 req-2]" {
		t.Fatalf("request IDs = %v", ids)
	}
	if w.ExportWritten.Load() != 2 || w.ExportDropped.Load() != 0 || w.ExportErrors.Load() != 1 {
		t.Fatalf("written=%d dropped=%d errors=%d", w.ExportWritten.Load(), w.ExportDropped.Load(), w.ExportErrors.Load())
	}
}

func TestHTTPExportCongestionIsBestEffort(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	w, err := OpenWithSinks("", 1, slog.New(slog.DiscardHandler), []SinkConfig{
		{Type: "http", URL: server.URL, BatchSize: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.Record(&Event{Event: "first"})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first batch did not start")
	}
	for _, event := range []string{"queued", "dropped"} {
		r, err := w.Reserve(0)
		if err != nil {
			t.Fatal(err)
		}
		r.Write(&Event{Event: event})
	}
	if w.ExportDropped.Load() != 1 {
		t.Fatalf("dropped=%d, want 1", w.ExportDropped.Load())
	}
	close(release)
	released = true
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if w.ExportWritten.Load() != 2 {
		t.Fatalf("written=%d, want 2", w.ExportWritten.Load())
	}
}

func TestLocalParquetExport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "parquet")
	cfg := SinkConfig{Type: "parquet", Path: dir}
	w, err := OpenWithSinks("", 8, slog.New(slog.DiscardHandler), []SinkConfig{cfg})
	if err != nil {
		t.Fatal(err)
	}
	w.Record(&Event{
		TS: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Event: "query", RequestID: "req-1",
		Roles: []string{"admin"}, Identity: map[string]string{"kind": "agent"},
	})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "audit-*.parquet"))
	if err != nil || len(files) != 1 {
		t.Fatalf("Parquet files = %v, err = %v", files, err)
	}

	ctx := context.Background()
	db, err := OpenParquetDB(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var timestamp time.Time
	var id, role, kind string
	query := `SELECT ts, request_id, roles[1], json_extract_string(identity, '$.kind') FROM read_parquet(?)`
	if err := db.QueryRowContext(ctx, query, files[0]).Scan(&timestamp, &id, &role, &kind); err != nil {
		t.Fatal(err)
	}
	if timestamp.Unix() != 1767323045 || id != "req-1" || role != "admin" || kind != "agent" {
		t.Fatalf("Parquet event = %v %q %q %q", timestamp, id, role, kind)
	}
}
