// Package engine owns the embedded DuckDB instance: boot from the catalog,
// hardening, concurrency limits and statement inspection/execution.
package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow/array"
	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/catalogcache"
	"github.com/lucasapassos/curral/internal/config"
)

// Options are the resource and safety knobs set from the command line.
type Options struct {
	MaxConcurrency int
	QueueTimeout   time.Duration
	QueryTimeout   time.Duration
	Threads        int
	MemoryLimit    string
	TempDir        string
	MaxTempSize    string
	ExtensionDir   string
	SpillHTTPFS    string   // private, digest-verified copy supplied by cluster startup
	ExternalAccess bool     // keep enable_external_access on (needed by some remote sources)
	AllowedPaths   []string // extra allowed_directories when external access is off
	// SchemaCacheTTL is how long a schema listing (Schema) is reused before
	// it is reloaded in the background; 0 loads it on every call.
	SchemaCacheTTL time.Duration
	// AuditHistory enables the query_history view over a Parquet audit sink.
	AuditHistory *audit.SinkConfig
	// Running supplies the request snapshot for the running_queries view.
	Running func() []audit.Event
	// TableHistory is the file that remembers dropped and replaced table
	// names across restarts; empty keeps them in memory.
	TableHistory string
}

var (
	ErrBusy      = errors.New("too many concurrent queries")
	ErrForbidden = errors.New("forbidden")
	// ErrDryRun, returned by an authorize callback, stops the statement
	// right after the decision; the engine still checks that row filters
	// and masks could be applied, so a dry run reports what a run would.
	ErrDryRun = errors.New("dry run")
	// ErrMaxRows is returned after a result was cut at its row limit.
	ErrMaxRows = errors.New("row limit reached")
	// ErrArrowUnavailable is returned when Arrow or Parquet output is requested
	// in a build compiled without -tags duckdb_arrow.
	ErrArrowUnavailable = errors.New("arrow output is not available in this build (needs -tags duckdb_arrow)")
)

// QueryError is a problem with the submitted SQL (parse/bind/runtime).
type QueryError struct{ Err error }

func (e *QueryError) Error() string { return e.Err.Error() }
func (e *QueryError) Unwrap() error { return e.Err }

// DatabaseInfo is the public view of an attached database.
type DatabaseInfo struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Schema   string `json:"schema"`
	ReadOnly bool   `json:"read_only"`
}

type Engine struct {
	db             *sql.DB
	sem            chan struct{}
	metadata       chan struct{} // serializes catalog metadata queries
	opts           Options
	def            string
	databases      []DatabaseInfo
	known          map[string]string // lower(name) -> name, catalog file databases
	catalogs       map[string]string // lower(name) -> name, every attached catalog (incl. memory, temp, system)
	schemas        map[string]string // name -> schema used by USE
	scanFuncs      map[string]bool   // table functions that scan attached non-DuckDB catalogs
	caches         map[string]*catalogcache.Proxy
	protectionASTs *lru[string] // SQL text -> immutable parser output
	renderedSQL    *lru[string] // verified tree -> SQL that parses back to it
	macros         macroCache
	waiting        atomic.Int64 // requests waiting for a slot
	schema         schemaCache
	history        tableHistory
	stored         storedDynamicSQL
	readEffects    storedDynamicSQL // worker-only exclusions from immutable catalog definitions
	log            *slog.Logger
	auditDB        *sql.DB
	auditScopes    sync.Map // request nonce -> *auditExecution, only during authorized execution
}

