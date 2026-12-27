package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/lucasapassos/curral/internal/policy"
)

type quotaClient struct {
	endpoint, epoch, revision string
	transport                 *http.Transport
}

func newQuotaClient(cfg ClusterConfig) (*quotaClient, error) {
	if cfg.QuotaCoordinator == "" && cfg.QuotaEpoch == "" {
		return nil, nil
	}
	if !quotaHex(cfg.QuotaEpoch, 32) || validateGatewayWorkers(map[string]string{"coordinator": cfg.QuotaCoordinator}) != nil || cfg.Admission.MaxPerIdentity != 0 {
		return nil, errors.New("quota coordination requires an HTTPS DNS origin, a 32-character lowercase hex epoch and zero max-active-per-identity")
	}
	tr, err := gatewayTransport(cfg.ClientTLS)
	if err != nil {
		return nil, err
	}
	tr.MaxConnsPerHost = 128
	tr.MaxIdleConnsPerHost = 32
	return &quotaClient{
		endpoint: cfg.QuotaCoordinator + quotaRPCPath, epoch: cfg.QuotaEpoch, revision: cfg.Revision,
		transport: tr,
	}, nil
}

func (c *quotaClient) rpc(ctx context.Context, q quotaRPC) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	q.Nonce, q.Epoch, q.Revision = quotaID(), c.epoch, c.revision
	data, err := json.Marshal(q)
	if err != nil || len(data) > quotaRPCBytes {
		return "", errQuotaUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(data))
	if err != nil {
		return "", errQuotaUnavailable
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		return "", errQuotaUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, quotaRPCBytes+1))
	if err != nil || ctx.Err() != nil || len(body) > quotaRPCBytes || len(resp.Trailer) != 0 || len(resp.Header.Values("Content-Encoding")) != 0 {
		return "", errQuotaUnavailable
	}
	if resp.StatusCode == 429 && len(body) == 0 && (q.Op == "acquire" || q.Op == "inspect") {
		return "", errConcurrency
	}
	var reply quotaReply
	if resp.StatusCode != 200 || len(resp.Header.Values("Content-Type")) != 1 || resp.Header.Get("Content-Type") != "application/json" ||
		!quotaDecode(body, &reply) || reply.Nonce != q.Nonce {
		return "", errQuotaUnavailable
	}
	if q.Op == "acquire" {
		if !quotaHex(reply.Lease, 32) {
			return "", errQuotaUnavailable
		}
	} else if reply.Lease != q.Lease {
		return "", errQuotaUnavailable
	}
	return reply.Lease, nil
}

func (c *quotaClient) ready(ctx context.Context) bool {
	if c == nil {
		return true
	}
	_, err := c.rpc(ctx, quotaRPC{Op: "ready"})
	return err == nil
}

// quotaDigest provides stable identifiers and checksums across gateways.
// Admission keys come from the authenticated principal and policy. Never
// pass passwords or bearer credentials here.
func quotaDigest(s string) string {
	if s == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(s))
	return hex.EncodeToString(digest[:])
}

func (c *quotaClient) acquire(ctx context.Context, a quotaAdmission, l policy.Limits) (*remoteQuotaLease, error) {
	return c.acquireTracked(ctx, a, l, nil, clusterTicket{})
}

func (c *quotaClient) acquireTracked(ctx context.Context, a quotaAdmission, l policy.Limits, recovery *gatewayRecovery, t clusterTicket) (*remoteQuotaLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Once sent, acquire can commit even if the public caller disconnects.
	// Let the RPC finish within its own timeout so we can return a known
	// lease before dispatch. Never retry an ambiguous acquire.
	a.User, a.Actor = quotaDigest(a.User), quotaDigest(a.Actor)
	id, err := c.rpc(context.Background(), quotaRPC{Op: "acquire", Admission: a, Group: quotaDigest(l.ConcurrencyGroup), Max: l.MaxConcurrency})
	if err != nil {
		return nil, err
	}
	lease := &remoteQuotaLease{client: c, id: id}
	if recovery != nil {
		if err := recovery.journal.save(id, t); err != nil {
			recovery.failed.Store(true)
			lease.release()
			return nil, errQuotaUnavailable
		}
		lease.recovery = recovery
	}
	if err := ctx.Err(); err != nil {
		lease.release()
		return nil, err
	}
	return lease, nil
}

type remoteQuotaLease struct {
	client   *quotaClient
	id       string
	recovery *gatewayRecovery
}

func (l *remoteQuotaLease) inspect(ctx context.Context, limits policy.Limits) (bool, error) {
	_, err := l.client.rpc(ctx, quotaRPC{Op: "inspect", Lease: l.id, Group: quotaDigest(limits.ConcurrencyGroup), Max: limits.MaxConcurrency})
	if errors.Is(err, errConcurrency) {
		return false, nil
	}
	return err == nil, err
}

func (l *remoteQuotaLease) release() {
	// Stay in the tracked handler or cancellation attempt, including during
	// drain. If both attempts fail the coordinator may retain this lease.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for range 2 {
		if _, err := l.client.rpc(ctx, quotaRPC{Op: "release", Lease: l.id}); err == nil {
			if l.recovery != nil {
				l.recovery.forget(l.id)
			}
			return
		}
		if ctx.Err() != nil {
			break
		}
	}
	if l.recovery != nil {
		l.recovery.retryRelease(l.id)
	}
}
