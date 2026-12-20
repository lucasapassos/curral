//go:build !agent

package server

import (
	"context"
	"net/http"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/docs"
)

// Without the agent build tag the built-in chat agent is not compiled in.
// These stubs are the seams agent.go fills in: each is empty or returns a
// constant, so the compiler inlines it and drops the branch it guards, and
// the request path is the one of a server that never had an agent. An agent
// token ("curral-agent.…") is then just a bearer token that is not an API
// key, refused like any invalid JWT.

type agentState struct{}

type agentCaller struct{}

func agentCallerOf(*http.Request) agentCaller { return agentCaller{} }

func (*Server) agentLogin(caller, string) (*auth.Principal, bool) { return nil, false }

func agentTokenElsewhere(string, string) (method, reason string, ok bool) { return "", "", false }

func agentEvent(*audit.Event, *auth.Principal) {}

type docAgent struct{}

func (*Server) docAgent(*http.Request, *auth.Principal, string) docAgent { return docAgent{} }

func (docAgent) event(action string) string { return "doc_" + action }

func (docAgent) refused() (int, string) { return 0, "" }

func (docAgent) beforePolicy(context.Context, *audit.Event, *docs.Doc, *docs.Doc) error { return nil }

func (docAgent) afterPolicy() error { return nil }

func (docAgent) handled(http.ResponseWriter, *http.Request, *audit.Event, error, func(int, string, string, string)) bool {
	return false
}
