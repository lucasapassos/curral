# Curral settings reference

Generated from the CLI. See the [configuration guide](settings.md) for profiles, precedence and complete examples. Each section lists the fields accepted by one process. A dash means unset or inapplicable. Lists replace earlier lists. Durations use units such as `ms`, `s`, `m` or `h`.

Every service file takes `version: 1` and a `mode` matching the command. Set `--config` or `CURRAL_CONFIG` to select a file. The standalone agent reference sets `--agent` (`CURRAL_AGENT`). Keep `CURRAL_MASK_SALT` and `CURRAL_JEV_KEY` outside YAML. Coordinator initialization is a separate operation.

## curral serve

| YAML | Type | Default | Flag | Environment | Description |
|---|---|---|---|---|---|
| `addons.agent.config` | string | — | — | — | Path to agent.yaml. Requires a build with the agent tag. |
| `addons.agent.enabled` | boolean | `false` | — | — | Load this add-on at startup. When false, its configuration file is ignored. |
| `addons.documents.config` | string | — | — | — | Path to documents.yaml for the semantic document store and search. |
| `addons.documents.enabled` | boolean | `false` | — | — | Load this add-on at startup. When false, its configuration file is ignored. |
| `audit.destination` | string | — | `--audit-log` | `CURRAL_AUDIT_LOG` | audit log file (JSON lines), '-' for stdout. empty disables local auditing. Queries are refused while it cannot be written. SIGHUP reopens it. Relative paths resolve beside this YAML file. |
| `audit.queue` | integer | `4096` | `--audit-queue` | `CURRAL_AUDIT_QUEUE` | audit events buffered in memory |
| `audit.sql` | string | `redacted` | `--audit-sql` | `CURRAL_AUDIT_SQL` | SQL text in audit events: redacted (literals become ?), full or hash |
| `auth.auditBurst` | integer | `32` | `--auth-audit-burst` | `CURRAL_AUTH_AUDIT_BURST` | maximum burst of rejected authentication audit events |
| `auth.auditInterval` | duration | `5s` | `--auth-audit-interval` | `CURRAL_AUTH_AUDIT_INTERVAL` | time between new anonymous authentication audit samples after the burst |
| `auth.cacheTTL` | duration | `5m0s` | `--auth-cache-ttl` | `CURRAL_AUTH_CACHE_TTL` | cache successful password checks for this long (0 = off) |
| `auth.failureWindow` | duration | `5m0s` | `--auth-failure-window` | `CURRAL_AUTH_FAILURE_WINDOW` | window in which failed logins are counted |
| `auth.ipMaxFailures` | integer | `10` | `--auth-ip-max-failures` | `CURRAL_AUTH_IP_MAX_FAILURES` | failed logins from one client IP within the window before it is locked out (0 = off) |
| `auth.lockout` | duration | `15m0s` | `--auth-lockout` | `CURRAL_AUTH_LOCKOUT` | how long a lockout lasts |
| `auth.maxPending` | integer | `1024` | `--auth-max-pending` | `CURRAL_AUTH_MAX_PENDING` | maximum concurrent credential checks including queued logins |
| `auth.oidc.audience` | string | — | `--oidc-audience` | `CURRAL_OIDC_AUDIENCE` | required audience (aud) of JWTs |
| `auth.oidc.hostedDomains` | array | — | `--oidc-hosted-domain` | `CURRAL_OIDC_HOSTED_DOMAIN` | only accept Google tokens whose hd claim is this Workspace domain (repeatable) |
| `auth.oidc.issuer` | string | — | `--oidc-issuer` | `CURRAL_OIDC_ISSUER` | accept bearer JWTs from this OIDC issuer (discovery + JWKS). empty disables |
| `auth.oidc.maxTokenBytes` | integer | `16384` | `--oidc-max-token-bytes` | `CURRAL_OIDC_MAX_TOKEN_BYTES` | maximum JWT size in bytes before OIDC parsing (0 = no limit) |
| `auth.oidc.providers` | string | — | `--oidc-providers` | `CURRAL_OIDC_PROVIDERS` | YAML file listing multiple OIDC providers (mutually exclusive with --oidc-issuer). Relative paths resolve beside this YAML file. |
| `auth.oidc.requireEmailVerified` | boolean | `true` | `--oidc-require-email-verified` | `CURRAL_OIDC_REQUIRE_EMAIL_VERIFIED` | with --oidc-user-claim email, reject tokens without email_verified=true (disable for providers that never send it, e.g. Entra ID) |
| `auth.oidc.rolesClaim` | string | `roles` | `--oidc-roles-claim` | `CURRAL_OIDC_ROLES_CLAIM` | JWT claim with the roles. dotted paths allowed (realm_access.roles) |
| `auth.oidc.skew` | duration | `30s` | `--oidc-skew` | `CURRAL_OIDC_SKEW` | clock skew tolerated when validating JWT times |
| `auth.oidc.userClaim` | string | `sub` | `--oidc-user-claim` | `CURRAL_OIDC_USER_CLAIM` | JWT claim used as the user name (e.g. email, preferred_username) |
| `auth.userMaxFailures` | integer | `30` | `--auth-user-max-failures` | `CURRAL_AUTH_USER_MAX_FAILURES` | failed logins for one user name within the window before it is locked out (0 = off) |
| `auth.users` | string | — | `--users` | `CURRAL_USERS` | users file with bcrypt password hashes and roles (required). Relative paths resolve beside this YAML file. |
| `authorization.limitsQuery` | string | — | `--policy-limits-query` | `CURRAL_POLICY_LIMITS_QUERY` | optional Rego rule with per-request limits {timeout, max_rows}, e.g. data.curral.limits |
| `authorization.maskSaltFile` | string | — | `--mask-salt-file` | `CURRAL_MASK_SALT_FILE` | read the hash mask salt from this file (one final newline is ignored). Relative paths resolve beside this YAML file. |
| `authorization.masksQuery` | string | — | `--policy-masks-query` | `CURRAL_POLICY_MASKS_QUERY` | optional Rego rule with column masks per table, e.g. data.curral.masks |
| `authorization.policies` | array | — | `--policy` | `CURRAL_POLICY` | Rego policy file, or JSON/YAML data file exposed as data.* (repeatable, required). Relative paths resolve beside this YAML file. |
| `authorization.query` | string | `data.curral.allow` | `--policy-query` | `CURRAL_POLICY_QUERY` | Rego decision that must evaluate to true |
| `authorization.rowFilters` | string | — | `--row-filters` | `CURRAL_ROW_FILTERS` | row-level security file (per table, which rows matching users see). reloaded on SIGHUP. Relative paths resolve beside this YAML file. |
| `authorization.rowFiltersMissing` | string | `strict` | `--row-filters-missing` | `CURRAL_ROW_FILTERS_MISSING` | what to do when a table in --row-filters does not exist yet: strict (abort boot) or warn (log and keep rules for missing tables). reload denies access if validation fails |
| `authorization.rowFiltersQuery` | string | `data.curral.row_filters` | `--policy-row-filters-query` | `CURRAL_POLICY_ROW_FILTERS_QUERY` | Rego table-to-SQL row predicates, ANDed with file-based RLS |
| `authorization.tests` | string | — | `--policy-tests` | `CURRAL_POLICY_TESTS` | YAML file of declarative policy test cases to run in curral check. Relative paths resolve beside this YAML file. |
| `catalog` | string | — | `--catalog` | `CURRAL_CATALOG` | catalog file: extensions, secrets, databases to ATTACH (required). Relative paths resolve beside this YAML file. |
| `engine.allowedPaths` | array | — | `--allowed-path` | `CURRAL_ALLOWED_PATH` | path or URL prefix still reachable with external access off (repeatable) |
| `engine.extensionDir` | string | — | `--extension-dir` | `CURRAL_EXTENSION_DIR` | DuckDB extension_directory (for offline/preinstalled extensions). Relative paths resolve beside this YAML file. |
| `engine.externalAccess` | boolean | `false` | `--external-access` | `CURRAL_EXTERNAL_ACCESS` | keep enable_external_access on (lets queries read files/URLs) |
| `engine.maxTempSize` | string | — | `--max-temp-size` | `CURRAL_MAX_TEMP_SIZE` | DuckDB max_temp_directory_size, e.g. 20GB |
| `engine.memoryLimit` | string | — | `--memory-limit` | `CURRAL_MEMORY_LIMIT` | DuckDB memory_limit, e.g. 8GB |
| `engine.schemaCacheTtl` | duration | `10m0s` | `--schema-cache-ttl` | `CURRAL_SCHEMA_CACHE_TTL` | reuse the /v1/schema listing for this long, then reload it in the background. DDL through curral reloads it at once (0 = load on every request) |
| `engine.tempDir` | string | — | `--temp-dir` | `CURRAL_TEMP_DIR` | DuckDB temp_directory for spilling. Relative paths resolve beside this YAML file. |
| `engine.threads` | integer | `0` | `--threads` | `CURRAL_THREADS` | DuckDB threads (0 = DuckDB default) |
| `flight.listen` | string | — | `--flight-listen` | `CURRAL_FLIGHT_LISTEN` | serve Arrow Flight SQL (JDBC/ADBC clients such as DBeaver and DataGrip) on this address, e.g. :31337, with the same users, policy, TLS and audit as HTTP. empty disables |
| `flight.maxMessageBytes` | integer | `4194304` | `--flight-max-message-bytes` | `CURRAL_FLIGHT_MAX_MESSAGE_BYTES` | maximum bytes in an incoming Flight SQL message |
| `flight.maxParameterBytes` | integer | `16777216` | `--flight-max-parameter-bytes` | `CURRAL_FLIGHT_MAX_PARAMETER_BYTES` | maximum bytes per Flight SQL parameter stream, also applied separately to decoded parameters |
| `flight.maxParameterSets` | integer | `100000` | `--flight-max-parameter-sets` | `CURRAL_FLIGHT_MAX_PARAMETER_SETS` | maximum parameter sets in a Flight SQL prepared update |
| `flight.maxPatternBytes` | integer | `65536` | `--flight-max-pattern-bytes` | `CURRAL_FLIGHT_MAX_PATTERN_BYTES` | maximum bytes in a Flight SQL metadata filter pattern |
| `flight.maxStreams` | integer | `64` | `--flight-max-streams` | `CURRAL_FLIGHT_MAX_STREAMS` | maximum concurrent streams per Flight SQL connection |
| `limits.maxBody` | integer | `1048576` | `--max-body` | `CURRAL_MAX_BODY` | maximum request body size in bytes |
| `limits.maxConcurrency` | integer | `8` | `--max-concurrency` | `CURRAL_MAX_CONCURRENCY` | queries executing at the same time |
| `limits.maxConcurrencyPerActor` | integer | `0` | `--max-concurrency-per-actor` | `CURRAL_MAX_CONCURRENCY_PER_ACTOR` | concurrent queries one delegating API key (actor) may run at once across all its identities (0 = no limit) |
| `limits.maxConcurrencyPerUser` | integer | `0` | `--max-concurrency-per-user` | `CURRAL_MAX_CONCURRENCY_PER_USER` | queries one user may run at once when the policy sets no max_concurrency (0 = no limit) |
| `limits.maxRows` | integer | `0` | `--max-rows` | `CURRAL_MAX_ROWS` | maximum rows returned per query (0 = unlimited) |
| `limits.queryTimeout` | duration | `1m0s` | `--query-timeout` | `CURRAL_QUERY_TIMEOUT` | maximum query duration (0 = none) |
| `limits.queueTimeout` | duration | `5s` | `--queue-timeout` | `CURRAL_QUEUE_TIMEOUT` | how long a query waits for a free slot before 503 |
| `logging.file` | string | — | `--logging` | `CURRAL_LOGGING` | optional logging YAML file (audit, exports, live events and query history). Relative paths resolve beside this YAML file. |
| `logging.format` | string | `text` | `--log-format` | `CURRAL_LOG_FORMAT` | text or json |
| `logging.level` | string | `info` | `--log-level` | `CURRAL_LOG_LEVEL` | debug, info, warn or error |
| `server.httpIdleTimeout` | duration | `2m0s` | `--http-idle-timeout` | `CURRAL_HTTP_IDLE_TIMEOUT` | public HTTP keep-alive idle timeout |
| `server.httpProgressTimeout` | duration | `30s` | `--http-progress-timeout` | `CURRAL_HTTP_PROGRESS_TIMEOUT` | public HTTP timeout for a blocked body read, write or flush |
| `server.listen` | string | `127.0.0.1:8080` | `--listen` | `CURRAL_LISTEN` | HTTP listen address |
| `server.mcp` | boolean | `false` | `--mcp` | `CURRAL_MCP` | enable the Streamable HTTP MCP endpoint at POST /mcp |
| `server.metrics` | string | — | `--metrics-listen` | `CURRAL_METRICS_LISTEN` | serve Prometheus /metrics on this separate address (e.g. 127.0.0.1:9090). empty disables |
| `server.serveSkill` | string | `docs` | `--serve-skill` | `CURRAL_SERVE_SKILL` | how much of the agent skill to serve, unauthenticated, at GET / and GET /skill/...: docs (SKILL.md and the API reference. the scripts come from the repository at this version), all (also the scripts, over TLS or to loopback only) or off |
| `server.shutdownDrainTimeout` | duration | `5s` | `--shutdown-drain-timeout` | `CURRAL_SHUTDOWN_DRAIN_TIMEOUT` | additional time to drain canceled requests and close the audit log |
| `server.shutdownTimeout` | duration | `30s` | `--shutdown-timeout` | `CURRAL_SHUTDOWN_TIMEOUT` | time to allow listeners to shut down gracefully |
| `server.tls.cert` | string | — | `--tls-cert` | `CURRAL_TLS_CERT` | serve HTTPS with this certificate (PEM, full chain). reloaded on SIGHUP. Relative paths resolve beside this YAML file. |
| `server.tls.key` | string | — | `--tls-key` | `CURRAL_TLS_KEY` | private key for --tls-cert (PEM). Relative paths resolve beside this YAML file. |
| `server.trustedProxies` | array | — | `--trusted-proxy` | `CURRAL_TRUSTED_PROXY` | CIDR or IP of a reverse proxy allowed to set X-Forwarded-For (repeatable) |

