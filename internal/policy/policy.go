// Package policy evaluates Rego policies in-process with the OPA SDK.
package policy

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/loader"
	"github.com/open-policy-agent/opa/v1/rego"

	"github.com/lucasapassos/curral/internal/config"
)

type Policy struct {
	query   rego.PreparedEvalQuery
	pool    *rego.PreparedEvalQuery // optional dedicated worker pool
	limits  *rego.PreparedEvalQuery // optional per-request limits
	masks   *rego.PreparedEvalQuery // optional column masks
	filters *rego.PreparedEvalQuery // optional row predicates
	docs    *rego.PreparedEvalQuery // optional semantic document writes
	// SHA256 identifies the policy and data files loaded, so audit records
	// show which version of the rules made each decision.
	SHA256 string
	// DefaultDocs is set when document writes follow the built-in rules
	// because the policy files do not define DefaultDocsQuery.
	DefaultDocs bool
}

// DefaultDocsQuery is the decision on document writes. Unlike any other name,
// it falls back to built-in rules when the policy files do not define it.
const DefaultDocsQuery = "data.curral.docs_allow"

//go:embed docs_default.rego
var defaultDocsModule string

// Load compiles the given .rego files (and optional JSON/YAML data files,
// loaded under data.*) once. query is the decision, e.g. data.curral.allow;
// limitsQuery (optional, e.g. data.curral.limits) yields per-request limits.
func Load(ctx context.Context, query string, files []string, limitsQuery ...string) (*Policy, error) {
	q := Queries{Allow: query}
	if len(limitsQuery) > 0 {
		q.Limits = limitsQuery[0]
	}
	return LoadQueries(ctx, files, q)
}

// Queries names the rules a policy is evaluated with.
type Queries struct {
	Pool    string // optional, e.g. data.curral.pool
	Allow   string // required decision, e.g. data.curral.allow
	Limits  string // optional, e.g. data.curral.limits
	Masks   string // optional, e.g. data.curral.masks
	Filters string // optional, e.g. data.curral.row_filters
	Docs    string // optional, e.g. data.curral.docs_allow
}

