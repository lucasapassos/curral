package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClientRefusesRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect reached the destination")
	}))
	defer target.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	t.Setenv("CURRAL_TOKEN", "test-token")
	if err := runCapabilities([]string{"--url", source.URL, "--insecure"}); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("expected redirect status, got %v", err)
	}
}

func TestParamFlag(t *testing.T) {
	var p paramFlag
	for _, v := range []string{"42", "1.5", "true", "null", `"quoted"`, "plain text"} {
		if err := p.Set(v); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal([]any(p))
	if string(b) != `[42,1.5,true,null,"quoted","plain text"]` {
		t.Fatalf("%s", b)
	}
	if err := p.Set(`[1,2]`); err == nil {
		t.Fatal("array accepted")
	}
}

func TestSavedCredentialsOrigin(t *testing.T) {
	t.Setenv("CURRAL_TOKEN", "")
	t.Setenv("CURRAL_USER", "")
	t.Setenv("CURRAL_PASSWORD", "")
	if err := os.Unsetenv("CURRAL_PASSWORD"); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "credentials")
	t.Setenv("CURRAL_CONFIG", cfgPath)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request with mismatched saved credentials reached the other origin")
	}))
	defer target.Close()
	t.Setenv("CURRAL_URL", target.URL)
	for _, saved := range []string{"CURRAL_TOKEN=test-token\n", "CURRAL_USER=analyst\nCURRAL_PASSWORD=test-password\n"} {
		if err := os.WriteFile(cfgPath, []byte("CURRAL_URL=https://127.0.0.1:1234\n"+saved), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, run := range []func([]string) error{runCapabilities, runMCP} {
			if err := run(nil); err == nil || !strings.Contains(err.Error(), "different server origin") {
				t.Fatalf("expected saved credential origin error, got %v", err)
			}
		}
	}
	cfg := map[string]string{"CURRAL_URL": "https://EXAMPLE.test:443/base", "CURRAL_TOKEN": "saved"}
	req := httptest.NewRequest(http.MethodGet, "https://example.test/other/v1/schema", nil)
	if err := applyAuth(req, "", cfg); err != nil || req.Header.Get("Authorization") != "Bearer saved" {
		t.Fatalf("same-origin credential: %v, %q", err, req.Header.Get("Authorization"))
	}
	t.Setenv("CURRAL_TOKEN", "explicit")
	req = httptest.NewRequest(http.MethodGet, target.URL, nil)
	if err := applyAuth(req, "", cfg); err != nil || req.Header.Get("Authorization") != "Bearer explicit" {
		t.Fatalf("explicit credential: %v, %q", err, req.Header.Get("Authorization"))
	}
}

func TestRunQuery(t *testing.T) {
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		switch got["sql"] {
		case "DENY":
			w.Header().Set("X-Request-Id", "rid-1")
			w.WriteHeader(403)
			w.Write([]byte(`{"error":"forbidden"}`))
		case "CUT":
			w.Header().Set("Trailer", "X-Curral-Error, X-Curral-Row-Count")
			w.Write([]byte("a\n1\n"))
			w.Header().Set("X-Curral-Row-Count", "1")
			w.Header().Set("X-Curral-Error", "row limit reached")
		default:
			w.Write([]byte("a\n1\n"))
		}
	}))
	defer srv.Close()
	t.Setenv("CURRAL_URL", srv.URL)
	t.Setenv("CURRAL_TOKEN", "curral_ABC\n")
	out := filepath.Join(t.TempDir(), "out.csv")

	if err := runQuery([]string{"-o", out, "-p", "7", "-d", "sales", "SELECT", "1"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); string(b) != "a\n1\n" {
		t.Fatalf("output %q", b)
	}
	if auth != "Bearer curral_ABC" || got["sql"] != "SELECT 1" || got["database"] != "sales" ||
		got["format"] != "csv" || got["params"].([]any)[0] != float64(7) {
		t.Fatalf("request: auth=%q body=%v", auth, got)
	}
	if err := runQuery([]string{"-o", out, "DENY"}); err == nil || !strings.Contains(err.Error(), "403") ||
		!strings.Contains(err.Error(), "rid-1") || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("403: %v", err)
	}
	if err := runQuery([]string{"-o", out, "CUT"}); err == nil || !strings.Contains(err.Error(), "row limit reached") {
		t.Fatalf("trailer error not reported: %v", err)
	}
	t.Setenv("CURRAL_TOKEN", "")
	t.Setenv("CURRAL_USER", "")
	t.Setenv("CURRAL_CONFIG", filepath.Join(t.TempDir(), "missing"))
	if err := runQuery([]string{"SELECT 1"}); err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Fatalf("no credentials: %v", err)
	}

	// Credentials file fallback (written by curral.sh login).
	cfg := filepath.Join(t.TempDir(), "credentials")
	os.WriteFile(cfg, []byte("CURRAL_URL="+srv.URL+"\nCURRAL_TOKEN=curral_FILE\n"), 0o600)
	t.Setenv("CURRAL_URL", "")
	t.Setenv("CURRAL_CONFIG", cfg)
	if err := runQuery([]string{"-o", out, "SELECT 1"}); err != nil {
		t.Fatalf("from credentials file: %v", err)
	}
	if auth != "Bearer curral_FILE" {
		t.Fatalf("auth from file = %q", auth)
	}
}

func TestEncodeContextFlag(t *testing.T) {
	rawJSON := `{"subject":"alice","agent":"bot"}`
	want := base64.RawURLEncoding.EncodeToString([]byte(rawJSON))
	if got := encodeContextFlag("  " + rawJSON + "  "); got != want {
		t.Fatalf("json encode: got %q, want %q", got, want)
	}
	if got := encodeContextFlag("  " + want + " "); got != want {
		t.Fatalf("passthrough b64: got %q, want %q", got, want)
	}
	if got := encodeContextFlag(""); got != "" {
		t.Fatalf("empty: got %q", got)
	}
}

func TestSchemaSendsContext(t *testing.T) {
	requests := make(chan *http.Request, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("CURRAL_URL", srv.URL)
	t.Setenv("CURRAL_TOKEN", "test-token")
	t.Setenv("CURRAL_EXECUTION_CONTEXT", "")
	t.Setenv("CURRAL_CALLER_CONTEXT", "")
	raw := `{"subject":"alice"}`
	encoded := base64.RawURLEncoding.EncodeToString([]byte(raw))
	if err := runSchema([]string{"--execution-context", raw}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURRAL_CALLER_CONTEXT", encoded)
	if err := runSchema(nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"X-Curral-Execution-Context", "X-Curral-Caller-Context"} {
		r := <-requests
		if r.URL.Path != "/v1/schema" || r.Header.Get(want) != encoded {
			t.Fatalf("schema request did not contain %s", want)
		}
	}
	if err := runCapabilities([]string{"--caller-context", raw}); err == nil {
		t.Fatal("capabilities accepted a caller context flag")
	}
	if err := runCapabilities(nil); err != nil {
		t.Fatal(err)
	}
	r := <-requests
	if r.URL.Path != "/v1/capabilities" || r.Header.Get("X-Curral-Caller-Context") != "" {
		t.Fatal("capabilities should work independently of the context environment")
	}
}