## curral gateway

| YAML | Type | Default | Flag | Environment | Description |
|---|---|---|---|---|---|
| `audit.destination` | string | — | `--audit-log` | `CURRAL_AUDIT_LOG` | audit destination (required). Use a JSON Lines file or '-' for stdout. Relative paths resolve beside this YAML file. |
| `audit.queue` | integer | `4096` | `--audit-queue` | `CURRAL_AUDIT_QUEUE` | audit events buffered in memory |
| `audit.sql` | string | `hash` | `--audit-sql` | `CURRAL_AUDIT_SQL` | SQL audit format (must be hash) |
| `auth.auditBurst` | integer | `32` | `--auth-audit-burst` | `CURRAL_AUTH_AUDIT_BURST` | maximum burst of rejected authentication audit events |
| `auth.auditInterval` | duration | `5s` | `--auth-audit-interval` | `CURRAL_AUTH_AUDIT_INTERVAL` | time between new anonymous authentication audit samples after the burst |
| `auth.cacheTTL` | duration | `5m0s` | `--auth-cache-ttl` | `CURRAL_AUTH_CACHE_TTL` | cache successful password checks for this long (0 = off) |
| `auth.failureWindow` | duration | `5m0s` | `--auth-failure-window` | `CURRAL_AUTH_FAILURE_WINDOW` | window in which failed logins are counted |
| `auth.ipMaxFailures` | integer | `10` | `--auth-ip-max-failures` | `CURRAL_AUTH_IP_MAX_FAILURES` | failed logins from one client IP within the window before it is locked out (0 = off) |
| `auth.lockout` | duration | `15m0s` | `--auth-lockout` | `CURRAL_AUTH_LOCKOUT` | how long a lockout lasts |
| `auth.maxPending` | integer | `1024` | `--auth-max-pending` | `CURRAL_AUTH_MAX_PENDING` | maximum concurrent credential checks including queued logins |
| `auth.oidc.audience` | string | — | `--oidc-audience` | `CURRAL_OIDC_AUDIENCE` | required audience (aud) of JWTs |
| `auth.oidc.hostedDomains` | array | — | `--oidc-hosted-domain` | `CURRAL_OIDC_HOSTED_DOMAIN` | only accept Google tokens whose hd claim is this Workspace domain (repeatable) |
| `auth.oidc.issuer` | string | — | `--oidc-issuer` | `CURRAL_OIDC_ISSUER` | OIDC issuer for gateway bearer JWT authentication via discovery and JWKS. Empty disables single-issuer authentication |
| `auth.oidc.maxTokenBytes` | integer | `16384` | `--oidc-max-token-bytes` | `CURRAL_OIDC_MAX_TOKEN_BYTES` | maximum JWT size in bytes before OIDC parsing (0 = no limit) |
| `auth.oidc.providers` | string | — | `--oidc-providers` | `CURRAL_OIDC_PROVIDERS` | YAML file listing multiple OIDC providers (mutually exclusive with --oidc-issuer). Relative paths resolve beside this YAML file. |
| `auth.oidc.requireEmailVerified` | boolean | `true` | `--oidc-require-email-verified` | `CURRAL_OIDC_REQUIRE_EMAIL_VERIFIED` | with --oidc-user-claim email, reject tokens without email_verified=true (disable for providers that never send it, e.g. Entra ID) |
| `auth.oidc.rolesClaim` | string | `roles` | `--oidc-roles-claim` | `CURRAL_OIDC_ROLES_CLAIM` | JWT claim with the roles. dotted paths allowed (realm_access.roles) |
| `auth.oidc.skew` | duration | `30s` | `--oidc-skew` | `CURRAL_OIDC_SKEW` | clock skew tolerated when validating JWT times |
| `auth.oidc.userClaim` | string | `sub` | `--oidc-user-claim` | `CURRAL_OIDC_USER_CLAIM` | JWT claim used as the user name (e.g. email, preferred_username) |
| `auth.userMaxFailures` | integer | `30` | `--auth-user-max-failures` | `CURRAL_AUTH_USER_MAX_FAILURES` | failed logins for one user name within the window before it is locked out (0 = off) |
| `auth.users` | string | — | `--users` | `CURRAL_USERS` | users file with bcrypt password hashes and roles (required). API key concurrency limits require isolated pools. Relative paths resolve beside this YAML file. |
| `authorization.limitsQuery` | string | — | `--policy-limits-query` | `CURRAL_POLICY_LIMITS_QUERY` | per-request limits decision, e.g. data.curral.limits (requires isolated pools) |
| `authorization.maskSaltFile` | string | — | `--mask-salt-file` | `CURRAL_MASK_SALT_FILE` | read the hash mask salt from this file (one final newline is ignored). Relative paths resolve beside this YAML file. |
| `authorization.maskSaltSha256` | string | — | `--mask-salt-sha256` | `CURRAL_MASK_SALT_SHA256` | SHA-256 version of the effective mask salt (required with a salt) |
| `authorization.masksQuery` | string | — | `--policy-masks-query` | `CURRAL_POLICY_MASKS_QUERY` | optional Rego rule with column masks per table, e.g. data.curral.masks |
| `authorization.policies` | array | — | `--policy` | `CURRAL_POLICY` | Rego policy file, or JSON/YAML data file exposed as data.* (repeatable, required). Relative paths resolve beside this YAML file. |
| `authorization.query` | string | `data.curral.allow` | `--policy-query` | `CURRAL_POLICY_QUERY` | Rego decision that must evaluate to true |
| `authorization.rowFilters` | string | — | `--row-filters` | `CURRAL_ROW_FILTERS` | row-level security file loaded at startup. Changes require a restart. Relative paths resolve beside this YAML file. |
| `authorization.rowFiltersMissing` | string | `strict` | `--row-filters-missing` | `CURRAL_ROW_FILTERS_MISSING` | must be strict. Missing tables abort worker startup |
| `authorization.rowFiltersQuery` | string | `data.curral.row_filters` | `--policy-row-filters-query` | `CURRAL_POLICY_ROW_FILTERS_QUERY` | Rego table-to-SQL row predicates, ANDed with file-based RLS |
| `catalog` | string | — | `--catalog` | `CURRAL_CATALOG` | catalog file for immutable DuckDB snapshots with READ_ONLY: true (required). Relative paths resolve beside this YAML file. |
| `cluster.quota.coordinator` | string | — | `--quota-coordinator` | `CURRAL_QUOTA_COORDINATOR` | shared quota service HTTPS origin for dedicated pools |
| `cluster.quota.epoch` | string | — | `--quota-epoch` | `CURRAL_QUOTA_EPOCH` | pinned 32-character coordinator boot ID |
| `cluster.tls.ca` | string | — | `--cluster-ca` | `CURRAL_CLUSTER_CA` | cluster CA bundle (required). Relative paths resolve beside this YAML file. |
| `cluster.tls.cert` | string | — | `--cluster-cert` | `CURRAL_CLUSTER_CERT` | cluster certificate chain (required). Relative paths resolve beside this YAML file. |
| `cluster.tls.key` | string | — | `--cluster-key` | `CURRAL_CLUSTER_KEY` | cluster private key (required). Relative paths resolve beside this YAML file. |
| `engine.maxTempSize` | string | — | `--max-temp-size` | `CURRAL_MAX_TEMP_SIZE` | DuckDB max_temp_directory_size, e.g. 20GB |
| `engine.memoryLimit` | string | — | `--memory-limit` | `CURRAL_MEMORY_LIMIT` | DuckDB memory_limit, e.g. 8GB |
| `engine.schemaCacheTtl` | duration | `10m0s` | `--schema-cache-ttl` | `CURRAL_SCHEMA_CACHE_TTL` | how long workers reuse the /v1/schema listing before a background refresh (0 = load on every request) |
| `engine.spillHttpfs` | string | — | `--spill-httpfs` | `CURRAL_SPILL_HTTPFS` | absolute path to a local httpfs.duckdb_extension for encrypted spill. Relative paths resolve beside this YAML file. |
| `engine.spillHttpfsSha256` | string | — | `--spill-httpfs-sha256` | `CURRAL_SPILL_HTTPFS_SHA256` | lowercase SHA-256 digest of the local spill extension |
| `engine.threads` | integer | `0` | `--threads` | `CURRAL_THREADS` | DuckDB threads (0 = DuckDB default) |
| `gateway.discovery.path` | string | — | `--worker-file` | `CURRAL_WORKER_FILE` | path to a versioned JSON worker inventory (exclusive with --worker). Relative paths resolve beside this YAML file. |
| `gateway.discovery.type` | string | — | — | — | Use file with a versioned inventory path or static with a list of workers. |
| `gateway.discovery.workers` | array | — | `--worker` | `CURRAL_WORKER` | worker ID=https://HOST:PORT (repeatable, required without --worker-file) |
| `gateway.flight.listen` | string | — | `--flight-listen` | `CURRAL_FLIGHT_LISTEN` | experimental public read-only Flight SQL address (empty disables). Uses the gateway public TLS certificate, required outside loopback |
| `gateway.flight.maxMessageBytes` | integer | `4194304` | `--flight-max-message-bytes` | `CURRAL_FLIGHT_MAX_MESSAGE_BYTES` | maximum bytes in an incoming Flight SQL message |
| `gateway.flight.maxParameterBytes` | integer | `16777216` | `--flight-max-parameter-bytes` | `CURRAL_FLIGHT_MAX_PARAMETER_BYTES` | maximum bytes per Flight SQL parameter stream, also applied separately to decoded parameters |
| `gateway.flight.maxParameterSets` | integer | `100000` | `--flight-max-parameter-sets` | `CURRAL_FLIGHT_MAX_PARAMETER_SETS` | maximum Flight SQL parameter sets (gateway prepared queries accept one set and updates are disabled) |
| `gateway.flight.maxPatternBytes` | integer | `65536` | `--flight-max-pattern-bytes` | `CURRAL_FLIGHT_MAX_PATTERN_BYTES` | maximum bytes in a Flight SQL metadata filter pattern |
| `gateway.flight.maxStreams` | integer | `64` | `--flight-max-streams` | `CURRAL_FLIGHT_MAX_STREAMS` | maximum concurrent streams per Flight SQL connection |
| `gateway.journal` | string | — | `--gateway-journal` | `CURRAL_GATEWAY_JOURNAL` | private persistent Linux directory for recovering coordinated quota leases. Relative paths resolve beside this YAML file. |
| `gateway.listen` | string | — | `--listen` | `CURRAL_LISTEN` | TCP listen address in host:port form (required) |
| `gateway.maxActivePerIdentity` | integer | `0` | `--max-active-per-identity` | `CURRAL_MAX_ACTIVE_PER_IDENTITY` | maximum active requests per authenticated identity (0 disables the cap) |
| `gateway.mcp` | boolean | `false` | `--mcp` | `CURRAL_MCP` | enable the Streamable HTTP MCP endpoint at POST /mcp |
| `gateway.partitionJobs` | string | — | `--partition-jobs` | `CURRAL_PARTITION_JOBS` | local JSON file defining experimental batch jobs (requires dedicated pools). Relative paths resolve beside this YAML file. |
| `gateway.peer.cert` | string | — | `--peer-cert` | `CURRAL_PEER_CERT` | peer server certificate chain signed by the cluster CA. Relative paths resolve beside this YAML file. |
| `gateway.peer.clientName` | string | — | `--peer-client-name` | `CURRAL_PEER_CLIENT_NAME` | exact gateway client certificate DNS SAN for peers |
| `gateway.peer.gateway` | string | — | `--peer-gateway` | `CURRAL_PEER_GATEWAY` | static peer gateway HTTPS DNS origin for coordinated dedicated pools |
| `gateway.peer.key` | string | — | `--peer-key` | `CURRAL_PEER_KEY` | peer server private key. Relative paths resolve beside this YAML file. |
| `gateway.peer.listen` | string | — | `--peer-listen` | `CURRAL_PEER_LISTEN` | private mTLS peer gateway listen address |
| `gateway.pools.batch.workers` | array | — | `--pool-worker` | `CURRAL_POOL_WORKER` | Worker IDs for this dedicated pool. Supply the same bindings on every gateway and worker. |
| `gateway.pools.interactive.workers` | array | — | `--pool-worker` | `CURRAL_POOL_WORKER` | Worker IDs for this dedicated pool. Supply the same bindings on every gateway and worker. |
| `gateway.pools.resources` | array | — | `--worker-resources` | `CURRAL_WORKER_RESOURCES` | ID=THREADS:MEMORY_MIB:TEMP_MIB for every pool worker on every node (repeatable, replaces --threads, --memory-limit and --max-temp-size) |
| `gateway.queue.perClass` | integer | `0` | `--queue-per-class` | `CURRAL_QUEUE_PER_CLASS` | maximum waiting requests per class (0 disables queueing) |
| `gateway.queue.perIdentity` | integer | `0` | `--queue-per-identity` | `CURRAL_QUEUE_PER_IDENTITY` | maximum waiting requests per authenticated identity |
| `gateway.queue.timeout` | duration | `0s` | `--queue-timeout` | `CURRAL_QUEUE_TIMEOUT` | maximum wait for gateway admission, measured from request arrival |
| `gateway.reservations.batchSlots` | integer | `0` | `--batch-slots` | `CURRAL_BATCH_SLOTS` | slots reserved for the batch class |
| `gateway.reservations.interactivePrincipals` | array | — | `--interactive-principal` | `CURRAL_INTERACTIVE_PRINCIPAL` | authenticated basic:NAME or api_key:NAME assigned to the interactive class (repeatable) |
| `gateway.reservations.interactiveSlots` | integer | `0` | `--interactive-slots` | `CURRAL_INTERACTIVE_SLOTS` | slots reserved for the interactive class |
| `gateway.routing.mode` | string | `off` | `--routing-mode` | `CURRAL_ROUTING_MODE` | dedicated pool query routing experiment (off, shadow, affinity, capacity-shadow, capacity, adaptive-shadow, adaptive) |
| `gateway.routing.policy` | string | — | `--policy-pool-query` | `CURRAL_POLICY_POOL_QUERY` | Rego decision returning interactive or batch (required with --pool-worker) |
| `gateway.snapshotManifest` | string | — | `--snapshot-manifest` | `CURRAL_SNAPSHOT_MANIFEST` | signed snapshot inventory for comparison with full local verification. Relative paths resolve beside this YAML file. |
| `gateway.snapshotPublicKey` | string | — | `--snapshot-public-key` | `CURRAL_SNAPSHOT_PUBLIC_KEY` | trusted Ed25519 public key for the snapshot manifest (PEM). Relative paths resolve beside this YAML file. |
| `gateway.workloads.agents.principals` | array | — | `--agent-principal` | `CURRAL_AGENT_PRINCIPAL` | authenticated basic:NAME or api_key:NAME assigned to the agent class (repeatable) |
| `gateway.workloads.agents.slots` | integer | `0` | `--agent-slots` | `CURRAL_AGENT_SLOTS` | shared gateway slots reserved for the agent class |
| `gateway.workloads.dashboards.principals` | array | — | `--dashboard-principal` | `CURRAL_DASHBOARD_PRINCIPAL` | authenticated basic:NAME or api_key:NAME assigned to the dashboard class (repeatable) |
| `gateway.workloads.dashboards.slots` | integer | `0` | `--dashboard-slots` | `CURRAL_DASHBOARD_SLOTS` | shared gateway slots reserved for the dashboard class |
| `gateway.workloads.etl.principals` | array | — | `--etl-principal` | `CURRAL_ETL_PRINCIPAL` | authenticated basic:NAME or api_key:NAME assigned to the etl class (repeatable) |
| `gateway.workloads.etl.slots` | integer | `0` | `--etl-slots` | `CURRAL_ETL_SLOTS` | shared gateway slots reserved for the etl class |
| `limits.maxBody` | integer | `1048576` | `--max-body` | `CURRAL_MAX_BODY` | maximum request body size in bytes |
| `limits.maxConcurrencyPerActor` | integer | `0` | `--max-concurrency-per-actor` | `CURRAL_MAX_CONCURRENCY_PER_ACTOR` | per-actor concurrency limit (requires isolated pools when positive) |
| `limits.maxConcurrencyPerUser` | integer | `0` | `--max-concurrency-per-user` | `CURRAL_MAX_CONCURRENCY_PER_USER` | per-user concurrency limit (requires isolated pools when positive) |
| `limits.maxRows` | integer | `0` | `--max-rows` | `CURRAL_MAX_ROWS` | maximum rows returned per query (0 = unlimited) |
| `limits.queryTimeout` | duration | `1m0s` | `--query-timeout` | `CURRAL_QUERY_TIMEOUT` | maximum query duration (must be positive) |
| `logging.format` | string | `text` | `--log-format` | `CURRAL_LOG_FORMAT` | text or json |
| `logging.level` | string | `info` | `--log-level` | `CURRAL_LOG_LEVEL` | debug, info, warn or error |
| `server.httpIdleTimeout` | duration | `2m0s` | `--http-idle-timeout` | `CURRAL_HTTP_IDLE_TIMEOUT` | HTTP keep-alive idle timeout |
| `server.httpProgressTimeout` | duration | `30s` | `--http-progress-timeout` | `CURRAL_HTTP_PROGRESS_TIMEOUT` | HTTP timeout for a blocked body read, write or flush |
| `server.metrics` | string | — | `--metrics-listen` | `CURRAL_METRICS_LISTEN` | separate Prometheus listener at a literal loopback IP and TCP port (empty disables) |
| `server.shutdownDrainTimeout` | duration | `5s` | `--shutdown-drain-timeout` | `CURRAL_SHUTDOWN_DRAIN_TIMEOUT` | additional time to drain canceled requests and close the audit log |
| `server.shutdownTimeout` | duration | `30s` | `--shutdown-timeout` | `CURRAL_SHUTDOWN_TIMEOUT` | time to allow listeners to shut down gracefully |
| `server.tls.cert` | string | — | `--tls-cert` | `CURRAL_TLS_CERT` | public gateway TLS certificate (PEM, full chain). Required outside loopback. Changes require a restart. Relative paths resolve beside this YAML file. |
| `server.tls.key` | string | — | `--tls-key` | `CURRAL_TLS_KEY` | private key for --tls-cert (PEM). Changes require a restart. Relative paths resolve beside this YAML file. |
| `server.trustedProxies` | array | — | `--trusted-proxy` | `CURRAL_TRUSTED_PROXY` | CIDR or IP of a reverse proxy allowed to set X-Forwarded-For (repeatable) |