// LoadQueries compiles the policy files once for every configured query.
func LoadQueries(ctx context.Context, files []string, q Queries) (*Policy, error) {
	query := q.Allow
	if len(files) == 0 {
		return nil, fmt.Errorf("no policy files given")
	}
	prepare := func(q string) (rego.PreparedEvalQuery, error) {
		return rego.New(
			rego.Query(q),
			rego.Load(files, nil),
			rego.StrictBuiltinErrors(true),
		).PrepareForEval(ctx)
	}
	pq, err := prepare(query)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	p := &Policy{query: pq}
	if q.Pool != "" {
		route, err := prepare(q.Pool)
		if err != nil {
			return nil, fmt.Errorf("policy pool: %w", err)
		}
		p.pool = &route
	}
	if q.Limits != "" {
		lq, err := prepare(q.Limits)
		if err != nil {
			return nil, fmt.Errorf("policy limits: %w", err)
		}
		p.limits = &lq
	}
	if q.Masks != "" {
		mq, err := prepare(q.Masks)
		if err != nil {
			return nil, fmt.Errorf("policy masks: %w", err)
		}
		p.masks = &mq
	}
	if q.Filters != "" {
		fq, err := prepare(q.Filters)
		if err != nil {
			return nil, fmt.Errorf("policy row filters: %w", err)
		}
		p.filters = &fq
	}
	if q.Docs != "" {
		dq, err := prepare(q.Docs)
		if err == nil && q.Docs == DefaultDocsQuery {
			var defined bool
			if defined, err = definesDocs(files); err == nil && !defined {
				p.DefaultDocs = true
				dq, err = rego.New(
					rego.Query("data.curral_default_docs.allow"),
					rego.Module("docs_default.rego", defaultDocsModule),
					rego.StrictBuiltinErrors(true),
				).PrepareForEval(ctx)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("policy docs: %w", err)
		}
		p.docs = &dq
	}
	if p.SHA256, err = hashFiles(files); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	return p, nil
}

// definesDocs reports whether the policy or data files say anything about
// DefaultDocsQuery. An undefined result is not enough to tell: rules that do
// not match a request are undefined too, and that means deny.
func definesDocs(files []string) (bool, error) {
	loaded, err := loader.NewFileLoader().All(files)
	if err != nil {
		return false, err
	}
	compiler, err := loaded.Compiler()
	if err != nil {
		return false, err
	}
	if len(compiler.GetRules(ast.MustParseRef(DefaultDocsQuery))) > 0 {
		return true, nil
	}
	data, _ := loaded.Documents["curral"].(map[string]any)
	_, ok := data["docs_allow"]
	return ok, nil
}

// Pool requires exactly one supported string decision. There is no fallback
// class for an unconfigured, undefined or ambiguous decision.
func (p *Policy) Pool(ctx context.Context, input map[string]any) (string, error) {
	if p == nil || p.pool == nil {
		return "", fmt.Errorf("policy pool: query not configured")
	}
	v, err := ast.InterfaceToValue(input)
	if err != nil {
		return "", fmt.Errorf("policy pool input: %w", err)
	}
	rs, err := p.pool.Eval(ctx, rego.EvalParsedInput(v))
	if err != nil {
		return "", fmt.Errorf("policy pool: %w", err)
	}
	if len(rs) != 1 || len(rs[0].Expressions) != 1 {
		return "", fmt.Errorf("policy pool: expected exactly one decision")
	}
	pool, ok := rs[0].Expressions[0].Value.(string)
	if !ok || (pool != "interactive" && pool != "batch") {
		return "", fmt.Errorf("policy pool: expected interactive or batch")
	}
	return pool, nil
}

// Limits narrow what an allowed request may use. Zero means no limit.
type Limits struct {
	Timeout time.Duration `json:"timeout,omitempty"`
	MaxRows int64         `json:"max_rows,omitempty"`
	// MaxConcurrency caps simultaneous queries of ConcurrencyGroup (by
	// default the user). Requests over it are refused, not queued.
	MaxConcurrency   int64  `json:"max_concurrency,omitempty"`
	ConcurrencyGroup string `json:"concurrency_group,omitempty"`
}

// Limits evaluates the limits query, if configured. An undefined result means
// no limits. timeout accepts a duration string ("30s") or seconds; max_rows a
// number.
func (p *Policy) Limits(ctx context.Context, input map[string]any) (Limits, error) {
	var l Limits
	if p.limits == nil {
		return l, nil
	}
	v, err := ast.InterfaceToValue(input)
	if err != nil {
		return l, err
	}
	rs, err := p.limits.Eval(ctx, rego.EvalParsedInput(v))
	if err != nil {
		return l, err
	}
	if len(rs) == 0 || len(rs[0].Expressions) == 0 {
		return l, nil
	}
	obj, ok := rs[0].Expressions[0].Value.(map[string]any)
	if !ok {
		return l, fmt.Errorf("limits must be an object, got %T", rs[0].Expressions[0].Value)
	}
	for k, val := range obj {
		switch k {
		case "timeout":
			switch t := val.(type) {
			case string:
				if l.Timeout, err = time.ParseDuration(t); err != nil {
					return l, fmt.Errorf("limits.timeout: %w", err)
				}
			case json.Number:
				f, err := t.Float64()
				if err != nil {
					return l, fmt.Errorf("limits.timeout: %w", err)
				}
				l.Timeout = time.Duration(f * float64(time.Second))
			default:
				return l, fmt.Errorf("limits.timeout: unsupported %T", val)
			}
		case "max_rows":
			n, ok := val.(json.Number)
			if !ok {
				return l, fmt.Errorf("limits.max_rows: unsupported %T", val)
			}
			if l.MaxRows, err = n.Int64(); err != nil {
				return l, fmt.Errorf("limits.max_rows: %w", err)
			}
		case "max_concurrency":
			n, ok := val.(json.Number)
			if !ok {
				return l, fmt.Errorf("limits.max_concurrency: unsupported %T", val)
			}
			if l.MaxConcurrency, err = n.Int64(); err != nil {
				return l, fmt.Errorf("limits.max_concurrency: %w", err)
			}
		case "concurrency_group":
			g, ok := val.(string)
			if !ok || g == "" {
				return l, fmt.Errorf("limits.concurrency_group must be a non-empty string")
			}
			l.ConcurrencyGroup = g
		default:
			return l, fmt.Errorf("limits: unknown key %q", k)
		}
	}
	if l.Timeout < 0 || l.MaxRows < 0 || l.MaxConcurrency < 0 {
		return l, fmt.Errorf("limits must not be negative")
	}
	return l, nil
}

// Masks evaluates the masks query, if configured: table -> column -> SQL
// expression replacing the column. An undefined result means no masks.
// Values are presets ("null", "redact", "last:N", "first:N", "email", "hash")
// or {"sql": "..."}. Anything malformed is an error, so the request is refused.
func (p *Policy) Masks(ctx context.Context, input map[string]any) (map[string]map[string]string, error) {
	if p.masks == nil {
		return nil, nil
	}
	v, err := ast.InterfaceToValue(input)
	if err != nil {
		return nil, err
	}
	rs, err := p.masks.Eval(ctx, rego.EvalParsedInput(v))
	if err != nil {
		return nil, err
	}
	if len(rs) == 0 || len(rs[0].Expressions) == 0 {
		return nil, nil
	}
	tables, ok := rs[0].Expressions[0].Value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("masks must be an object of tables, got %T", rs[0].Expressions[0].Value)
	}
	out := map[string]map[string]string{}
	for table, cols := range tables {
		if len(strings.Split(table, ".")) != 3 {
			return nil, fmt.Errorf("masks: table %q must be catalog.schema.table", table)
		}
		colMap, ok := cols.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("masks.%s must be an object of columns", table)
		}
		out[table] = map[string]string{}
		for col, m := range colMap {
			expr, err := maskSQL(col, m)
			if err != nil {
				return nil, fmt.Errorf("masks.%s.%s: %w", table, col, err)
			}
			out[table][col] = expr
		}
	}
	return out, nil
}

