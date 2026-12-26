# Query logging

For a local JSONL audit trail, keep using `--audit-log`. To add live events,
exports or SQL history, pass `--logging examples/logging.yaml` (or set
`CURRAL_LOGGING`). All three features are opt-in and independent of the
operational logger on stderr. See the [sample configuration](../examples/logging.yaml).

## Configure delivery

```yaml
sql: redacted
sinks:
  - type: file
    path: /var/log/curral/audit.jsonl
  - type: http
    url: https://logs.example.com/ingest
    token: ${LOG_TOKEN}
  - type: parquet
    path: /var/log/curral/history
history:
  enabled: true
events:
  enabled: true
```

Flags override environment variables, which override YAML, then defaults.
`--audit-log` replaces the YAML file/stdout destination only. An explicitly
empty flag disables that destination. `--audit-sql` overrides `sql` and
`--audit-queue` overrides `queue`. String paths, endpoints and credentials
support `${VAR}` and `${VAR:-default}`. Use `curral check` with the server
flags to catch invalid settings. It does not verify delivery.

- **File or stdout.** Configure at most one local JSONL destination. Use
  `type: stdout` or a file path of `-` for stdout. This preserves the existing
  [fail-closed reservation](security.md#audit-log) before execution.
- **HTTP.** A batch is an `application/x-ndjson` POST with a stable
  `Idempotency-Key` across retries. Return 2xx after accepting the batch.
  Redirects are refused. Use HTTPS for credentials. The optional `token`
  sets a Bearer header.
- **Parquet.** Use `type: parquet` with a local directory, or `type: s3`
  with an `s3://bucket/prefix/`, `region`, `access_key_id` and
  `secret_access_key`. For R2 use `type: r2` with the S3 API `endpoint`
  and the same path and key fields. Use a dedicated prefix. The server
  needs a writable staging directory and DuckDB's `httpfs` extension for
  object storage. Grant write access and, for history, list and read.
  Use bucket lifecycle rules or local file rotation for retention.

Exports use independent bounded queues (default 4096 events each). Each
worker flushes at 500 events, about 8 MiB or 5s by default. Tune
`batch_size` and `flush_interval` per export. Longer intervals reduce
small files on object storage. Failed deliveries may be retried up to
three attempts. Full queues, exhausted retries or a crash can lose events.
Remote failures never block queries. Keep the local file for auditing.

`sql` defaults to `redacted`. Choose `hash` to omit SQL text or `full` to
include literals. Protect every destination as sensitive data, including
actor, caller, identity and network metadata. Parameters are counted only.

Exported batches omit raw error messages. The local JSONL log keeps them.

## Live events

With `events.enabled: true`, connect with normal API credentials.

```sh
curl -N -u analyst http://localhost:8080/v1/events
```

Use the SSE `event` field to distinguish `query.received`, `query.queued`
(only when waiting), `query.started` and the terminal events
`query.completed`, `query.failed`, `query.denied`, `query.cancelled` and
`query.timeout`. Correlate JSON payloads using `request_id`. Dry runs and
prepares do not execute. Filter by `agent`, `run_id`, `event` or your own
`user`. Streams match the effective user, actor and authentication method. Shared keys with caller-only metadata cannot subscribe and those queries stay out of SSE. Auth and policy reloads close existing streams and clear replay. Streams omit raw
errors and restrict SQL text to redacted statements up to 4096 bytes.
Hash mode omits the text.

Pass the last SSE id as `Last-Event-ID` to resume within this process's
replay window (`events.buffer_size`, default 1024 events across users).
A stale cursor may replay duplicates. Reconnect to the same instance.
Slow readers are disconnected. Heartbeat comments default to every 15s
(`events.heartbeat`). Disable buffering in reverse proxies.

## SQL history

`history.enabled: true` reserves the catalog name `curral`. It uses the
configured Parquet destination. If there are several, set `history.path`
to the exact prefix of one of them. New rows appear after a successful
batch flush. Running queries reflect this instance only.

**Review OPA grants first.** Treat both views as privileged. Readers of
these tables can see other users' activity, including queries submitted
before a grant was made. Check wildcard grants and keep the storage
directory outside any paths users can read directly.

```sql
SELECT ts, request_id, "user", sql, decision, status, duration_ms
FROM curral.system.query_history
ORDER BY ts DESC LIMIT 50;

SELECT ts, request_id, "user", agent, sql
FROM curral.system.running_queries;
```

History reads the retained batches on demand. Large histories can make
queries expensive. An external analytics tool can also read the Zstandard
Parquet files directly.

## Reload and monitoring

`SIGHUP` reopens the local file and reloads the SQL mode, file path and
export destinations. Invalid settings leave the previous configuration
in place. Restart to change queue capacity, SSE settings, the history
source or to enable/disable local auditing or all outputs. Restart for
changed environment variables.

Monitor `curral_audit_export_written_total`, `curral_audit_export_dropped_total`
and `curral_audit_export_errors_total` on the [metrics endpoint](operations.md).
Deliveries and drops count once per destination. Errors count attempts.