## curral worker

| YAML | Type | Default | Flag | Environment | Description |
|---|---|---|---|---|---|
| `audit.destination` | string | — | `--audit-log` | `CURRAL_AUDIT_LOG` | audit destination (required). Use a JSON Lines file or '-' for stdout. Relative paths resolve beside this YAML file. |
| `audit.queue` | integer | `4096` | `--audit-queue` | `CURRAL_AUDIT_QUEUE` | audit events buffered in memory |
| `audit.sql` | string | `hash` | `--audit-sql` | `CURRAL_AUDIT_SQL` | SQL audit format (must be hash) |
| `auth.auditBurst` | integer | `32` | `--auth-audit-burst` | `CURRAL_AUTH_AUDIT_BURST` | maximum burst of rejected authentication audit events |
| `auth.auditInterval` | duration | `5s` | `--auth-audit-interval` | `CURRAL_AUTH_AUDIT_INTERVAL` | time between new anonymous authentication audit samples after the burst |
| `auth.cacheTTL` | duration | `5m0s` | `--auth-cache-ttl` | `CURRAL_AUTH_CACHE_TTL` | cache successful password checks for this long (0 = off) |
| `auth.failureWindow` | duration | `5m0s` | `--auth-failure-window` | `CURRAL_AUTH_FAILURE_WINDOW` | window in which failed logins are counted |
| `auth.ipMaxFailures` | integer | `10` | `--auth-ip-max-failures` | `CURRAL_AUTH_IP_MAX_FAILURES` | failed logins from one client IP within the window before it is locked out (0 = off) |
| `auth.lockout` | duration | `15m0s` | `--auth-lockout` | `CURRAL_AUTH_LOCKOUT` | how long a lockout lasts |
| `auth.maxPending` | integer | `1024` | `--auth-max-pending` | `CURRAL_AUTH_MAX_PENDING` | maximum concurrent credential checks including queued logins |
| `auth.oidc.audience` | string | — | `--oidc-audience` | `CURRAL_OIDC_AUDIENCE` | required audience (aud) of JWTs |
| `auth.oidc.hostedDomains` | array | — | `--oidc-hosted-domain` | `CURRAL_OIDC_HOSTED_DOMAIN` | only accept Google tokens whose hd claim is this Workspace domain (repeatable) |
| `auth.oidc.issuer` | string | — | `--oidc-issuer` | `CURRAL_OIDC_ISSUER` | OIDC issuer for gateway bearer JWT authentication via discovery and JWKS. Empty disables single-issuer authentication |
| `auth.oidc.maxTokenBytes` | integer | `16384` | `--oidc-max-token-bytes` | `CURRAL_OIDC_MAX_TOKEN_BYTES` | maximum JWT size in bytes before OIDC parsing (0 = no limit) |
| `auth.oidc.providers` | string | — | `--oidc-providers` | `CURRAL_OIDC_PROVIDERS` | YAML file listing multiple OIDC providers (mutually exclusive with --oidc-issuer). Relative paths resolve beside this YAML file. |
| `auth.oidc.requireEmailVerified` | boolean | `true` | `--oidc-require-email-verified` | `CURRAL_OIDC_REQUIRE_EMAIL_VERIFIED` | with --oidc-user-claim email, reject tokens without email_verified=true (disable for providers that never send it, e.g. Entra ID) |
| `auth.oidc.rolesClaim` | string | `roles` | `--oidc-roles-claim` | `CURRAL_OIDC_ROLES_CLAIM` | JWT claim with the roles. dotted paths allowed (realm_access.roles) |
| `auth.oidc.skew` | duration | `30s` | `--oidc-skew` | `CURRAL_OIDC_SKEW` | clock skew tolerated when validating JWT times |
| `auth.oidc.userClaim` | string | `sub` | `--oidc-user-claim` | `CURRAL_OIDC_USER_CLAIM` | JWT claim used as the user name (e.g. email, preferred_username) |
| `auth.userMaxFailures` | integer | `30` | `--auth-user-max-failures` | `CURRAL_AUTH_USER_MAX_FAILURES` | failed logins for one user name within the window before it is locked out (0 = off) |
| `auth.users` | string | — | `--users` | `CURRAL_USERS` | users file with bcrypt password hashes and roles (required). API key concurrency limits require isolated pools. Relative paths resolve beside this YAML file. |
| `authorization.limitsQuery` | string | — | `--policy-limits-query` | `CURRAL_POLICY_LIMITS_QUERY` | per-request limits decision, e.g. data.curral.limits (requires isolated pools) |
| `authorization.maskSaltFile` | string | — | `--mask-salt-file` | `CURRAL_MASK_SALT_FILE` | read the hash mask salt from this file (one final newline is ignored). Relative paths resolve beside this YAML file. |
| `authorization.maskSaltSha256` | string | — | `--mask-salt-sha256` | `CURRAL_MASK_SALT_SHA256` | SHA-256 version of the effective mask salt (required with a salt) |
| `authorization.masksQuery` | string | — | `--policy-masks-query` | `CURRAL_POLICY_MASKS_QUERY` | optional Rego rule with column masks per table, e.g. data.curral.masks |
| `authorization.policies` | array | — | `--policy` | `CURRAL_POLICY` | Rego policy file, or JSON/YAML data file exposed as data.* (repeatable, required). Relative paths resolve beside this YAML file. |
| `authorization.query` | string | `data.curral.allow` | `--policy-query` | `CURRAL_POLICY_QUERY` | Rego decision that must evaluate to true |
| `authorization.rowFilters` | string | — | `--row-filters` | `CURRAL_ROW_FILTERS` | row-level security file loaded at startup. Changes require a restart. Relative paths resolve beside this YAML file. |
| `authorization.rowFiltersMissing` | string | `strict` | `--row-filters-missing` | `CURRAL_ROW_FILTERS_MISSING` | must be strict. Missing tables abort worker startup |
| `authorization.rowFiltersQuery` | string | `data.curral.row_filters` | `--policy-row-filters-query` | `CURRAL_POLICY_ROW_FILTERS_QUERY` | Rego table-to-SQL row predicates, ANDed with file-based RLS |
| `catalog` | string | — | `--catalog` | `CURRAL_CATALOG` | catalog file for immutable DuckDB snapshots with READ_ONLY: true (required). Relative paths resolve beside this YAML file. |
| `cluster.quota.coordinator` | string | — | `--quota-coordinator` | `CURRAL_QUOTA_COORDINATOR` | shared quota service HTTPS origin for dedicated pools |
| `cluster.quota.epoch` | string | — | `--quota-epoch` | `CURRAL_QUOTA_EPOCH` | pinned 32-character coordinator boot ID |
| `cluster.tls.ca` | string | — | `--cluster-ca` | `CURRAL_CLUSTER_CA` | cluster CA bundle (required). Relative paths resolve beside this YAML file. |
| `cluster.tls.cert` | string | — | `--cluster-cert` | `CURRAL_CLUSTER_CERT` | cluster certificate chain (required). Relative paths resolve beside this YAML file. |
| `cluster.tls.key` | string | — | `--cluster-key` | `CURRAL_CLUSTER_KEY` | cluster private key (required). Relative paths resolve beside this YAML file. |
| `engine.maxTempSize` | string | — | `--max-temp-size` | `CURRAL_MAX_TEMP_SIZE` | DuckDB max_temp_directory_size, e.g. 20GB |
| `engine.memoryLimit` | string | — | `--memory-limit` | `CURRAL_MEMORY_LIMIT` | DuckDB memory_limit, e.g. 8GB |
| `engine.schemaCacheTtl` | duration | `10m0s` | `--schema-cache-ttl` | `CURRAL_SCHEMA_CACHE_TTL` | how long workers reuse the /v1/schema listing before a background refresh (0 = load on every request) |
| `engine.spillHttpfs` | string | — | `--spill-httpfs` | `CURRAL_SPILL_HTTPFS` | absolute path to a local httpfs.duckdb_extension for encrypted spill. Relative paths resolve beside this YAML file. |
| `engine.spillHttpfsSha256` | string | — | `--spill-httpfs-sha256` | `CURRAL_SPILL_HTTPFS_SHA256` | lowercase SHA-256 digest of the local spill extension |
| `engine.tempDir` | string | — | `--temp-dir` | `CURRAL_TEMP_DIR` | DuckDB temp_directory for spilling. Relative paths resolve beside this YAML file. |
| `engine.threads` | integer | `0` | `--threads` | `CURRAL_THREADS` | DuckDB threads (0 = DuckDB default) |
| `gateway.pools.batch.workers` | array | — | `--pool-worker` | `CURRAL_POOL_WORKER` | Worker IDs for this dedicated pool. Supply the same bindings on every gateway and worker. |
| `gateway.pools.interactive.workers` | array | — | `--pool-worker` | `CURRAL_POOL_WORKER` | Worker IDs for this dedicated pool. Supply the same bindings on every gateway and worker. |
| `gateway.pools.resources` | array | — | `--worker-resources` | `CURRAL_WORKER_RESOURCES` | ID=THREADS:MEMORY_MIB:TEMP_MIB for every pool worker on every node (repeatable, replaces --threads, --memory-limit and --max-temp-size) |
| `gateway.routing.policy` | string | — | `--policy-pool-query` | `CURRAL_POLICY_POOL_QUERY` | Rego decision returning interactive or batch (required with --pool-worker) |
| `limits.maxBody` | integer | `1048576` | `--max-body` | `CURRAL_MAX_BODY` | maximum request body size in bytes |
| `limits.maxConcurrency` | integer | `0` | `--max-concurrency` | `CURRAL_MAX_CONCURRENCY` | worker capacity for concurrent requests (required, must be positive) |
| `limits.maxConcurrencyPerActor` | integer | `0` | `--max-concurrency-per-actor` | `CURRAL_MAX_CONCURRENCY_PER_ACTOR` | per-actor concurrency limit (requires isolated pools when positive) |
| `limits.maxConcurrencyPerUser` | integer | `0` | `--max-concurrency-per-user` | `CURRAL_MAX_CONCURRENCY_PER_USER` | per-user concurrency limit (requires isolated pools when positive) |
| `limits.maxRows` | integer | `0` | `--max-rows` | `CURRAL_MAX_ROWS` | maximum rows returned per query (0 = unlimited) |
| `limits.queryTimeout` | duration | `1m0s` | `--query-timeout` | `CURRAL_QUERY_TIMEOUT` | maximum query duration (must be positive) |
| `logging.format` | string | `text` | `--log-format` | `CURRAL_LOG_FORMAT` | text or json |
| `logging.level` | string | `info` | `--log-level` | `CURRAL_LOG_LEVEL` | debug, info, warn or error |
| `server.httpIdleTimeout` | duration | `2m0s` | `--http-idle-timeout` | `CURRAL_HTTP_IDLE_TIMEOUT` | HTTP keep-alive idle timeout |
| `server.httpProgressTimeout` | duration | `30s` | `--http-progress-timeout` | `CURRAL_HTTP_PROGRESS_TIMEOUT` | HTTP timeout for a blocked body read, write or flush |
| `server.shutdownDrainTimeout` | duration | `5s` | `--shutdown-drain-timeout` | `CURRAL_SHUTDOWN_DRAIN_TIMEOUT` | additional time to drain canceled requests and close the audit log |
| `server.shutdownTimeout` | duration | `30s` | `--shutdown-timeout` | `CURRAL_SHUTDOWN_TIMEOUT` | time to allow listeners to shut down gracefully |
| `server.trustedProxies` | array | — | `--trusted-proxy` | `CURRAL_TRUSTED_PROXY` | CIDR or IP of a reverse proxy allowed to set X-Forwarded-For (repeatable) |
| `worker.fenceFile` | string | — | `--worker-fence-file` | `CURRAL_WORKER_FENCE_FILE` | absolute path on durable private local storage for worker restart recovery (Linux). Relative paths resolve beside this YAML file. |
| `worker.gatewayName` | string | — | `--gateway-name` | `CURRAL_GATEWAY_NAME` | exact gateway client certificate DNS SAN (required) |
| `worker.id` | string | — | `--worker-id` | `CURRAL_WORKER_ID` | unique worker identifier (required) |
| `worker.listen` | string | — | `--listen` | `CURRAL_LISTEN` | TCP listen address in host:port form (required) |
| `worker.telemetry` | boolean | `false` | `--worker-telemetry` | `CURRAL_WORKER_TELEMETRY` | collect worker resource telemetry (requires --worker-resources) |

