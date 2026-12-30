package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/encode"
)

// Private objects have no optional members. encoding/json alone accepts
// case-insensitive keys, missing fields, and null in place of scalar values.
func workerFields(v any, fields string, nullable ...string) bool {
	obj, ok := v.(map[string]any)
	names := strings.Fields(fields)
	if !ok || len(obj) != len(names) {
		return false
	}
	for _, name := range names {
		value, present := obj[name]
		if !present || value == nil && !slices.Contains(nullable, name) {
			return false
		}
	}
	return true
}

const workerTicketFields = "version revision worker_id instance_id request_id deadline_ms"

func workerDecode(data []byte, dst any) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return d.Decode(dst) == nil
}

func workerEnvelope(data jsontext.Value, call *clusterCall, cancel bool) bool {
	// IsValid rejects duplicate names (including nested context), malformed
	// Unicode and trailing input. Keep number lexemes intact in both passes.
	var fields map[string]any
	if !data.IsValid() || !workerDecode(data, &fields) {
		return false
	}
	if cancel {
		return workerFields(fields, workerTicketFields) && workerDecode(data, &call.clusterTicket)
	}
	if !workerFields(fields, workerTicketFields+" client_ip principal op args") ||
		!workerFields(fields["principal"], "name method issuer actor roles allowed_roles roles_before_ceiling attributes actor_max_concurrency identity caller", "identity", "caller", "roles_before_ceiling") ||
		!workerDecode(data, call) {
		return false
	}
	p := fields["principal"].(map[string]any)
	for _, name := range []string{"roles", "allowed_roles", "roles_before_ceiling"} {
		values, _ := p[name].([]any)
		for _, value := range values {
			if value == nil {
				return false
			}
		}
	}
	attrs, _ := p["attributes"].(map[string]any)
	for _, v := range attrs {
		if v == nil {
			return false
		}
	}
	if _, err := netip.ParseAddr(call.ClientIP); err != nil {
		return false
	}
	switch call.Op {
	case "query":
		return workerFields(fields["args"], "sql params database format dry_run max_rows")
	case "prepare":
		return workerFields(fields["args"], "sql database")
	case "flight_query":
		if !workerFields(fields["args"], "sql database params") {
			return false
		}
		params, ok := fields["args"].(map[string]any)["params"].([]any)
		if !ok || len(params) == 0 {
			return false
		}
		for _, param := range params {
			// Handles omit empty values, including empty strings and blobs.
			if workerFields(param, "t") {
				switch param.(map[string]any)["t"] {
				case "null", "string", "bytes":
					continue
				}
				return false
			}
			if !workerFields(param, "t v") || param.(map[string]any)["t"] == "null" {
				return false
			}
		}
		return true
	case "partition":
		if !workerFields(fields["args"], "job_id index job timeout_ns") {
			return false
		}
		j := fields["args"].(map[string]any)["job"]
		if !workerFields(j, "name database schema table key value cuts parallelism") {
			return false
		}
		cuts, ok := j.(map[string]any)["cuts"].([]any)
		if !ok || len(cuts) > 31 {
			return false
		}
		for _, cut := range cuts {
			if cut == nil {
				return false
			}
		}
		return true
	case "schema":
		return workerFields(fields["args"], "database schema table")
	case "databases":
		return workerFields(fields["args"], "")
	}
	return false
}

func workerQuery(raw json.RawMessage) (queryRequest, bool) {
	var q queryRequest
	if !workerDecode(raw, &q) || strings.TrimSpace(q.SQL) == "" || q.MaxRows < 0 || q.Params == nil {
		return q, false
	}
	f, ok := encode.ParseFormat(q.Format)
	_, err := convertParams(q.Params)
	return q, ok && string(f) == q.Format && err == nil
}

func workerContext(raw json.RawMessage) (*auth.ExecutionContext, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	return auth.DecodeExecutionContext(base64.RawURLEncoding.EncodeToString(raw))
}

// Only the gateway sees credentials and JWT claims. Reconstruct local users
// and keys from pinned settings, never from public authentication headers.
func (h *clusterWorker) principal(w clusterPrincipal) *auth.Principal {
	if strings.TrimSpace(w.Name) == "" || w.ActorMaxConcurrency < 0 || !h.pooled() && w.ActorMaxConcurrency != 0 || w.RolesBeforeCeiling != nil && len(w.RolesBeforeCeiling) == 0 {
		return nil
	}
	identity, err := workerContext(w.Identity)
	if err != nil {
		return nil
	}
	caller, err := workerContext(w.Caller)
	if err != nil || (identity != nil) != (w.Actor != "") || identity != nil && caller != nil {
		return nil
	}
	p := &auth.Principal{Name: w.Name, Method: w.Method}
	if w.Method != auth.MethodAPIKey && (identity != nil || caller != nil) {
		return nil
	}
	switch w.Method {
	case auth.MethodJWT:
		if w.Issuer == "" || !slices.Contains(h.cfg.Issuers, w.Issuer) {
			return nil
		}
		p.Issuer, p.Roles = w.Issuer, w.Roles
	case auth.MethodBasic:
		found := false
		for _, u := range h.cfg.Users.Users {
			if u.Name == w.Name {
				p.Roles = u.Roles
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	case auth.MethodAPIKey:
		name := w.Name
		if identity != nil {
			name = w.Actor
		}
		found := false
		for _, k := range h.cfg.Users.APIKeys {
			if k.Name != name {
				continue
			}
			expires, err := k.ExpiresAt()
			if err != nil || !expires.IsZero() && !time.Now().Before(expires) || k.Delegation != (identity != nil) || k.MaxConcurrency != w.ActorMaxConcurrency {
				return nil
			}
			p.ActorMaxConcurrency = k.MaxConcurrency
			p.Name, p.Roles, p.Attributes = k.Name, k.Roles, k.Attributes
			if k.Delegation {
				p.Delegation, p.AllowedRoles, p.DocsWrite = true, k.AllowedRoles, k.DocsWrite
				p, err = h.auth.Delegate(p, identity)
				if err != nil {
					return nil
				}
			} else {
				p.Caller = caller
			}
			found = true
			break
		}
		if !found {
			return nil
		}
	default:
		return nil
	}
	if p.ActorMaxConcurrency != w.ActorMaxConcurrency || p.Name != w.Name || p.Actor != w.Actor || p.Issuer != w.Issuer || !maps.Equal(p.Attributes, w.Attributes) ||
		!slices.Equal(p.Roles, w.Roles) || !slices.Equal(p.AllowedRoles, w.AllowedRoles) ||
		!slices.Equal(p.RolesBeforeCeiling, w.RolesBeforeCeiling) {
		return nil
	}
	return p
}
