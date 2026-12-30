# Changelog

Versions follow [Semantic Versioning](https://semver.org). Each release's
notes are taken from its section here.

## [Unreleased]

### Added
- Optional [logging configuration](docs/logging.md) for batched HTTP and Parquet exports (local, S3 and R2), authenticated query events over SSE and SQL views for running queries and history.

## [v0.13.0] - 2026-12-27

- Add an opt-in [read-only Flight SQL listener](docs/sql-gateway-flight.md)
  to the experimental gateway. HTTP and Flight share worker capacity.
  Multi-gateway deployments require an external routing policy that keeps
  each Flight session on one gateway.
- Enable [MCP over HTTPS](docs/agents.md#mcp-on-a-gateway) with
  `gateway.mcp` for capabilities, schema, dry runs and read-only queries.
  MCP uses the existing HTTP port and requires no session affinity.
- Configure both protocols in [curral.yaml](docs/settings.md#gateway-and-workers)
  or the [Helm chart](charts/curral/README.md). Both are disabled by default.
  Upgrade workers and gateways together using matching builds.

## [v0.12.0] - 2026-12-27

Standalone deployments keep their existing flags and environment settings.
The experimental SQL gateway serves read-only snapshots. The new
`-cluster` and `-operator` image tags and the packaged Helm chart provide
the Kubernetes deployment. Worker autoscaling is exclusive to Kubernetes.

### Fixed

- Return cancellation or deadline status when DuckDB reports a native
  interrupt after the query context has ended. This also covers Flight SQL.

### Configuration

- [Versioned service settings](docs/settings.md), init profiles, local diagnostics,
  editor schemas and a [generated reference](docs/settings-reference.md).
- Separate [documents](docs/documents.md) and [agent](docs/agent.md) add-on files.
- [Workload reservations](docs/sql-workloads.md) for authenticated dashboard,
  ETL and agent clients on shared gateways.
- [Helm deployment profiles](charts/curral/README.md) with optional service
  files, per-pool resource budgets, scaling bounds and configurable storage.

### Added

- [Opt-in Linux quota journal](docs/sql-gateway-recovery.md#gateway-restart-recovery)
  for gateway restarts. The Kubernetes operator preserves worker inventory
  during recovery and reports the measured startup horizon for burst decisions.
- Optional Kubernetes gateway shard isolation and [local resilience and
  capacity drills](docs/sql-gateway-wave1.md) for worker, gateway, network,
  node and quorum failures.
- [Gateway operations](docs/sql-gateway-operations.md) with opt-in Linux
  worker restart proofs, persistent quota coordination through etcd,
  authenticated one-hop overflow, Kubernetes backlog scaling and
  `curral cluster` administration. The lab includes failover drills
  and open-loop load with deadlines measured from scheduled arrivals.

- [Helm chart](charts/curral/README.md) and a [rootless deployment lab](deploy/lab/README.md)
  for the experimental gateway, with synthetic Iceberg snapshots, workload
  comparisons, Prometheus and Grafana, TLS rotation and recovery drills.
- Experimental `curral gateway` and `curral worker` commands for routing
  HTTP reads across mutually authenticated workers with identical read-only
  DuckDB snapshots. The gateway supports bounded queues, class reservations,
  per-identity caps, a reloadable worker inventory and loopback Prometheus
  metrics. Dedicated pools support Rego routing and cross-pool quotas
  for users, delegated actors and policy groups. Optional
  `curral quota-coordinator` shares those limits across gateways for
  one boot generation. `curral snapshot-manifest` signs and verifies
  catalog metadata alongside full snapshot verification.
  For encrypted spill, workers can load a locally provisioned,
  digest-pinned httpfs extension. See the [cluster guide](docs/sql-gateway.md)
  for operational limits.
- [Per-worker DuckDB budgets](docs/sql-gateway.md#heterogeneous-workers)
  for dedicated pools, with optional simulated and active capacity routing.
- Experimental [adaptive routing](docs/sql-gateway.md#enable-adaptive-routing)
  with optional cgroup v2 and spill measurements, shadow decisions and
  per-worker pressure gauges on the gateway's loopback metrics listener.
- Experimental [Kubernetes operator](deploy/kubernetes/README.md) for
  demand-based scaling of dedicated worker pools, with bounded warm
  capacity and drain confirmation before scale-in. Use the
  [manual inventory tool](deploy/cluster/MANUAL.md) on independent hosts
  and Docker. The `cluster` image target supports both deployments.
- Single-host tests for [adaptive pool scaling](deploy/scale/AUTOSCALE.md#adaptive-scaling)
  for the local Linux controller, with sustained pressure signals, recent
  demand history and idle-worker selection before draining.
- Single-host tests for [predictive scaling](deploy/scale/AUTOSCALE.md#predictive-scaling)
  for recurring demand, with a local comparison of reactive scaling,
  static warm capacity and prewarming one extra worker. Optional
  [automatic calibration](deploy/scale/AUTOSCALE.md#automatic-lead-calibration)
  uses recent boot times, burst regularity and a per-pool prewarm budget.
- Optional [partition jobs](docs/sql-gateway.md#partition-jobs) for named
  batch counts and integer sums across dedicated read-only workers.
- Local scale experiments with isolated Curral replicas, optional Caddy load
  balancing, per-pool autoscaling and an HTTP benchmark that checks query
  results, live worker loss and draining. See the
  [reference deployment](deploy/scale/README.md) and [load tool](tools/scale/README.md).
- Optional [routing experiments](docs/sql-gateway.md#evaluate-routing-preferences)
  for dedicated gateway pools. Observe a shadow decision, test affinity
  on equal-load workers and measure cost estimates. The default keeps
  rotating ties by occupancy. A separate [loopback lab](tools/transport/README.md)
  compares HTTP and gRPC transfer of Arrow IPC and NDJSON.

### Security

- Bind Flight SQL statement tickets and prepared handles to their issuing
  listener and authenticated identity. Reconnect and prepare again after
  upgrades or restarts. See [listener affinity](docs/sql-gateway-flight.md).

- Clear physical NULL slots in fixed-width Arrow IPC and Flight output,
  including packed booleans and values hidden by nested NULLs. Do not
  serialize a subsequent fixed-width row as padding at a row limit.
- Require Go 1.27.5 or newer for standard library security fixes, including
  fixes for HTTP and JSON handling.

## [v0.11.1] - 2026-12-26

### Added

- **Policy names in `curral check`:** it warns about table and schema names in
  the policy and data files that are spelled in another way (letter case or
  quotes) than `input.tables` and `input.targets` spell them. A rule comparing
  the text would not match them.

### Removed

- **macOS binary:** releases no longer have one. On a Mac, use the Docker image
  (linux/arm64) or build from source. The clients are not affected.

### Security

- **Documents of a replaced table:** when a table is dropped and someone else
  creates another one under its name, documents about the old table are hidden
  from everyone but admins until an admin saves them again. Tables rebuilt by
  the same user or key keep their documents. Dropped names now survive a
  restart, in `.table-history` in `--docs-dir`.
- **Computed `nextval`:** `nextval` with anything but a quoted sequence name
  returns 403 for every role. Write the name directly.

## [v0.11.0] - 2026-12-26

Fixes from a security audit of the whole codebase. Several defaults and
refusals change: read "Before upgrading" and run `curral check` with your own
configuration first.

### Before upgrading

- **Several OIDC providers:** each `identities:` entry for JWT users needs the
  exact `issuer`. Entries without one no longer grant roles, and `curral check`
  warns about them. Domain patterns need a verified e-mail claim.
- **Row filters with several OIDC providers:** a rule with `users:` needs the
  `issuer` those people log in with. Without it, a matching JWT user sees zero
  rows of the table. The same happens with a filter that reads `curral_user`
  but not the new `curral_issuer` variable; such a mask gives NULL. Compare both
  with your ACL table. `curral check` names the YAML rules; Rego rules warn when
  a query uses them, and can compare the new `input.issuer`.
- **Document writes without a `docs_allow` rule** used to be denied to everyone.
  Built-in rules now apply: the role `admin` writes any document, and the new
  role `docs_writer` creates documents and changes its own. To keep documents
  read-only, add `default docs_allow := false` to the policy. A policy that
  already defines `docs_allow` is not affected.
- **Errors for people with a filter or mask:** any failure of their query
  reads `protected query failed`, with the request id. In the `redacted` and
  `hash` audit modes, the logs of every query keep the error's category and not
  its text; `--audit-sql full` keeps the text.
- **Author-only document policies:** use `input.author_matches`. With several
  OIDC providers, documents written before this version do not record their
  author's provider, so only a non-author grant, such as an admin role, can
  change them.
- **OIDC e-mail:** providers using `user_claim: email` now require
  `email_verified`. Set `require_email_verified: false` for a trusted provider
  that omits the claim. JWTs must carry `exp`, and those above 16 KiB are
  refused (`--oidc-max-token-bytes`, 0 for no limit).
- **Listen address:** `curral serve` listens on `127.0.0.1:8080` by default.
  Set `--listen` or `CURRAL_LISTEN` for remote clients. The Docker images still
  listen on `:8080`.
- **Docker Compose:** the `tls` profile binds Caddy's ports 80 and 443 to
  `127.0.0.1` by default. For remote access, set `CURRAL_TLS_BIND` and
  `CURRAL_CONFIG_DIR` with your own configuration and credentials, then rerun
  `docker compose --profile tls up -d`.
- **Dynamic SQL functions** (`query()`, `query_table()`, `postgres_query()`,
  `postgres_execute()` and others listed in docs/security.md) return 403 for
  every role, admin included. So does any statement that names a stored view or
  macro using one, directly or through another. `curral check` names them.
- **`COPY ... TO`** is refused for every role, even with external access
  enabled. Export with a SELECT through the API. `COPY ... FROM` still works.
- **Row filters and masks** must name physical tables: a rule on a view stops
  startup. Table names without a catalog inside a rule resolve in the server's
  default database, and user macros in a rule need their full name. People with
  a filter or mask cannot use macros or table functions curral cannot verify.
- **Policies that compare `input.targets`:** an existing local table is now
  named as in `input.tables`. Names with spaces, accents or other special
  characters are quoted, as in `sales.main."região"`, and letter case is the
  catalog's. A deny rule with the old spelling stops matching.
- **`EXPLAIN`** needs the permissions of the statement it explains.
- **Semantic documents:** reading them, and the document counts of
  `/v1/schema`, needs at least one effective role. New limits, each with a flag
  where 0 means none: 10,000 documents, 256 MiB, 50 SQL examples per document,
  30 s to validate the SQL of a write, 4 KiB per search question and 16 KiB of
  each document sent to Jev. A store already above them still loads.
- **Flight SQL limits**, each with a flag: 64 streams per connection, 4 MiB per
  message, and for bound parameters 16 MiB and 100,000 rows per update. Nested
  parameter values are refused: send them as text with a SQL cast. A session
  ends 12 hours after the password login, even if the client renews it.
- **Skill scripts** refuse remote `http://` unless `CURRAL_ALLOW_HTTP=1`.
- **Chat agent:** `max_sessions_per_user` allows 3 live conversations per
  person by default. A change of roles, policy or row filters starts a new
  history.

- **Names in the policy input:** lake schemas and tables, which match any letter
  case, arrive in lower case in `input.tables` and `input.targets`. A policy that
  compares them with capitals stops matching.
- **Settings and catalog functions:** `duckdb_settings()`, `duckdb_secrets()`,
  `which_secret()` and `current_setting()` return 403 for every role, except
  `current_setting('TimeZone')` and `current_setting('Calendar')`.
- **Selecting a database** (the `database` field, Flight SQL catalog) needs a
  database that `/v1/schema` lists for the caller. Any other returns 403,
  existing or not, also for roles that can only write to it.
- **Dry runs** count against the concurrency quota (429 when over it). A denied
  one repeats only the names written in the SQL, and an allowed one leaves out
  view sources the caller cannot read; `admin` still sees everything.
- **Quotas of delegated users** are counted per delegating key.
- **Reload (`SIGHUP`):** a table whose changed row filter does not validate is
  refused until a reload fixes it, while the new users, keys and policy take
  effect. Before, the whole reload was discarded.
- **Browsers:** writes coming from another site return 403. A reverse proxy must
  keep `Host`, or be in `--trusted-proxy` and send `X-Forwarded-Host` and
  `X-Forwarded-Proto`. Skill scripts are served over HTTPS or to a loopback
  address only.
- **HTTP connections** close after 2 minutes idle, or when a read or write stays
  blocked for 30 seconds (`--http-idle-timeout`, `--http-progress-timeout`).
- **Spill files** of queries larger than memory are encrypted. `init_sql` can turn
  that off with `SET temp_file_encryption = false`.

### Checking production before upgrading

Written so that a person or an agent can follow it. Steps 1, 3 and 4 only read
files. Run them where the audit log and the configuration are, and stop at any
result that is not listed as expected.

**1. Search the audit log for what is now refused.** It needs `jq`, and
`--audit-sql` as `redacted` (the default) or `full`: `hash` keeps no SQL text.
Set `LOGS` to the current file and the rotated ones, `.gz` included.

```bash
LOGS="/var/log/curral/audit.jsonl*"

# Functions refused for every role, admin included.
BLOCKED='query|query_table|duckdb_table_sample|read_duckdb'
BLOCKED="$BLOCKED|json_execute_serialized_sql|json_serialize_plan"
BLOCKED="$BLOCKED|mysql_query|mysql_execute|postgres_query|postgres_execute"
BLOCKED="$BLOCKED|sqlite_query|sqlite_scan|sqlite_attach"
BLOCKED="$BLOCKED|quack_query|quack_query_by_name"
BLOCKED="$BLOCKED|ducklake_table_changes|ducklake_table_insertions|ducklake_table_deletions"
BLOCKED="$BLOCKED|table_changes|table_insertions|table_deletions|__internal_uc_plan_table_scan"
# Settings and secrets. current_setting('TimeZone') and ('Calendar') still work,
# but a redacted log shows every argument as ?, so look at each of those.
BLOCKED="$BLOCKED|current_setting|duckdb_settings|duckdb_secrets|which_secret"

events() { zcat -f $LOGS | jq -rR 'fromjson? | select(.event == "query" or .event == "prepare" or .event == "dry_run")
  | [.ts, .user, .actor // "-", .status, (.sql // "" | gsub("\\s+"; " "))] | join("\t")'; }

echo "events read:            $(events | wc -l)"
echo "events without the SQL: $(events | awk -F'\t' '$5 == ""' | wc -l)"
echo "--- blocked functions"
events | grep -iP "\b($BLOCKED)\b\"? ?\(" | tail -50
echo "--- COPY ... TO"
events | grep -iP "\t(EXPLAIN (ANALYZE )?)?COPY\b.* TO\b" | tail -50
```

Expected: many events read, none without the SQL, and nothing under the two
headings. Events without the SQL are statements the log could not redact: this
search says nothing about them. If "events read" is 0, the path is wrong or
auditing is off, and the search proves nothing.

**2. Run the new version's `curral check`** with production's flags or `CURRAL_*`
variables. It opens the databases and runs `init_sql`, and a local `.duckdb` file
opens in one process at a time, so do not point it at files a running server
uses: use a copy of them, or a maintenance window. It serves nothing.

```bash
curral check 2>&1 | tee check.log
grep -E 'level=(WARN|ERROR)' check.log
```

Expected: a last line starting with `ok:`. These warnings need action:

- `local catalog definition uses blocked dynamic SQL`: a stored view or macro
  calls a function from step 1. Create it again with its SQL written directly.
- Warnings about `identities` or row-filter users without an `issuer`.
- A row filter or mask that names a view stops the check: name its tables.

**3. Look for these in the configuration.**

| Where | Look for | Do |
| --- | --- | --- |
| Users file | `identities:` entries without `issuer`, when there are several OIDC providers | add the exact issuer |
| Row-filter file | `users:` rules without `issuer`; `getvariable('curral_user')` without `curral_issuer` | add them |
| OIDC providers | `user_claim: email` and a provider that omits `email_verified` | `require_email_verified: false`, only if trusted |
| Policy | `input.targets` or `input.tables` compared with capitals, or with names holding spaces or accents | use the new spelling |
| Policy | documents in use and no `docs_allow` rule | the built-in rules apply: see above |
| Start command | no `--listen` and remote clients | set it |
| Reverse proxy | `Host` changed, or `X-Forwarded-Proto` missing | keep `Host`, add `--trusted-proxy` |

**4. Look for the function names of step 1 in saved SQL too:** dashboards, dbt
projects, scheduled jobs and scripts. A job that runs once a month may not be in
the logs.

```bash
grep -rniP "\b($BLOCKED)\b\"?\s*\(" path/to/sql path/to/dashboards
```

### Security

- Row filters and masks are applied to sources verified in the syntax tree and
  the final plan. Protected queries take a few milliseconds longer; see
  docs/authorization.md. They do not list the attached lakes on each request.
- The tokenizer refuses SQL it cannot split exactly as DuckDB does, and accepts
  unquoted accented names.
- Every Flight SQL execution is inspected again with its own parameters, and
  session variables are set before the statement is prepared.
- Parallel login attempts count against the lockout before the password is
  checked, and at most 1,024 checks wait at once (`--auth-max-pending`).
- Per-user quotas, audit events and document authorship tell apart people with
  the same name in different providers. Audit events gain `issuer`.
- A delegating key's `allowed_roles` no longer drops a row filter tied to a
  role it removes.
- `isolate: true` on a table of the row-filter file copies the admitted rows,
  already masked, before the caller's SQL runs, so failures cannot reveal hidden
  rows. It costs a scan per query: see docs/authorization.md.
- Flight SQL authenticates before reading a request, validates parameters
  before using them, checks the user again as each statement starts, frees the
  query slot of a stalled reader at the timeout, and answers a failed handler
  with an error without stopping the server.
- A query or listing that ends in an internal failure is recorded in the audit
  log and frees its place in the queue.
- Role grants from JWTs are scoped by issuer. Failed-login tracking and the
  password cache are bounded.
- Document writes are validated outside the store lock, checked by the policy
  before errors that depend on the catalog, and refused with 412 when the
  document changed meanwhile.
- The clients, the MCP bridge and the skill scripts refuse redirects, and saved
  credentials are only sent to the server they were saved for.
- The chat agent bounds charts, answers, queues and conversations, and binds
  histories to the person's permissions.
- Audit metadata is bounded without dropping table names, and pending events
  are written again after the log recovers. Catalog cache fills no longer race
  with writes.
- Users, policy and row filters are replaced together on a reload, and each
  request uses one version of the three. Credentials are checked again once the
  request body has arrived.
- Refused logins share an audit sampler with a `suppressed` count, IPv6 lockouts
  group addresses by /64, and requests without credentials do not count.
- Shutdown waits for running requests before closing the audit log.
- `--mask-salt-file` reads the salt of the `hash` mask from a file.
- A timeout or a client that leaves interrupts planning, not only execution.
- With `--docs-scope schema`, a short name that fitted a dropped table does not
  start to fit another one.
- Releases are built without shared caches, with pinned actions and Python
  packages checked by hash.

## [v0.10.0] - 2026-12-20

An optional built-in chat agent for Slack and Telegram, document writes over
MCP, a role ceiling and lineage for delegation, and concurrency quotas per
actor and per key.

### Added
- **Built-in chat agent (`--agent <file>`, `CURRAL_AGENT`)**, a build-time
  option: compiled in only with `-tags agent` (the `-agent` image). The
  default binary, image and release downloads contain none of its code and
  refuse `--agent` at startup with a message saying how to get it; `curral
  version` reports `agent true` or `agent false`. People ask
  questions in Slack (Socket Mode) or Telegram (long polling) and a Pi agent
  (`pi --mode rpc`, one process per conversation) answers with SQL. Each
  channel user id is mapped to a subject in the agent file, which gets its
  roles from the users file's `identities:`; unmapped people are refused.
  Requests run on a loopback-only listener with a per-conversation token, as
  the person, delegated by the actor `agent`, read-only, under the same
  policy, row filters, masks, limits and audit; `input.identity.direct`
  lets the policy keep sensitive tables to direct chats. The chat tokens'
  variables are removed from curral's environment after startup and never
  reach Pi, the conversation token and credentials (the values of the
  credential variables, and key-like text such as `sk-proj-****abcd`) are
  redacted from logged Pi output and provider errors, which people in the
  chat never see, and Slack link and media unfurls are off on every message
  curral posts, a chart's caption included. Pi runs in `/`, so the
  working directory it puts in the system prompt reveals no server path. Only
  the configured provider's credential variables reach Pi (anything else,
  other providers' keys and `AWS_*` included, must be listed in `env`), with
  a warning at startup, on reload and in `curral check` when none is found;
  a passed proxy gets the loopback addresses added to `NO_PROXY`. The
  person's words reach the model after a fixed `The person wrote:` line, so
  they never run as Pi commands; Pi's output lines (8 MiB), answers
  (64 KiB) and stdin writes (10 s) are bounded. A conversation's history is
  tied to its subject, so remapping a person starts afresh. Audit events
  carry the audit-only `caller.chat_user_id`, never shown to the policy.
  `session_retention` deletes conversations idle past it from
  `session_dir`. The file reloads on `SIGHUP` (tokens, `pi_bin` and
  `session_dir` need a restart); `curral check --agent` validates it and
  finds Pi. See [docs/agent.md](docs/agent.md).
- **Approved documentation from the chat**: with `docs_write: true`, the
  agent's semantic document writes become proposals (`202`,
  `doc_propose_*` audit events) shown with Approve and Reject buttons; an
  approval applies the change as the person who approved it, under
  `--policy-docs-query`. A proposal shows the change in full: the whole
  document for a create, a line diff over every written field for an
  update, with invisible characters shown as escapes such as `\u{202E}`;
  one too large to review in the chat is refused (`413`), as is a sixth
  waiting in a conversation (`429`). Any mapped person may approve; only
  the proposer, or someone the docs decision would allow to make the change
  (checked without writing, audited as `doc_check_*`), may reject, and each
  rejection is audited as `doc_reject_*`. The write's audit event names the
  proposal, who proposed it and the approver's chat user id.
- **Charts in the chat**: an optional Pi extension (`agent/extension`,
  `chart_extension`) draws a declarative Observable Plot specification from
  a query run as the person, and curral posts the PNG to the conversation
  (`agent_chart` audit event).
- **MCP tools `curral_save_doc` and `curral_delete_doc`**: create, replace or
  delete semantic documents (with an optional `if_match`), under the docs
  decision, over `POST /mcp` and `curral mcp`.
- **`-agent` Docker image** (`vX.Y.Z-agent`, `latest-agent`;
  `docker build --target agent`): curral built with `-tags agent` plus
  Node 24, Pi 1.10.0 and the chart extension. Pi is pinned in
  `agent/pi/package.json` with its whole dependency tree locked in
  `agent/pi/package-lock.json`, installed at `/opt/curral/agent/pi` with
  `pi` on `PATH` (`/usr/local/bin/pi`); Dependabot opens weekly pull
  requests for Pi and the chart extension. The default image is unchanged
  and does not contain the agent.
- **Delegation role ceiling and lineage (`allowed_roles`, `agent`, `run_id`, `parent_run_id`)**:
  delegating API keys may set `allowed_roles` to cap effective identities to
  `subject_roles ∩ allowed_roles` (exposed on `input.actor.allowed_roles` and
  `GET /v1/capabilities`). Execution and caller contexts accept optional
  `agent`, `run_id` and `parent_run_id` strings, surfaced as top-level audit
  event fields and query log attributes.
- **Per-actor and per-key concurrency quotas**: `--max-concurrency-per-actor`
  and `max_concurrency` on API keys enforce pre-queue concurrency limits (for
  delegating keys, across all delegated subjects) so one agent cannot bypass
  per-user limits by fanning out across identities.
- **Delegation headers in `curral mcp`**: `--execution-context` /
  `--caller-context` (and `CURRAL_EXECUTION_CONTEXT` / `CURRAL_CALLER_CONTEXT`)
  forward delegation or caller-context headers (raw JSON or base64url) on tool
  calls while keeping `/v1/capabilities` un-delegated.
- **`docs_allow` cases in `curral check --policy-tests`**: declarative policy
  test suites now support `docs:` cases (`create`, `update`, `delete`,
  optional `docs_write`) evaluated against `--policy-docs-query`.

### Security & Changed
- **Bounded response buffering on `POST /mcp`**: in-process MCP tool calls now
  cap buffered API responses at 32 MiB (configurable via `mcp.Options.MaxRespBytes`),
  matching the stdio bridge instead of buffering unboundedly.
- **Dependencies**: DuckDB Go driver 2.20001.0, OPA 1.23.3, gRPC 1.86.0,
  jwx 3.5.1, `golang.org/x/crypto` 0.62.0 and `golang.org/x/term` 0.49.0.

## [v0.9.0] - 2026-11-26

Multi-tenant isolation hardening, native MCP support, multi-issuer OIDC,
transparent protection on local views, Parquet output, and Flight SQL
cancellation.

### Added
- **Native MCP server**: Streamable HTTP endpoint (`--mcp` -> `POST /mcp`,
  protected by authentication and advertised at `GET /`) and stdio client
  bridge (`curral mcp`) exposing `curral_capabilities`, `curral_schema`,
  `curral_dry_run`, `curral_query`, `curral_search_docs` and `curral_get_doc`
  through the same policy, RLS, masking, limits and audit pipeline.
- **Multiple OIDC providers (`--oidc-providers`)**: YAML configuration for
  federating multiple JWT issuers simultaneously with per-provider
  `role_prefix`, strict `iss`-based routing and isolated JWKS verification.
- **Column masking presets (`hash`, `email`, `first:N`)** and `--mask-salt`
  (`CURRAL_MASK_SALT`, unset from the process environment after boot):
  deterministic salted SHA-256 hashing for `JOIN`/`COUNT(DISTINCT)` without
  exposing the salt in session variables, plus `NULL`-preserving email and
  prefix masks.
- **Declarative policy test runner (`curral check --policy-tests <file.yaml>`)**:
  validates multi-tenant access matrices (`allow`, `row_filters`, `masks`,
  `limits`, `docs_allow`) against the real OPA bundle and catalog in CI.
- **Semantic document SQL validation (`--docs-validate-sql off|warn|strict`)**:
  prepares `context.sqls[].sql` via DuckDB dry-run on document writes (after
  `docs_allow` authorization) and in `curral check`.
- **Transparent protection on local DuckDB views**: queries against local
  views over RLS/masked tables now rewrite recursively (with depth/cycle
  limits, column alias preservation and plan scan verification) instead of
  being refused as indirect reads.
- **Parquet output (`format=parquet` / `application/vnd.apache.parquet`)** on
  `POST /v1/query` (requires `-tags duckdb_arrow`), respecting `max_rows`.
- **Flight SQL `CancelFlightInfo` & prepared-statement inspection cache**:
  in-flight query cancellation isolated strictly per owner, plus a bounded
  short-lived inspection cache invalidated on DDL (while always re-evaluating
  policy, RLS, masks and limits on execution).
- **HTTP `gzip` compression** for JSON/CSV/NDJSON responses, Prometheus
  metrics for schema cache, docs search, Jev and Iceberg passthrough, and
  `--row-filters-missing strict|warn`.
- **Cross-platform clients & releases**: `clients/python/curral.py` updates,
  Windows/macOS signal handling in `cmd/curral`, and `darwin/arm64` +
  `windows/amd64` release artifacts alongside `linux/amd64` and `linux/arm64`.

### Security & Changed
- **Multi-tenant catalog isolation**: inaccessible databases are now hidden
  from `GET /v1/databases`, `GET /v1/schema`, Flight `DoGetCatalogs` and
  `SetSessionOptions`; BM25 IDF is scoped to accessible documents under
  `--docs-scope schema`; per-user concurrency is enforced before queueing.
- **Inspection & rewrite hardening**: blocked `postgres_query` /
  `postgres_execute` as dynamic SQL; scoped `usesSessionVariables` to local
  catalogs; fixed default-schema qualification in `qualify` and multi-role
  limit aggregation in `examples/policy.rego`.
- **Memory hygiene**: periodic sweepers for auth cache and Iceberg catalog
  cache (with a 128 MiB body cap).

## [v0.8.0] - 2026-10-27

Agent discovery and onboarding ([#32](https://github.com/lucasapassos/curral/pull/32)),
and semantic documents scoped to query permissions with delegated writes
([#31](https://github.com/lucasapassos/curral/pull/31)).

### Added
- `GET /v1/schema` reports `docs` on each table: how many semantic
  documents are about it, by the rule of the document filters, so a
  listing filtered by the table's name shows exactly them; omitted when
  none. Under `--docs-scope schema` only documents the caller may read
  count. A client can skip listing documents for tables without any.
- Documents served by `GET /v1/docs`, `GET /v1/docs/{id}` and `POST
  /v1/docs/search` can carry `accessible_tables` and `inaccessible_tables`:
  which of their `tables` the caller may query, by the caller's
  `/v1/schema` listing. Always under `--docs-scope schema`; under `all`
  when asked with `?access=true` (`"access": true` in a search).
- `GET /v1/docs` and `POST /v1/docs/search` take `tables` and `schemas`
  (lists of up to 100 names, any of which matches) besides `table` and
  `schema`; the filters apply before ranking, so documents outside them
  take no place in the shortlist or the limit.
- `--docs-validate-names off|warn|strict` (default `off`): document writes
  resolve `context.tables` and `context.schemas` to qualified catalog
  names, so scopes and clients match them exactly. `strict` refuses (400)
  a name that fits no object or several; `warn` keeps such names and logs
  them. The policy sees the resolved names. Resolution reads the whole
  catalog, so a writer learns whether a name exists.
- `GET /v1/docs` returns the collection's `ETag` (the documents shown, their
  versions and the caller's access to their tables) and answers 304 to a
  matching `If-None-Match`.
- `GET /v1/capabilities` reports `docs.ranker`: `jev` with `--jev-key`,
  `bm25` otherwise.
- Each `POST /v1/docs/search` result carries `matched`: the question's
  terms found in the document and the fields holding them.
- The server hands out its own agent skill, so an agent needs nothing but
  the URL: `GET /` describes the server (version, endpoints, authentication,
  the install command) and `GET /skill/...` serves `skills/curral`'s
  `SKILL.md` and `references/api.md` from the binary, unauthenticated.
  Scripts are code, so by default (`--serve-skill docs`) they come from the
  repository pinned to the server's version; `--serve-skill all` serves them
  too (over TLS or to loopback only), for networks without GitHub access,
  and `--serve-skill off` removes both routes.
- `skills/curral/scripts/install.sh` downloads the skill into a directory
  from the repository (`CURRAL_SKILL_REF`) or from a server
  (`CURRAL_SKILL_SOURCE`).
- `docs/agents.md`: installing the skill in Claude Code, Codex, Hermes,
  OpenClaw and omp, credentials, and what to configure on a server for
  agents to do well.
- `scripts/curral.sh` and `curral.ps1` read `CURRAL_CA` (a PEM file with a
  private CA) from the environment or the credentials file, gain a
  `capabilities` command (`GET /v1/capabilities`), and explain a 404 from
  `/v1/docs` as the feature being off.
- The example `poet` role reads `sales` and `logs`, so the account that
  writes semantic documents can see the tables it documents.

### Changed
- Document filters match names both ways: `?table=sales.main.orders` finds
  a document about `orders` as `?table=orders` already found one about
  `sales.main.orders`.
- `--docs-scope schema`: a semantic document that names tables or schemas
  is served only to callers who may query at least one of them, as listed
  by `/v1/schema` and audited as `docs_scope`. Reads and writes alike
  answer 404 for an out-of-scope id, a short name shared across databases
  counts only when every table it fits is readable, and documents naming
  no table or schema reach everyone. The default `all` keeps serving every
  document to every authenticated user.
- `GET /v1/capabilities` reports `docs` (`enabled`, `scope`,
  `delegated_writes`), so a client knows whether `/v1/docs` is served
  without probing it.
- Delegated document writes: a delegating key with `docs_write: true`
  creates, updates and deletes semantic documents on behalf of the identity
  it names. The docs decision then sees `input.identity` and `input.actor`
  and the document's author is the identity. Without the flag, delegated
  requests keep refusing writes; the flag on a key without `delegation` is
  refused when the users file loads.
- `DESCRIBE` and `SHOW` of a table with row filters or masks return its
  columns, as `GET /v1/schema` already does for the same caller, instead of
  being refused as indirect reads; `SUMMARIZE` keeps reading the protected
  rows and `EXPLAIN` stays refused.
- A dry run of a statement whose row filters or masks cannot be applied
  (a protected table behind a view, `EXPLAIN`, a write that reads it) now
  answers `decision: deny, decided_by: protection` with the reason, as the
  run would, instead of `allow`.
- Several statements in one request get `one statement per request` as
  the error instead of the driver's message.
- The skill documents the writing journey (`dry_run` first, one statement
  per request, no transactions), table and column comments, `EXPLAIN` on
  protected tables, working with several servers (`CURRAL_CONFIG`), and
  asks the agent to offer recording what it learned as a semantic document.

## [v0.7.0] - 2026-10-25

### Added
- Execution delegation: API keys with `delegation: true` query on behalf of
  the identity they name in `X-Curral-Execution-Context`, over HTTP and
  Flight SQL. The policy sees it as `input.identity` and the key as
  `input.actor` (with the key's `attributes`); its own roles are never
  used, requests are read-only and responses confirm the identity in
  `X-Curral-Effective-Subject`. See `docs/delegation.md`.
- `GET /v1/capabilities` describes the credential and the delegation
  contract.
- Policy row predicates (`--policy-row-filters-query`, default
  `data.curral.row_filters`), ANDed with the `--row-filters` file, and the
  `curral_identity` session variable for filters and masks.

### Changed
- DuckDB 2.0.0 (was 1.5.6). Database files DuckDB 2.0 creates (a catalog
  path that does not exist yet, files seeded with DuckDB 2.0) use storage
  format v2.0.0+, which older curral releases (DuckDB 1.x) cannot open, so
  there is no going back to an older release with them; back them up
  first. Existing 1.x files keep their storage version when written.
- `SHOW <table>` goes through the policy as a read of that table under
  DuckDB 2.0's parser too. `SHOW` of a name that DuckDB would read as a
  setting, or that it parses again (dots or quotes inside one quoted
  identifier), is unresolved; qualify the table or use `DESCRIBE`. So are
  `SHOW`/`DESCRIBE` inside a `WITH` clause, and a bare `SHOW` next to a
  direct `pragma_show(...)` call.
- Row filters (file and policy) and `{"sql": ...}` masks must each be a
  single SQL expression; a filter that could escape its parentheses, or
  holds `;`, comments or dollar quotes, is refused.
- Shared keys may send an audit-only `X-Curral-Caller-Context`; audit events
  gain `actor`, `identity` and `caller`, and refused identities are recorded
  as `delegation_denied`.
- The agent skill keeps curral credentials out of the conversation:
  `scripts/curral.sh login`, run by the user in a terminal, asks for the
  URL and the password (not echoed) and saves them to
  `~/.config/curral/credentials` (mode 600, or `$CURRAL_CONFIG`), which the
  script reads when the environment has no credentials. `curral.sh status`
  checks the connection without showing the secret and exits 5 when none
  is configured; the skill starts with it and asks the user to run `login`
  instead of asking for the password in the chat.
- `skills/curral/scripts/curral.ps1`: the skill's client for PowerShell on
  Windows (5.1 or later, with the `curl.exe` that ships with Windows), with
  the same commands, output and exit codes as `curral.sh`. Its `login`
  stores the secret in `%APPDATA%\curral\credentials` encrypted with DPAPI.

### Fixed
- Nested `SHOW`/`DESCRIBE` results cannot hide metadata reads of unauthorized
  tables through views or macros when matching the statement to its plan.
- `scripts/curral.sh` broke Basic auth when the user or password contained
  `"`.

## [v0.6.0] - 2026-10-12

### Added
- Arrow Flight SQL on a second port with `--flight-listen` (off by default),
  so DBeaver, DataGrip (Arrow Flight SQL JDBC driver) and ADBC clients
  connect to curral. Calls go through the same authentication, lockouts,
  policy, row filters, masks, limits, audit log and metrics as the HTTP API,
  over the same TLS certificate. A password login gets a 12-hour session
  token; database trees list only what the user may query; preparing a
  statement authorizes it (`prepare` audit event) and returns its parameter
  and result types; the `database` header or JDBC's `setCatalog` picks the
  database for unqualified names.

## [v0.5.0] - 2026-10-10

### Added
- Semantic documents: with `--docs-dir`, `/v1/docs` stores JSON notes on
  schemas, tables and example SQL (one file each) for AI agents to read.
  Any authenticated user reads them; writes (`POST`, `PUT`, `PATCH` merge
  patch, `DELETE`, with `If-Match`) follow the policy decision
  `--policy-docs-query` (default `data.curral.docs_allow`) and are audited.
  The example policy grants them to the new `poet` role.
- `POST /v1/docs/search` returns the semantic documents that best fit a
  question: `table`/`schema` filters, then BM25 over the documents (title
  weighted most; accents, identifiers and plurals folded). With `--jev-key`,
  TypeSafe's Jev model judges the best `--search-shortlist` candidates and
  only those at or above `--jev-threshold` (0.7) are returned, ranked by
  it; when none is, those at or above `--jev-floor` (0.2) come back as weak
  matches.
- The Python client reads, searches and writes semantic documents
  (`docs()`, `doc()`, `search_docs()`, `create_doc()`, `update_doc()`,
  `patch_doc()`, `delete_doc()`), and the agent skill searches them before
  writing SQL; `scripts/curral.sh` gains `docs`, `doc`, `search` and
  `doc-create`/`doc-update`/`doc-patch`/`doc-delete`.

### Fixed
- `scripts/curral.sh schema` split filter values on spaces, so a value such
  as `table=x -x http://host` became curl options (e.g. sending the
  credentials through a proxy). Filters are now always passed as single
  URL-encoded values.

## [v0.4.1] - 2026-10-09

### Changed
- The Go module path is now `github.com/lucasapassos/curral`, so
  `go install -tags duckdb_arrow github.com/lucasapassos/curral/cmd/curral@latest`
  works.
- Dependencies: arrow-go 18.8.0 and golang.org/x/sync 0.24.0.
- The deployment guide and the agent skill under `skills/curral` are now in
  English.
- The Docker Hub page carries an overview of the image, kept in sync from
  `.github/DOCKERHUB.md`.

## [v0.4.0] - 2026-10-09

### Changed
- Licensed under Apache 2.0; release tarballs include the `LICENSE`.
- Documentation rewritten in English: a shorter README and reference pages
  under `docs/`.
- `examples/catalog.yaml` no longer attaches `logs` as `READ_ONLY`, which
  failed on a fresh data directory; the example policy grants no writes
  there anyway.
- `docker-compose.yml` reads the R2 credentials only as `R2_CATALOG_URI`,
  `R2_WAREHOUSE` and `R2_TOKEN`; the older alias names are gone.

## [v0.3.3] - 2026-10-09

### Security
- Fixed: on a bind failure the policy saw the names in the statement, so a
  view over a denied table passed as readable and its errors (unknown
  column, types) mapped that table. Each name is now resolved as
  `SELECT * FROM name` would be, views to their base tables.

## [v0.3.2] - 2026-10-09

### Security
- Fixed: errors raised while binding, before the policy ran, mapped tables
  the caller cannot read: an unknown column gave 400 "column not found"
  where an existing one gave 403, and type errors named column types. Read
  file functions leaked whether a path existed the same way. When binding
  fails, the policy is now asked about the tables and table functions named
  in the parse tree; if it denies, the caller gets exactly the response of a
  valid denied statement (also in dry runs). Syntax errors, and errors on
  objects the caller may read, are reported as before.

## [v0.3.1] - 2026-10-09

### Security
- Fixed: a write reading DESCRIBE output (`INSERT ... SELECT ... FROM
  (DESCRIBE t)`, `CREATE TABLE/VIEW ... AS ... (DESCRIBE t)`) still copied
  the columns of a denied table, since only SELECT was checked. Writes that
  contain DESCRIBE, SHOW or SUMMARIZE (or DESC starting a query) are now
  unresolved, so the policy fails closed; `ORDER BY ... DESC` is unaffected.
- Fixed: catalog listings were only refused when the plan named them, so
  statements without a plan (`COPY (SELECT ... duckdb_tables()) ...`,
  `SET VARIABLE x = (... duckdb_views())`) could still run them and crash
  the server. Any mention of a listing function, pragma or catalog schema
  in such a statement is refused, and so are `query()`, `query_table()`
  and `json_execute_serialized_sql()`, whose SQL is a string.
- Fixed: a view or table macro wrapping DESCRIBE revealed the columns of the
  table it describes. A plan with more bind-time results (CHUNK_GET) than
  the statement's own DESCRIBEs is now unresolved.
- Fixed: error suggestions were only removed from SQL errors and when they
  started a line; they are now removed from every error message.

## [v0.3.0] - 2026-10-09

### Security
- Fixed: `DESCRIBE`/`SHOW` (also as a subquery, or `DESCRIBE SELECT ...`)
  revealed the columns and types of tables the policy denies: DuckDB answers
  them while binding, so the plan read no table. The inner query of each
  DESCRIBE is now inspected like a real read; `SHOW TABLES`-style catalog
  listings are unresolved (fail closed). `SUMMARIZE` was already covered.
- Fixed: DuckDB error suggestions ("Did you mean ...?", "Candidate
  bindings: ...") named tables and columns the caller cannot read, before
  the policy ran. They are removed from responses (logs and audit keep the
  full message), which point to `GET /v1/schema` instead.
- Fixed: `/v1/schema` listed tables and views in a single `UNION ALL` of
  `duckdb_tables()` and `duckdb_views()`, which crashed the process (SIGSEGV
  in DuckDB) when run concurrently with queries on an Iceberg catalog. The
  same statement sent to `/v1/query` crashed v0.2.2 as well (DuckDB issue),
  so catalog listings are now refused for every role, before the policy:
  `duckdb_tables()`, `duckdb_views()`, `duckdb_columns()` and the other
  catalog-wide functions, `information_schema`/`pg_catalog` views,
  `SHOW TABLES`, `PRAGMA show_tables` and `CALL duckdb_*()`. Use
  `GET /v1/schema` instead.

### Added
- `max_rows` in `/v1/query` requests: lowers the row limit for that request
  (never raises the server's or the role's). Also `curral query -max-rows`
  and `max_rows=` in the Python client; a cut at the limit the caller asked
  for is a sample there, not an error. The dry run reports the effective
  limit.
- `GET /v1/schema`: tables and views with their columns (type, nullability,
  comments), filtered per caller through the same inspection, policy and
  protections as `SELECT * FROM object`; masked columns and row-filtered
  tables are flagged. Narrow with `?database=`, `?schema=`, `?table=`.
  Audited as `schema` events.
- Schema snapshot cache (`--schema-cache-ttl`, default 10m), loaded at boot,
  refreshed in the background when stale and at once after DDL through
  curral. Against R2 (4 tables): ~4 s cold, ~0.5 ms cached; per-caller
  filtering runs in memory, so policy changes apply immediately.

## [v0.2.2] - 2026-10-08

### Performance
- Row filters/masks: rewrites are cached (LRU, 4096 entries) by statement,
  database and protections; the indirect-read check still runs on every
  request against that request's plan, so a view redefined later is caught
  (tested). Session variables are only set when a filter or mask calls
  getvariable() or a user macro (detected on DuckDB's parse tree).
- Fixed overhead per protected query: ~1.6 ms -> ~0.2 ms (engine benchmark).
  Local point lookups at 8 clients lose ~20% throughput vs unprotected
  (was ~58%); on R2 the p50 overhead is ~1.5-2.5 ms (was ~3.5 ms).

## [v0.2.1] - 2026-10-08

### Security
- Fixed: a local view over a lake (Iceberg) table bypassed row filters, masks
  and table-level policy, because DuckDB's plan does not name the Iceberg table
  behind the view. Inspection now counts lake scans against direct references;
  extra scans (`hidden_remote_scans`) make the statement unresolved, and users
  with any filter or mask on a lake table are refused such statements even
  under a policy that accepts unresolved ones. Found by validating against
  the real R2 catalog; covered by R2 integration tests.

## [v0.2.0] - 2026-10-08

### Data protection
- Row-level security from a file (`--row-filters`): per table, rules by role
  or user (exact or `*@domain`) with a SQL predicate; matching rules are OR-ed;
  users matching no rule are not filtered. `getvariable('curral_user')` and
  `getvariable('curral_roles')` allow ACL tables. Validated against the real
  tables at boot, `check` and reload (SIGHUP).
- Column masking decided by the policy (`--policy-masks-query`): presets
  `null`, `redact`, `last:N`, or custom SQL.
- Applied by rewriting DuckDB's own parse tree: each protected table becomes a
  filtered, masked subquery, so user predicates never see real values.
  Fail-closed: non-SELECT statements on protected tables, indirect reads
  (views/macros), unstable round trips, TABLESAMPLE/AT and PIVOT are refused.
- Dry runs and audit events show `row_filters` and `masked_columns`;
  `curral_queries_rewritten_total` counts rewritten queries.
- Differential test and weekly fuzz against a pre-filtered, pre-masked copy.

## [v0.1.0] - 2026-10-07

First release. A single Go binary that embeds DuckDB and serves SQL over REST
with authentication, Rego-based authorization and auditing.

### Engine
- Databases mounted from a catalog file via `ATTACH`: DuckDB files and any
  ATTACH-capable source (Iceberg REST catalogs such as Cloudflare R2, Postgres,
  S3...). Credentials come from `${ENV}` references and are removed from the
  environment after boot.
- Hardened instance: external access off (allowlisted prefixes), locked
  configuration, no extension loading; ATTACH, DETACH, LOAD, INSTALL and UPDATE
  EXTENSIONS are always denied.
- A fresh connection and a single transaction per request; concurrency limit
  with a queue; per-request and per-role timeouts.
- Catalog metadata cache for Iceberg REST (`cache_ttl`): ~8 ms instead of
  250–900 ms per query on R2.

### Security
- Authentication: local users (bcrypt), API keys (`curral gen-api-key`) and
  OIDC JWTs (Keycloak, Auth0, Entra, Google...), with `identities` mapping users
  or e-mail domains to roles.
- Authorization by an embedded OPA policy over the inspected statement:
  tables read (from DuckDB's plan, or its parser for Iceberg), write targets,
  table functions, statement type. Inspection fails closed on anything it
  cannot read exactly like DuckDB, and is checked by differential fuzzing.
- Per-request limits from the policy: timeout, max rows, max concurrency per
  user or group.
- TLS (with reload), brute-force lockouts per IP and user, trusted proxies.

### Operations
- Audit log (JSONL) with fail-closed execution, redacted SQL, policy hash and
  per-stage timings; Prometheus metrics; reload of users, policy and
  certificate on SIGHUP; dry runs.
- Output as CSV, JSON, NDJSON or Arrow IPC (~7x faster than CSV for large
  results).
- `curral query` command-line client and a Python client (`clients/python`).
- Docker image `lucasapassos/curral` (distroless, extensions included, works
  offline; linux/amd64 and linux/arm64), compose file with an optional Caddy
  TLS front.
