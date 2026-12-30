// Package config loads the catalog and users files.
package config

import (
	"fmt"
	"net/mail"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Catalog describes everything mounted into DuckDB at startup.
type Catalog struct {
	Extensions []string       `yaml:"extensions"`
	Settings   map[string]any `yaml:"settings"`
	Secrets    []Secret       `yaml:"secrets"`
	Databases  []Database     `yaml:"databases"`
	Default    string         `yaml:"default"`
	InitSQL    []string       `yaml:"init_sql"`

	// EnvRefs lists the environment variables the file referenced, so the
	// server can drop them from its environment once they are consumed.
	EnvRefs []string `yaml:"-"`
}

// Secret becomes CREATE SECRET name (TYPE type, key value, ...).
type Secret struct {
	Name   string         `yaml:"name"`
	Type   string         `yaml:"type"`
	Params map[string]any `yaml:"params"`
}

// Database becomes ATTACH 'path' AS name (key value, ...).
type Database struct {
	Name    string         `yaml:"name"`
	Path    string         `yaml:"path"`
	Schema  string         `yaml:"schema"` // schema for unqualified names; default main
	Options map[string]any `yaml:"options"`
	// CacheTTL enables curral's catalog metadata cache (Iceberg REST only),
	// e.g. "30s". Readers may see other writers' commits up to TTL late.
	CacheTTL string `yaml:"cache_ttl"`
}

// CacheDuration parses CacheTTL; zero means disabled.
func (d Database) CacheDuration() time.Duration {
	ttl, _ := time.ParseDuration(d.CacheTTL)
	return ttl
}

// Endpoint returns the ENDPOINT option, if any.
func (d Database) Endpoint() string {
	s, _ := lookupFold(d.Options, "ENDPOINT").(string)
	return s
}

// DefaultSchema is the schema USE selects for this database.
func (d Database) DefaultSchema() string {
	if d.Schema != "" {
		return d.Schema
	}
	return "main"
}

// Type returns the ATTACH TYPE option, defaulting to duckdb.
func (d Database) Type() string {
	if t, ok := lookupFold(d.Options, "TYPE").(string); ok && t != "" {
		return strings.ToLower(t)
	}
	return "duckdb"
}

// ReadOnly reports whether the database is attached READ_ONLY.
func (d Database) ReadOnly() bool {
	switch v := lookupFold(d.Options, "READ_ONLY").(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}

func lookupFold(m map[string]any, key string) any {
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return nil
}

// Users is the content of the users file.
type Users struct {
	Users      []User     `yaml:"users"`
	APIKeys    []APIKey   `yaml:"api_keys"`
	Identities []Identity `yaml:"identities"`
}

// Identity grants roles to users authenticated by OIDC, matched on the user
// claim: an exact value (ana@gmail.com) or a whole e-mail domain
// (*@example.com). Case-insensitive.
type Identity struct {
	Match  string   `yaml:"match"`
	Roles  []string `yaml:"roles"`
	Issuer string   `yaml:"issuer,omitempty"` // exact OIDC issuer, when scoped
}

// Matches reports whether user matches the identity pattern.
func (i Identity) Matches(user string) bool {
	return matchIdentity(strings.ToLower(i.Match), strings.ToLower(user))
}

// MatchesClaim matches a role grant. A domain grant expects a mailbox, and
// case folding must keep non-ASCII letters distinct from ASCII names.
func (i Identity) MatchesClaim(user string) bool {
	if strings.HasPrefix(i.Match, "*@") {
		addr, err := mail.ParseAddress(user)
		if err != nil || addr.Address != user {
			return false
		}
	}
	return matchIdentity(foldIdentityClaim(i.Match), foldIdentityClaim(user))
}

func foldIdentityClaim(name string) string {
	return strings.Map(func(r rune) rune {
		lower := unicode.ToLower(r)
		if r > unicode.MaxASCII && lower <= unicode.MaxASCII {
			return r
		}
		return lower
	}, name)
}

func matchIdentity(m, u string) bool {
	if domain, ok := strings.CutPrefix(m, "*@"); ok {
		at := strings.LastIndexByte(u, '@')
		return at > 0 && u[at+1:] == domain
	}
	return m == u
}

// APIKey authenticates a service with "Authorization: Bearer curral_...".
// Only the SHA-256 of the key is stored (generate with curral gen-api-key).
type APIKey struct {
	Name    string   `yaml:"name"`
	KeyHash string   `yaml:"key_sha256"`
	Roles   []string `yaml:"roles"`
	Expires string   `yaml:"expires"` // optional, RFC 3339 or YYYY-MM-DD
	// Delegation makes the key a trusted service that must name the
	// effective identity of every data request (X-Curral-Execution-Context).
	// Its own roles are never used for those requests.
	Delegation bool `yaml:"delegation"`
	// Attributes describe the service to the policy (input.actor.attributes)
	// and to the service itself (GET /v1/capabilities), e.g. its tenant.
	Attributes map[string]string `yaml:"attributes"`
	// DocsWrite lets a delegating key create, update and delete semantic
	// documents on behalf of the identity it names, when the docs policy
	// allows that identity. Without it, delegated requests never write.
	DocsWrite bool `yaml:"docs_write"`
	// AllowedRoles caps the effective roles of a delegating key: the
	// identity receives only subject_roles ∩ allowed_roles. Empty means no
	// ceiling (the policy still decides what the actor may assert).
	AllowedRoles []string `yaml:"allowed_roles"`
	// MaxConcurrency caps simultaneous requests using this API key (for a
	// delegating key, across all its delegated identities; 0 = unlimited).
	MaxConcurrency int64 `yaml:"max_concurrency"`
}

// ExpiresAt parses Expires; zero means no expiry.
func (k APIKey) ExpiresAt() (time.Time, error) {
	if k.Expires == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, k.Expires); err == nil {
		return t, nil
	}
	return time.Parse(time.DateOnly, k.Expires)
}

type User struct {
	Name         string   `yaml:"name"`
	PasswordHash string   `yaml:"password_hash"`
	Roles        []string `yaml:"roles"`
}

// OIDCProvider configures one OIDC issuer in an --oidc-providers file.
type OIDCProvider struct {
	Issuer               string        `yaml:"issuer"`
	Audience             string        `yaml:"audience"`
	UserClaim            string        `yaml:"user_claim"`
	RolesClaim           string        `yaml:"roles_claim"`
	RolePrefix           string        `yaml:"role_prefix"`
	Skew                 time.Duration `yaml:"skew"`
	RequireEmailVerified *bool         `yaml:"require_email_verified"`
	HostedDomains        []string      `yaml:"hosted_domains"`
}

// EmailVerificationRequired reports the configured setting, defaulting to
// verification when the provider identifies users by email.
func (p OIDCProvider) EmailVerificationRequired() bool {
	if p.RequireEmailVerified != nil {
		return *p.RequireEmailVerified
	}
	return p.UserClaim == "email"
}

// LoadOIDCProviders reads and validates a multi-provider OIDC configuration file.
func LoadOIDCProviders(path string) ([]OIDCProvider, error) {
	var doc struct {
		Providers []OIDCProvider `yaml:"providers"`
	}
	if err := loadYAML(path, &doc); err != nil {
		return nil, err
	}
	if len(doc.Providers) == 0 {
		return nil, fmt.Errorf("%s: no providers defined", path)
	}
	seen := make(map[string]bool, len(doc.Providers))
	for i, p := range doc.Providers {
		if p.Issuer == "" || p.Audience == "" {
			return nil, fmt.Errorf("%s: provider[%d]: issuer and audience are required", path, i)
		}
		if seen[p.Issuer] {
			return nil, fmt.Errorf("%s: duplicate issuer %q", path, p.Issuer)
		}
		seen[p.Issuer] = true
		if p.Skew < 0 {
			return nil, fmt.Errorf("%s: provider %q: negative skew %s", path, p.Issuer, p.Skew)
		}
	}
	return doc.Providers, nil
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidIdent reports whether s is a plain SQL identifier/keyword.
func ValidIdent(s string) bool { return identRe.MatchString(s) }

// LoadCatalog reads and validates a catalog file, expanding ${VAR} references
// in string values from the environment.
func LoadCatalog(path string) (*Catalog, error) {
	var c Catalog
	if err := loadYAML(path, &c); err != nil {
		return nil, err
	}
	refs := map[string]bool{}
	expandHook = func(name string) { refs[name] = true }
	err := c.expand()
	expandHook = nil
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for name := range refs {
		c.EnvRefs = append(c.EnvRefs, name)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Catalog) expand() error {
	var err error
	for i := range c.Secrets {
		if err = expandMap(c.Secrets[i].Params); err != nil {
			return fmt.Errorf("secret %q: %w", c.Secrets[i].Name, err)
		}
	}
	for i := range c.Databases {
		d := &c.Databases[i]
		if d.Path, err = ExpandEnv(d.Path); err != nil {
			return fmt.Errorf("database %q: %w", d.Name, err)
		}
		if d.Schema, err = ExpandEnv(d.Schema); err != nil {
			return fmt.Errorf("database %q: %w", d.Name, err)
		}
		if d.CacheTTL, err = ExpandEnv(d.CacheTTL); err != nil {
			return fmt.Errorf("database %q: %w", d.Name, err)
		}
		if err = expandMap(d.Options); err != nil {
			return fmt.Errorf("database %q: %w", d.Name, err)
		}
	}
	if err = expandMap(c.Settings); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	for i := range c.InitSQL {
		if c.InitSQL[i], err = ExpandEnv(c.InitSQL[i]); err != nil {
			return fmt.Errorf("init_sql[%d]: %w", i, err)
		}
	}
	return nil
}

func (c *Catalog) validate() error {
	for _, e := range c.Extensions {
		if !ValidIdent(e) {
			return fmt.Errorf("invalid extension name %q", e)
		}
	}
	for k := range c.Settings {
		if !ValidIdent(k) {
			return fmt.Errorf("invalid setting name %q", k)
		}
	}
	for _, s := range c.Secrets {
		if !ValidIdent(s.Name) || !ValidIdent(s.Type) {
			return fmt.Errorf("secret %q: name and type must be identifiers", s.Name)
		}
		for k := range s.Params {
			if !ValidIdent(k) {
				return fmt.Errorf("secret %q: invalid param %q", s.Name, k)
			}
		}
	}
	if len(c.Databases) == 0 {
		return fmt.Errorf("no databases defined")
	}
	seen := map[string]bool{}
	for _, d := range c.Databases {
		if !ValidIdent(d.Name) {
			return fmt.Errorf("invalid database name %q", d.Name)
		}
		if seen[strings.ToLower(d.Name)] {
			return fmt.Errorf("duplicate database %q", d.Name)
		}
		seen[strings.ToLower(d.Name)] = true
		if d.Path == "" {
			return fmt.Errorf("database %q: path is required", d.Name)
		}
		for k := range d.Options {
			if !ValidIdent(k) {
				return fmt.Errorf("database %q: invalid option %q", d.Name, k)
			}
		}
		if d.CacheTTL != "" {
			ttl, err := time.ParseDuration(d.CacheTTL)
			if err != nil || ttl < 0 {
				return fmt.Errorf("database %q: invalid cache_ttl %q", d.Name, d.CacheTTL)
			}
			if ttl > 0 && (d.Type() != "iceberg" || d.Endpoint() == "") {
				return fmt.Errorf("database %q: cache_ttl needs TYPE iceberg with an ENDPOINT", d.Name)
			}
		}
	}
	if c.Default == "" {
		c.Default = c.Databases[0].Name
	}
	if !seen[strings.ToLower(c.Default)] {
		return fmt.Errorf("default database %q is not defined", c.Default)
	}
	return nil
}

// LoadUsers reads and validates a users file.
func LoadUsers(path string) (*Users, error) {
	var u Users
	if err := loadYAML(path, &u); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, usr := range u.Users {
		if usr.Name == "" || usr.PasswordHash == "" {
			return nil, fmt.Errorf("%s: users need name and password_hash", path)
		}
		if seen[usr.Name] {
			return nil, fmt.Errorf("%s: duplicate user %q", path, usr.Name)
		}
		seen[usr.Name] = true
	}
	for _, id := range u.Identities {
		m := id.Match
		if d, ok := strings.CutPrefix(m, "*@"); ok {
			m = d
		}
		if m == "" || strings.Contains(m, "*") || len(id.Roles) == 0 {
			return nil, fmt.Errorf("%s: identity %q needs an exact user or *@domain and at least one role", path, id.Match)
		}
	}
	keys := map[string]bool{}
	for _, k := range u.APIKeys {
		if k.Name == "" || len(k.KeyHash) != 64 || strings.Trim(strings.ToLower(k.KeyHash), "0123456789abcdef") != "" {
			return nil, fmt.Errorf("%s: api key %q needs a name and a 64-hex key_sha256", path, k.Name)
		}
		if seen[k.Name] || keys[k.Name] {
			return nil, fmt.Errorf("%s: duplicate name %q", path, k.Name)
		}
		for name, v := range k.Attributes {
			if !identRe.MatchString(name) || len(name) > 64 || len(v) > 256 || strings.ContainsAny(v, "\r\n\x00") {
				return nil, fmt.Errorf("%s: api key %q: invalid attribute %q", path, k.Name, name)
			}
		}
		if k.DocsWrite && !k.Delegation {
			return nil, fmt.Errorf("%s: api key %q: docs_write needs delegation: true", path, k.Name)
		}
		if len(k.AllowedRoles) > 0 && !k.Delegation {
			return nil, fmt.Errorf("%s: api key %q: allowed_roles needs delegation: true", path, k.Name)
		}
		for _, r := range k.AllowedRoles {
			if strings.TrimSpace(r) == "" || strings.TrimSpace(r) != r {
				return nil, fmt.Errorf("%s: api key %q: invalid allowed_role %q", path, k.Name, r)
			}
		}
		if k.MaxConcurrency < 0 {
			return nil, fmt.Errorf("%s: api key %q: max_concurrency must be >= 0", path, k.Name)
		}
		keys[k.Name] = true
		if _, err := k.ExpiresAt(); err != nil {
			return nil, fmt.Errorf("%s: api key %q: invalid expires %q", path, k.Name, k.Expires)
		}
	}
	return &u, nil
}

func loadYAML(path string, out any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// expandHook, when set, sees every variable name ExpandEnv resolves.
var expandHook func(name string)

var envRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// ExpandEnv replaces ${VAR} and ${VAR:-default}. A missing variable without a
// default is an error, so a typo never silently becomes an empty credential.
func ExpandEnv(s string) (string, error) {
	return ExpandEnvWith(s, os.LookupEnv)
}

// ExpandEnvWith also supports reloads after startup credentials have been
// removed from the process environment.
func ExpandEnvWith(s string, lookup func(string) (string, bool)) (string, error) {
	var missing []string
	out := envRe.ReplaceAllStringFunc(s, func(m string) string {
		g := envRe.FindStringSubmatch(m)
		if expandHook != nil {
			expandHook(g[1])
		}
		if v, ok := lookup(g[1]); ok {
			return v
		}
		if g[2] != "" {
			return g[3]
		}
		missing = append(missing, g[1])
		return ""
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variable(s) not set: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func expandMap(m map[string]any) error {
	for k, v := range m {
		nv, err := expandValue(v)
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		m[k] = nv
	}
	return nil
}

func expandValue(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return ExpandEnv(t)
	case []any:
		for i := range t {
			nv, err := expandValue(t[i])
			if err != nil {
				return nil, err
			}
			t[i] = nv
		}
	case map[string]any:
		return t, expandMap(t)
	}
	return v, nil
}

// StandaloneExpr reports whether s can be wrapped in parentheses and
// combined with other SQL without escaping them: its parentheses balance
// outside string literals and quoted identifiers, and it holds no statement
// separator, comment or dollar quote. Row filters and SQL masks may be built
// by a policy from request attributes; this keeps a value such as
// "x') OR ('1'='1" from turning one predicate into an OR with another.
func StandaloneExpr(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\'', '"':
			// E'...' strings take backslash escapes.
			escapes := c == '\'' && i > 0 && (s[i-1] == 'e' || s[i-1] == 'E') &&
				(i == 1 || !isIdentByte(s[i-2]))
			j := i + 1
			for ; j < len(s); j++ {
				if escapes && s[j] == '\\' {
					j++
					continue
				}
				if s[j] == c {
					if j+1 < len(s) && s[j+1] == c {
						j++
						continue
					}
					break
				}
			}
			if j >= len(s) {
				return false
			}
			i = j
		case '(':
			depth++
		case ')':
			if depth--; depth < 0 {
				return false
			}
		case ';', '$':
			return false
		case '-', '/':
			if i+1 < len(s) && (s[i+1] == '-' && c == '-' || s[i+1] == '*' && c == '/') {
				return false
			}
		}
	}
	return depth == 0
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