// MaskSaltPlaceholder is emitted by the "hash" column mask preset and replaced
// by the engine with the server's --mask-salt inside the protected subquery
// (never exposed as a DuckDB session variable readable by user SQL).
const MaskSaltPlaceholder = "__CURRAL_MASK_SALT__"

func maskSQL(col string, m any) (string, error) {
	c := `"` + strings.ReplaceAll(col, `"`, `""`) + `"`
	switch v := m.(type) {
	case string:
		switch {
		case v == "null":
			return "CASE WHEN false THEN " + c + " END", nil // NULL of the column's type
		case v == "redact":
			return "'***'", nil
		case v == "hash":
			return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE sha256(%s || ':' || CAST(%s AS VARCHAR)) END", c, MaskSaltPlaceholder, c), nil
		case v == "email":
			return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL WHEN strpos(CAST(%s AS VARCHAR), '@') > 1 THEN left(CAST(%s AS VARCHAR), 1) || '***@' || split_part(CAST(%s AS VARCHAR), '@', 2) ELSE '***' END", c, c, c, c), nil
		case strings.HasPrefix(v, "last:"):
			n, err := strconv.Atoi(strings.TrimPrefix(v, "last:"))
			if err != nil || n < 0 {
				return "", fmt.Errorf("invalid preset %q", v)
			}
			return fmt.Sprintf("'***' || right(CAST(%s AS VARCHAR), %d)", c, n), nil
		case strings.HasPrefix(v, "first:"):
			n, err := strconv.Atoi(strings.TrimPrefix(v, "first:"))
			if err != nil || n < 0 {
				return "", fmt.Errorf("invalid preset %q", v)
			}
			return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE left(CAST(%s AS VARCHAR), %d) || '***' END", c, c, n), nil
		}
		return "", fmt.Errorf("unknown preset %q (null, redact, last:N, first:N, email, hash or {\"sql\": ...})", v)
	case map[string]any:
		s, ok := v["sql"].(string)
		if !ok || strings.TrimSpace(s) == "" || len(v) != 1 {
			return "", fmt.Errorf(`custom masks are {"sql": "<expression>"}`)
		}
		if !config.StandaloneExpr(s) {
			return "", fmt.Errorf("custom mask must be a single SQL expression")
		}
		return s, nil
	}
	return "", fmt.Errorf("unsupported mask %T", m)
}

// hashFiles hashes names and contents of the given files, walking
// directories in lexical order.
func hashFiles(paths []string) (string, error) {
	h := sha256.New()
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%s\x00%d\x00", filepath.ToSlash(path), len(b))
			h.Write(b)
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Allow evaluates the decision. Anything but a single literal true is a deny.
func (p *Policy) Allow(ctx context.Context, input map[string]any) (bool, error) {
	return allowed(ctx, p.query, input)
}

// AllowDocs decides whether a semantic document may be created, updated or
// deleted. Without a docs query every write is denied; see DefaultDocsQuery for
// a policy that has no rule for it.
func (p *Policy) AllowDocs(ctx context.Context, input map[string]any) (bool, error) {
	if p.docs == nil {
		return false, nil
	}
	return allowed(ctx, *p.docs, input)
}

func allowed(ctx context.Context, q rego.PreparedEvalQuery, input map[string]any) (bool, error) {
	// Converting to an AST value up front skips OPA's JSON round-trip.
	v, err := ast.InterfaceToValue(input)
	if err != nil {
		return false, err
	}
	rs, err := q.Eval(ctx, rego.EvalParsedInput(v))
	if err != nil {
		return false, err
	}
	return rs.Allowed(), nil
}

// RowFilters evaluates table -> SQL predicate. Undefined means no additional
// predicate; errors fail closed. Predicates are ANDed with file-based RLS.
func (p *Policy) RowFilters(ctx context.Context, input map[string]any) (map[string]string, error) {
	if p.filters == nil {
		return nil, nil
	}
	v, err := ast.InterfaceToValue(input)
	if err != nil {
		return nil, err
	}
	rs, err := p.filters.Eval(ctx, rego.EvalParsedInput(v))
	if err != nil {
		return nil, err
	}
	if len(rs) == 0 || len(rs[0].Expressions) == 0 {
		return nil, nil
	}
	tables, ok := rs[0].Expressions[0].Value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("row_filters must be an object")
	}
	out := map[string]string{}
	for table, value := range tables {
		predicate, ok := value.(string)
		if len(strings.Split(table, ".")) != 3 || !ok || strings.TrimSpace(predicate) == "" || !config.StandaloneExpr(predicate) {
			return nil, fmt.Errorf("invalid row filter for %q", table)
		}
		out[table] = predicate
	}
	return out, nil
}
