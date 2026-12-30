# Query logging

For a local JSONL audit trail, keep using `--audit-log`. To add live events,
exports or SQL history, pass `--logging examples/logging.yaml` (or set
`CURRAL_LOGGING`). You can also set `logging.file` in [curral.yaml](settings.md). All three features are opt-in and independent of the
operational logger on stderr. See the [sample configuration](../examples/logging.yaml).

## Try it with Docker Compose

Run from the repository root. The [local demo](../examples/compose.logging.yaml)
builds the checked-out code and uses the example users and two empty DuckDB
databases. No cloud account is needed. Keep the public example passwords on
loopback only. Stop any other services using ports 8080 and 9090 first.

```sh
docker compose -f examples/compose.logging.yaml up -d --build --wait
curl -fsS http://127.0.0.1:8080/healthz
```

In one terminal, subscribe as the example analyst. Keep the connection open.

```sh
curl -N -u analyst:analyst-pw http://127.0.0.1:8080/v1/events
```

In another terminal, submit a query with the same credentials.

```sh
curl -i -u analyst:analyst-pw -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT 42 AS answer"}' http://127.0.0.1:8080/v1/query
```

Look for `query.received`, `query.started` and `query.completed` with the
response's `X-Request-Id`. The result contains 42. The stream shows
`SELECT ? AS answer`. After the sample's 30s flush interval, use the
example admin account to check the matching history row.

```sh
curl -fsS -u admin:admin-pw -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT request_id, sql, duration_ms FROM curral.system.query_history ORDER BY ts DESC LIMIT 5"}' \
  http://127.0.0.1:8080/v1/query
curl -fsS http://127.0.0.1:9090/metrics | grep curral_audit_
```

Stop the demo with `docker compose -f examples/compose.logging.yaml down`.
The named audit volume retains JSONL and Parquet files. The two demo
databases live in the container and disappear when it is removed.

### Enable logging in the repository's R2 stack

The root [Compose file](../docker-compose.yml) already mounts `examples/`
at `/etc/curral` and a writable volume at `/var/log/curral`. With the R2
catalog variables configured, save this as `compose.logging.override.yaml`
beside `docker-compose.yml`.

```yaml
services:
  curral:
    environment:
      CURRAL_LOGGING: /etc/curral/logging.yaml
      CURRAL_LOG_DIR: /var/log/curral
```

```sh
docker compose -f docker-compose.yml -f compose.logging.override.yaml up -d --build --wait
```

This keeps history on the local audit volume. The stack's existing
`CURRAL_AUDIT_LOG` and `CURRAL_AUDIT_SQL` take precedence over YAML.
To store history in R2, replace the local Parquet sink in
[logging.yaml](../examples/logging.yaml) with its commented R2 example.
Pass `R2_ENDPOINT`, `R2_ACCESS_KEY_ID` and `R2_SECRET_ACCESS_KEY` through
the service's `environment` as well, for example
`R2_ENDPOINT: ${R2_ENDPOINT:?set R2_ENDPOINT}`. The catalog's `R2_TOKEN`
serves a different purpose. Use a separate bucket or prefix outside
`R2_ALLOWED_PATH`. Recreate the service after changing its environment.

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
`user`. Streams match the effective user, actor, authentication method and OIDC issuer. Shared keys with caller-only metadata cannot subscribe and those queries stay out of SSE. Auth and policy reloads close existing streams and clear replay. Streams omit raw
errors and restrict SQL text to redacted statements up to 4096 bytes.
Hash mode omits the text.

Pass the last SSE id as `Last-Event-ID` to resume within this process's
replay window (`events.buffer_size`, default 1024 events across users).
A stale cursor may replay duplicates. Reconnect to the same instance.
Slow readers are disconnected. Heartbeat comments default to every 15s
(`events.heartbeat`). Disable buffering in reverse proxies.

### Python and JavaScript clients

The [Python 3 client](../examples/events.py) and
[Node.js 20+ client](../examples/events.mjs) use only standard libraries.
Start either one before submitting the analyst query above. Omit the
`?event=query.completed` filter to see every phase.

```sh
export CURRAL_USER=analyst CURRAL_PASSWORD=analyst-pw
export CURRAL_EVENTS_URL='http://127.0.0.1:8080/v1/events?event=query.completed'

python3 examples/events.py
# Or, in a shell with the same variables
node examples/events.mjs
```

Both print one JSON object per event to stdout and connection messages
to stderr. They ignore heartbeats, remember the last delivered id in
memory and reconnect after two seconds on stream closure or transient
network failures. A 4xx response stops the client. Press Ctrl+C to exit.
Use HTTPS outside loopback and supply credentials through your secret
manager. Keep credentials out of URLs and browser-side JavaScript.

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

## Troubleshooting

| Symptom | What to check |
|---|---|
| Startup fails | Run `docker compose -f examples/compose.logging.yaml logs --tail=80 curral` for the demo. Check YAML spelling, required variables and write permissions on the log directory. For a native installation run `curral check` with the same configuration flags as `serve`. |
| `/v1/events` returns 404 | Confirm the running version includes SSE, the container sees `CURRAL_LOGGING` and `events.enabled` is true. Restart after changing this setting. |
| Stream returns 401 or 403 | Check credential expiry, the `user` filter and whether a shared key is sending caller-only metadata. A stream cannot subscribe to a different user. |
| Connected but no events | Open the stream first, remove filters and submit a new query with the same credentials. Use `curl -N`. If direct access works, disable proxy buffering and keep the idle timeout longer than the heartbeat interval. |
| History returns 403 | Review OPA permissions for the two views. The example analyst cannot read them. Use the local demo admin for verification. |
| History is empty or stale | Wait one flush interval. Check `history.path` against the exporting sink and inspect export errors and drops. For object storage, verify the endpoint, region, list/read/write permissions, staging directory and `httpfs` availability. |
| Queries return 503 | Check `curral_audit_healthy`, disk space, file permissions and queue saturation. A failing remote export alone does not reject queries. |
| HTTP receiver misses batches | Check receiver logs for non-2xx responses, redirects or timeouts. Accept NDJSON and deduplicate retries by `Idempotency-Key`. Dropped batches have no automatic backfill. |