## curral quota-coordinator

| YAML | Type | Default | Flag | Environment | Description |
|---|---|---|---|---|---|
| `cluster.tls.ca` | string | — | `--cluster-ca` | `CURRAL_CLUSTER_CA` | private cluster CA file. Relative paths resolve beside this YAML file. |
| `cluster.tls.cert` | string | — | `--cluster-cert` | `CURRAL_CLUSTER_CERT` | coordinator server certificate. Relative paths resolve beside this YAML file. |
| `cluster.tls.key` | string | — | `--cluster-key` | `CURRAL_CLUSTER_KEY` | coordinator private key. Relative paths resolve beside this YAML file. |
| `quota.epochFile` | string | — | `--epoch-file` | `CURRAL_EPOCH_FILE` | epoch publication (never overwritten, same etcd epoch reusable). Relative paths resolve beside this YAML file. |
| `quota.etcd.ca` | string | — | `--etcd-ca` | `CURRAL_ETCD_CA` | etcd server CA file. Relative paths resolve beside this YAML file. |
| `quota.etcd.cert` | string | — | `--etcd-cert` | `CURRAL_ETCD_CERT` | etcd client certificate file. Relative paths resolve beside this YAML file. |
| `quota.etcd.endpoints` | string | — | `--etcd-endpoints` | `CURRAL_ETCD_ENDPOINTS` | comma-separated HTTPS origins of one etcd v3 cluster |
| `quota.etcd.key` | string | — | `--etcd-key` | `CURRAL_ETCD_KEY` | absolute etcd quota ledger key |
| `quota.etcd.keyFile` | string | — | `--etcd-key-file` | `CURRAL_ETCD_KEY_FILE` | etcd client private key file. Relative paths resolve beside this YAML file. |
| `quota.etcd.readinessListen` | string | — | `--etcd-readiness-listen` | `CURRAL_ETCD_READINESS_LISTEN` | optional private HTTP GET /readyz address (host:port) |
| `quota.etcd.tokenFile` | string | — | `--etcd-token-file` | `CURRAL_ETCD_TOKEN_FILE` | optional etcd v3 authorization token file. Relative paths resolve beside this YAML file. |
| `quota.gatewayName` | string | — | `--gateway-name` | `CURRAL_GATEWAY_NAME` | exact gateway client DNS SAN |
| `quota.listen` | string | — | `--listen` | `CURRAL_LISTEN` | private TCP listen address (host:port) |

