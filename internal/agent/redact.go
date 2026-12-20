//go:build agent

package agent

import (
	"regexp"
	"strings"
)

// Text a Pi process writes about a failed model request (the error of a
// message, a retry's final error, a notice, stderr) is written by the model
// provider, and providers quote credentials in it: OpenAI answers a wrong
// key with "Incorrect API key provided: sk-proj-****abcd", others echo a
// header or a URL with a key in it. Such text is only ever logged (the
// person in the chat is told that the model could not be reached, nothing
// more), and redactCredentials runs on it first. What it keeps is what
// helps the operator: the status, the error type and code, the provider's
// explanation around the redacted part.

// redacted replaces what redactCredentials removes.
const redacted = "[redacted]"

// minCredential is the shortest credential value redacted by value, and
// credentialRun the shortest piece of one redacted where it appears on its
// own (a key cut short, or quoted with its middle masked).
const (
	minCredential = 8
	credentialRun = 10
)

// credentialName tells, by its name, a variable whose value is a
// credential: the provider keys and tokens (OPENAI_API_KEY, HF_TOKEN,
// AWS_SECRET_ACCESS_KEY, ...) and anything named like them that env passes.
var credentialName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|AUTH)`)

// credentialValues returns the values of the credential variables in env
// (NAME=value records, as a Pi process receives them), long enough to be
// redacted safely.
func credentialValues(env []string) []string {
	var out []string
	for _, kv := range env {
		name, v, ok := strings.Cut(kv, "=")
		if !ok || len(v) < minCredential || !credentialName.MatchString(name) {
			continue
		}
		out = append(out, v)
	}
	return out
}

// Patterns of credentials as providers quote them, whole or masked. Each
// keeps what names the credential (Bearer, api_key=) and replaces the value.
var credentialPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// An Authorization scheme and its credential.
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=*…\-]{8,}`), "${1} " + redacted},
	// A named value: api_key=..., "x-api-key": "...", token: ..., password=...
	{regexp.MustCompile(`(?i)\b((?:x-)?api[_-]?key|access[_-]?token|refresh[_-]?token|secret(?:[_-]?(?:access[_-]?)?key)?|password|passwd|token|key)(["']?\s*[:=]\s*["']?)[^\s"',;&]{6,}`), "${1}${2}" + redacted},
	// Keys by their well-known prefixes, in full or masked ("sk-proj-****abcd",
	// "sk-…abcd"): OpenAI and Anthropic (sk-), Google (AIza), xAI, Groq,
	// Hugging Face, GitHub, Slack, AWS access key ids, NVIDIA, Fireworks,
	// Replicate, GitLab.
	{regexp.MustCompile(`\b(?:sk|rk|pk)[-_][A-Za-z0-9_*…\-]*[A-Za-z0-9_*…]`), redacted},
	{regexp.MustCompile(`\b(?:AIza|xai-|gsk_|hf_|ghp_|gho_|ghu_|ghs_|github_pat_|xox[abposr]-|xapp-|AKIA|ASIA|nvapi-|fw_|r8_|glpat-)[A-Za-z0-9_*…\-]{4,}`), redacted},
	// Anything masked with asterisks or an ellipsis between key characters.
	{regexp.MustCompile(`[A-Za-z0-9_\-]*\*{3,}[A-Za-z0-9_\-]*`), redacted},
	{regexp.MustCompile(`[A-Za-z0-9_\-]{2,}…[A-Za-z0-9_\-]{2,}`), redacted},
	// Long hexadecimal runs.
	{regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`), redacted},
}

// longToken is a long run of base64 or base64url characters; one mixing
// letters and digits is taken for a key or a token (see redactCredentials).
var longToken = regexp.MustCompile(`[A-Za-z0-9+/_\-]{32,}={0,2}`)

// redactCredentials removes credentials from text: each of values where it
// appears, whole or as a run of at least credentialRun of its characters,
// then whatever matches credentialPatterns, then long runs of base64
// characters that mix letters and digits (keys, tokens, signatures; words
// and paths mix no digits in).
func redactCredentials(text string, values []string) string {
	if text == "" {
		return text
	}
	text = redactValues(text, values)
	for _, p := range credentialPatterns {
		text = p.re.ReplaceAllString(text, p.repl)
	}
	return longToken.ReplaceAllStringFunc(text, func(s string) string {
		if strings.ContainsAny(s, "0123456789") && strings.IndexFunc(s, isLetter) >= 0 {
			return redacted
		}
		return s
	})
}

func isLetter(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }

// redactValues replaces every run of text that is a piece, credentialRun
// bytes or longer, of one of values (a whole value included).
func redactValues(text string, values []string) string {
	var mark []bool
	for _, v := range values {
		if len(v) < minCredential {
			continue
		}
		run := min(credentialRun, len(v))
		for i := 0; i+run <= len(v); i++ {
			piece := v[i : i+run]
			for from := 0; from <= len(text)-run; {
				j := strings.Index(text[from:], piece)
				if j < 0 {
					break
				}
				if mark == nil {
					mark = make([]bool, len(text))
				}
				for k := from + j; k < from+j+run; k++ {
					mark[k] = true
				}
				from += j + 1
			}
		}
	}
	if mark == nil {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); {
		if !mark[i] {
			b.WriteByte(text[i])
			i++
			continue
		}
		b.WriteString(redacted)
		for i < len(text) && mark[i] {
			i++
		}
	}
	return b.String()
}
