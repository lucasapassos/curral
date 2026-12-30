# Operations

Metrics, alerting, performance figures and the release process.

## Metrics

With `--metrics-listen`, `/metrics` (Prometheus format) is served on a port
separate from the API and **without authentication**. Keep that port on the
internal network.

| Metric | Type | Labels |
|---|---|---|
| `curral_queries_total` | counter | `status`, `decision`, `decided_by`, `statement_type` |
| `curral_policy_decisions_total` | counter | `role`, `decision` (each of the user's roles counts once) |
| `curral_query_stage_seconds` | histogram | `stage`: `queue`, `inspect`, `authorize`, `execute`, `total` |
| `curral_queries_running` / `curral_queries_waiting` / `curral_query_slots` | gauge | |
| `curral_rows_returned_total` / `curral_response_bytes_total` | counter | |
| `curral_auth_failures_total` | counter | |
| `curral_audit_events_written_total` / `curral_audit_events_dropped_total` | counter | |
| `curral_audit_healthy` | gauge | 0 = queries are being refused |
| `curral_audit_export_written_total` / `curral_audit_export_dropped_total` / `curral_audit_export_errors_total` | counter | [export deliveries, losses and failed attempts](logging.md) |
| `curral_catalog_cache_requests_total` | counter | `database`, `result` (`hit`, `miss`, `passthrough`) |
| `curral_schema_requests_total` / `curral_schema_duration_seconds` | counter / histogram | `status` |
| `curral_docs_search_requests_total` / `curral_docs_search_duration_seconds` | counter / histogram | `ranker`, `status` |
| `curral_jev_judgments_total` / `curral_jev_duration_seconds` | counter / histogram | `result` (`ok`, `error`) |
| `curral_auth_blocked_total` | counter | `scope` (`ip` or `user` lockout, or `queue` when `--auth-max-pending` is reached) |
| `curral_build_info` | gauge | `version`, `commit`, `duckdb`, `policy_sha256` |

Other metrics are documented next to their features:
`curral_auth_failures_total{method}` and `curral_auth_lockouts_total{scope}`
([Authentication](authentication.md)),
`curral_queries_throttled_total` and `curral_queries_rewritten_total`
([Authorization](authorization.md)), `curral_config_reloads_total` and
`curral_policy_info` ([Configuration](configuration.md#reload-without-restart)).
The standard Go runtime and process metrics (`go_*`, `process_*`) are exported
too.

Suggested alerts:

- `curral_audit_healthy == 0`: queries are being refused. Restore the sink and keep curral running so it can deliver pending records. Recovery retries every five seconds and may replay complete records from a partially written batch.
- `rate(curral_queries_total{status="503"}[5m]) > 0`: queue full or audit down.
- `curral_queries_waiting > 0` for a long time: raise `--max-concurrency`.
- A spike in `curral_policy_decisions_total{decision="deny"}` or in `curral_auth_failures_total`.

## Performance

Measured on the full HTTP path (auth, inspection, policy, execution and
serialization), on a 6-core machine:

| Scenario | Time |
|---|---|
| `SELECT 1` / point lookup | ~0.7 ms / ~0.9 ms per request |
| 1 million rows (4 columns), CSV | ~570 ms |
| 1 million rows, JSON | ~580 ms |
| 1 million rows, **Arrow** | **~140 ms** |
| Iceberg on R2 with `cache_ttl` | ~8 ms (no cache: 250–900 ms) |

- **Large results: prefer `format: arrow`.** DuckDB converts whole vectors
  straight to Arrow, without converting value by value. Clients such as
  pyarrow, polars and DuckDB itself read the stream directly.
- **CSV and JSON:** the decimal, date and CSV formatters are hand-written and
  tested against the Go standard library's and the driver's reference
  implementations.
- **Small queries:** latency is dominated by DuckDB's fixed cost. About
  0.25 ms comes from guarantees kept on purpose: a new connection per request
  (isolation between users) and the inspection that feeds the policy.
- **Iceberg catalogs with `cache_ttl`:** metadata reads go directly to the
  catalog while a write is in flight. The proxy invalidates cached metadata
  before forwarding the write and again before sending its response, including
  on error.

For the cost of row filters, masks and per-user quotas, see
[Authorization](authorization.md).

## Releasing

Releases are published from [GitHub releases](https://github.com/lucasapassos/curral/releases)
and Docker Hub (`lucasapassos/curral`, multi-arch linux/amd64 and linux/arm64).

Move the unreleased notes to a `## [vX.Y.Z]` section in `CHANGELOG.md`.
Set `version: X.Y.Z` and `appVersion: "vX.Y.Z"` in `charts/curral/Chart.yaml`.
Merge the tested pull request, then tag the **merged commit** and push
that single tag. For example, with the version and merged SHA in the shell,

```sh
git fetch origin main --tags
git merge-base --is-ancestor "$MERGED_SHA" origin/main &&
  git tag "$VERSION" "$MERGED_SHA" &&
  git push origin "refs/tags/$VERSION"
```

The release workflow checks metadata and tests both builds, prepares Linux
amd64 and arm64 binaries plus Windows amd64, then publishes multi-architecture
images in the same Docker Hub repository. It uses `DOCKERHUB_TOKEN` in the
tag-restricted `release` environment. The default user is `lucasapassos`
and the repository variable `DOCKERHUB_USERNAME` can override it.

| Image suffix | Purpose |
|---|---|
| none | Standalone server |
| `-agent` | Standalone with the optional chat agent |
| `-cluster` | Gateway, workers and quota coordinator |
| `-operator` | Kubernetes controller |

Verify both platforms for each versioned tag and its matching `latest`
alias. The GitHub release includes changelog notes, binary archives,
editor schemas inside each archive, a Helm chart and `SHA256SUMS`. The
manual workflow on main can restore missing GitHub assets from an unchanged
tag. It skips Docker publication.

The release tarballs (Linux, glibc 2.35+) ship with the `httpfs`, `avro` and
`iceberg` extensions pre-installed:

```sh
tar xzf curral_vX.Y.Z_linux_amd64.tar.gz && cd curral_vX.Y.Z_linux_amd64
./curral serve --extension-dir ./extensions --catalog ... --users ... --policy ...
```

See also: [Configuration](configuration.md) · [API](api.md) · [Authentication](authentication.md) · [Authorization](authorization.md) · [Security](security.md)
