package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	defaultSQL  = "SELECT 1 AS value"
	maxRequests = 1_000_000
	usage       = `Usage: curral-scale --url URL [--sql SQL] [--expect JSON_SCALAR]
                    [--concurrency 1] [--count 100] [--warmup 10]
                    [--timeout 5s] [--max-response-bytes 1048576]
Authentication comes from CURRAL_BEARER_TOKEN or CURRAL_USER and CURRAL_PASSWORD.
`
)

type expectation struct {
	enabled bool
	value   any
}

type config struct {
	endpoint                   string
	payload                    []byte
	user, password, token      string
	concurrency, count, warmup int
	timeout                    time.Duration
	maxBytes                   int64
	expected                   expectation
}

func parseConfig(args []string, getenv func(string) string) (config, error) {
	var cfg config
	var sql, expected string
	flags := flag.NewFlagSet("curral-scale", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.endpoint, "url", "", "")
	flags.StringVar(&sql, "sql", defaultSQL, "")
	flags.StringVar(&expected, "expect", "", "")
	flags.IntVar(&cfg.concurrency, "concurrency", 1, "")
	flags.IntVar(&cfg.count, "count", 100, "")
	flags.IntVar(&cfg.warmup, "warmup", 10, "")
	flags.DurationVar(&cfg.timeout, "timeout", 5*time.Second, "")
	flags.Int64Var(&cfg.maxBytes, "max-response-bytes", 1<<20, "")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return cfg, flag.ErrHelp
	} else if err != nil || flags.NArg() != 0 {
		return cfg, errors.New("invalid command line")
	}

	u, err := url.Parse(cfg.endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery ||
		u.RawQuery != "" || strings.Contains(cfg.endpoint, "#") {
		return cfg, errors.New("use a full endpoint URL without user info, query, or fragment")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback()) {
		return cfg, errors.New("use HTTPS or HTTP with a loopback IP address")
	}
	if cfg.concurrency < 1 || cfg.concurrency > 64 || cfg.count < 1 || cfg.count > maxRequests ||
		cfg.warmup < 0 || cfg.warmup > maxRequests || cfg.timeout <= 0 || cfg.timeout > 5*time.Minute {
		return cfg, errors.New("concurrency, request count, warmup, or timeout out of range")
	}
	if cfg.maxBytes < 1 || cfg.maxBytes > 8<<20 || cfg.maxBytes*int64(cfg.concurrency) > 64<<20 {
		return cfg, errors.New("response limit must be 1 byte to 8 MiB and at most 64 MiB across concurrent requests")
	}

	cfg.user, cfg.password, cfg.token = getenv("CURRAL_USER"), getenv("CURRAL_PASSWORD"), getenv("CURRAL_BEARER_TOKEN")
	if cfg.token != "" {
		if cfg.user != "" || cfg.password != "" || strings.IndexFunc(cfg.token, func(r rune) bool {
			return r < '!' || r > '~'
		}) >= 0 {
			return cfg, errors.New("use a Bearer token without whitespace or Basic credentials")
		}
	} else if cfg.user == "" || cfg.password == "" || strings.Contains(cfg.user, ":") {
		return cfg, errors.New("set CURRAL_BEARER_TOKEN or both CURRAL_USER and CURRAL_PASSWORD")
	}
	if strings.TrimSpace(sql) == "" || len(sql) > 64<<10 || !utf8.ValidString(sql) {
		return cfg, errors.New("SQL must be nonempty UTF-8 of at most 64 KiB")
	}
	sqlSet, expectSet := false, false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "sql":
			sqlSet = true
		case "expect":
			expectSet = true
		}
	})
	if !sqlSet && !expectSet {
		expected, expectSet = "1", true
	}
	if expectSet {
		value, ok := jsonScalar([]byte(expected))
		if !ok {
			return cfg, errors.New("expected value must be a JSON scalar")
		}
		cfg.expected = expectation{enabled: true, value: value}
	}
	cfg.payload, err = json.Marshal(struct {
		SQL    string `json:"sql"`
		Format string `json:"format"`
	}{SQL: sql, Format: "json"})
	if err != nil {
		return cfg, errors.New("could not encode request")
	}
	return cfg, nil
}

func jsonScalar(raw []byte) (any, bool) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if dec.Decode(&value) == nil {
		switch value.(type) {
		case nil, bool, string, json.Number:
			return value, true
		}
	}
	return nil, false
}

type resultEnvelope struct {
	Columns  json.RawMessage `json:"columns"`
	Data     json.RawMessage `json:"data"`
	RowCount json.RawMessage `json:"row_count"`
	Error    json.RawMessage `json:"error"`
}