// Open creates the DuckDB instance, mounts the catalog and locks it down.
func Open(ctx context.Context, cat *config.Catalog, opts Options, log *slog.Logger) (*Engine, error) {
	if opts.MaxConcurrency < 1 {
		opts.MaxConcurrency = 1
	}
	connector, err := duckdb.NewConnector("", nil)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(opts.MaxConcurrency + 1)
	// Fresh connection per request: temp objects, variables and USE never
	// leak between users. A DuckDB connection costs microseconds.
	db.SetMaxIdleConns(0)

	e := &Engine{
		db:             db,
		sem:            make(chan struct{}, opts.MaxConcurrency),
		metadata:       make(chan struct{}, 1),
		opts:           opts,
		def:            cat.Default,
		known:          map[string]string{},
		schemas:        map[string]string{},
		scanFuncs:      map[string]bool{},
		caches:         map[string]*catalogcache.Proxy{},
		protectionASTs: newLRU[string](512),
		renderedSQL:    newLRU[string](512),
		schema:         schemaCache{build: make(chan struct{}, 1)},
		log:            log,
	}
	for _, d := range cat.Databases {
		if e.auditTablesEnabled() && strings.EqualFold(d.Name, auditCatalog) {
			e.Close()
			return nil, fmt.Errorf("catalog %q is reserved for the audit tables", d.Name)
		}
		e.databases = append(e.databases, DatabaseInfo{Name: d.Name, Type: d.Type(), Schema: d.DefaultSchema(), ReadOnly: d.ReadOnly()})
		e.known[strings.ToLower(d.Name)] = d.Name
		e.schemas[d.Name] = d.DefaultSchema()
		if d.Type() != "duckdb" {
			// e.g. ICEBERG_SCAN: these plan nodes carry no table name.
			e.scanFuncs[d.Type()+"_scan"] = true
		}
	}
	if e.auditTablesEnabled() {
		e.databases = append(e.databases, DatabaseInfo{Name: auditCatalog, Type: "duckdb", Schema: auditSchema, ReadOnly: true})
		e.known[auditCatalog] = auditCatalog
		e.schemas[auditCatalog] = auditSchema
	}
	cat, err = e.startCaches(cat)
	if err != nil {
		e.Close()
		return nil, err
	}
	if err := e.history.load(opts.TableHistory); err != nil {
		e.Close()
		return nil, err
	}
	if err := e.boot(ctx, cat); err != nil {
		e.Close()
		return nil, err
	}
	// ATTACH/DETACH are always denied, so this set is fixed from now on.
	if err := e.loadCatalogs(ctx); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// startCaches puts a caching proxy in front of every catalog with cache_ttl
// and returns a copy of the catalog whose ENDPOINTs point at the proxies.
func (e *Engine) startCaches(cat *config.Catalog) (*config.Catalog, error) {
	out := *cat
	out.Databases = slices.Clone(cat.Databases)
	for i, d := range out.Databases {
		ttl := d.CacheDuration()
		if ttl <= 0 {
			continue
		}
		p, err := catalogcache.Start(d.Endpoint(), ttl, e.log)
		if err != nil {
			return nil, fmt.Errorf("database %s: %w", d.Name, err)
		}
		e.caches[d.Name] = p
		opts := maps.Clone(d.Options)
		for k := range opts {
			if strings.EqualFold(k, "ENDPOINT") {
				opts[k] = p.URL()
			}
		}
		out.Databases[i].Options = opts
		e.log.Info("catalog metadata cache enabled", "database", d.Name, "ttl", ttl.String())
	}
	return &out, nil
}

func (e *Engine) loadCatalogs(ctx context.Context) error {
	rows, err := e.db.QueryContext(ctx, "SELECT database_name FROM duckdb_databases()")
	if err != nil {
		return err
	}
	defer rows.Close()
	e.catalogs = map[string]string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		e.catalogs[strings.ToLower(name)] = name
	}
	return rows.Err()
}

// DuckDBVersion returns the embedded DuckDB version.
func (e *Engine) DuckDBVersion(ctx context.Context) string {
	var v string
	if err := e.db.QueryRowContext(ctx, "SELECT version()").Scan(&v); err != nil {
		return "unknown"
	}
	return v
}

// ResourceLimits returns the process-wide DuckDB settings supplied at boot.
func (e *Engine) ResourceLimits() (threads int, memoryLimit, maxTempSize string) {
	return e.opts.Threads, e.opts.MemoryLimit, e.opts.MaxTempSize
}

// Load reports queries executing, queries waiting for a slot, and the limit.
func (e *Engine) Load() (running, waiting, limit int) {
	return len(e.sem), int(e.waiting.Load()), cap(e.sem)
}

// CacheStats reports hits/misses/passthrough of a database's catalog cache, if enabled.
func (e *Engine) CacheStats(database string) (hits, misses, passthrough int64, ok bool) {
	p, ok := e.caches[database]
	if !ok {
		return 0, 0, 0, false
	}
	return p.Hits.Load(), p.Misses.Load(), p.Passthrough.Load(), true
}

// CachedDatabases lists databases with a catalog metadata cache.
func (e *Engine) CachedDatabases() []string {
	return slices.Sorted(maps.Keys(e.caches))
}

