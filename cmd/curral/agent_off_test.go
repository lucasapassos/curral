//go:build !agent

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The message a build without the agent gives for --agent: it says what is
// missing and where to get it.
func wantNoAgent(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "does not include the built-in chat agent") ||
		!strings.Contains(err.Error(), "-agent image") || !strings.Contains(err.Error(), "-tags agent") {
		t.Fatalf("%s: %v, want the refusal of a build without the agent", what, err)
	}
}

// --agent and CURRAL_AGENT are refused at once, before the required flags
// are even looked at; without them, serve and check go on as usual.
func TestAgentFlagWithoutAgentBuild(t *testing.T) {
	base := []string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego"}
	if f, err := parseFlags(base); err != nil || f.agent != "" {
		t.Fatalf("no --agent: %+v %v", f, err)
	}
	_, err := parseFlags(slices.Concat(base, []string{"--agent", "agent.yaml"}))
	wantNoAgent(t, "--agent", err)
	_, err = parseFlags([]string{"--agent", "agent.yaml"})
	wantNoAgent(t, "--agent alone", err)
	t.Setenv("CURRAL_AGENT", "agent.yaml")
	_, err = parseFlags(base)
	wantNoAgent(t, "CURRAL_AGENT", err)
	for _, checkOnly := range []bool{false, true} {
		wantNoAgent(t, "runServe", runServe([]string{"--agent", "agent.yaml"}, checkOnly))
	}
	t.Setenv("CURRAL_AGENT", "")
	if _, err := parseFlags(base); err != nil {
		t.Fatalf("empty CURRAL_AGENT: %v", err)
	}
}

// The default build must never link the agent again: nothing of
// internal/agent, internal/agentapi or the WebSocket library Slack needs,
// with the tags CI and the release build with (duckdb_arrow) and with none.
// With -tags agent they are there, which proves the check can fail.
func TestDefaultBuildHasNoAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	gobin := filepath.Join(os.Getenv("GOROOT"), "bin", "go")
	if _, err := os.Stat(gobin); err != nil {
		if gobin, err = exec.LookPath("go"); err != nil {
			t.Skip("no go tool")
		}
	}
	agentPkgs := func(tags string) []string {
		out, err := exec.Command(gobin, "list", "-tags", tags, "-deps", ".").CombinedOutput()
		if err != nil {
			t.Fatalf("go list -tags %q: %v\n%s", tags, err, out)
		}
		var found []string
		for pkg := range strings.FieldsSeq(string(out)) {
			if strings.Contains(pkg, "/internal/agent") || strings.HasPrefix(pkg, "github.com/coder/websocket") {
				found = append(found, pkg)
			}
		}
		return found
	}
	for _, tags := range []string{"", "duckdb_arrow"} {
		if found := agentPkgs(tags); len(found) > 0 {
			t.Errorf("the build with tags %q links the agent: %v", tags, found)
		}
	}
	found := agentPkgs("duckdb_arrow agent")
	for _, want := range []string{"/internal/agent", "/internal/agentapi", "/internal/agent/slack", "/internal/agent/telegram", "github.com/coder/websocket"} {
		if !slices.ContainsFunc(found, func(p string) bool { return strings.HasSuffix(p, want) }) {
			t.Errorf("the build with -tags agent does not link %s: %v", want, found)
		}
	}
}
