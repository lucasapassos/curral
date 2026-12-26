// Command curral serves DuckDB queries over REST with authentication and
// Rego-based authorization.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"golang.org/x/term"
	"google.golang.org/grpc"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/metrics"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/policytest"
	"github.com/lucasapassos/curral/internal/rerank"
	"github.com/lucasapassos/curral/internal/rls"
	"github.com/lucasapassos/curral/internal/server"
)

const usage = `curral - REST proxy for DuckDB with auth and Rego policies

Usage:
  curral serve          [flags]   start the HTTP server
  curral check          [flags]   validate catalog, users and policy, then exit
  curral hash-password            read a password and print its bcrypt hash
  curral query          [flags] [SQL]  run a statement on a curral server (client)
  curral schema         [flags] [filters...]  list tables and columns you may query
  curral capabilities   [flags]   show server capabilities and your credential info
  curral mcp            [flags]   run an MCP stdio server backed by a curral server
  curral gen-api-key NAME [ROLE...]
                                  create an API key; prints the key once and the users-file entry
  curral install-extensions --extension-dir DIR NAME...
                                  install DuckDB extensions (e.g. at image build time)
  curral healthcheck    [URL]     GET URL (default http://127.0.0.1:8080/healthz), exit 0 if 200
  curral version                  print version information

Every flag can also be set with an environment variable CURRAL_<FLAG>,
e.g. --max-concurrency -> CURRAL_MAX_CONCURRENCY. Repeatable flags take a
comma-separated list from the environment.

Run 'curral serve -h' for the flag list.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:], false)
	case "check":
		err = runServe(os.Args[2:], true)
	case "hash-password":
		err = runHash()
	case "gen-api-key":
		err = runGenAPIKey(os.Args[2:])
	case "query":
		err = runQuery(os.Args[2:])
	case "schema":
		err = runSchema(os.Args[2:])
	case "capabilities":
		err = runCapabilities(os.Args[2:])
	case "mcp":
		err = runMCP(os.Args[2:])
	case "install-extensions":
		err = runInstallExtensions(os.Args[2:])
	case "healthcheck":
		err = runHealthcheck(os.Args[2:])
	case "version", "--version":
		err = runVersion()
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "curral:", err)
		os.Exit(1)
	}
}

type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	*l = append(*l, v)
	return nil
}

type serveFlags struct {
	listen            string
	catalog           string
	users             string
	policies          listFlag
	policyQuery       string
	limitsQuery       string
	masksQuery        string
	filtersQuery      string
	docsQuery         string
	docsDir           string
	docsScope         string
	docsNames         string
	docsSQL           string
	maskSalt          string
	mcpEnabled        bool
	policyTests       string
	jevKey            string
	jevThreshold      float64
	jevFloor          float64
	jevTimeout        time.Duration
	shortlist         int
	rowFilters        string
	rowFiltersMissing string
	maxConcurrency    int
	perUserConc       int64
	perActorConc      int64
	queueTimeout      time.Duration
	queryTimeout      time.Duration
	maxRows           int64
	maxBody           int64
	threads           int
	memoryLimit       string
	tempDir           string
	maxTempSize       string
	extensionDir      string
	externalAccess    bool
	allowedPaths      listFlag
	schemaTTL         time.Duration
	authCacheTTL      time.Duration
	logging           string
	outputs           loggingConfig
	overrides         loggingOverrides
	auditLog          string
	auditSQL          string
	auditQueue        int
	metricsListen     string
	flightListen      string
	serveSkill        string
	oidcIssuer        string
	oidcProviders     string
	oidcAudience      string
	oidcUserClaim     string
	oidcRolesClaim    string
	oidcSkew          time.Duration
	oidcVerified      bool
	oidcDomains       listFlag
	tlsCert           string
	tlsKey            string
	trustedProxies    listFlag
	ipMaxFail         int
	userMaxFail       int
	failWindow        time.Duration
	lockout           time.Duration
	logLevel          string
	logFormat         string
	agent             string
}

func parseFlags(args []string) (*serveFlags, error) {
	f := &serveFlags{}
	fs := flag.NewFlagSet("curral serve", flag.ContinueOnError)
	fs.StringVar(&f.listen, "listen", ":8080", "HTTP listen address")
	fs.StringVar(&f.catalog, "catalog", "", "catalog file: extensions, secrets, databases to ATTACH (required)")
	fs.StringVar(&f.users, "users", "", "users file with bcrypt password hashes and roles (required)")
	fs.Var(&f.policies, "policy", "Rego policy file, or JSON/YAML data file exposed as data.* (repeatable, required)")
	fs.StringVar(&f.filtersQuery, "policy-row-filters-query", "data.curral.row_filters", "Rego table-to-SQL row predicates, ANDed with file-based RLS")
	fs.StringVar(&f.policyQuery, "policy-query", "data.curral.allow", "Rego decision that must evaluate to true")
	fs.StringVar(&f.masksQuery, "policy-masks-query", "", "optional Rego rule with column masks per table, e.g. data.curral.masks")
	fs.StringVar(&f.docsDir, "docs-dir", "", "directory of semantic documents served at /v1/docs, one JSON file each; empty disables. Reloaded on SIGHUP")
	fs.StringVar(&f.docsQuery, "policy-docs-query", "data.curral.docs_allow", "Rego decision allowing writes to /v1/docs (undefined = deny); used with --docs-dir")
	fs.StringVar(&f.docsScope, "docs-scope", server.DocsScopeAll, "who reads which documents: all (every authenticated user reads every document) or schema (a document about tables or schemas is served only to callers who may query one of them, as in /v1/schema); needs --docs-dir")
	fs.StringVar(&f.docsNames, "docs-validate-names", server.DocsNamesOff, "what document writes do with context.tables and context.schemas: off (saved as written), warn (names resolving to one catalog object are qualified, the rest logged) or strict (a name not resolving to exactly one object is refused with 400); needs --docs-dir")
	fs.StringVar(&f.docsSQL, "docs-validate-sql", server.DocsSQLOff, "what document writes (and curral check) do with context.sqls[].sql: off, warn (prepare and log failures) or strict (refuse invalid SQL with 400); needs --docs-dir")
	fs.StringVar(&f.maskSalt, "mask-salt", "", "secret salt for the hash column mask preset (prefer CURRAL_MASK_SALT)")
	fs.BoolVar(&f.mcpEnabled, "mcp", false, "enable the Streamable HTTP MCP endpoint at POST /mcp")
	fs.StringVar(&f.policyTests, "policy-tests", "", "YAML file of declarative policy test cases to run in curral check")
	fs.StringVar(&f.jevKey, "jev-key", "", "TypeSafe API key: /v1/docs/search asks Jev which documents fit the question (sends their content to TypeSafe); empty ranks by BM25 alone. Prefer CURRAL_JEV_KEY")
	fs.Float64Var(&f.jevThreshold, "jev-threshold", rerank.DefaultThreshold, "minimum Jev probability (0-1) for a document to match a search")
	fs.Float64Var(&f.jevFloor, "jev-floor", rerank.DefaultFloor, "when no document reaches --jev-threshold, return those at or above this as weak matches (below_threshold); 0 returns the best whatever their probability")
	fs.DurationVar(&f.jevTimeout, "jev-timeout", 5*time.Second, "time a search waits for Jev; documents not judged by then keep their BM25 place")
	fs.IntVar(&f.shortlist, "search-shortlist", 20, "best BM25 candidates a search hands to Jev")
	fs.StringVar(&f.rowFilters, "row-filters", "", "row-level security file (per table, which rows matching users see); reloaded on SIGHUP")
	fs.StringVar(&f.rowFiltersMissing, "row-filters-missing", "strict", "what to do when a table in --row-filters does not exist yet: strict (abort boot/reload) or warn (log and keep the rule)")
	fs.StringVar(&f.limitsQuery, "policy-limits-query", "", "optional Rego rule with per-request limits {timeout, max_rows}, e.g. data.curral.limits")
	fs.IntVar(&f.maxConcurrency, "max-concurrency", 8, "queries executing at the same time")
	fs.Int64Var(&f.perUserConc, "max-concurrency-per-user", 0, "queries one user may run at once when the policy sets no max_concurrency (0 = no limit)")
	fs.Int64Var(&f.perActorConc, "max-concurrency-per-actor", 0, "concurrent queries one delegating API key (actor) may run at once across all its identities (0 = no limit)")
	fs.DurationVar(&f.queueTimeout, "queue-timeout", 5*time.Second, "how long a query waits for a free slot before 503")
	fs.DurationVar(&f.queryTimeout, "query-timeout", 60*time.Second, "maximum query duration (0 = none)")
	fs.Int64Var(&f.maxRows, "max-rows", 0, "maximum rows returned per query (0 = unlimited)")
	fs.Int64Var(&f.maxBody, "max-body", 1<<20, "maximum request body size in bytes")
	fs.IntVar(&f.threads, "threads", 0, "DuckDB threads (0 = DuckDB default)")
	fs.StringVar(&f.memoryLimit, "memory-limit", "", "DuckDB memory_limit, e.g. 8GB")
	fs.StringVar(&f.tempDir, "temp-dir", "", "DuckDB temp_directory for spilling")
	fs.StringVar(&f.maxTempSize, "max-temp-size", "", "DuckDB max_temp_directory_size, e.g. 20GB")
	fs.StringVar(&f.extensionDir, "extension-dir", "", "DuckDB extension_directory (for offline/preinstalled extensions)")
	fs.BoolVar(&f.externalAccess, "external-access", false, "keep enable_external_access on (lets queries read files/URLs)")
	fs.Var(&f.allowedPaths, "allowed-path", "path or URL prefix still reachable with external access off (repeatable)")
	fs.DurationVar(&f.schemaTTL, "schema-cache-ttl", 10*time.Minute, "reuse the /v1/schema listing for this long, then reload it in the background; DDL through curral reloads it at once (0 = load on every request)")
	fs.DurationVar(&f.authCacheTTL, "auth-cache-ttl", 5*time.Minute, "cache successful password checks for this long (0 = off)")
	fs.StringVar(&f.logging, "logging", "", "optional logging YAML file (audit, exports, live events and query history)")
	fs.StringVar(&f.auditLog, "audit-log", "", "audit log file (JSON lines), '-' for stdout; empty disables local auditing. Queries are refused while it cannot be written; SIGHUP reopens it")
	fs.StringVar(&f.auditSQL, "audit-sql", server.AuditSQLRedacted, "SQL text in audit events: redacted (literals become ?), full or hash")
	fs.IntVar(&f.auditQueue, "audit-queue", 4096, "audit events buffered in memory")
	fs.StringVar(&f.metricsListen, "metrics-listen", "", "serve Prometheus /metrics on this separate address (e.g. 127.0.0.1:9090); empty disables")
	fs.StringVar(&f.serveSkill, "serve-skill", server.SkillDocs, "how much of the agent skill to serve, unauthenticated, at GET / and GET /skill/...: docs (SKILL.md and the API reference; the scripts come from the repository at this version), all (also the scripts, over TLS or to loopback only) or off")
	fs.StringVar(&f.flightListen, "flight-listen", "", "serve Arrow Flight SQL (JDBC/ADBC clients such as DBeaver and DataGrip) on this address, e.g. :31337, with the same users, policy, TLS and audit as HTTP; empty disables")
	fs.StringVar(&f.oidcIssuer, "oidc-issuer", "", "accept bearer JWTs from this OIDC issuer (discovery + JWKS); empty disables")
	fs.StringVar(&f.oidcProviders, "oidc-providers", "", "YAML file listing multiple OIDC providers (mutually exclusive with --oidc-issuer)")
	fs.StringVar(&f.oidcAudience, "oidc-audience", "", "required audience (aud) of JWTs")
	fs.StringVar(&f.oidcUserClaim, "oidc-user-claim", "sub", "JWT claim used as the user name (e.g. email, preferred_username)")
	fs.StringVar(&f.oidcRolesClaim, "oidc-roles-claim", "roles", "JWT claim with the roles; dotted paths allowed (realm_access.roles)")
	fs.DurationVar(&f.oidcSkew, "oidc-skew", 30*time.Second, "clock skew tolerated when validating JWT times")
	fs.BoolVar(&f.oidcVerified, "oidc-require-email-verified", true, "with --oidc-user-claim email, reject tokens without email_verified=true (disable for providers that never send it, e.g. Entra ID)")
	fs.Var(&f.oidcDomains, "oidc-hosted-domain", "only accept Google tokens whose hd claim is this Workspace domain (repeatable)")
	fs.StringVar(&f.tlsCert, "tls-cert", "", "serve HTTPS with this certificate (PEM, full chain); reloaded on SIGHUP")
	fs.StringVar(&f.tlsKey, "tls-key", "", "private key for --tls-cert (PEM)")
	fs.Var(&f.trustedProxies, "trusted-proxy", "CIDR or IP of a reverse proxy allowed to set X-Forwarded-For (repeatable)")
	fs.IntVar(&f.ipMaxFail, "auth-ip-max-failures", 10, "failed logins from one client IP within the window before it is locked out (0 = off)")
	fs.IntVar(&f.userMaxFail, "auth-user-max-failures", 30, "failed logins for one user name within the window before it is locked out (0 = off)")
	fs.DurationVar(&f.failWindow, "auth-failure-window", 5*time.Minute, "window in which failed logins are counted")
	fs.DurationVar(&f.lockout, "auth-lockout", 15*time.Minute, "how long a lockout lasts")
	fs.StringVar(&f.logLevel, "log-level", "info", "debug, info, warn or error")
	fs.StringVar(&f.logFormat, "log-format", "text", "text or json")
	fs.StringVar(&f.agent, "agent", "", "agent file: a built-in chat agent (Slack, Telegram) answering people with their own identity, through Pi processes on a loopback listener; empty disables. Reloaded on SIGHUP"+agentFlagNote)

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if err := applyEnv(fs); err != nil {
		return nil, err
	}
	// Before the required flags: a build without the agent says so first.
	if err := agentBuilt(f.agent); err != nil {
		return nil, err
	}
	var missing []string
	if f.catalog == "" {
		missing = append(missing, "--catalog")
	}
	if f.users == "" {
		missing = append(missing, "--users")
	}
	if len(f.policies) == 0 {
		missing = append(missing, "--policy")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required flags: %s", strings.Join(missing, ", "))
	}
	if (f.tlsCert == "") != (f.tlsKey == "") {
		return nil, fmt.Errorf("--tls-cert and --tls-key go together")
	}
	if f.oidcProviders != "" && f.oidcIssuer != "" {
		return nil, fmt.Errorf("--oidc-providers and --oidc-issuer are mutually exclusive")
	}
	if !server.ValidDocsScope(f.docsScope) {
		return nil, fmt.Errorf("--docs-scope must be %s or %s", server.DocsScopeAll, server.DocsScopeSchema)
	}
	if f.docsScope != server.DocsScopeAll && f.docsDir == "" {
		return nil, fmt.Errorf("--docs-scope %s needs --docs-dir", f.docsScope)
	}
	if !server.ValidDocsNames(f.docsNames) {
		return nil, fmt.Errorf("--docs-validate-names must be %s, %s or %s", server.DocsNamesOff, server.DocsNamesWarn, server.DocsNamesStrict)
	}
	if f.docsNames != server.DocsNamesOff && f.docsDir == "" {
		return nil, fmt.Errorf("--docs-validate-names %s needs --docs-dir", f.docsNames)
	}
	if !server.ValidDocsSQL(f.docsSQL) {
		return nil, fmt.Errorf("--docs-validate-sql must be %s, %s or %s", server.DocsSQLOff, server.DocsSQLWarn, server.DocsSQLStrict)
	}
	if f.docsSQL != server.DocsSQLOff && f.docsDir == "" {
		return nil, fmt.Errorf("--docs-validate-sql %s needs --docs-dir", f.docsSQL)
	}
	if f.jevThreshold <= 0 || f.jevThreshold > 1 {
		return nil, fmt.Errorf("--jev-threshold must be above 0 and at most 1")
	}
	if f.jevFloor < 0 || f.jevFloor >= f.jevThreshold {
		return nil, fmt.Errorf("--jev-floor must be at least 0 and below --jev-threshold")
	}
	if f.shortlist < 1 {
		return nil, fmt.Errorf("--search-shortlist must be at least 1")
	}
	if f.perUserConc < 0 {
		return nil, fmt.Errorf("--max-concurrency-per-user must be >= 0")
	}
	if f.perActorConc < 0 {
		return nil, fmt.Errorf("--max-concurrency-per-actor must be >= 0")
	}
	switch f.rowFiltersMissing {
	case "strict", "warn":
	default:
		return nil, fmt.Errorf("--row-filters-missing must be strict or warn")
	}
	switch f.serveSkill {
	case server.SkillDocs, server.SkillAll, server.SkillOff:
	default:
		return nil, fmt.Errorf("--serve-skill must be docs, all or off")
	}
	if err := f.configureLogging(fs); err != nil {
		return nil, err
	}
	switch f.auditSQL {
	case server.AuditSQLRedacted, server.AuditSQLFull, server.AuditSQLHash:
	default:
		return nil, fmt.Errorf("--audit-sql must be redacted, full or hash")
	}
	return f, nil
}

// applyEnv fills flags not given on the command line from CURRAL_* variables.
func applyEnv(fs *flag.FlagSet) error {
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	var err error
	fs.VisitAll(func(fl *flag.Flag) {
		if set[fl.Name] || err != nil {
			return
		}
		env := "CURRAL_" + strings.ToUpper(strings.ReplaceAll(fl.Name, "-", "_"))
		v, ok := os.LookupEnv(env)
		if !ok {
			return
		}
		if _, isList := fl.Value.(*listFlag); isList {
			for item := range strings.SplitSeq(v, ",") {
				if item = strings.TrimSpace(item); item != "" {
					if err = fs.Set(fl.Name, item); err != nil {
						return
					}
				}
			}
			return
		}
		if e := fs.Set(fl.Name, v); e != nil {
			err = fmt.Errorf("%s: %w", env, e)
		}
	})
	return err
}

func newLogger(level, format string) (*slog.Logger, error) {
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(level)); err != nil {
		return nil, err
	}
	opts := &slog.HandlerOptions{Level: lv}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts)), nil
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts)), nil
}

func runServe(args []string, checkOnly bool) error {
	f, err := parseFlags(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	log, err := newLogger(f.logLevel, f.logFormat)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cat, err := config.LoadCatalog(f.catalog)
	if err != nil {
		return err
	}
	users, err := config.LoadUsers(f.users)
	if err != nil {
		return err
	}
	loadPolicy := func(ctx context.Context) (*policy.Policy, error) {
		q := policy.Queries{Allow: f.policyQuery, Limits: f.limitsQuery, Masks: f.masksQuery, Filters: f.filtersQuery}
		if f.docsDir != "" || (checkOnly && f.policyTests != "") {
			q.Docs = f.docsQuery
		}
		return policy.LoadQueries(ctx, f.policies, q)
	}
	pol, err := loadPolicy(ctx)
	if err != nil {
		return err
	}
	// The agent file may reference the same variables as the catalog: it is
	// read while they are still set, and before the engine opens, so a broken
	// file fails fast. Its own are removed once the agent has started
	// (unsetAgentEnv).
	var agentCfg *agentConfig
	if f.agent != "" {
		if agentCfg, err = loadAgentFile(f.agent); err != nil {
			return err
		}
	}
	var events *server.Events
	var running func() []audit.Event
	if f.outputs.Events.Enabled || f.outputs.History.Enabled {
		buffer := 0
		if f.outputs.Events.Enabled {
			buffer = f.outputs.Events.BufferSize
		}
		events = server.NewEvents(buffer, f.outputs.Events.Heartbeat)
		if f.outputs.History.Enabled {
			running = events.Running
		}
	}
	eng, err := engine.Open(ctx, cat, engine.Options{
		AuditHistory:   f.outputs.source,
		Running:        running,
		MaxConcurrency: f.maxConcurrency,
		QueueTimeout:   f.queueTimeout,
		QueryTimeout:   f.queryTimeout,
		Threads:        f.threads,
		MemoryLimit:    f.memoryLimit,
		TempDir:        f.tempDir,
		MaxTempSize:    f.maxTempSize,
		ExtensionDir:   f.extensionDir,
		ExternalAccess: f.externalAccess,
		AllowedPaths:   f.allowedPaths,
		SchemaCacheTTL: f.schemaTTL,
	}, log)
	if err != nil {
		return err
	}
	defer eng.Close()
	// The catalog's credentials now live inside DuckDB; keep them out of the
	// process environment so nothing that can read it later finds them.
	for _, name := range cat.EnvRefs {
		os.Unsetenv(name)
	}
	if f.maskSalt != "" {
		os.Unsetenv("CURRAL_MASK_SALT")
	}

	dbs := make([]string, 0, len(eng.Databases()))
	for _, d := range eng.Databases() {
		dbs = append(dbs, d.Name)
	}
	rowRules, err := loadRowFilters(ctx, f.rowFilters, eng, f.rowFiltersMissing, log)
	if err != nil {
		return err
	}
	if checkOnly {
		if f.oidcProviders != "" {
			if _, err := config.LoadOIDCProviders(f.oidcProviders); err != nil {
				return err
			}
		}
		checkSrv := &server.Server{
			Engine:          eng,
			Log:             log,
			MaxRows:         f.maxRows,
			MaxBody:         f.maxBody,
			MaskSalt:        f.maskSalt,
			DocsValidateSQL: f.docsSQL,
			Version:         version,
		}
		checkSrv.SetAuth(auth.New(users, 0))
		checkSrv.SetPolicy(pol)
		checkSrv.SetRowFilters(rowRules)
		if f.docsDir != "" {
			if checkSrv.Docs, err = docs.Open(f.docsDir); err != nil {
				return err
			}
			if errs := checkSrv.ValidateAllDocsSQL(ctx, f.docsSQL); len(errs) > 0 {
				for _, e := range errs {
					fmt.Fprintln(os.Stderr, "docs-sql:", e)
				}
				if f.docsSQL == server.DocsSQLStrict {
					return fmt.Errorf("%d semantic document SQL check(s) failed", len(errs))
				}
			}
		}
		if f.policyTests != "" {
			suite, err := policytest.Load(f.policyTests)
			if err != nil {
				return err
			}
			eval := func(ctx context.Context, p *auth.Principal, q, db string, mr int64) (policytest.DryRunResult, int, error) {
				status, body := checkSrv.DryRunForPrincipal(ctx, p, q, db, mr)
				var res policytest.DryRunResult
				if status == http.StatusOK {
					if err := json.Unmarshal(body, &res); err != nil {
						return res, status, err
					}
				}
				return res, status, nil
			}
			docsEval := func(ctx context.Context, p *auth.Principal, dc policytest.DocsCase) (string, string, string, error) {
				toMap := func(v *policytest.DocView) map[string]any {
					if v == nil {
						return nil
					}
					tables := v.Tables
					if tables == nil {
						tables = []string{}
					}
					schemas := v.Schemas
					if schemas == nil {
						schemas = []string{}
					}
					return map[string]any{
						"title":   v.Title,
						"author":  v.Author,
						"tables":  tables,
						"schemas": schemas,
					}
				}
				return checkSrv.DryRunDocsForPrincipal(ctx, p, dc.Action, dc.DocID, dc.Author, toMap(dc.Doc), toMap(dc.Current))
			}
			results := policytest.RunWithDocs(ctx, eval, docsEval, suite)
			failed := 0
			for _, r := range results {
				if r.Passed {
					fmt.Printf("PASS %s\n", r.Name)
				} else {
					failed++
					fmt.Fprintf(os.Stderr, "FAIL %s:\n", r.Name)
					for _, msg := range r.Failures {
						fmt.Fprintf(os.Stderr, "  - %s\n", msg)
					}
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d policy test(s) failed", failed, len(results))
			}
		}
		if f.agent != "" {
			summary, err := checkAgentWith(agentCfg, checkSrv, f.docsDir, os.Stderr)
			if err != nil {
				return err
			}
			fmt.Println(summary)
		}
		fmt.Printf("ok: %d database(s) [%s], %d user(s), %d api key(s), %d identit(ies), %d table(s) with row filters, policy %s\n",
			len(dbs), strings.Join(dbs, ", "), len(users.Users), len(users.APIKeys), len(users.Identities), rowRules.Len(), f.policyQuery)
		return nil
	}
	// Remote catalogs take seconds to list; have /v1/schema ready early.
	eng.WarmSchema()

	var aw *audit.Writer
	if f.auditLog != "" || len(f.outputs.Sinks) > 0 {
		if aw, err = audit.OpenWithSinks(f.auditLog, f.auditQueue, log, f.outputs.Sinks); err != nil {
			return fmt.Errorf("audit log: %w", err)
		}
		log.Info("audit logging enabled", "path", f.auditLog, "sql", f.auditSQL, "exports", len(f.outputs.Sinks))
	} else {
		log.Warn("audit log disabled (--audit-log not set)")
	}

	var mtr *metrics.Metrics
	var metricsSrv *http.Server
	if f.metricsListen != "" {
		src := metrics.Sources{
			Load:       eng.Load,
			CacheStats: eng.CacheStats,
			CachedDBs:  eng.CachedDatabases(),
			BuildLabels: map[string]string{
				"version": version, "commit": commit, "duckdb": eng.DuckDBVersion(ctx),
			},
		}
		if aw != nil {
			src.ExportStats = func() (int64, int64, int64) {
				return aw.ExportWritten.Load(), aw.ExportDropped.Load(), aw.ExportErrors.Load()
			}
			src.AuditStats = func() (int64, int64, bool) {
				return aw.Written.Load(), aw.Dropped.Load(), aw.Healthy() == nil
			}
		}
		mtr = metrics.New(src)
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", mtr.Handler())
		metricsSrv = &http.Server{Addr: f.metricsListen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics server", "err", err)
			}
		}()
		log.Info("metrics enabled", "addr", f.metricsListen)
	}

	var oidc auth.TokenAuthenticator
	if f.oidcProviders != "" {
		ps, err := config.LoadOIDCProviders(f.oidcProviders)
		if err != nil {
			return err
		}
		cfgs := make([]auth.OIDCConfig, len(ps))
		issuers := make([]string, len(ps))
		for i, p := range ps {
			skew := p.Skew
			if skew == 0 {
				skew = 30 * time.Second
			}
			cfgs[i] = auth.OIDCConfig{
				Issuer:               p.Issuer,
				Audience:             p.Audience,
				UserClaim:            p.UserClaim,
				RolesClaim:           p.RolesClaim,
				RolePrefix:           p.RolePrefix,
				Skew:                 skew,
				RequireEmailVerified: p.RequireEmailVerified,
				HostedDomains:        p.HostedDomains,
			}
			issuers[i] = p.Issuer
		}
		oidc, err = auth.NewMultiOIDC(ctx, cfgs)
		if err != nil {
			return err
		}
		log.Info("multi-oidc enabled", "file", f.oidcProviders, "providers", len(cfgs), "issuers", issuers)
	} else if f.oidcIssuer != "" {
		oidc, err = auth.NewOIDC(ctx, auth.OIDCConfig{
			Issuer: f.oidcIssuer, Audience: f.oidcAudience,
			UserClaim: f.oidcUserClaim, RolesClaim: f.oidcRolesClaim, Skew: f.oidcSkew,
			RequireEmailVerified: f.oidcVerified && f.oidcUserClaim == "email",
			HostedDomains:        f.oidcDomains,
		})
		if err != nil {
			return err
		}
		log.Info("oidc enabled", "issuer", f.oidcIssuer, "audience", f.oidcAudience,
			"user_claim", f.oidcUserClaim, "roles_claim", f.oidcRolesClaim,
			"require_email_verified", f.oidcVerified && f.oidcUserClaim == "email", "hosted_domains", f.oidcDomains)
	}

	srv := &server.Server{
		OIDC:       oidc,
		Metrics:    mtr,
		Engine:     eng,
		Log:        log,
		MaxRows:    f.maxRows,
		MaxBody:    f.maxBody,
		Audit:      aw,
		Events:     events,
		AuditSQL:   f.auditSQL,
		Version:    version,
		ServeSkill: f.serveSkill,
		MaskSalt:   f.maskSalt,
		MCPEnabled: f.mcpEnabled,
	}
	if f.docsDir != "" {
		if srv.Docs, err = docs.Open(f.docsDir); err != nil {
			return err
		}
		srv.DocsScope, srv.DocsValidateNames, srv.DocsValidateSQL = f.docsScope, f.docsNames, f.docsSQL
		log.Info("semantic documents enabled", "dir", f.docsDir, "docs", srv.Docs.Len(), "policy_query", f.docsQuery, "scope", f.docsScope, "validate_names", f.docsNames, "validate_sql", f.docsSQL)
		srv.SearchThreshold, srv.SearchFloor, srv.SearchShortlist = f.jevThreshold, f.jevFloor, f.shortlist
		if f.jevKey != "" {
			srv.Judge = &rerank.Jev{Key: f.jevKey, Timeout: f.jevTimeout}
			log.Info("document search ranked by Jev", "threshold", f.jevThreshold, "floor", f.jevFloor, "shortlist", f.shortlist)
		}
	}
	srv.SetAuth(auth.New(users, f.authCacheTTL))
	srv.SetPolicy(pol)
	srv.SetRowFilters(rowRules)
	if rowRules.Len() > 0 {
		log.Info("row filters enabled", "file", f.rowFilters, "tables", rowRules.Len())
	}
	if mtr != nil {
		mtr.SetPolicySource(func() string { return srv.Policy().SHA256 })
	}

	var agentRT *agentRuntime
	if f.agent != "" {
		if agentRT, err = startAgent(f.agent, agentCfg, srv, f.docsDir, log); err != nil {
			return err
		}
		// The channels hold the chat tokens now.
		unsetAgentEnv(agentCfg)
		// Covers the early returns below; after a normal shutdown it is a
		// no-op. Runs before eng.Close.
		defer func() { <-stopAgent(context.Background(), agentRT, 5*time.Second) }()
	}

	var certs *server.CertLoader
	if f.tlsCert != "" {
		if certs, err = server.NewCertLoader(f.tlsCert, f.tlsKey); err != nil {
			return err
		}
	}

	// SIGHUP: reopen the audit log (logrotate) and reload users, policy and
	// semantic documents.
	// A broken file keeps the previous version in effect. The catalog is
	// locked into DuckDB at boot and needs a restart.
	hup := make(chan os.Signal, 1)
	notifyReload(hup)
	go func() {
		for range hup {
			if f.logging != "" {
				if err := f.reloadLogging(aw, srv); err != nil {
					log.Error("logging reload failed; keeping current configuration", "err", err)
				} else {
					log.Info("logging configuration reloaded")
				}
			}
			if aw != nil {
				if err := aw.Reopen(); err != nil {
					log.Error("audit log reopen failed", "err", err)
				}
			}
			if certs != nil {
				if err := certs.Reload(); err != nil {
					log.Error("tls certificate reload failed; keeping the current one", "err", err)
				} else {
					log.Info("tls certificate reloaded")
				}
			}
			users, err := config.LoadUsers(f.users)
			var newPol *policy.Policy
			if err == nil {
				newPol, err = loadPolicy(context.Background())
			}
			var newRules *rls.Rules
			if err == nil {
				newRules, err = loadRowFilters(context.Background(), f.rowFilters, eng, f.rowFiltersMissing, log)
			}
			if err != nil {
				srv.Reload(nil, nil, err) // users, policy and row filters all stay as they were
			} else {
				srv.SetRowFilters(newRules)
				srv.Reload(auth.New(users, f.authCacheTTL), newPol, nil)
			}
			// After the users file, so unknown subjects are judged against
			// the new identities.
			if agentRT != nil {
				agentRT.reload()
			}
			if err != nil {
				continue
			}
			if srv.Docs != nil {
				if err := srv.Docs.Reload(); err != nil {
					log.Error("semantic documents reload failed; keeping the current ones", "err", err)
				} else {
					log.Info("semantic documents reloaded", "docs", srv.Docs.Len())
				}
			}
		}
	}()

	proxies, err := parsePrefixes(f.trustedProxies)
	if err != nil {
		return err
	}
	srv.TrustedProxies = proxies
	srv.MaxConcurrencyPerUser = f.perUserConc
	srv.MaxConcurrencyPerActor = f.perActorConc
	limiterCfg := func(n int) auth.LimiterConfig {
		return auth.LimiterConfig{MaxFailures: n, Window: f.failWindow, Lockout: f.lockout}
	}
	srv.IPLimiter = auth.NewLimiter(limiterCfg(f.ipMaxFail))
	srv.UserLimiter = auth.NewLimiter(limiterCfg(f.userMaxFail))
	go func() {
		for range time.Tick(time.Minute) {
			srv.IPLimiter.Sweep()
			srv.UserLimiter.Sweep()
			srv.SweepAuth()
		}
	}()

	errc := make(chan error, 3)
	var flightSrv *grpc.Server
	if f.flightListen != "" {
		var tlsConf *tls.Config
		if certs != nil {
			tlsConf = certs.TLSConfig()
		}
		if flightSrv, err = srv.Flight(tlsConf); err != nil {
			return err
		}
		lis, err := net.Listen("tcp", f.flightListen)
		if err != nil {
			return fmt.Errorf("--flight-listen: %w", err)
		}
		go func() { errc <- flightSrv.Serve(lis) }()
		if certs == nil {
			log.Warn("serving plaintext Flight SQL: credentials travel unencrypted (--tls-cert/--tls-key)")
		}
		log.Info("flight sql listening", "addr", f.flightListen, "tls", certs != nil)
	}

	if agentRT != nil {
		agentRT.serve(errc)
	}

	httpSrv := &http.Server{
		Addr:              f.listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if certs != nil {
		httpSrv.TLSConfig = certs.TLSConfig()
		go func() { errc <- httpSrv.ListenAndServeTLS("", "") }()
	} else {
		go func() { errc <- httpSrv.ListenAndServe() }()
		log.Warn("serving plain HTTP: credentials travel unencrypted unless a TLS proxy is in front (--tls-cert/--tls-key)")
	}
	log.Info("curral listening", "addr", f.listen, "tls", certs != nil, "trusted_proxies", f.trustedProxies, "databases", dbs, "max_concurrency", f.maxConcurrency,
		"version", version, "policy_sha256", pol.SHA256)

	select {
	case err = <-errc:
		events.Close()
		if flightSrv != nil {
			flightSrv.Stop()
		}
		<-stopAgent(context.Background(), agentRT, 5*time.Second)
	case <-ctx.Done():
		events.Close()
		log.Info("shutting down")
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		flightDone := stopGRPC(shutCtx, flightSrv)
		agentDone := stopAgent(shutCtx, agentRT, 0)
		err = httpSrv.Shutdown(shutCtx)
		<-flightDone
		<-agentDone
	}
	if metricsSrv != nil {
		metricsSrv.Close()
	}
	// After HTTP and Flight shutdown no handler can still write events.
	if aw != nil {
		if cerr := aw.Close(); cerr != nil {
			log.Error("audit log close", "err", cerr)
		}
	}
	return err
}

// stopGRPC lets g's running calls finish, cutting them when ctx ends; the
// channel is closed once g has stopped. A nil g is already stopped.
func stopGRPC(ctx context.Context, g *grpc.Server) <-chan struct{} {
	done := make(chan struct{})
	if g == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		stopped := make(chan struct{})
		go func() { g.GracefulStop(); close(stopped) }()
		select {
		case <-stopped:
		case <-ctx.Done():
			g.Stop()
			<-stopped
		}
	}()
	return done
}

// Set at build time: -ldflags "-X main.version=... -X main.commit=..."
var (
	version = "dev"
	commit  = "unknown"
)

// loadRowFilters reads the RLS file and prepares every rule against its
// table, so a typo fails startup (or a reload) instead of every query. When
// missing is "warn", tables that do not exist yet are logged and kept.
func loadRowFilters(ctx context.Context, path string, eng *engine.Engine, missing string, log *slog.Logger) (*rls.Rules, error) {
	if path == "" {
		return nil, nil
	}
	r, err := rls.Load(path)
	if err != nil {
		return nil, err
	}
	err = r.Each(func(table string, rule rls.Rule) error {
		err := eng.CheckProtection(ctx, table, engine.Protection{Filter: rule.Where})
		if err != nil && missing == "warn" && strings.Contains(err.Error(), "does not exist") {
			log.Warn("row filter table does not exist yet; keeping rule", "table", table, "err", err)
			return nil
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// parsePrefixes accepts CIDRs and single addresses.
func parsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("--trusted-proxy %q: not an IP or CIDR", s)
		}
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

func runVersion() error {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer db.Close()
	var duck string
	if err := db.QueryRow("SELECT version()").Scan(&duck); err != nil {
		return err
	}
	fmt.Printf("curral %s (commit %s, %s, DuckDB %s, arrow %v, agent %v)\n", version, commit, runtime.Version(), duck, engine.ArrowAvailable, agentAvailable)
	return nil
}

func runInstallExtensions(args []string) error {
	fs := flag.NewFlagSet("curral install-extensions", flag.ContinueOnError)
	dir := fs.String("extension-dir", "", "directory to install into (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || fs.NArg() == 0 {
		return errors.New("usage: curral install-extensions --extension-dir DIR NAME...")
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec("SET extension_directory = '" + strings.ReplaceAll(*dir, "'", "''") + "'"); err != nil {
		return err
	}
	for _, name := range fs.Args() {
		if !config.ValidIdent(name) {
			return fmt.Errorf("invalid extension name %q", name)
		}
		// LOAD as well, so a broken download fails the build, not the boot.
		for _, q := range []string{"INSTALL " + name, "LOAD " + name} {
			if _, err := db.Exec(q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		fmt.Println("installed", name)
	}
	return nil
}

func runHealthcheck(args []string) error {
	url := "http://127.0.0.1:8080/healthz"
	if len(args) > 0 {
		url = args[0]
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return nil
}

func runGenAPIKey(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: curral gen-api-key NAME [ROLE...]")
	}
	key, hash, err := auth.NewAPIKey()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "API key for %s (shown only now; store it in a secret manager):\n", args[0])
	fmt.Println(key)
	fmt.Fprintln(os.Stderr, "\nAdd to the users file under api_keys:")
	roles := "[]"
	if len(args) > 1 {
		roles = "[" + strings.Join(args[1:], ", ") + "]"
	}
	fmt.Fprintf(os.Stderr, "  - name: %s\n    key_sha256: %s\n    roles: %s\n    # expires: 2027-12-31\n", args[0], hash, roles)
	return nil
}

func readPassword(fd int) ([]byte, error) { return term.ReadPassword(fd) }

func runHash() error {
	var pass string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "Password: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		pass = string(b)
	} else {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		pass = strings.TrimRight(line, "\r\n")
	}
	if pass == "" {
		return errors.New("empty password")
	}
	h, err := auth.Hash(pass)
	if err != nil {
		return err
	}
	fmt.Println(h)
	return nil
}