func (e *Engine) boot(ctx context.Context, cat *config.Catalog) error {
	conn, err := e.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var stmts []stmt
	set := func(name string, val any) {
		lit, _ := literal(val)
		s := fmt.Sprintf("SET GLOBAL %s = %s", name, lit)
		stmts = append(stmts, stmt{s, s})
	}
	if e.opts.Threads > 0 {
		set("threads", e.opts.Threads)
	}
	if e.opts.MemoryLimit != "" {
		set("memory_limit", e.opts.MemoryLimit)
	}
	if e.opts.TempDir != "" {
		set("temp_directory", e.opts.TempDir)
	}
	if e.opts.MaxTempSize != "" {
		set("max_temp_directory_size", e.opts.MaxTempSize)
	}
	set("temp_file_encryption", true)
	if path := e.opts.SpillHTTPFS; path != "" {
		// DuckDB uses the crypto provider from httpfs for encrypted spill.
		// Load only the staged, signed artifact. Never install it from the
		// network or grant SQL access to the directory that contains it.
		if !filepath.IsAbs(path) || filepath.Base(path) != "httpfs.duckdb_extension" ||
			e.opts.ExternalAccess || len(e.opts.AllowedPaths) != 0 || e.opts.ExtensionDir != "" ||
			len(cat.Extensions)+len(cat.Settings)+len(cat.InitSQL)+len(cat.Secrets) != 0 {
			return errors.New("encrypted worker spill requires a local httpfs artifact and a restricted catalog")
		}
		set("autoinstall_known_extensions", false)
		set("autoload_known_extensions", false)
		set("allow_community_extensions", false)
		stmts = append(stmts, stmt{"LOAD " + quoteString(path), "LOAD pinned httpfs"})
	}
	if e.opts.ExtensionDir != "" {
		set("extension_directory", e.opts.ExtensionDir)
	}
	// Unoptimized logical plans list every referenced table, even ones the
	// optimizer would prune; inspect() relies on that.
	set("explain_output", "all")

	// Open native catalogs before extension-backed catalogs so the dynamic
	// SQL check never enumerates objects in a remote catalog.
	bootCat := *cat
	bootCat.Databases = slices.Clone(cat.Databases)
	slices.SortStableFunc(bootCat.Databases, func(a, b config.Database) int {
		switch {
		case a.Type() == "duckdb" && b.Type() != "duckdb":
			return -1
		case a.Type() != "duckdb" && b.Type() == "duckdb":
			return 1
		default:
			return 0
		}
	})
	catStmts, err := bootStatements(&bootCat)
	if err != nil {
		return err
	}
	// bootStatements emits one statement per attachment and one per init_sql
	// entry at the end. Check once every native catalog is attached.
	firstInit := len(stmts) + len(catStmts) - len(cat.InitSQL)
	checkAt := firstInit
	for i, database := range bootCat.Databases {
		if database.Type() != "duckdb" {
			checkAt = firstInit - len(bootCat.Databases) + i
			break
		}
	}
	stmts = append(stmts, catStmts...)
	beforeHardening := len(stmts)
	stmts = append(stmts, e.hardening(cat)...)
	for i, s := range stmts {
		if i == checkAt {
			if err := e.findStoredDynamicSQL(ctx, conn); err != nil {
				return fmt.Errorf("boot: checking views and macros for dynamic SQL: %w", err)
			}
		}
		if i == beforeHardening {
			if err := e.bootAuditTables(ctx, conn); err != nil {
				return err
			}
		}
		if n := i - firstInit; n >= 0 && n < len(cat.InitSQL) {
			if err := e.checkInitSQL(cat.Default, s.sql); err != nil {
				return fmt.Errorf("boot: %s: %w", s.log, err)
			}
		}
		e.log.Debug("boot", "sql", s.log)
		if _, err := conn.ExecContext(ctx, s.sql); err != nil {
			return fmt.Errorf("boot: %s: %w", s.log, err)
		}
	}
	return nil
}

