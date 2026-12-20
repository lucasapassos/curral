//go:build agent

package agent

import (
	"strings"
	"testing"
)

// Provider error texts as they reach the log: credentials gone, the status,
// the error type and the explanation kept.
func TestRedactCredentials(t *testing.T) {
	const key = "sk-proj-Q7xLmN2pR9sT4vW8yZ1aB3cD5eF6gH0jK"
	cases := []struct {
		name, in string
		gone     []string
		kept     []string
	}{
		{
			name: "openai 401, project key",
			in:   `401 {"error":{"message":"Incorrect API key provided: sk-proj-********************************************************************************************************************************************************0jK1. You can find your API key at https://platform.openai.com/account/api-keys.","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`,
			gone: []string{"0jK1", "sk-proj-"},
			kept: []string{"401", "Incorrect API key provided: " + redacted + ". You can find your API key at https://platform.openai.com/account/api-keys.", `"type":"invalid_request_error"`, `"code":"invalid_api_key"`},
		},
		{
			name: "openai, older masked form",
			in:   "Incorrect API key provided: sk-abc12***************************wxyz.",
			gone: []string{"abc12", "wxyz"},
			kept: []string{"Incorrect API key provided: " + redacted + "."},
		},
		{
			name: "ellipsis",
			in:   "Incorrect API key provided: sk-…abcd (status 401)",
			gone: []string{"abcd"},
			kept: []string{"status 401"},
		},
		{
			name: "the configured key, whole and in pieces",
			in:   "request with " + key + " failed; prefix " + key[:20] + " and middle " + key[12:30],
			gone: []string{key, key[:20], key[12:30], "Q7xLmN2pR9"},
			kept: []string{"request with ", " failed; prefix ", " and middle "},
		},
		{
			name: "bearer header",
			in:   "403 Forbidden: Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.c2lnbmF0dXJl",
			gone: []string{"eyJhbGciOiJIUzI1NiJ9", "c2lnbmF0dXJl"},
			kept: []string{"403 Forbidden", "Bearer " + redacted},
		},
		{
			name: "key in a url",
			in:   "GET https://generativelanguage.googleapis.com/v1beta/models?key=AIzaSyD-9tSrke72PouQMnMX-a7eZSW0jkFMBWY: 400 API key not valid",
			gone: []string{"AIzaSyD-9tSrke72PouQMnMX-a7eZSW0jkFMBWY", "9tSrke72"},
			kept: []string{"400 API key not valid", "key="},
		},
		{
			name: "long hex and base64 runs",
			in:   "x-api-key: 0123456789abcdef0123456789abcdef0123 and token dGhpc2lzYXNlY3JldHRva2VudGhhdGlzbG9uZzEyMzQ1Ng==",
			gone: []string{"0123456789abcdef", "dGhpc2lzYXNlY3JldHRva2Vu"},
			kept: []string{"x-api-key: " + redacted},
		},
		{
			name: "nothing to redact",
			in:   "429 Rate limit reached for gpt-4.1-mini in organization on tokens per min (TPM): Limit 200000, Used 199000. Please try again in 300ms. See https://platform.openai.com/docs/guides/rate-limits",
			kept: []string{"429 Rate limit reached for gpt-4.1-mini in organization on tokens per min (TPM): Limit 200000, Used 199000. Please try again in 300ms. See https://platform.openai.com/docs/guides/rate-limits"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redactCredentials(c.in, []string{key})
			for _, g := range c.gone {
				if strings.Contains(got, g) {
					t.Errorf("%q still in %q", g, got)
				}
			}
			for _, k := range c.kept {
				if !strings.Contains(got, k) {
					t.Errorf("%q lost from %q", k, got)
				}
			}
		})
	}
}

func TestCredentialValues(t *testing.T) {
	got := credentialValues([]string{"OPENAI_API_KEY=sk-0123456789", "HF_TOKEN=hf_abcdefghij", "AWS_SECRET_ACCESS_KEY=abcdefgh12",
		"TZ=America/Sao_Paulo", "AWS_REGION=us-east-1", "SHORT_KEY=abc", "NOEQUALS"})
	if strings.Join(got, ",") != "sk-0123456789,hf_abcdefghij,abcdefgh12" {
		t.Fatalf("credentialValues = %q", got)
	}
}
