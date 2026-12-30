package server

import (
	"context"
	"net/http"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

type accessConfig struct {
	auth   *auth.Authenticator
	policy *policy.Policy
	rules  *rls.Rules
}

type accessConfigKey struct{}

func (s *Server) currentConfig() *accessConfig {
	if c := s.config.Load(); c != nil {
		return c
	}
	return &accessConfig{}
}

func (s *Server) configFor(ctx context.Context) *accessConfig {
	if ctx != nil {
		if c, _ := ctx.Value(accessConfigKey{}).(*accessConfig); c != nil {
			return c
		}
	}
	return s.currentConfig()
}

func (s *Server) pinConfig(ctx context.Context) context.Context {
	if ctx.Value(accessConfigKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, accessConfigKey{}, s.currentConfig())
}

func (s *Server) editConfig(edit func(*accessConfig)) {
	for {
		old := s.config.Load()
		next := &accessConfig{}
		if old != nil {
			*next = *old
		}
		edit(next)
		if s.config.CompareAndSwap(old, next) {
			s.Events.invalidate()
			return
		}
	}
}

func (s *Server) policyFor(ctx context.Context) *policy.Policy { return s.configFor(ctx).policy }

// refreshHTTPPrincipal starts execution after a body has arrived. Basic
// credentials already verified against the same authenticator can be reused.
func (s *Server) refreshHTTPPrincipal(w http.ResponseWriter, r *http.Request, p *auth.Principal, on surface) (*http.Request, *auth.Principal) {
	current := s.currentConfig()
	old := s.configFor(r.Context())
	r = r.WithContext(context.WithValue(r.Context(), accessConfigKey{}, current))
	if p.Method == auth.MethodBasic && old.auth == current.auth {
		return r, p
	}
	c := s.httpCaller(r)
	header := r.Header.Get("Authorization")
	actor, agent := s.agentLogin(c, header)
	if !agent {
		var method, user, reason string
		actor, method, user, reason = s.authenticate(r.Context(), header, nil, nil)
		if actor == nil && reason != "" {
			s.loginFailure(c, method, user, reason)
		}
	}
	if actor == nil {
		writeError(w, http.StatusUnauthorized, "invalid or expired credentials")
		return r, nil
	}
	effective, err := s.executionPrincipal(r.Context(), actor, r.Header.Values(executionContextHeader), r.Header.Values(callerContextHeader), on)
	if err != nil {
		s.delegationDenied(c, actor)
		writeError(w, http.StatusForbidden, "execution identity refused")
		return r, nil
	}
	w.Header().Set(effectiveSubjectHeader, effective.Name)
	return r, effective
}

// ReloadConfig publishes all access controls together.
func (s *Server) ReloadConfig(a *auth.Authenticator, p *policy.Policy, rules *rls.Rules, err error) {
	ev := &audit.Event{TS: time.Now().UTC(), Event: "config_reload", Version: s.Version}
	if err != nil {
		ev.Decision, ev.Error = "error", oneLine(err.Error())
		if active := s.Policy(); active != nil {
			ev.PolicySHA256 = active.SHA256
		}
		s.Log.Error("reload failed; keeping previous users, policy and row filters", "err", err)
		s.Metrics.Reload("error")
	} else {
		old := s.config.Swap(&accessConfig{auth: a, policy: p, rules: rules})
		s.Events.invalidate()
		ev.Decision, ev.PolicySHA256 = "allow", p.SHA256
		s.Log.Info("users, policy and row filters reloaded", "policy_sha256", p.SHA256, "policy_changed", old == nil || old.policy == nil || old.policy.SHA256 != p.SHA256)
		s.Metrics.Reload("ok")
	}
	if s.Audit != nil {
		s.Audit.Record(ev)
	}
}

func callerAt(c caller, ctx context.Context) caller {
	c.ctx = ctx
	return c
}