func (e *Engine) hardening(cat *config.Catalog) []stmt {
	var out []stmt
	add := func(s string) { out = append(out, stmt{s, s}) }
	if !e.opts.ExternalAccess {
		// allowed_directories takes prefixes (dirs, s3://bucket/), allowed_paths
		// exact files.
		dirs := toAny(e.opts.AllowedPaths)
		var files []any
		for _, d := range cat.Databases {
			// Attached files must stay reachable (WAL, checkpoints).
			if d.Type() == "duckdb" && d.Path != ":memory:" {
				files = append(files, d.Path, d.Path+".wal")
			}
		}
		if len(dirs) > 0 {
			lit, _ := literal(dirs)
			add("SET GLOBAL allowed_directories = " + lit)
		}
		if len(files) > 0 {
			lit, _ := literal(files)
			add("SET GLOBAL allowed_paths = " + lit)
		}
		add("SET GLOBAL enable_external_access = false")
	}
	add("SET GLOBAL autoinstall_known_extensions = false")
	add("SET GLOBAL autoload_known_extensions = false")
	add("SET GLOBAL allow_community_extensions = false")
	add("SET GLOBAL lock_configuration = true")
	return out
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func (e *Engine) Close() error {
	err := e.db.Close()
	if e.auditDB != nil {
		err = errors.Join(err, e.auditDB.Close())
	}
	for _, p := range e.caches {
		p.Close()
	}
	return err
}

func (e *Engine) Databases() []DatabaseInfo { return e.databases }

// Default is the catalog used for unqualified names.
func (e *Engine) Default() string { return e.def }

func (e *Engine) Ping(ctx context.Context) error { return e.db.PingContext(ctx) }

// Request is one statement to run.
type Request struct {
	// ReadOnly requires a native SELECT inside a read-only transaction.
	// For workers serving immutable, restricted DuckDB snapshots only.
	ReadOnly    bool
	SQL         string
	Params      []any
	Database    string        // catalog to USE; empty means the default
	Timing      *Timing       // filled in when not nil
	DryRunNames *NamedSources // optional syntactic names for a dry run
	// ExecTimeout, read once authorize returns, bounds execution (e.g. a
	// per-role limit from the policy). The engine's QueryTimeout still caps
	// the whole request.
	ExecTimeout *time.Duration
	// OnQueued runs before waiting for an engine slot. OnExecute runs
	// immediately before executing the authorized, prepared statement.
	OnQueued  func()
	OnExecute func()
	// EmitArrow, when set, replaces emit: the result is handed over as Arrow
	// record batches, converted by DuckDB a whole vector at a time.
	EmitArrow func(array.RecordReader) error
	// Describe, when set, stops a statement the policy allowed right before
	// it would run: it receives the result columns and parameter types
	// instead, and nothing executes. Missing parameters are inspected as
	// NULL.
	Describe func(Description) error
	// Protect, read once authorize returns, maps qualified tables to the
	// row filter and column masks they must be read with. Only SELECT can
	// read protected tables; the statement is rewritten to apply them.
	Protect *map[string]Protection
	// User and Roles are exposed to SQL as the session
	// variables curral_user and curral_roles (getvariable(...)), a
	// delegated identity, as JSON, as curral_identity ('' otherwise).
	// MaskSalt is substituted only in policy-provided protection expressions.
	User         string
	Issuer       string // verified OIDC issuer; empty for other methods
	Roles        []string
	IdentityJSON string
	MaskSalt     string
	Identity     string // who runs it, to tell rebuilt tables from other ones
}

func (req Request) beginSQL() string {
	if req.ReadOnly {
		// DuckDB 2.0.1 permits connection-local temporary writes for
		// protection staging but rejects persistent writes, including
		// sequence changes reached through views. The Go driver does not
		// support sql.TxOptions.ReadOnly, so use DuckDB's SQL syntax.
		return "BEGIN TRANSACTION READ ONLY"
	}
	return "BEGIN TRANSACTION"
}

// Description is what a statement takes and returns, read without running
// it.
type Description struct {
	Columns []Column // result columns, with DuckDB type names
	Params  []string // DuckDB type names of $1, $2, ... ("" when unknown)
}

// Timing breaks a request's time down by stage.
type Timing struct {
	Queue     time.Duration // waiting for a concurrency slot
	Inspect   time.Duration // connection, prepare and inspection
	Authorize time.Duration // the authorize callback
	Execute   time.Duration // execution, streaming and commit
}

// Inspection is what authorization gets to see before anything executes.
type Inspection struct {
	StatementType string   `json:"statement_type"`
	Database      string   `json:"database"`
	Tables        []string `json:"tables"`    // catalog.schema.table read by the statement
	Targets       []string `json:"targets"`   // catalog.schema.object written/created/dropped
	Functions     []string `json:"functions"` // table functions used as sources (read_csv, range, ...)
	Databases     []string `json:"databases"`
	Resolved      bool     `json:"resolved"` // false: tables/targets may be incomplete
	// HiddenRemoteScans counts scans of remote catalogs (Iceberg...) that are
	// not direct references in the statement, e.g. a view over a lake table.
	// Their tables are unknown, so Resolved is false.
	HiddenRemoteScans int `json:"hidden_remote_scans,omitempty"`

	// Raw plan sources (with repeats), reused by the protection rewrite.
	planTables, planFuncs []string
	planned               bool
}

// Column describes a result column.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Rows is a forward-only cursor over raw driver values.
type Rows interface {
	Next(dest []driver.Value) error
}

// Statement types that change the instance itself are never allowed,
// whatever the policy says.
var alwaysDenied = map[duckdb.StmtType]bool{
	duckdb.STATEMENT_TYPE_ATTACH:    true,
	duckdb.STATEMENT_TYPE_DETACH:    true,
	duckdb.STATEMENT_TYPE_LOAD:      true,
	duckdb.STATEMENT_TYPE_EXTENSION: true,
	stmtUpdateExtensions:            true,
}

// Table functions that list the objects of every attached catalog. Over an
// Iceberg catalog DuckDB can crash (SIGSEGV) when two of them run at once,
// e.g. information_schema.tables (a UNION ALL of duckdb_tables and
// duckdb_views) next to other queries. They are refused for every role;
// GET /v1/schema lists the catalog safely.
var catalogListing = map[string]bool{
	"duckdb_tables": true, "duckdb_views": true, "duckdb_columns": true,
	"duckdb_schemas": true, "duckdb_indexes": true, "duckdb_sequences": true,
	"duckdb_constraints": true, "duckdb_dependencies": true, "duckdb_types": true,
	"duckdb_functions": true,
}

// PRAGMAs that expand to catalog listings.
var catalogPragmas = map[string]bool{"show_tables": true, "show_tables_expanded": true}

// listsCatalog reports a catalog listing in the statement: from the plan's
// table functions or, when there is no plan to read (PRAGMA, CALL, COPY, SET
// VARIABLE, ...), from any mention of a listing function, pragma or catalog
// schema. An unresolved statement the lexer cannot read reliably is refused
// too.
func listsCatalog(query string, insp Inspection) (string, bool) {
	for _, f := range insp.Functions {
		if catalogListing[f] {
			return f, true
		}
	}
	if insp.Resolved {
		return "", false
	}
	toks, ok := tokenize(normalizeSQLWhitespace(query))
	if !ok {
		return "this statement", true
	}
	// No plan to read the functions from (PRAGMA, CALL, COPY, SET
	// VARIABLE, ...): refuse any mention of a listing function, pragma or
	// catalog schema.
	for _, t := range toks {
		if t.kind != tokWord && t.kind != tokQuoted {
			continue
		}
		name := strings.ToLower(t.text)
		if catalogListing[name] || catalogPragmas[name] || catalogSchemas[name] {
			return name, true
		}
	}
	return "", false
}

func normalizeSQLWhitespace(query string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' {
			return '\n'
		}
		if r != '\n' && unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, query)
}

