package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const resultBody = `{"columns":[{"name":"value","type":"INTEGER"}],"data":[{"value":1}],"row_count":1}`

func testEnv(key string) string {
	if key == "CURRAL_BEARER_TOKEN" {
		return "test-token"
	}
	return ""
}

func TestConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
		args []string
	}{
		{name: "userinfo", url: "https://user:secret@example.test/v1/query"},
		{name: "query", url: "https://example.test/v1/query?token=secret"},
		{name: "cleartext", url: "http://example.test/v1/query"},
		{name: "bad option", args: []string{"--secret"}},
		{name: "empty scalar", args: []string{"--expect", ""}},
		{name: "nonscalar", args: []string{"--expect", "[]"}},
		{name: "nonpositive timeout", args: []string{"--timeout", "0s"}},
		{name: "response budget", args: []string{"--concurrency", "64", "--max-response-bytes", "2097152"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := tc.url
			if endpoint == "" {
				endpoint = "http://127.0.0.1:8080/v1/query"
			}
			_, err := parseConfig(append([]string{"--url", endpoint}, tc.args...), testEnv)
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatal("invalid configuration did not fail cleanly")
			}
		})
	}

	cfg, err := parseConfig([]string{"--url", "https://example.test/v1/query", "--sql", "SELECT 2"}, testEnv)
	if err != nil || cfg.expected.enabled {
		t.Fatalf("custom SQL should have no implicit scalar check: %v", err)
	}
}

func TestValidateResult(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		expected         string
		trailer          http.Header
	}{
		{name: "default", body: resultBody, expected: "1", want: "valid"},
		{name: "empty result", body: `{"columns":[],"data":[],"row_count":0}`, want: "valid"},
		{name: "invalid JSON", body: resultBody[:len(resultBody)-1], want: "invalid_json"},
		{name: "trailing data", body: resultBody + "true", want: "invalid_json"},
		{name: "invalid envelope", body: "null", want: "invalid_result"},
		{name: "null rows", body: strings.Replace(resultBody, `[{"value":1}]`, "null", 1), want: "invalid_result"},
		{name: "missing count", body: strings.Replace(resultBody, `,"row_count":1`, "", 1), want: "unknown_row_count"},
		{name: "boolean count", body: strings.Replace(resultBody, `"row_count":1`, `"row_count":true`, 1), want: "unknown_row_count"},
		{name: "wrong count", body: strings.Replace(resultBody, `"row_count":1`, `"row_count":2`, 1), want: "unknown_row_count"},
		{name: "trailer mismatch", body: resultBody, trailer: http.Header{"X-Curral-Row-Count": {"2"}}, want: "unknown_row_count"},
		{name: "in-band cut", body: resultBody[:len(resultBody)-1] + `,"error":"row limit reached"}`, want: "incomplete_result"},
		{name: "trailer cut", body: resultBody, trailer: http.Header{"X-Curral-Error": {"row limit reached"}}, want: "incomplete_result"},
		{name: "scalar mismatch", body: resultBody, expected: "2", want: "scalar_mismatch"},
		{name: "number is not boolean", body: resultBody, expected: "true", want: "scalar_mismatch"},
		{name: "null scalar", body: strings.Replace(resultBody, `"value":1`, `"value":null`, 1), expected: "null", want: "valid"},
		{name: "large exact scalar", body: strings.Replace(resultBody, `"value":1`, `"value":9007199254740993`, 1), expected: "9007199254740992", want: "scalar_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, enabled := jsonScalar([]byte(tc.expected))
			got := validateResult([]byte(tc.body), nil, tc.trailer, expectation{enabled, value})
			if got != tc.want {
				t.Fatalf("outcome = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		maxBytes   int64
		timeout    time.Duration
		handler    http.HandlerFunc
	}{
		{
			name: "oversize", want: "body_too_large", maxBytes: 8,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, resultBody)
			},
		},
		{
			name: "short framed body", want: "truncated_body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", fmt.Sprint(len(resultBody)+1))
				fmt.Fprint(w, resultBody)
			},
		},
		{
			name: "body deadline", want: "timeout", timeout: 100 * time.Millisecond,
			handler: func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, "{")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			},
		},
		{
			name: "trailer error", want: "incomplete_result",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Trailer", "X-Curral-Error")
				fmt.Fprint(w, resultBody)
				w.Header().Set("X-Curral-Error", "row limit reached")
			},
		},
		{
			name: "redirect not followed", want: "http_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other" {
					fmt.Fprint(w, resultBody)
					return
				}
				http.Redirect(w, r, "/other", http.StatusFound)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("missing Bearer credentials")
				}
				tc.handler(w, r)
			}))
			defer server.Close()
			cfg, err := parseConfig([]string{"--url", server.URL + "/v1/query"}, testEnv)
			if err != nil {
				t.Fatal(err)
			}
			if tc.maxBytes != 0 {
				cfg.maxBytes = tc.maxBytes
			}
			if tc.timeout != 0 {
				cfg.timeout = tc.timeout
			}
			client := newClient(cfg)
			defer client.CloseIdleConnections()
			got := query(client, cfg)
			if got.outcome != tc.want || int64(got.bytes) > cfg.maxBytes+1 {
				t.Fatalf("attempt = %+v, want %q with bounded body", got, tc.want)
			}
		})
	}
}

func TestReport(t *testing.T) {
	const errorBody = "private upstream error"
	var queries atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			SQL, Format string
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/query" ||
			r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&request) != nil ||
			request.SQL != defaultSQL || request.Format != "json" {
			t.Error("request did not use the Curral JSON API")
		}
		if user, password, ok := r.BasicAuth(); !ok || user != "reader" || password != "test-password" {
			t.Error("missing Basic credentials")
		}
		switch queries.Add(1) {
		case 3:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, errorBody)
		case 4:
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, errorBody)
		default:
			fmt.Fprint(w, resultBody)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	env := map[string]string{"CURRAL_USER": "reader", "CURRAL_PASSWORD": "test-password"}
	code := run([]string{"--url", server.URL + "/v1/query", "--count", "3", "--warmup", "2", "--concurrency", "2"},
		func(key string) string { return env[key] }, &out, io.Discard)
	var report struct {
		Warmup, Measured phaseReport
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if code != 1 || queries.Load() != 5 || report.Warmup.ValidQueries != 2 ||
		report.Measured.ValidQueries != 1 || report.Measured.HTTPStatuses[429] != 1 ||
		report.Measured.HTTPStatuses[503] != 1 || report.Measured.Latency == nil ||
		report.Measured.ResponseBytes != int64(len(resultBody)+2*len(errorBody)) ||
		report.Measured.ValidQueriesPerS <= 0 {
		t.Fatal("unexpected warmup or measured summary")
	}
	for _, private := range []string{server.URL, defaultSQL, errorBody, "test-password"} {
		if strings.Contains(out.String(), private) {
			t.Fatal("report included request or response data")
		}
	}
}