## documents.yaml

| YAML | Type | Default | Flag | Environment | Description |
|---|---|---|---|---|---|
| `dir` | string | — | `--docs-dir` | `CURRAL_DOCS_DIR` | directory of semantic documents served at /v1/docs, one JSON file each. empty disables. Reloaded on SIGHUP. Relative paths resolve beside this YAML file. |
| `jev.floor` | number | `0.2` | `--jev-floor` | `CURRAL_JEV_FLOOR` | when no document reaches --jev-threshold, return those at or above this as weak matches (below_threshold). 0 returns the best whatever their probability |
| `jev.maxDocumentBytes` | integer | `16384` | `--jev-max-document-bytes` | `CURRAL_JEV_MAX_DOCUMENT_BYTES` | maximum encoded bytes per document sent to Jev (0 = no total cap) |
| `jev.threshold` | number | `0.7` | `--jev-threshold` | `CURRAL_JEV_THRESHOLD` | minimum Jev probability (0-1) for a document to match a search |
| `jev.timeout` | duration | `5s` | `--jev-timeout` | `CURRAL_JEV_TIMEOUT` | time a search waits for Jev. documents not judged by then keep their BM25 place |
| `maxBytes` | integer | `268435456` | `--docs-max-bytes` | `CURRAL_DOCS_MAX_BYTES` | maximum total bytes of stored document JSON files (0 = no limit) |
| `maxCount` | integer | `10000` | `--docs-max-count` | `CURRAL_DOCS_MAX_COUNT` | maximum stored semantic documents (0 = no limit) |
| `maxSQLs` | integer | `50` | `--docs-max-sqls` | `CURRAL_DOCS_MAX_SQLS` | maximum SQL examples per semantic document (0 = no limit) |
| `scope` | string | `all` | `--docs-scope` | `CURRAL_DOCS_SCOPE` | reads require an effective role: all serves every document, schema serves scoped documents only to callers who may query a referenced table or a table in a referenced schema as in /v1/schema. needs --docs-dir |
| `searchMaxQuestionBytes` | integer | `4096` | `--docs-search-max-question-bytes` | `CURRAL_DOCS_SEARCH_MAX_QUESTION_BYTES` | maximum UTF-8 bytes per document search question (0 = no limit) |
| `searchShortlist` | integer | `20` | `--search-shortlist` | `CURRAL_SEARCH_SHORTLIST` | best BM25 candidates a search hands to Jev |
| `sqlValidationTimeout` | duration | `30s` | `--docs-sql-validation-timeout` | `CURRAL_DOCS_SQL_VALIDATION_TIMEOUT` | time for SQL validation of one document write, including the entire batch (0 = no batch limit) |
| `validateNames` | string | `off` | `--docs-validate-names` | `CURRAL_DOCS_VALIDATE_NAMES` | what document writes do with context.tables and context.schemas: off (saved as written), warn (names resolving to one catalog object are qualified, the rest logged) or strict (a name not resolving to exactly one object is refused with 400). needs --docs-dir |
| `validateSQL` | string | `off` | `--docs-validate-sql` | `CURRAL_DOCS_VALIDATE_SQL` | what document writes (and curral check) do with context.sqls[].sql: off, warn (prepare and log failures) or strict (refuse invalid SQL with 400). needs --docs-dir |
| `writeQuery` | string | `data.curral.docs_allow` | `--policy-docs-query` | `CURRAL_POLICY_DOCS_QUERY` | Rego decision allowing writes to /v1/docs. if the policy does not define the default one, built-in rules let the role admin write any document and docs_writer its own (undefined = deny otherwise). used with --docs-dir |
