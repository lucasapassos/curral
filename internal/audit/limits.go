package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	maxFieldBytes    = 1024
	maxMetadataBytes = 32 << 10
	truncationMarker = "…"
)

// metadataBudget bounds the total input to the encoder, including collections.
// Each item is charged for its structure as well as its string bytes.
type metadataBudget struct {
	remaining int
	truncated bool
}

func boundedEvent(e Event) Event {
	// Caller context cannot spend the budget for server-derived evidence.
	// Preserve every inspected name. The statement and catalog expansion
	// determine the number of names, and each name has its own size limit.
	evidence := evidenceLimits{}
	for _, s := range []*string{
		&e.Event, &e.RequestID, &e.JobID, &e.JobName, &e.User, &e.AuthMethod, &e.Issuer, &e.RemoteAddr,
		&e.Database, &e.StatementType, &e.SQLSHA256, &e.Doc, &e.Decision,
		&e.DecidedBy, &e.PolicySHA256, &e.Version, &e.WorkerID, &e.WorkerInstance, &e.WorkloadClass, &e.ClusterRevision,
	} {
		*s = evidence.name(*s)
	}
	e.Targets = evidence.names(e.Targets)
	e.Tables = evidence.names(e.Tables)
	e.Functions = evidence.names(e.Functions)
	e.RowFilters = evidence.names(e.RowFilters)
	e.Roles = evidence.names(e.Roles)
	if e.MaskedColumns != nil {
		masked := make(map[string][]string, len(e.MaskedColumns))
		for table, columns := range e.MaskedColumns {
			masked[evidence.name(table)] = evidence.names(columns)
		}
		e.MaskedColumns = masked
	}

	server := metadataBudget{remaining: maxMetadataBytes}
	e.Limits = boundedMap(&server, e.Limits, func(v any) any { return server.value(v, 0) })
	e.TimingMS = boundedMap(&server, e.TimingMS, func(v float64) float64 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			server.truncated = true
			return 0
		}
		return v
	})

	caller := metadataBudget{remaining: maxMetadataBytes}
	for _, s := range []*string{&e.Actor, &e.Agent, &e.RunID, &e.ParentRunID, &e.ForwardedFor, &e.Error} {
		*s = caller.text(*s)
	}
	e.Identity = caller.value(e.Identity, 0)
	e.Caller = caller.value(e.Caller, 0)
	e.Truncated = e.Truncated || evidence.truncated || server.truncated || caller.truncated
	return e
}

type evidenceLimits struct {
	truncated bool
}

func (e *evidenceLimits) name(s string) string {
	// A shortened name occupies the last few lengths below the byte
	// limit, depending on its last UTF-8 character. Reserve that suffix
	// there so a literal name cannot shadow a shortened name.
	reservedSuffix := len(s) > maxFieldBytes-utf8.UTFMax && strings.HasSuffix(s, truncationMarker)
	if len(s) <= maxFieldBytes && !reservedSuffix {
		return s
	}
	e.truncated = true
	sum := sha256.Sum256([]byte(s))
	suffix := "~" + hex.EncodeToString(sum[:16]) + truncationMarker
	return prefix(s, maxFieldBytes-len(suffix)) + suffix
}

func (e *evidenceLimits) names(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, name := range in {
		out[i] = e.name(name)
	}
	return out
}

// LimitText bounds a diagnostic string using the audit writer's field limit.
func LimitText(s string) string { return cut(s, maxFieldBytes) }

func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	if limit < len(truncationMarker) {
		return ""
	}
	return prefix(s, limit-len(truncationMarker)) + truncationMarker
}

// prefix is called with an end inside s.
func prefix(s string, end int) string {
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func (b *metadataBudget) take(n int) bool {
	if n > b.remaining {
		b.truncated = true
		return false
	}
	b.remaining -= n
	return true
}

func (b *metadataBudget) text(s string) string {
	bounded := cut(s, min(maxFieldBytes, b.remaining))
	b.remaining -= len(bounded)
	b.truncated = b.truncated || len(s) > len(bounded) || (len(s) > maxFieldBytes)
	return bounded
}

func boundedMap[V any](b *metadataBudget, in map[string]V, bound func(V) V) map[string]V {
	if in == nil {
		return nil
	}
	out := make(map[string]V, min(len(in), 16))
	for k, v := range in {
		if !b.take(16) {
			break
		}
		// Keep the original key or omit the entry, so two keys cannot
		// collide after truncation.
		if len(k) > maxFieldBytes || !b.take(len(k)) {
			b.truncated = true
			continue
		}
		out[k] = bound(v)
	}
	return out
}

// Identity and caller contexts are JSON values decoded by the auth package.
func (b *metadataBudget) value(in any, depth int) any {
	if !b.take(16) || depth > 8 {
		b.truncated = true
		return nil
	}
	switch v := in.(type) {
	case nil, bool, int, int32, int64, uint, uint32, uint64:
		return v
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v
		}
	case string:
		return b.text(v)
	case json.Number:
		if len(v) > 0 && len(v) <= maxFieldBytes &&
			(v[0] == '-' || v[0] >= '0' && v[0] <= '9') &&
			strings.TrimSpace(string(v)) == string(v) && json.Valid([]byte(v)) && b.take(len(v)) {
			return v
		}
	case map[string]any:
		return boundedMap(b, v, func(v any) any { return b.value(v, depth+1) })
	case []any:
		if v == nil {
			return v
		}
		out := make([]any, 0, min(len(v), 16))
		for _, item := range v {
			if b.remaining < 16 {
				b.truncated = true
				break
			}
			out = append(out, b.value(item, depth+1))
		}
		return out
	}
	b.truncated = true
	return nil
}