func validateResult(body []byte, headers, trailers http.Header, expected expectation) string {
	var result resultEnvelope
	if !utf8.Valid(body) {
		return "invalid_json"
	}
	if err := json.Unmarshal(body, &result); err != nil {
		var syntaxError *json.SyntaxError
		if errors.As(err, &syntaxError) {
			return "invalid_json"
		}
		return "invalid_result"
	}
	if bytes.TrimSpace(body)[0] != '{' {
		return "invalid_result"
	}
	if result.Error != nil || headers.Get("X-Curral-Error") != "" || trailers.Get("X-Curral-Error") != "" {
		return "incomplete_result"
	}
	var count int64
	if len(result.RowCount) == 0 || bytes.Equal(result.RowCount, []byte("null")) ||
		json.Unmarshal(result.RowCount, &count) != nil || count < 0 {
		return "unknown_row_count"
	}
	for _, values := range [][]string{headers.Values("X-Curral-Row-Count"), trailers.Values("X-Curral-Row-Count")} {
		for _, value := range values {
			if value != fmt.Sprint(count) {
				return "unknown_row_count"
			}
		}
	}
	var columns []struct {
		Name *string `json:"name"`
		Type *string `json:"type"`
	}
	if json.Unmarshal(result.Columns, &columns) != nil || columns == nil ||
		len(result.Data) == 0 || result.Data[0] != '[' {
		return "invalid_result"
	}
	for _, col := range columns {
		if col.Name == nil || col.Type == nil {
			return "invalid_result"
		}
	}

	// The envelope decoder already checked the array syntax. Iterate without
	// retaining a slice of rows or decoding each cell.
	rows := json.NewDecoder(bytes.NewReader(result.Data))
	if _, err := rows.Token(); err != nil {
		return "invalid_result"
	}
	var seen int64
	var row json.RawMessage
	for rows.More() {
		if rows.Decode(&row) != nil || len(row) == 0 || row[0] != '{' {
			return "invalid_result"
		}
		seen++
	}
	if count != seen {
		return "unknown_row_count"
	}
	if expected.enabled {
		if seen != 1 || len(columns) != 1 {
			return "scalar_mismatch"
		}
		var cells map[string]json.RawMessage
		if json.Unmarshal(row, &cells) != nil || len(cells) != 1 {
			return "scalar_mismatch"
		}
		value, ok := jsonScalar(cells[*columns[0].Name])
		if !ok || value != expected.value {
			return "scalar_mismatch"
		}
	}
	return "valid"
}

type attempt struct {
	outcome string
	status  int
	bytes   int
	latency time.Duration
}

func newClient(cfg config) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = cfg.concurrency
	transport.MaxConnsPerHost = cfg.concurrency
	transport.MaxResponseHeaderBytes = 64 << 10
	return &http.Client{
		Transport: transport,
		Timeout:   cfg.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func query(client *http.Client, cfg config) attempt {
	req, err := http.NewRequest(http.MethodPost, cfg.endpoint, bytes.NewReader(cfg.payload))
	if err != nil {
		return attempt{outcome: "transport_error"}
	}
	// Prevent replay on a reused connection that fails before a write.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	} else {
		req.SetBasicAuth(cfg.user, cfg.password)
	}

	res, err := client.Do(req)
	if err != nil {
		return attempt{outcome: networkOutcome(err, "transport_error")}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, cfg.maxBytes+1))
	result := attempt{status: res.StatusCode, bytes: len(body)}
	switch {
	case res.StatusCode != http.StatusOK:
		result.outcome = "http_error"
	case int64(len(body)) > cfg.maxBytes:
		result.outcome = "body_too_large"
	case err != nil:
		result.outcome = networkOutcome(err, "truncated_body")
	default:
		result.outcome = validateResult(body, res.Header, res.Trailer, cfg.expected)
	}
	return result
}

func networkOutcome(err error, fallback string) string {
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout"
	}
	return fallback
}

type latencyPercentiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
}

type phaseReport struct {
	Requests         int                 `json:"requests"`
	ElapsedSeconds   float64             `json:"elapsed_seconds"`
	ValidQueries     int                 `json:"valid_queries"`
	ValidQueriesPerS float64             `json:"valid_queries_per_second"`
	Latency          *latencyPercentiles `json:"valid_latency_ms"`
	ResponseBytes    int64               `json:"response_body_bytes_read"`
	Outcomes         map[string]int      `json:"outcomes"`
	HTTPStatuses     map[int]int         `json:"http_errors_by_status"`
}

func runPhase(client *http.Client, cfg config, count int) phaseReport {
	report := phaseReport{
		Requests:     count,
		Outcomes:     make(map[string]int),
		HTTPStatuses: map[int]int{429: 0, 503: 0},
	}
	if count == 0 {
		return report
	}
	var next atomic.Int64
	var workers sync.WaitGroup
	results := make(chan attempt, cfg.concurrency)
	latencies := make([]time.Duration, 0, count)
	start := time.Now()
	for range min(cfg.concurrency, count) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for next.Add(1) <= int64(count) {
				started := time.Now()
				result := query(client, cfg)
				result.latency = time.Since(started)
				results <- result
			}
		}()
	}
	go func() {
		workers.Wait()
		close(results)
	}()
	for result := range results {
		report.Outcomes[result.outcome]++
		report.ResponseBytes += int64(result.bytes)
		switch result.outcome {
		case "valid":
			latencies = append(latencies, result.latency)
		case "http_error":
			report.HTTPStatuses[result.status]++
		}
	}
	report.ElapsedSeconds = time.Since(start).Seconds()
	report.ValidQueries = len(latencies)
	if len(latencies) > 0 {
		report.ValidQueriesPerS = float64(len(latencies)) / report.ElapsedSeconds
		slices.Sort(latencies)
		percentile := func(p int) float64 {
			return float64(latencies[(len(latencies)*p+99)/100-1]) / float64(time.Millisecond)
		}
		report.Latency = &latencyPercentiles{P50: percentile(50), P95: percentile(95), P99: percentile(99)}
	}
	return report
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cfg, err := parseConfig(args, getenv)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		fmt.Fprint(stderr, usage)
		return 2
	}

	client := newClient(cfg)
	defer client.CloseIdleConnections()
	warmup := runPhase(client, cfg, cfg.warmup)
	measured := runPhase(client, cfg, cfg.count)
	report := struct {
		Concurrency int         `json:"concurrency"`
		Warmup      phaseReport `json:"warmup"`
		Measured    phaseReport `json:"measured"`
	}{cfg.concurrency, warmup, measured}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		fmt.Fprintln(stderr, "could not write report")
		return 2
	}
	if measured.ValidQueries != cfg.count {
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}
