# Security model

The protections that hold regardless of the policy, the audit trail, how the inspection is verified, and the known limitations.

To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## Guarantees independent of the policy

- **`lock_configuration`**: after startup the configuration is locked and clients cannot change settings.
- **External access**: `enable_external_access=false` by default, which restricts file and network readers. `COPY ... TO` is refused even with external access enabled. `COPY ... FROM` still goes through write authorization.
- **Extensions**: autoinstall/autoload and community extensions are turned off.
- **Always-denied statements**: `ATTACH`, `DETACH`, `LOAD`, `INSTALL` and `UPDATE EXTENSIONS`, whatever the policy says.
- **Blocked catalog functions.** Catalog-wide listings such as `duckdb_tables()` and `duckdb_views()` are blocked for all roles. Use [the schema endpoint](api.md#get-v1schema).
- **Blocked dynamic SQL.** Direct calls to SQL runners and certain relation readers are blocked for every role, including admin. See [Direct dynamic SQL](#direct-dynamic-sql).
- **Settings controls** allow `current_setting` with a literal `TimeZone` or `Calendar`. Settings listings and secret inspection functions are refused. A `version()` query remains available. Restricted calls in stored local views and macros are checked at startup.
- **Fail-closed inspection**:
  - Statements with lexical constructs the tokenizer does not model exactly like DuckDB (`$$...$$`, nested comments, `E'...'`) get `resolved=false`.
  - The verb found by the tokenizer must match the type DuckDB prepared.
  - Types without explicit handling (CALL, VACUUM, COPY DATABASE...) also get `resolved=false`.
- **Row filters and masks**: protection keys name physical tables. For callers
  with protections, curral verifies relation sources and refuses dynamic SQL
  table functions, opaque macros and other sources it cannot verify. Supported
  local views are checked through their definitions. Use `isolate: true` on
  local row-filtered tables to finish filtering before running caller
  expressions. Without isolation, an optimizer can reorder expressions and
  query failure may disclose information about excluded rows. Isolation
  leaves timing, resource failures and visible row counts observable. See
  [Data protection](authorization.md#data-protection-row-filters-rls-and-column-masking).
- **Startup secrets**. Curral unsets catalog, mask salt and chat token
  variables after startup to keep them out of subsequent environment lookups
  and child process environments. Linux `/proc/<pid>/environ` can still show
  the initial values. Give curral a protected catalog or agent YAML with
  literal secret values, or use `--mask-salt-file` for the mask salt. Keep
  these files outside permitted SQL paths and inaccessible to untrusted
  agent processes. File-based configuration keeps secrets out of procfs
  environment data. See [Linux proc_pid_environ(5)](https://www.man7.org/linux/man-pages/man5/proc_pid_environ.5.html).
- **Multi-statement**: rejected before anything executes.
- **New connection per request**: TEMP tables, variables and `USE` do not leak between users.
- **One transaction per request**: inspection, authorization and execution see the same snapshot. Remote catalog metadata is fetched once per request; failures roll back.
- **No metadata in errors**: binder hints that could name objects the caller cannot read are stripped from responses (see [API](api.md#post-v1query)).

### Direct dynamic SQL

The request SQL is checked before DuckDB binds it. This includes direct calls with
literal arguments, quoted or qualified names, `CALL`, `PRAGMA`, and catalog dot
calls. An `EXECUTE` statement refers to a prepared statement on the current
connection. Curral uses a fresh connection for each request and checks the SQL in
any `PREPARE` body submitted to the gateway.

Write the SQL directly, use `UNION ALL BY NAME` to combine named tables, and
reference attached tables by name. For SQL that must run on a remote database,
create a view in the remote database and reference it through its attachment.

Views and macros already stored in local DuckDB catalogs are covered too. At
startup and in `curral check`, curral finds those whose definition calls one of
these functions, directly or through another view or macro, and logs a warning
naming each one without its definition. Every statement that names one is then
refused with 403 for every role. The comparison ignores the catalog and schema,
so a table, column or alias with the same name is refused as well. Only `DROP`
is allowed: drop the object and create it again with its SQL written directly. A
dropped view is cleared at once, a macro at the next restart, and so are views
that depended on a dropped one.

Views and macros created by `init_sql` are checked from its text, and startup
stops if an entry cannot be checked. A catalog that `init_sql` attaches is not
checked: list it under `databases` instead.

This inventory is for DuckDB 2.0.1, bundled by the `v2.20001.0` Go driver.
Function registrations were checked with `duckdb_functions()` in the embedded
engine and official extensions for that release. [DuckDB Go version mapping](https://duckdb.org/docs/2.0/clients/go/overview)

| Blocked functions | Evidence |
| --- | --- |
| `query`, `query_table` | Execute supplied SQL or read relations named by string arguments. [DuckDB guide](https://duckdb.org/docs/2.0/guides/sql_features/query_and_query_table_functions) |
| `json_execute_serialized_sql`, `json_serialize_plan` | Execute a serialized statement or bind supplied SQL and return the logical plan. The former is registered as both a table function and a pragma. [JSON SQL functions](https://duckdb.org/docs/current/data/json/sql_to_and_from_json) |
| `duckdb_table_sample`, `read_duckdb` | Return sampled rows of a named table or read a named table from another DuckDB file. [Table sample](https://duckdb.org/docs/2.0/sql/meta/duckdb_table_functions#duckdb_table_sample), [DuckDB file reader](https://duckdb.org/docs/2.0/guides/file_formats/read_duckdb) |
| `mysql_query`, `mysql_execute` | Pass SQL to the attached MySQL database. [MySQL extension](https://duckdb.org/docs/2.0/core_extensions/mysql) |
| `postgres_query`, `postgres_execute` | Pass SQL to the attached PostgreSQL database. The official 2.0.1 extension did not register the historical `postgres_scan` or `postgres_scan_pushdown` functions. [PostgreSQL extension](https://duckdb.org/docs/2.0/core_extensions/postgres/overview), [historical scanner documentation](https://duckdb.org/2022/09/30/postgres-scanner) |
| `sqlite_query`, `sqlite_scan`, `sqlite_attach` | The 2.0.1 SQLite extension registers these with `database, sql`, `path, table_name`, and `file_name, overwrite` arguments respectively. They send SQL, scan a named table, or expose relations from a SQLite file. [SQLite extension](https://duckdb.org/docs/2.0/core_extensions/sqlite), [version-pinned extension artifact](https://extensions.duckdb.org/v2.0.1/linux_amd64/sqlite_scanner.duckdb_extension.gz) |
| `quack_query`, `quack_query_by_name` | Send SQL to a Quack URI or an attached catalog. `catalog.query(...)` uses the second function. [Quack function reference](https://duckdb.org/docs/2.0/quack/reference#client-queries) |
| `ducklake_table_changes`, `ducklake_table_insertions`, `ducklake_table_deletions`, and their qualified `table_changes`, `table_insertions`, `table_deletions` forms | Read changed rows from relations selected by name. [DuckLake change feed](https://ducklake.select/docs/stable/duckdb/advanced_features/data_change_feed) |
| `__internal_uc_plan_table_scan` | The Unity Catalog extension registers a scan planner with endpoint, catalog, schema, table, token, and filter arguments. [Unity Catalog scan planning](https://duckdb.org/docs/current/core_extensions/unity_catalog#server-side-scan-planning), [version-pinned extension artifact](https://extensions.duckdb.org/v2.0.1/linux_amd64/unity_catalog.duckdb_extension.gz) |

`nextval` is accepted only with the sequence name as a quoted string, such as
`nextval('sales.main.ids')`. A name built by an expression or passed as a
parameter returns HTTP 403, because the policy could not be told which
sequence the statement advances.

## Public HTTP listener

The listener closes idle keep-alive connections. Body reads, writes and
flushes get rolling I/O deadlines, so a progressing download can outlast
the I/O timeout. Query execution limits still apply. State-changing browser
requests from another origin receive 403, including on the MCP endpoint.
Clients that send neither `Origin` nor cross-site fetch metadata may use
the API normally. Trusted reverse proxies should replace
`X-Forwarded-Proto` and `X-Forwarded-Host` with the public scheme and host.

## The agent skill

`GET /` and `GET /skill/...` need no authentication. They serve the agent
skill's **documentation** (`SKILL.md`, `references/api.md`), which is public
and the same as in the repository. The skill's **scripts** are code the
agent executes and that reads its credentials file, so by default
(`--serve-skill docs`) the server does not serve them: it names the
repository URL pinned to its own version, and the agent fetches them from
there. `--serve-skill all` serves them too, for networks without access to
GitHub, over TLS or to a direct loopback client using a loopback hostname.
For forwarded requests, keep HTTPS at the proxy and have it replace
`X-Forwarded-Proto` with `https`. Configure `--trusted-proxy` for non-loopback
proxy peers. Serving scripts makes whoever controls the server,
or the connection to it, able to run code on every agent's machine. Note
that the server already influences agents through what it serves (table
comments, semantic documents, error messages), as any data source does;
`--serve-skill off` removes the two routes if even the documentation is
unwanted.

## The built-in chat agent

With `--agent`, curral runs a language-model agent for people writing in
Slack or Telegram (see [Built-in chat agent](agent.md)). It is a new way to
reach the data, and it is only as safe as the following holds.

The agent is compiled in only with the `agent` build tag (the `-agent`
image). The default binary, image and release downloads contain none of its
code: they refuse `--agent` at startup, have no loopback agent listener, and
treat an agent token (`Bearer curral-agent....`) as any other invalid
credential.

What protects the data:

- **Each person's own access.** Every request of a conversation runs as the
  person's subject, with the roles `identities:` gives it, the actor `agent`,
  and the same policy, row filters, masks, limits and audit as their own
  queries. People not mapped in the agent file, or whose subject has no
  role, are refused before any process starts.
- **Read-only.** Agent requests are delegated, so only `SELECT` runs,
  whatever the policy allows the roles; a second execution context cannot be
  stacked on them.
- **Tokens that work on loopback only.** A conversation's token is random,
  held in memory as a hash, accepted only by the `127.0.0.1` listener (which
  accepts nothing else) and revoked when the conversation's process stops.
- **No shell, no files.** Pi runs with its built-in tools, extensions,
  skills, prompt templates and context files off; its only tools are curral's
  MCP tools and the chart tool. Its environment holds the configured
  provider's credential variables (no other provider's, and no `AWS_*`
  unless the provider is `amazon-bedrock`), a few process settings, what
  `env` lists and the conversation's token, not curral's other secrets.
  When a proxy variable is passed, loopback addresses are added to
  `NO_PROXY`, so the token and query results never go through the proxy.
- **The person's words are never commands.** Each message reaches the model
  after a fixed line (`The person wrote:`), so text starting with `/`
  cannot run a Pi command such as one that turns the curral tools off.
- **Bounded output.** A Pi output line over 8 MiB stops the process, an
  answer is cut at 64 KiB, and a Pi that stops reading its input for 10
  seconds is treated as crashed: a runaway process or model cannot exhaust
  curral's memory or hold a conversation forever.
- **Chat token inheritance**. Pi's `env` refuses the variables that supply
  Slack and Telegram tokens and filters any passed variable holding one.
  Curral unsets those variables after startup, subject to the Linux procfs
  limitation above. A `SIGHUP` reload keeps the tokens it already holds.
  What a Pi process
  writes that reaches the log (stderr, notices, errors) has its
  conversation token replaced by `[agent token]`, and message text is
  never logged.
- **Provider errors are redacted and stay in the log.** Model providers
  quote credentials in their errors (OpenAI answers a wrong key with
  `Incorrect API key provided: sk-proj-****abcd`). Before such text is
  logged, the values of the credential variables Pi was given (whole, or any
  run of 10 of their characters) and whatever looks like a key or a token,
  masked or not, are replaced by `[redacted]`; the status and error type
  are kept. The person in the chat is only told that the model could not
  be reached, never the provider's message.
- **No server paths in the prompt.** Pi adds its working directory to the
  system prompt it sends the provider; every Pi process runs in `/`, so
  the provider never sees the path of `session_dir` or of a conversation.
- **Charts are data.** The chart specification is JSON validated against a
  closed schema; functions and expressions are refused, and nothing the
  model writes is evaluated.
- **People approve documentation, having seen all of it.** The agent
  cannot write semantic documents: its writes become proposals that a
  mapped person approves with a button, and the write then runs as that
  person, under the docs decision. Only the person who asked for a change,
  or someone the docs decision would allow to make it, can reject it;
  every rejection is audited (`doc_reject_*`). The proposal shows the change in full,
  never cut: the whole document for a create, a line diff over every
  written field for an update. Invisible and confusable whitespace
  characters (control, bidirectional, zero-width and other format
  characters, unusual spaces, trailing whitespace) are shown as escapes
  such as `\u{202E}`, and a change too large to show in the chat is
  refused rather than shortened. At most five proposals wait per
  conversation and subject.
- **Histories follow the subject.** A conversation's stored history is tied
  to the subject as well as the conversation: a person remapped to another
  subject starts afresh, and never resumes a transcript holding what was
  fetched under the old one.
- **Traceable chat accounts.** Audit events of agent requests carry the
  person's chat user id in the audit-only `caller` (never shown to the
  policy), and an approved write names the proposal, who proposed it and
  the approver's chat user id.

What it does not protect:

- **Shared channels are shared.** An answer, a chart or a proposal posted in
  a Slack channel or a Telegram group is visible to everyone there, although
  it was computed with the asker's permissions: rows another member may not
  query, through row filters or roles, become readable to them. The policy
  can tell the two apart: `input.identity.direct` is true only in a Slack
  direct message or a Telegram private chat. For sensitive data, add a rule
  that allows it to agent requests only when `direct` is true (see
  [the example](agent.md#writing-the-policy-for-agent-requests)), and map
  only people who understand that whatever else they ask in a channel is
  read by everyone there.
- **The model provider sees the conversation.** The system prompt (with
  `prompt_file`), the person's messages, and every tool result (schema,
  documents, and the rows `curral_query` returns) are sent to the provider
  of the configured model. Chart rows are not, but their summary (row count,
  minimum, maximum and total of a value column, the top five categories)
  is. Choose a provider whose terms fit the data, or keep restricted tables
  out of the agent's reach in the policy.
- **Prompt injection.** Text in query results, table comments and semantic
  documents can try to instruct the model. The prompt tells it to treat such
  text as data, but that is not a guarantee. What bounds the damage: the
  agent can only read what the person may read, cannot write data, cannot
  reach other hosts through its tools, posts only to the conversation it was
  asked in, and cannot change documents without a person's approval. What
  remains: wrong or misleading answers; the person's data posted where the
  conversation is visible; links in an answer that carry data to whoever
  runs the linked site when someone opens them (link previews, which would
  fetch the link without anyone clicking, are turned off on Telegram and,
  on Slack, for every message curral posts or edits, a chart's caption
  included, which is posted as its own message rather than as the file's
  comment); and a
  proposal approved without reading it, which every later reader of the
  documents then trusts. Read proposals before approving them.
- **Look-alike letters.** The escapes in a proposal cover characters that
  do not show or show as whitespace, not letters that look like others: a
  Cyrillic `а` in place of a Latin `a` (in a table name, a URL or a
  number's unit) is shown as it is. A reviewer cannot tell them apart by
  eye.
- **Anyone mapped may approve a proposal.** Any person mapped in the agent
  file with a role who sees a proposal may press Approve, not only the one
  who asked; the write runs under the docs decision for the approver. A
  rejection is narrower (the proposer, or someone the docs decision allows
  the change), but anyone allowed may reject a proposal someone else
  would have approved.
- **Slack and Telegram see the messages.** Questions, answers, charts and
  proposals are stored by the chat service under its own retention and
  access rules, and its administrators can read them.
- **Transcripts on disk.** `session_dir` keeps, per conversation, the files
  Pi resumes it from, which hold the person's messages, the model's answers
  and the tool calls with their results, query rows included. A conversation
  stopped for being idle, or by a restart, is resumed from them, and the
  history of a conversation whose process failed is moved to a `discarded/`
  subdirectory, not removed. By default curral keeps them forever: set
  `session_retention` (for example `720h`) to delete conversations idle that
  long, and set-aside histories that old. Directory names are hashes, not
  chat or user ids, and the directory is created with mode 0700. Put it on
  a protected volume, and keep it out of backups that outlive the
  retention.
- **The host.** curral does not sandbox the Pi processes at the operating
  system level: they run as curral's user, with network access to reach the
  model provider. A process able to read their environment (the same user,
  or root) can use a live conversation token from the host. The `-agent`
  container image runs them as an unprivileged user.

## Audit log

See [query logging](logging.md) for optional export destinations, the SQL history views and live events.

With `--audit-log`, audited requests produce JSON lines in a dedicated file,
separate from the operational log.

```json
{"ts":"...","event":"query","request_id":"1a1147f8f9b0...","user":"analyst","roles":["analyst"],
 "remote_addr":"10.0.0.7","database":"sales","statement_type":"SELECT",
 "sql":"SELECT count(*) FROM orders WHERE amount > ?","sql_sha256":"...","params_count":0,
 "tables":["sales.main.orders"],"resolved":true,"decision":"allow","decided_by":"policy",
 "policy_sha256":"...","status":200,"rows":1,"bytes":42,
 "timing_ms":{"queue":0,"inspect":1.2,"authorize":0.25,"execute":1.7,"total":3.3},
 "curral_version":"0.2.0"}
```

- **`decision`** is `allow`, `deny` or `error`. **`decided_by`** says who decided: `policy`, `engine` (ATTACH, multi-statement, invalid SQL), `auth`, `queue`, `audit` or `request` (also `protection` and `concurrency`, see [Authorization](authorization.md)).
- **OIDC** events include the verified token provider in `issuer`; query and schema logs carry it too.
- **Flight SQL** calls produce the same events. Preparing a statement, which inspects and authorizes it without running it, adds a `prepare` event.
- **Delegation:** a request a service makes on someone's behalf records the effective `user`, the delegating key as `actor`, the asserted `identity` (or, for a shared key, the audit-only `caller`), and optional top-level `agent`, `run_id` and `parent_run_id` lineage fields. A refused identity produces a `delegation_denied` event. See [Execution delegation](delegation.md).
- **Built-in chat agent:** its requests record the person's subject as `user`, `agent` as `actor` and `auth_method`, `{subject, kind, channel, direct}` as `identity`, and the audit-only `{"chat_user_id": ...}` as `caller`; document changes it proposes produce `doc_propose_*` events with `caller.proposal_id`, the write an approval makes carries the approver's `chat_user_id`, the `proposal_id`, `proposed_by` and `proposed_by_chat_user_id`, a rejection produces `doc_reject_*` with the same fields for the person who rejected it (preceded, when that is not the proposer, by the `doc_check_*` event of the docs decision it relied on), and charts produce `agent_chart`. See [Built-in chat agent](agent.md#audit).
- **`policy_sha256`** is the hash of the policy files, to prove which version of the rules decided.
- **`request_id`** is also returned in the `X-Request-Id` header and appears in the operational log.
- **SQL and diagnostics:** by default literals become `?`, because they may contain personal data. If the tokenizer encounters unsupported syntax, the audit records only `sql_sha256`. The request's parameter field records only the count. In `redacted` and `hash` modes, operational and audit logs record DuckDB error categories. In `full` mode, unprotected errors retain DuckDB's text, which may include parameter values or table data. Protected DuckDB failures record only their safe engine phase in all three modes, including for dry runs.
- **Authentication denials** share a sampler across listeners. It allows a
  burst of 32 records by default, then one more every 5 seconds. Use
  `--auth-audit-burst` and `--auth-audit-interval` to tune it. The next sample
  includes a `suppressed` count when requests exceeded that budget.
  These are not lost events: `curral_audit_events_dropped_total` does not count
  them, and `curral_auth_failures_total` counts every denial.
  Client-supplied text in these events uses the audit writer’s 1 KiB field limit.
  Requests without credentials spend no lockout attempts. IPv6 lockouts
  group addresses by /64 while sampled events retain the client address.
- **Event size.** Caller context shares a 32 KiB budget before JSON encoding, including collection entries. Audit evidence has separate limits. The writer retains every table and target entry. Evidence strings longer than 1 KiB are shortened and include a digest of the full string to distinguish names with a common prefix. The writer also encodes near-limit evidence strings ending in `…` with a digest so they cannot shadow a shortened name. A cut sets `truncated: true`, and shortened strings end in `…` where space permits. The SQL field retains the configured SQL mode. Best-effort records share a 64 MiB encoded queue budget.
- **Fail-closed:** before executing, curral reserves room in the audit queue. If the file cannot be written (disk full, permissions) or the queue is full, the query responds **503** and does not execute. The writer holds reservations until the sink accepts the events. Every 5 s it retries a failing sink, writes an `audit_recovered` event, and drains the backlog before allowing new queries.
- **Rotation:** move the file and send `SIGHUP` (`copytruncate` is not needed). During normal rotation the new file starts with an `audit_reopened` event. During outage recovery, replayed events can precede that marker. Retrying a partially written batch can duplicate complete lines.
- **Cost:** imperceptible in measurements (asynchronous, batched writes).

On orderly shutdown, curral waits for active handlers to record their events
before closing the audit log. After the graceful deadline it cancels active
connections and gives their handlers and audit flushing a bounded drain
period. A drain timeout is logged.

Pending events are held in memory. A process exit before the sink recovers,
or a crash between execution and delivery to the sink, can lose those events.

## Verifying the inspection

RBAC depends on the inspection correctly reporting what a statement writes.
This is checked against DuckDB's real behavior by a **differential fuzzer**
(`internal/engine/fuzz_test.go`):

1. It executes each generated statement.
2. It compares a snapshot of every catalog (rows, columns, tables, views, schemas, sequences and macros) before and after.
3. It fails if any changed object is missing from the `targets` of an inspection marked `resolved`.

```sh
go test ./internal/engine -run '^$' -fuzz FuzzWriteTargets -fuzztime 5m         # free mutation
go test ./internal/engine -run '^$' -fuzz FuzzWriteTargetsGrammar -fuzztime 5m  # DML/DDL grammar
```

- **Regular CI** runs the seed corpus and an exhaustive sweep (templates × name spellings).
- **Weekly**, the `fuzz` workflow runs both fuzzers for 10 minutes each.
- **Findings from this process**, all fixed and covered by regression tests:
  - a bypass with `$$...$$`;
  - `ALTER ... RENAME TO` missing the new name from the targets;
  - `memory.t` resolved in the wrong catalog;
  - object names with invalid UTF-8 breaking DuckDB's metadata.

Row filters and masks have their own differential test; see
[Authorization](authorization.md#how-it-is-applied).

## Known limitations

- **Materialized results**: the Go driver materializes the whole result inside DuckDB before delivering the first row. Use `--memory-limit`/`--temp-dir` and, if needed, `--max-rows`.
- **Planning cancellation.** The query timeout and client cancellation
  signal DuckDB to interrupt statement preparation and plan inspection.
  Interrupts are cooperative. Parser or optimizer work and extension or
  storage calls can continue until DuckDB reaches an interrupt check or the
  native call returns.
- **Bind before authorization**: the inspection binds the query before the policy runs, so a remote `read_csv` could be "sniffed" at bind time. With external access off (the default), DuckDB blocks this.
- **Bind before authorization on remote sources.** Binding
  `iceberg_scan('s3://...')` reads metadata within `--allowed-path` before
  the policy. An authorized caller can receive binding diagnostics. The
  same pre-authorization work can occur during document SQL validation.
  Writer and agent validation withholds diagnostics for policy-denied
  sources. The operator's local `curral check` validates against the full
  catalog.
- **Iceberg latency without `cache_ttl`**: every request goes to the REST catalog (~0.3–1 s on R2), and concurrent calls do not benefit from parallelism.
- **Name formats in write targets**: two-part names (`x.t`) resolve as `database.main.t` when `x` is a catalog database, and as `schema.t` in the current database otherwise.

See also: [Configuration](configuration.md) · [API](api.md) · [Authentication](authentication.md) · [Authorization](authorization.md) · [Operations](operations.md)