// Schemas made of views over the listing functions.
var catalogSchemas = map[string]bool{
	"information_schema": true, "pg_catalog": true,
	"sqlite_master": true, "sqlite_schema": true, "sqlite_temp_master": true, "sqlite_temp_schema": true,
}

// Statement types that may add, drop or change tables, views or columns.
var schemaChanging = map[string]bool{
	"CREATE": true,
	"DROP":   true,
	"ALTER":  true,
}

// Query inspects the statement, asks authorize, executes it and hands the
// result to emit. Nothing runs before authorize returns nil.
func (e *Engine) Query(ctx context.Context, req Request,
	authorize func(context.Context, Inspection) error,
	emit func([]Column, Rows) error,
) error {
	if !utf8.ValidString(req.SQL) {
		// DuckDB would store invalid UTF-8 in object names and comments,
		// after which its own metadata functions fail for everyone.
		return &QueryError{errors.New("sql is not valid UTF-8")}
	}
	if e.auditTablesEnabled() {
		lower := strings.ToLower(req.SQL)
		if strings.Contains(lower, historyScan) || strings.Contains(lower, runningScan) {
			return fmt.Errorf("%w: use the audit views in curral.system", ErrForbidden)
		}
	}
	if strings.ContainsRune(req.SQL, 0) {
		return &QueryError{errors.New("sql contains a NUL byte")}
	}
	if req.ReadOnly && e.hasReadEffect(req.SQL) {
		return ErrForbidden
	}
	if err := e.rejectDynamicSQL(req.SQL); err != nil {
		return err
	}
	tm := req.Timing
	if tm == nil {
		tm = &Timing{}
	}
	mark := time.Now()
	lap := func(d *time.Duration) {
		now := time.Now()
		*d += now.Sub(mark)
		mark = now
	}
	err := e.acquireWithWait(ctx, req.OnQueued)
	lap(&tm.Queue)
	if err != nil {
		return err
	}
	defer func() { <-e.sem }()
	defer lap(&tm.Execute)

	if e.opts.QueryTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.opts.QueryTimeout)
		defer cancel()
	}

	database := e.def
	if req.Database != "" {
		name, ok := e.known[strings.ToLower(req.Database)]
		if !ok {
			return &QueryError{fmt.Errorf("unknown database %q", req.Database)}
		}
		database = name
	}

	conn, err := e.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "USE "+quoteIdent(database)+"."+quoteIdent(e.schemas[database])); err != nil {
		return err
	}

	args := make([]driver.NamedValue, len(req.Params))
	for i, p := range req.Params {
		args[i] = driver.NamedValue{Ordinal: i + 1, Value: p}
	}

	ctx = e.macros.pin(ctx)
	// One transaction around inspection and execution: both see the same
	// snapshot, and remote catalogs (Iceberg REST) are only asked for table
	// metadata once instead of once per prepare/EXPLAIN.
	if _, err := conn.ExecContext(ctx, req.beginSQL()); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	// Narrowed by ExecTimeout after authorization; also covers COMMIT.
	execCtx, cancelExec := ctx, context.CancelFunc(func() {})
	startExecution := func() context.Context {
		if req.ExecTimeout != nil && *req.ExecTimeout > 0 {
			execCtx, cancelExec = context.WithTimeout(ctx, *req.ExecTimeout)
		}
		return execCtx
	}
	var protected bool
	var ddl bool // committed changes invalidate the schema cache
	var mayChangeMacros bool
	var dropped []string
	var change tableChange
	defer func() { cancelExec() }()
	err = conn.Raw(func(dc any) (err error) {
		c := dc.(*duckdb.Conn)
		if req.DryRunNames != nil {
			defer func() {
				if (errors.Is(err, ErrForbidden) || errors.Is(err, ErrDryRun)) && ctx.Err() == nil {
					*req.DryRunNames = namedSources(ctx, c, req.SQL)
				}
			}()
		}
		var auditID string
		if e.auditTablesEnabled() {
			auditID = rand.Text()
		}
		if err := setSessionVariables(ctx, c, req.User, req.Issuer, req.Roles, req.IdentityJSON, auditID); err != nil {
			return err
		}
		// Prepare (not PrepareContext): it refuses multi-statement input
		// instead of executing all but the last statement.
		ds, err := prepareSingle(ctx, c, req.SQL)
		if err != nil {
			if strings.Contains(err.Error(), "multi-statement") {
				return &QueryError{errors.New("one statement per request: send each statement in its own request, without ';' between them")}
			}
			return e.failedBeforePolicy(ctx, c, req, database, &QueryError{err}, authorize)
		}
		st := ds.(*duckdb.Stmt)
		defer st.Close()

		typ, err := st.StatementType()
		if err != nil {
			return e.failedBeforePolicy(ctx, c, req, database, &QueryError{err}, authorize)
		}
		// inspect normalizes EXPLAIN ANALYZE to its inner statement, so
		// enforce the top-level kind here, before either dry run or execution.
		if req.ReadOnly && typ != duckdb.STATEMENT_TYPE_SELECT {
			return ErrForbidden
		}
		mayChangeMacros = !keepsMacros[typ]
		if alwaysDenied[typ] {
			return fmt.Errorf("%w: %s statements are not allowed", ErrForbidden, stmtTypeName(typ))
		}
		if typ == duckdb.STATEMENT_TYPE_TRANSACTION {
			return &QueryError{errors.New("transaction statements are not supported: each request runs in its own transaction")}
		}
		if req.Describe != nil {
			for len(args) < st.NumInput() {
				args = append(args, driver.NamedValue{Ordinal: len(args) + 1})
			}
		}
		params := st
		insp, err := e.inspect(ctx, c, typ, req.SQL, args, database)
		lap(&tm.Inspect)
		if err := ctx.Err(); err != nil {
			return err
		}
		if f, ok := listsCatalog(req.SQL, insp); ok {
			return fmt.Errorf("%w: %s lists every attached catalog, which can crash the server on Iceberg catalogs; use GET /v1/schema", ErrForbidden, f)
		}
		if err != nil {
			if insp.Resolved {
				return e.failedBeforePolicy(ctx, c, req, database, err, authorize)
			}
			if aerr := authorize(ctx, insp); aerr != nil && !errors.Is(aerr, ErrDryRun) {
				return aerr
			}
			return bindQueryError(ctx, req.Protect, err)
		}
		ddl = schemaChanging[insp.StatementType]
		if insp.StatementType == "DROP" {
			dropped = insp.Targets
		}
		if ddl && typ == duckdb.STATEMENT_TYPE_EXPLAIN {
			// A plain EXPLAIN is authorized as its inner statement but
			// does not run it.
			_, ddl, _ = stripExplain(req.SQL)
			if !ddl {
				dropped = nil
			}
		}
		if ddl {
			change = tableChangeOf(req.SQL, insp.Targets)
		}
		if e.auditTablesEnabled() && auditCatalogWrite(req.SQL, database, insp) {
			return fmt.Errorf("%w: the curral catalog is read-only", ErrForbidden)
		}
		err = authorize(ctx, insp)
		lap(&tm.Authorize)
		if err != nil {
			if errors.Is(err, ErrDryRun) && req.Protect != nil && len(*req.Protect) > 0 {
				// A dry run reports protections a run could not apply.
				if _, perr := e.protectStatement(ctx, c, typ, req, args, database, insp, true, nil); perr != nil {
					return perr
				}
			}
			return err
		}

		execSQL := req.SQL
		staged := false
		if req.Protect != nil && len(*req.Protect) > 0 {
			rewritten, err := e.protectStatement(ctx, c, typ, req, args, database, insp, req.Describe != nil,
				func() context.Context {
					staged = true
					lap(&tm.Authorize)
					return startExecution()
				})
			if err != nil {
				return err
			}
			if rewritten != req.SQL {
				protected = true
				if err := execCtx.Err(); err != nil {
					return err
				}
				rs, err := prepareSingle(execCtx, c, rewritten)
				if err != nil {
					return safeProtectedError(execCtx, "prepare", err)
				}
				defer rs.Close()
				st, execSQL = rs.(*duckdb.Stmt), rewritten
				if !staged {
					lap(&tm.Authorize)
				}
			}
		}
		if req.Describe != nil {
			d, err := describeStmt(st, params)
			if protected {
				err = safeProtectedError(execCtx, "describe", err)
			}
			if err != nil {
				return err
			}
			return req.Describe(d)
		}

		if !staged {
			startExecution()
		}
		// Publish the scope only for execution. The statement bound during
		// inspection carries the request nonce but cannot read audit data yet.
		if scope := newAuditExecution(execCtx, insp); scope != nil && auditID != "" {
			defer scope.close()
			e.auditScopes.Store(auditID, scope)
			defer e.auditScopes.Delete(auditID)
		}
		if req.OnExecute != nil {
			if err := execCtx.Err(); err != nil {
				return err
			}
			req.OnExecute()
		}
		if req.EmitArrow != nil {
			rr, err := queryArrow(execCtx, c, execSQL, args)
			if protected {
				err = safeProtectedError(execCtx, "execute", err)
			}
			if err != nil {
				return err
			}
			defer rr.Release()
			if protected {
				return req.EmitArrow(protectedRecords{RecordReader: rr, ctx: execCtx})
			}
			return req.EmitArrow(rr)
		}
		dr, err := st.QueryContext(execCtx, args)
		if err != nil {
			if protected {
				return safeProtectedError(execCtx, "execute", err)
			}
			return &QueryError{err}
		}
		defer dr.Close()

		names := dr.Columns()
		cols := make([]Column, len(names))
		typed, _ := dr.(driver.RowsColumnTypeDatabaseTypeName)
		for i, n := range names {
			cols[i] = Column{Name: n}
			if typed != nil {
				cols[i].Type = typed.ColumnTypeDatabaseTypeName(i)
			}
		}
		if protected {
			return emit(cols, protectedRows{Rows: dr, ctx: execCtx})
		}
		return emit(cols, dr)
	})
	// DuckDB can return its native interrupt before the driver wraps the
	// context error. Preserve cancellation/deadline status for HTTP and Flight
	// without reclassifying unrelated SQL failures or policy denials.
	if err != nil && execCtx.Err() != nil {
		var native *duckdb.Error
		if errors.As(err, &native) && native.Type == duckdb.ErrorTypeInterrupt {
			return execCtx.Err()
		}
	}
	if err != nil || req.Describe != nil {
		return err // a description leaves nothing to commit
	}
	if err := execCtx.Err(); err != nil {
		return err // timed out while streaming: roll back
	}
	if mayChangeMacros {
		defer e.macros.change()()
	}
	if err := e.commit(execCtx, conn, change, req.Identity); err != nil {
		if protected {
			return safeProtectedError(execCtx, "commit", err)
		}
		return &QueryError{err}
	}
	committed = true
	if ddl {
		e.InvalidateSchema()
	}
	if len(dropped) > 0 {
		e.stored.dropView(req.SQL, dropped)
	}
	return nil
}

