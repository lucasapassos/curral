package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/textproto"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/policy"
)

const (
	clusterQuotaPath   = "/internal/v1/quota"
	clusterQuotaHeader = "X-Curral-Quota"
	quotaHeaderLimit   = 8 << 10
	quotaDecisionLimit = 64 << 10
	quotaTimeout       = 5 * time.Second
)

var errQuotaUnavailable = errors.New("quota check unavailable")

type quotaChallenge struct {
	Nonce string `json:"nonce"`
	Group string `json:"group"`
	Max   int64  `json:"max"`
}

type quotaDecision struct {
	clusterTicket
	Nonce string `json:"nonce"`
	Grant bool   `json:"grant"`
}

// Only our own fixed wire encoding is valid. Round-tripping rejects
// aliases, duplicates, missing or null fields and invalid Unicode.
func quotaDecode(data []byte, dst any) bool {
	if json.Unmarshal(data, dst) != nil {
		return false
	}
	canonical, err := json.Marshal(dst)
	return err == nil && bytes.Equal(data, canonical)
}

func parseQuotaChallenge(header textproto.MIMEHeader) (quotaChallenge, bool) {
	var c quotaChallenge
	values := header.Values(clusterQuotaHeader)
	if len(values) != 1 || len(values[0]) > quotaHeaderLimit {
		return c, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(values[0])
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != values[0] || !quotaDecode(raw, &c) || c.Max < 0 || c.Max == 0 && c.Group == "" {
		return c, false
	}
	nonce, err := hex.DecodeString(c.Nonce)
	return c, err == nil && len(nonce) == 16 && hex.EncodeToString(nonce) == c.Nonce
}

type quotaWait struct {
	ctx    context.Context
	nonce  string
	result chan bool
}

// The pending decision lives on the active execution slot. Consume it
// under the same lock as slot removal, without waiting on network I/O.
func (s *workerSlots) decide(d quotaDecision) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.active[d.RequestID]
	if slot == nil || slot.deadline != d.DeadlineMS || time.Now().UnixMilli() >= d.DeadlineMS {
		return false
	}
	wait := slot.quota
	if wait == nil || wait.nonce != d.Nonce || wait.ctx.Err() != nil {
		return false
	}
	slot.quota = nil
	wait.result <- d.Grant
	return true
}

func (e *workerExecution) approve(ctx context.Context, l policy.Limits) error {
	if l.ConcurrencyGroup == "" && l.MaxConcurrency == 0 {
		return ctx.Err()
	}
	if len(l.ConcurrencyGroup) > quotaHeaderLimit || !utf8.ValidString(l.ConcurrencyGroup) || l.MaxConcurrency < 0 {
		return errQuotaUnavailable
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	c := quotaChallenge{Nonce: hex.EncodeToString(nonce[:]), Group: l.ConcurrencyGroup, Max: l.MaxConcurrency}
	data, err := json.Marshal(c)
	if err != nil || base64.RawURLEncoding.EncodedLen(len(data)) > quotaHeaderLimit {
		return errQuotaUnavailable
	}
	waitCtx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	wait := &quotaWait{ctx: waitCtx, nonce: c.Nonce, result: make(chan bool, 1)}
	slots := &e.worker.slots
	slots.mu.Lock()
	slot := slots.active[e.ticket.RequestID]
	if slot == nil || slot.deadline != e.ticket.DeadlineMS || slot.quota != nil || waitCtx.Err() != nil {
		slots.mu.Unlock()
		return errQuotaUnavailable
	}
	slot.quota = wait
	slots.mu.Unlock()

	// net/http immediately flushes informational responses. Flush() would
	// commit a final 200. Remove the private challenge before any final write.
	rc := http.NewResponseController(e.writer)
	deadline, _ := waitCtx.Deadline()
	_ = rc.SetWriteDeadline(deadline)
	e.writer.Header().Set(clusterQuotaHeader, base64.RawURLEncoding.EncodeToString(data))
	e.writer.WriteHeader(http.StatusEarlyHints)
	e.writer.Header().Del(clusterQuotaHeader)
	original, _ := ctx.Deadline()
	_ = rc.SetWriteDeadline(original)
	if ctx.Err() != nil {
		_ = rc.SetWriteDeadline(time.Now())
		return ctx.Err()
	}
	select {
	case grant := <-wait.result:
		if waitCtx.Err() != nil || !time.Now().Before(deadline) || time.Now().UnixMilli() >= e.ticket.DeadlineMS {
			return errQuotaUnavailable
		}
		if !grant {
			return errConcurrency
		}
		return nil
	case <-waitCtx.Done():
		return errQuotaUnavailable
	}
}

// Install only on the execution request. The callback uses the original
// context so the separate decision POST cannot recursively invoke it.
func (p *gatewayPool) quotaTrace(ctx context.Context, node *gatewayNode, t clusterTicket, lease quotaReservation, denied *atomic.Bool) func(int, textproto.MIMEHeader) error {
	var seen atomic.Bool
	return func(code int, header textproto.MIMEHeader) error {
		if code != http.StatusEarlyHints || !seen.CompareAndSwap(false, true) || ctx.Err() != nil ||
			t.InstanceID != node.pin.InstanceID || t.WorkerID != node.pin.WorkerID || t.Version != node.pin.Version || t.Revision != node.pin.Revision || time.Now().UnixMilli() >= t.DeadlineMS {
			return errQuotaUnavailable
		}
		c, ok := parseQuotaChallenge(header)
		if !ok {
			return errQuotaUnavailable
		}
		grant, err := lease.inspect(ctx, policy.Limits{MaxConcurrency: c.Max, ConcurrencyGroup: c.Group})
		if err != nil {
			return errQuotaUnavailable
		}
		denied.Store(!grant)
		body, err := json.Marshal(quotaDecision{clusterTicket: t, Nonce: c.Nonce, Grant: grant})
		if err != nil || len(body) > quotaDecisionLimit {
			return errQuotaUnavailable
		}
		rpc, cancel := context.WithTimeout(ctx, quotaTimeout)
		defer cancel()
		resp, err := p.request(rpc, node.origin+clusterQuotaPath, body)
		if err != nil {
			return errQuotaUnavailable
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return errQuotaUnavailable
		}
		return rpc.Err()
	}
}
