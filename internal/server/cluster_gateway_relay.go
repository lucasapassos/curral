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
	"github.com/lucasapassos/curral/internal/encode"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/gateway"
)

// relay returns the dispatch audit status and whether the public stream
// must be aborted after audit. No application body is buffered or replayed.
func (p *gatewayPool) relay(w http.ResponseWriter, ctx context.Context, node *gatewayNode, slot gateway.Reservation, ticket clusterTicket, data []byte, stream bool, ev *audit.Event) (int, bool) {
	// Interrupt stalled reads on a dead boot without canceling the caller.
	// Only the caller's context determines public disconnect/timeout status.
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(node.exit, cancel)
	defer stop()
	var connected atomic.Bool
	var denied atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	lease, _ := ctx.Value(clusterQuotaKey{}).(quotaReservation)
	if lease != nil {
		trace.Got1xxResponse = p.quotaTrace(workerCtx, node, ticket, lease, &denied)
	}
	workerCtx = httptrace.WithClientTrace(workerCtx, trace)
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
	if node.fenced() || gatewayContextStatus(ctx) != 0 {
		return fail()
	}
	resp, err := p.request(workerCtx, node.origin+"/internal/v1/execute", data)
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
	return relayGatewayResponse(w, workerCtx, resp, stream, ev, ticket.InstanceID+"/"+ticket.RequestID, &done, &committed, fail)
}

// Both hops require explicit completion before a stream is considered successful.
func relayGatewayResponse(w http.ResponseWriter, ctx context.Context, resp *http.Response, stream bool, ev *audit.Event, proofID string, done, committed *bool, fail func() (int, bool)) (int, bool) {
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
		w.Header().Add("Trailer", "X-Curral-Row-Count, X-Curral-Error")
	}
	w.WriteHeader(resp.StatusCode)
	*committed = true
	// Flight consumes one IPC message at a time in this goroutine. The
	// ordinary read loop below must then see an immediate, proven EOF.
	var consumed bool
	if out, ok := w.(*gatewayFirstWrite); ok && stream {
		if flight, ok := out.ResponseWriter.(*flightResponse); ok {
			if resp.Header.Get("Content-Type") != encode.Arrow.ContentType() || flight.consume == nil {
				return fail()
			}
			var err error
			ev.Rows, err = flight.consume(ctx, io.TeeReader(resp.Body, w))
			ev.Bytes = flight.bytes
			if err != nil {
				return fail()
			}
			consumed = true
		}
	}
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if readErr == io.EOF {
			values := resp.Trailer.Values("X-Curral-Complete")
			*done = len(values) == 1 && values[0] == proofID
		}
		if gatewayContextStatus(ctx) != 0 {
			return fail()
		}
		if n > 0 {
			if consumed {
				return fail()
			}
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
	if !*done || gatewayContextStatus(ctx) != 0 {
		return fail()
	}
	if stream {
		counts := resp.Trailer.Values("X-Curral-Row-Count")
		errs := resp.Trailer.Values("X-Curral-Error")
		if len(counts) != 1 || len(errs) > 1 || len(errs) == 1 && errs[0] != engine.ErrMaxRows.Error() {
			return fail()
		}
		rows, err := strconv.ParseUint(counts[0], 10, 63)
		if err != nil || consumed && ev.Rows != int64(rows) {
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
