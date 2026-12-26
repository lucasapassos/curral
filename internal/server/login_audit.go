package server

import (
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
)

const DefaultAuthAuditInterval = 5 * time.Second
const DefaultAuthAuditBurst = 32

type authAuditSampler struct {
	mu         sync.Mutex
	last       time.Time
	available  int
	suppressed int64
}

func (a *authAuditSampler) sample(now time.Time, interval time.Duration, burst int) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last.IsZero() {
		a.last, a.available = now, burst
	}
	if elapsed := now.Sub(a.last) / interval; elapsed > 0 {
		a.available = a.available + int(min(elapsed, time.Duration(burst-a.available)))
		a.last = a.last.Add(elapsed * interval)
	}
	if a.available == 0 {
		a.suppressed++
		return 0, false
	}
	a.available--
	n := a.suppressed
	a.suppressed = 0
	return n, true
}

func clientLimitKey(addr string) string {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return addr
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

func (s *Server) loginFailure(c caller, method, user, reason string) {
	s.Metrics.AuthFailure(method)
	s.recordLogin(c, "auth_failure", method, user, reason, http.StatusUnauthorized)
}

func (s *Server) recordLogin(c caller, kind, method, user, reason string, status int) {
	interval := s.AuthAuditInterval
	if interval <= 0 {
		interval = DefaultAuthAuditInterval
	}
	burst := s.AuthAuditBurst
	if burst <= 0 {
		burst = DefaultAuthAuditBurst
	}
	suppressed, ok := s.authAudit.sample(time.Now(), interval, burst)
	if !ok {
		return
	}
	if s.Log != nil {
		s.Log.Info("authentication refused", "event", kind, "method", method, "user", audit.LimitText(user),
			"reason", audit.LimitText(reason), "client", c.addr, "request_id", c.requestID, "suppressed", suppressed)
	}
	if s.Audit != nil {
		ev := s.event(c, kind, nil)
		ev.User, ev.AuthMethod, ev.Error = user, method, reason
		ev.Suppressed = suppressed
		ev.Decision, ev.DecidedBy, ev.Status = "deny", "auth", status
		s.Audit.Record(ev)
	}
}

// FlushAuthAudit counts suppressed denials that have not yet accompanied a
// sample. Call it after draining the listeners and before closing the audit.
func (s *Server) FlushAuthAudit() {
	s.authAudit.mu.Lock()
	n := s.authAudit.suppressed
	s.authAudit.suppressed = 0
	s.authAudit.mu.Unlock()
	if n > 0 {
		s.Log.Info("authentication denials sampled", "suppressed", n)
		if s.Audit != nil {
			s.Audit.Record(&audit.Event{TS: time.Now().UTC(), Event: "auth_suppressed", Suppressed: n, Version: s.Version})
		}
	}
}