// maskSaltPlaceholder matches policy.MaskSaltPlaceholder without importing
// internal/policy. It is substituted inside the protected subquery only so the
// secret salt is never exposed as a DuckDB session variable to user SQL.
const maskSaltPlaceholder = "__CURRAL_MASK_SALT__"

// protectStatement applies the request's row filters and masks to the
// statement: only a SELECT (DESCRIBE and SHOW included) can be rewritten.
func (e *Engine) protectStatement(ctx context.Context, c *duckdb.Conn, typ duckdb.StmtType, req Request,
	args []driver.NamedValue, database string, insp Inspection, schemaOnly bool,
	startStaging func() context.Context,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if typ != duckdb.STATEMENT_TYPE_SELECT {
		return "", errProtected("protected tables can only be read with SELECT")
	}
	sql, _, err := e.protect(ctx, c, req.SQL, args, database, *req.Protect, req.MaskSalt, insp, schemaOnly, startStaging)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", err
	}
	return sql, rejectDirectDynamicSQL(sql)
}

func protectionUsesMaskSalt(p Protection) bool {
	if strings.Contains(p.Filter, maskSaltPlaceholder) {
		return true
	}
	for _, expr := range p.Masks {
		if strings.Contains(expr, maskSaltPlaceholder) {
			return true
		}
	}
	return false
}

