//go:build !agent

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/lucasapassos/curral/internal/server"
)

// This build has no built-in chat agent: it is compiled in only with the
// agent build tag (agent.go). --agent (or CURRAL_AGENT) is still a flag, so
// that asking for the agent fails at once and says how to get it, rather
// than as an unknown flag. Everything below the refusal in agentBuilt is
// never reached; it only gives runServe the names agent.go defines.

// agentAvailable reports, in curral version, that the agent is not compiled
// in.
const agentAvailable = false

// agentFlagNote ends the --agent usage line.
const agentFlagNote = " (not included in this build: see docs/agent.md)"

var errNoAgent = errors.New("--agent: this build of curral does not include the built-in chat agent; " +
	"use the -agent image (for example lucasapassos/curral:latest-agent) or a binary built with -tags agent (see docs/agent.md)")

// agentBuilt refuses any --agent.
func agentBuilt(path string) error {
	if path == "" {
		return nil
	}
	return errNoAgent
}

type (
	agentConfig  struct{}
	agentRuntime struct{}
)

func loadAgentFile(string) (*agentConfig, error) { return nil, errNoAgent }

func checkAgentWith(*agentConfig, *server.Server, string, io.Writer) (string, error) {
	return "", errNoAgent
}

func startAgent(string, *agentConfig, *server.Server, string, *slog.Logger) (*agentRuntime, error) {
	return nil, errNoAgent
}

func unsetAgentEnv(*agentConfig) {}

func stopAgent(context.Context, *agentRuntime, time.Duration) <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

func (*agentRuntime) reload() {}

func (*agentRuntime) serve(chan<- error) {}
