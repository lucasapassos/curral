package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/server"
)

func loggingFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logging.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loggingFlags(path string) []string {
	return []string{"--catalog=a", "--users=b", "--policy=c", "--logging=" + path}
}

func TestLoggingPrecedence(t *testing.T) {
	path := loggingFile(t, `sql: full
queue: 32
sinks:
 - {type: file, path: yaml.jsonl}
 - {type: http, url: "https://example.invalid", token: "${CURRAL_TEST_LOG_KEY}"}
 - {type: parquet, path: history, flush_interval: 10s}
events: {enabled: true}
history: {enabled: true}
`)
	t.Setenv("CURRAL_TEST_LOG_KEY", "value: # quotes ' and spaces")
	t.Setenv("CURRAL_AUDIT_LOG", "env.jsonl")
	t.Setenv("CURRAL_AUDIT_SQL", "redacted")
	t.Setenv("CURRAL_LOGGING", path)
	f, err := parseFlags([]string{"--catalog=a", "--users=b", "--policy=c", "--audit-sql=hash"})
	if err != nil {
		t.Fatal(err)
	}
	c := f.outputs
	if f.auditLog != "env.jsonl" || f.auditSQL != "hash" || f.auditQueue != 32 || len(c.Sinks) != 2 || c.Sinks[0].Token != os.Getenv("CURRAL_TEST_LOG_KEY") || c.Sinks[1].FlushInterval != 10*time.Second || c.source.Path != "history" || !c.Events.Enabled || c.Events.Heartbeat != 15*time.Second {
		t.Fatal("unexpected logging settings")
	}
	if err := os.Unsetenv("CURRAL_TEST_LOG_KEY"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.readLogging(); err != nil {
		t.Fatal(err)
	}
	f, err = parseFlags(append(loggingFlags(loggingFile(t, "sinks: [{type: stdout}]")), "--audit-log="))
	if err != nil || f.auditLog != "" {
		t.Fatal("explicit disable did not override stdout", err)
	}
}

func TestLoggingRejectsInvalidSettings(t *testing.T) {
	for _, body := range []string{
		"sinks: [{type: http, urll: a}]",
		"sinks: [{type: http, url: 'file:///secret'}]",
		"sinks: [{type: r2, path: 'local'}]",
		"sinks: [{type: stdout}, {type: file, path: b}]",
		"sinks: [{type: parquet, path: a}, {type: parquet, path: 'a/'}]",
		"sinks: [{type: file, path: '${CURRAL_MISSING_LOG_VAR}'}]",
		"history: {enabled: true}",
		"events: {enabled: true, buffer_size: -1}",
		"queue: -1", "sql: invalid", "sql: full\n---\nqueue: 1",
	} {
		if _, err := parseFlags(loggingFlags(loggingFile(t, body))); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestLoggingReload(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	path := loggingFile(t, "sinks: [{type: file, path: "+a+"}]")
	f, err := parseFlags(loggingFlags(path))
	if err != nil {
		t.Fatal(err)
	}
	w, err := audit.OpenWithSinks(f.auditLog, f.auditQueue, slog.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := &server.Server{AuditSQL: f.auditSQL}
	reload := func(body string) error {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return f.reloadLogging(w, srv)
	}
	if err := reload("sql: hash\nsinks: [{type: file, path: " + b + "}]"); err != nil {
		t.Fatal(err)
	}
	if err := reload("sql: full\nevents: {enabled: true}"); err == nil || srv.AuditSQLMode() != "hash" {
		t.Fatal("invalid reload changed privacy mode")
	}
	w.Record(&audit.Event{Event: "after_reload"})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(b)
	if err != nil || !strings.Contains(string(data), "after_reload") {
		t.Fatal("missing event in new file", err)
	}
}