func bindMaskSalt(p Protection, salt string) Protection {
	lit := quoteString(salt)
	bound := Protection{Filter: strings.ReplaceAll(p.Filter, maskSaltPlaceholder, lit), Isolate: p.Isolate}
	if len(p.Masks) > 0 {
		bound.Masks = make(map[string]string, len(p.Masks))
		for col, expr := range p.Masks {
			bound.Masks[col] = strings.ReplaceAll(expr, maskSaltPlaceholder, lit)
		}
	}
	return bound
}

// failedBeforePolicy decides what a caller may see of an error raised while
// binding, before the policy ran. Binder and catalog errors describe the
// objects the statement names ("column x not found", "cannot compare
// VARCHAR and INTEGER"), so for a table the caller cannot read they would
// map its columns and types by trial. The policy is asked about the tables
// and table functions named in the parse tree: if it denies, the caller
// gets exactly the refusal a valid statement would get; otherwise the error.
// Syntax errors depend on the text alone and pass through.
func (e *Engine) failedBeforePolicy(ctx context.Context, c *duckdb.Conn, req Request, database string, err error,
	authorize func(context.Context, Inspection) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var qe *QueryError
	if !errors.As(err, &qe) || strings.HasPrefix(qe.Error(), "Parser Error") {
		return err
	}
	insp := Inspection{Database: database, Tables: []string{}, Targets: []string{}, Functions: []string{}}
	// The failed statement may have aborted the transaction.
	query := req.SQL
	if restartTx(ctx, c, req.beginSQL()) == nil {
		if tables, funcs, aerr := astSources(ctx, c, query); aerr == nil {
			insp.StatementType, insp.Resolved = "SELECT", true
			insp.Functions = funcs
			// Names alone would let a view stand in for the tables it
			// reads: resolve each one as a query on it would be.
			for _, t := range tables {
				e.expandRef(ctx, c, e.qualify(t, database), database, &insp, req.beginSQL())
			}
		} else if verb, targets, reads, ok := writeTargets(query); ok {
			// The lexer may miss reads of a write: let the policy fail closed.
			insp.StatementType = verb
			for _, t := range targets {
				insp.Targets = append(insp.Targets, e.qualify(t, database))
			}
			for _, t := range reads {
				insp.Tables = append(insp.Tables, e.qualify(t, database))
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	insp.Tables, insp.Targets, insp.Functions = uniq(insp.Tables), uniq(insp.Targets), uniq(insp.Functions)
	dbs := []string{}
	for _, n := range append(slices.Clone(insp.Tables), insp.Targets...) {
		dbs = append(dbs, strings.SplitN(n, ".", 2)[0])
	}
	insp.Databases = uniq(dbs)
	if aerr := authorize(ctx, insp); aerr != nil && !errors.Is(aerr, ErrDryRun) {
		return aerr
	}
	return bindQueryError(ctx, req.Protect, err)
}

// expandRef adds to insp what "SELECT * FROM name" reads: a view's base
// tables, a lake table's remote scan. A name that does not resolve (the
// typo behind the error, say) is added as written.
func (e *Engine) expandRef(ctx context.Context, c *duckdb.Conn, name, database string, insp *Inspection, beginSQL string) {
	parts, err := tableDisplayParts(name)
	if err != nil {
		insp.Tables = append(insp.Tables, name)
		return
	}
	q := "SELECT * FROM " + quoteCatalogName(parts)
	if ds, err := prepareSingle(ctx, c, q); err == nil {
		ds.Close()
		if sub, err := e.inspect(ctx, c, duckdb.STATEMENT_TYPE_SELECT, q, nil, database); err == nil {
			insp.Tables = append(insp.Tables, sub.Tables...)
			insp.Functions = append(insp.Functions, sub.Functions...)
			insp.Resolved = insp.Resolved && sub.Resolved
			insp.HiddenRemoteScans += sub.HiddenRemoteScans
			return
		}
	}
	_ = restartTx(ctx, c, beginSQL) // a failed prepare may abort the transaction
	insp.Tables = append(insp.Tables, name)
}

// setSessionVariables initializes the caller's session before any user SQL
// is prepared. The connection is new for each request.
func setSessionVariables(ctx context.Context, c *duckdb.Conn, user, issuer string, roles []string, identity, auditID string) error {
	if strings.ContainsRune(user, 0) || strings.ContainsRune(issuer, 0) || strings.ContainsRune(identity, 0) {
		return &QueryError{errors.New("caller metadata contains a NUL byte")}
	}
	rl := make([]any, len(roles))
	for i, r := range roles {
		if strings.ContainsRune(r, 0) {
			return &QueryError{errors.New("caller metadata contains a NUL byte")}
		}
		rl[i] = r
	}
	list, err := literal(rl)
	if err != nil {
		return err
	}
	if len(roles) == 0 {
		list = "[]::VARCHAR[]"
	}
	// One round trip; the statements are built here, not from user input.
	var auditVar string
	if auditID != "" {
		auditVar = "; SET VARIABLE curral_audit_id = " + quoteString(auditID)
	}
	_, err = c.ExecContext(ctx, "SET VARIABLE curral_user = "+quoteString(user)+
		"; SET VARIABLE curral_issuer = "+quoteString(issuer)+
		"; SET VARIABLE curral_roles = "+list+
		"; SET VARIABLE curral_identity = "+quoteString(identity)+auditVar, nil)
	return err
}

func (e *Engine) acquire(ctx context.Context) error {
	return e.acquireWithWait(ctx, nil)
}

func (e *Engine) acquireWithWait(ctx context.Context, onWait func()) error {
	select {
	case e.sem <- struct{}{}:
		return nil
	default:
	}
	if e.opts.QueueTimeout <= 0 {
		return ErrBusy
	}
	e.waiting.Add(1)
	defer e.waiting.Add(-1)
	if onWait != nil {
		onWait()
	}
	t := time.NewTimer(e.opts.QueueTimeout)
	defer t.Stop()
	select {
	case e.sem <- struct{}{}:
		return nil
	case <-t.C:
		return ErrBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DuckDB's binder suggests close matches from the whole catalog ("Did you
// mean "restricted.table"?", "Candidate bindings: ..."), before any policy
// has run: they would reveal tables and columns the caller cannot read.
// Suggestions may share a line with the error or follow it.
var (
	suggestion = regexp.MustCompile(`[ \t]*(Did you mean\b|Candidate (bindings|tables)\b)[^\n]*\n?`)
	blankLines = regexp.MustCompile(`\n{3,}`)
)

// PublicError is the message a client may see for err. Catalog suggestions
// are removed from every error (DuckDB's text also reaches clients through
// wrapped errors); logs and audit keep the full text.
func PublicError(err error) string {
	msg := err.Error()
	clean := suggestion.ReplaceAllString(msg, "")
	if clean == msg {
		return msg
	}
	clean = blankLines.ReplaceAllString(clean, "\n\n")
	return strings.TrimRight(clean, "\n") + "\n(suggestions omitted: GET /v1/schema lists the tables and columns you can read)"
}
