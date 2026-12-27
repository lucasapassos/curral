package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
)

// relay returns the dispatch audit status and whether the public stream
// must be aborted after audit. No application body is buffered or replayed.
func (p *gatewayPool) relay(w http.ResponseWriter, ctx context.Context, node *gatewayNode, slot gateway.Reservation, ticket clusterTicket, data []byte, stream bool, ev *audit.Event) (int, bool) {
	var connected atomic.Bool
	var denied atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	lease, _ := ctx.Value(clusterQuotaKey{}).(quotaReservation)
	if lease != nil {
		trace.Got1xxResponse = p.quotaTrace(ctx, node, ticket, lease, &denied)
	}
	ctx = httptrace.WithClientTrace(ctx, trace)
	done := false
	defer func() {
		if done || !connected.Load() {
			slot.Release()
		} else {
			p.cancel(node, ticket, slot)
		}
	}()
	committed := false
	fail := func() (int, bool) {
		code := gatewayContextStatus(ctx)
		if code == 0 {
			code = 503
		}
		ev.Error = "worker response incomplete"
		if !committed {
			if code == 504 {
				writeError(w, code, "gateway timeout")
			} else if code != 499 {
				writeError(w, code, "worker unavailable")
			}
		}
		return code, committed
	}
	if gatewayContextStatus(ctx) != 0 {
		return fail()
	}
	resp, err := p.request(ctx, node.origin+"/internal/v1/execute", data)
	if err != nil {
		return fail()
	}
	defer resp.Body.Close()
	if trace.Got1xxResponse != nil && ((denied.Load() && resp.StatusCode != http.StatusTooManyRequests) || len(resp.Header.Values(clusterQuotaHeader)) != 0) {
		return fail()
	}
	if rejects := resp.Header.Values("X-Curral-Internal-Reject"); len(rejects) != 0 {
		p.quarantine(node)
		// The explicit protocol rejection is a definitive refusal of admission.
		done = len(rejects) == 1 && rejects[0] == "1" && (resp.StatusCode == 400 || resp.StatusCode == 403 || resp.StatusCode == 409)
		return fail()
	}
	if resp.StatusCode == 503 && resp.Header.Get("Retry-After") == "1" {
		w.Header().Set("Retry-After", "1")
	}
	_, declared := resp.Trailer["X-Curral-Complete"]
	if !declared || resp.StatusCode >= 300 && resp.StatusCode < 400 || resp.StatusCode < 200 || resp.Header.Get("Content-Encoding") != "" || gatewayContextStatus(ctx) != 0 {
		return fail()
	}
	for _, key := range []string{"Content-Type", "Retry-After", "X-Curral-Statement-Type", "X-Curral-Max-Rows"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	stream = stream && resp.StatusCode == 200
	if stream && ev.JobID != "" {
		proof := resp.Header.Values(partitionPolicyHeader)
		if len(proof) != 1 || !quotaHex(proof[0], 64) {
			return fail()
		}
		// Only the in-process fragment collector receives this private header.
		w.Header().Set(partitionPolicyHeader, proof[0])
	}
	if stream {
		w.Header().Set("Trailer", "X-Curral-Row-Count, X-Curral-Error")
	}
	w.WriteHeader(resp.StatusCode)
	committed = true
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if readErr == io.EOF {
			values := resp.Trailer.Values("X-Curral-Complete")
			done = len(values) == 1 && values[0] == ticket.InstanceID+"/"+ticket.RequestID
		}
		if gatewayContextStatus(ctx) != 0 {
			return fail()
		}
		if n > 0 {
			written, err := w.Write(buf[:n])
			ev.Bytes += int64(written)
			if err != nil || written != n {
				return fail()
			}
			if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return fail()
			}
		}
		if readErr != nil {
			break
		}
	}
	if !done || gatewayContextStatus(ctx) != 0 {
		return fail()
	}
	if stream {
		counts := resp.Trailer.Values("X-Curral-Row-Count")
		errs := resp.Trailer.Values("X-Curral-Error")
		if len(counts) != 1 || len(errs) > 1 || len(errs) == 1 && errs[0] != engine.ErrMaxRows.Error() {
			return fail()
		}
		rows, err := strconv.ParseUint(counts[0], 10, 63)
		if err != nil {
			return fail()
		}
		ev.Rows = int64(rows)
		w.Header().Set("X-Curral-Row-Count", counts[0])
		if len(errs) == 1 {
			ev.Error = errs[0]
			w.Header().Set("X-Curral-Error", errs[0])
		}
	}
	return resp.StatusCode, false
}
