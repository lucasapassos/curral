# Configuration

How to run `curral serve`: command-line flags, the catalog file, reloading, Docker and building from source.

For `curral gateway`, `curral worker`, `curral quota-coordinator` and
`curral snapshot-manifest`, see the [experimental cluster guide](sql-gateway.md).

For new installations, [start with `curral init`](settings.md) and the
[service settings reference](settings-reference.md). The same CLI options
work with or without a file. The YAML file keeps the
[semantic documents](documents.md) and [agent](agent.md) add-ons separate.
Changes to `curral.yaml` and `documents.yaml` require a restart.

## Running the server

```sh
curral hash-password                       # generates the bcrypt hash for users.yaml

# The example passwords are public. Use them only for local tests.
CURRAL_DATA=./data curral serve --listen 127.0.0.1:8080 \
  --catalog examples/catalog.yaml \
  --users   examples/users.yaml \
  --policy  examples/policy.rego \
  --policy  examples/roles.json \
  --max-concurrency 8 --queue-timeout 5s --query-timeout 60s \
  --memory-limit 8GB --threads 8

curral check ...                           # validates the files and mounts the catalog without starting HTTP
curral serve -h                            # every flag
```

Every flag can also be set from the environment as `CURRAL_<FLAG>`, for
example `CURRAL_MAX_CONCURRENCY=16`. Repeatable flags accept a comma-separated
list: `CURRAL_POLICY=policy.rego,roles.json`.

The standalone server listens on `127.0.0.1:8080` by default. Set
`--listen` or `CURRAL_LISTEN` explicitly for clients that connect through
another interface. The Docker images set `CURRAL_LISTEN=:8080` inside the
container so the host's port publishing and container networking work.

## Flags

| Flag | Default | |
|---|---|---|
| `--listen` | `127.0.0.1:8080` | HTTP listen address. Set an explicit address, such as `:8080`, for remote clients. Docker images set `CURRAL_LISTEN=:8080`. |
| `--catalog` | — | extensions, secrets and databases (`ATTACH`) |
| `--users` | — | users, bcrypt hashes and roles |
| `--policy` | — | `.rego` or JSON/YAML data (`data.*`), repeatable |
| `--policy-query` | `data.curral.allow` | decision that must be `true` |
| `--policy-limits-query` | (off) | optional rule with per-request limits, e.g. `data.curral.limits` |
| `--policy-masks-query` | (off) | optional rule with column masks, e.g. `data.curral.masks` |
| `--policy-row-filters-query` | `data.curral.row_filters` | rule with SQL row predicates per table, ANDed with `--row-filters`; undefined adds none |
| `--docs-dir` | (off) | directory of semantic documents served at `/v1/docs`; reloaded on `SIGHUP` |
| `--policy-docs-query` | `data.curral.docs_allow` | decision allowing writes to `/v1/docs`. If the policy does not define the default one, [built-in rules](authorization.md#semantic-documents) apply; otherwise undefined means deny |
| `--docs-scope` | `all` | Reads require an effective role. `all` serves every document. `schema` serves scoped documents according to the caller's table access in `/v1/schema`. Needs `--docs-dir`. |
| `--docs-validate-names` | `off` | what writes do with `context.tables` and `context.schemas`: `off` saves them as written; `warn` qualifies the names that resolve to one catalog object and logs the rest; `strict` refuses (400) a name not resolving to exactly one object. Resolution reads the whole catalog, so a writer learns whether a name exists. Needs `--docs-dir` |
| `--docs-validate-sql` | `off` | what writes (and `curral check`) do with `context.sqls[].sql`: `off`, `warn` (prepare and log failures) or `strict` (refuse invalid SQL with 400); needs `--docs-dir` |
| `--docs-max-count` | 10000 | document count limit, with `0` disabling the limit |
| `--docs-max-bytes` | 268435456 (256 MiB) | total bytes of stored document JSON files, with `0` disabling the limit |
| `--docs-max-sqls` | 50 | SQL examples per document, with `0` disabling the limit |
| `--docs-sql-validation-timeout` | 30s | deadline for the entire SQL-validation batch of one write. `0` disables the batch deadline. The engine query timeout still applies to each example. |
| `--docs-search-max-question-bytes` | 4096 (4 KiB) | UTF-8 bytes per search question, with `0` disabling the question limit |
| `--mask-salt` | (off) | secret salt for the `hash` column mask preset (`CURRAL_MASK_SALT`) |
| `--mask-salt-file` | (off) | read the same salt from a file, ignoring one final newline. Use either this flag or `--mask-salt` |
| `--mcp` | `false` | enable the Streamable HTTP Model Context Protocol endpoint at `POST /mcp` |
| `--policy-tests` | (off) | YAML file of declarative policy test cases executed by `curral check` |
| `--jev-key` | (off) | TypeSafe API key: `/v1/docs/search` asks Jev which documents fit the question; prefer `CURRAL_JEV_KEY`. Sends the candidate documents to TypeSafe |
| `--jev-threshold` | 0.7 | minimum Jev probability for a search match |
| `--jev-floor` | 0.2 | when nothing reaches the threshold, documents at or above this still come back as weak matches (`below_threshold`); 0 returns the best whatever their probability |
| `--jev-timeout` | 5s | how long a search waits for Jev; unrated documents keep their BM25 place |
| `--jev-max-document-bytes` | 16384 (16 KiB) | encoded bytes sent to Jev for each document, with `0` disabling the total document cap |
| `--search-shortlist` | 20 | best BM25 candidates a search hands to Jev |
| `--row-filters` | (off) | RLS file: which rows each user sees, per table; reloaded on `SIGHUP` |
| `--row-filters-missing` | `strict` | what to do when a table in `--row-filters` does not exist yet: `warn` logs and keeps rules for absent tables. Otherwise a failed table check aborts startup or disables access to the table on reload, unless its rules did not change |
| `--max-concurrency` | 8 | queries executing at the same time |
| `--queue-timeout` | 5s | wait for a free slot; after that the response is 503 |
| `--max-concurrency-per-user` | 0 (no limit) | concurrent queries per user when the policy sets no `max_concurrency` |
| `--max-concurrency-per-actor` | 0 (no limit) | concurrent queries per delegating API key (actor) across all its effective identities |
| `--query-timeout` | 60s | maximum duration; after that the response is 504 |
| `--max-rows` | 0 | row limit per response (0 = no limit) |
| `--threads`, `--memory-limit`, `--temp-dir`, `--max-temp-size` | | DuckDB resources. Keep the spill directory outside every `--allowed-path` when external access is off. |
| `--extension-dir` | | pre-installed extensions (offline) |
| `--external-access` | false | keeps `enable_external_access` on |
| `--allowed-path` | | prefix (directory or `s3://bucket/`) allowed while external access is off, repeatable |
| `--auth-cache-ttl` | 5m | cache of already-verified passwords |
| `--auth-max-pending` | 1024 | maximum concurrent credential checks including queued logins |
| `--schema-cache-ttl` | 10m | reuse of the `/v1/schema` listing. Expired snapshots reload in the background. A value of 0 loads on every request and serializes refreshes. |
| `--oidc-issuer` / `--oidc-audience` | (off) | accept JWTs from this OIDC provider; the audience is mandatory |
| `--oidc-user-claim` / `--oidc-roles-claim` | `sub` / `roles` | user and roles claims (dotted paths work: `realm_access.roles`) |
| `--oidc-max-token-bytes` | 16384 (16 KiB) | maximum JWT size before parsing and issuer routing; `0` disables this check; HTTP and gRPC header limits still apply |
| `--oidc-skew` | 30s | clock tolerance for `exp`/`nbf` |
| `--oidc-require-email-verified` | true | with `--oidc-user-claim email`, requires `email_verified=true` |
| `--oidc-hosted-domain` | (any) | accept only tokens with this `hd` claim (Google Workspace domain), repeatable, for `--oidc-issuer`; with `--oidc-providers` set `hosted_domains` in the file |
| `--logging` | (off) | [Logging YAML](logging.md) for audit destinations, SSE and SQL history |
| `--audit-log` | (off) | JSONL audit file; `-` = stdout; `SIGHUP` reopens it |
| `--audit-sql` | `redacted` | SQL text in the audit log: `redacted`, `full` or `hash` |
| `--audit-queue` | 4096 | in-memory events waiting to be written |
| `--metrics-listen` | (off) | separate address for the Prometheus `/metrics`, e.g. `127.0.0.1:9090` |
| `--serve-skill` | `docs` | how much of the agent skill to serve, unauthenticated, at `GET /` and `GET /skill/...`: `docs` (SKILL.md and the API reference; scripts come from the repository at this version), `all` (also the scripts, over TLS or to loopback only) or `off`; see [AI agents](agents.md) |
| `--flight-listen` | (off) | serve [Flight SQL](api.md#flight-sql-dbeaver-datagrip-jdbc-adbc) (DBeaver, DataGrip, JDBC, ADBC) on this address, e.g. `:31337`, with the same users, policy, TLS and audit |
| `--flight-max-streams` | 64 | concurrent Flight SQL streams per connection |
| `--flight-max-message-bytes` | 4194304 (4 MiB) | maximum incoming gRPC message size on the Flight SQL listener |
| `--flight-max-parameter-bytes` | 16777216 (16 MiB) | separate per-DoPut limits on received bytes, expanded IPC metadata and buffer references, IPC buffer allocations, and decoded parameter data |
| `--flight-max-parameter-sets` | 100000 | maximum parameter rows per prepared update |
| `--flight-max-pattern-bytes` | 65536 (64 KiB) | maximum byte length of each Flight SQL schema or table filter pattern |
| `--tls-cert` / `--tls-key` | (plain HTTP) | native HTTPS, TLS 1.2+; the certificate reloads on `SIGHUP` |
| `--trusted-proxy` | (none) | IP/CIDR of a proxy allowed to set `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host`, repeatable |
| `--http-idle-timeout` | 2m | maximum idle time between requests on a public HTTP connection |
| `--http-progress-timeout` | 30s | timeout for each blocked public HTTP body read, write or flush |
| `--shutdown-timeout` | 30s | time for listeners to finish active work before canceling it |
| `--shutdown-drain-timeout` | 5s | additional time for canceled requests to finish and the audit log to flush |
| `--auth-audit-burst` | 32 | maximum burst of sampled authentication denials across listeners |
| `--auth-audit-interval` | 5s | time to earn one additional authentication audit sample |
| `--auth-ip-max-failures` | 10 | login failures per IPv4 address or IPv6 /64 within the window before lockout (0 = off) |
| `--auth-user-max-failures` | 30 | failures per user name within the window before lockout (0 = off) |
| `--auth-failure-window` / `--auth-lockout` | 5m / 15m | counting window / lockout duration |
| `--agent` | (off) | agent file: the [built-in chat agent](agent.md) answering people on Slack or Telegram with their own identity, through Pi processes on a loopback listener; reloaded on `SIGHUP` (tokens, `pi_bin` and `session_dir` need a restart). Only in a build with the agent (the `-agent` image, or `go build -tags agent`): the default binary and image refuse it at startup, saying so |

Curral enables DuckDB's temporary file encryption by default. DuckDB can
still permit SQL file readers to access files in its spill directory, so
dedicate that directory to DuckDB and keep other files out of it. The
catalog's trusted `init_sql` can set `temp_file_encryption` explicitly.
[DuckDB temporary file encryption](https://duckdb.org/2025/11/19/encryption-in-duckdb)

## Catalog

See `examples/catalog.yaml`. Values accept `${VAR}` and `${VAR:-default}`. A
missing variable without a default aborts startup, so credentials are never
empty by accident. To keep secrets out of the initial process environment,
put literal secret values in a protected catalog YAML mounted only for
curral. Keep `--external-access` off for untrusted SQL callers and keep
configuration files outside all `--allowed-path` entries. `ATTACH` and secret options are passed through as-is, so
Iceberg, Postgres, S3 and so on all work the same way:

```yaml
extensions: [httpfs, iceberg]
secrets:
  - name: lake_catalog
    type: iceberg
    params: { CLIENT_ID: "${ICEBERG_CLIENT_ID}", CLIENT_SECRET: "${ICEBERG_CLIENT_SECRET}" }
databases:
  - name: lake
    path: ${ICEBERG_WAREHOUSE}
    options: { TYPE: iceberg, SECRET: lake_catalog, ENDPOINT: "${ICEBERG_ENDPOINT}" }
```

Secret values and paths are redacted in the log.

The `schema` field (default `main`) sets the schema used for unqualified
names. Iceberg catalogs have no `main`, so set the namespace (e.g.
`schema: analytics`).

`READ_ONLY: true` in a database's `options` requires the file to already
exist: DuckDB cannot create a database in read-only mode. That is why the
example catalog ships with it commented out for `logs`; the example policy
grants no writes there anyway.

### Cloudflare R2 Data Catalog

The example is in `examples/catalog.r2.yaml` and `examples/r2.env.example`. No
S3 secret is needed, because R2 vends storage credentials through the catalog.
With external access off, allow just the bucket:

```sh
curral serve --listen 127.0.0.1:8080 --catalog examples/catalog.r2.yaml ... --allowed-path s3://<bucket>/
```

#### Catalog metadata cache (`cache_ttl`)

On every request DuckDB asks the REST catalog for the table metadata
(`loadTable`), and that is not cached across transactions. On R2 this round
trip costs 250–900 ms, nearly all of the query time. The files themselves
(avro, parquet) are already kept in DuckDB's own external file cache.

`cache_ttl` puts a local caching proxy (`127.0.0.1`) between DuckDB and the
catalog:

```yaml
databases:
  - name: lake
    path: ${R2_WAREHOUSE}
    schema: analytics
    cache_ttl: 30s
    options: { TYPE: iceberg, SECRET: r2_catalog, ENDPOINT: "${R2_CATALOG_URI}" }
```

- **Caching rules:**
  - Only 200 responses to GET are cached.
  - The key includes a hash of the `Authorization` header.
  - Identical concurrent requests collapse into a single upstream call.
- **Writes:** any POST/PUT/DELETE (commit) passes straight through and empties the cache.
- **Temporary credentials:** if the response carries `*expires-at-ms`, the entry expires 1 minute before the credentials do. R2 does not report expiry, so keep the TTL short.
- **Trade-off:** commits by **other** writers can take up to `cache_ttl` to show up.

Measured against R2 (simple aggregation, over HTTP with auth and policy):

| | no cache | `cache_ttl: 30s` |
|---|---|---|
| p50, 1 client | 273 ms | 8 ms |
| throughput, 8 clients | 3 req/s | 338 req/s |

Integration test (skipped when the variables are not set):

```sh
source .env.r2 && go test ./internal/engine -run R2 -v
```

## Reload without restart

`SIGHUP` (or `docker compose kill -s HUP curral`) reloads the **users file**,
**policy** (`.rego` and data) and **row filters** as one snapshot and reopens
the audit log.

- **Invalid configuration file:** the previous snapshot stays in effect and the error goes to the log.
- **Failed row-filter table check:** the new users, policy and rules take effect. Updates and reads of the affected table are refused until a reload validates it. If its rules are the same as before, they stay in force instead, so a lake that is down during log rotation does not disable a table. The log identifies the disabled table.
- **In-flight requests:** SQL that has already started can finish with its original snapshot. HTTP rechecks credentials after reading the request body. Flight SQL checks the credentials and effective identity at the start of each statement, including each execution in a prepared update batch.
- **Password cache:** it is dropped on reload, so removed users or changed passwords lose access for new operations.
- **Tracking:** each attempt produces a `config_reload` audit event, with the new `policy_sha256` or the error, and counts in `curral_config_reloads_total`. `curral_policy_info` shows the hash in effect.
- **Catalog:** it is mounted and locked at startup, so changes to it require a restart.
- **OIDC providers:** settings in the `--oidc-providers` file are loaded at
  startup. Changes require a restart. On `SIGHUP`, curral warns if the file
  changed or could not be checked.

The `--docs-dir` documents and the TLS certificate
also reload on `SIGHUP`, and so does the `--agent` file, with the exceptions
listed in [Built-in chat agent](agent.md#reload-and-restart).

## Docker

```sh
docker compose up --build        # uses .env (R2 credentials) and examples/
```

- **`distroless/cc` image** (~190 MB), non-root user, no shell.
- **The `httpfs`, `avro` and `iceberg` extensions** are installed at build time with the binary's own DuckDB, so the container boots **without internet access** and with pinned versions. Other extensions: `--build-arg EXTENSIONS="httpfs avro iceberg postgres"`.
- **`docker-compose.yml`** runs with a read-only filesystem, `cap_drop: ALL` and a tmpfs for DuckDB's spill, and publishes the port only on `127.0.0.1`. It requires `R2_SCHEMA` and `R2_ALLOWED_PATH`, along with the `R2_CATALOG_URI`, `R2_WAREHOUSE` and `R2_TOKEN` credentials.
- **Helper subcommands:** `curral version`, `curral healthcheck [url]` (used by `HEALTHCHECK`, since the image has no curl) and `curral install-extensions --extension-dir DIR names...`.

The example credentials are public. The optional `tls` profile also binds to
loopback by default. See [publishing with your own configuration](authentication.md#publishing-the-repositorys-compose-stack)
for `CURRAL_CONFIG_DIR` and `CURRAL_TLS_BIND`.

The `-agent` image (`docker build --target agent .`, published as
`vX.Y.Z-agent` and `latest-agent`) holds curral built with the chat agent
(`-tags agent`) and adds Node, Pi and the chart extension for `--agent`; it
is not distroless. The default image and the release binaries are built
without the agent and refuse `--agent`. See
[Built-in chat agent](agent.md#container-image).

For a production deployment behind Caddy with automatic TLS, see
[deploy/README.md](../deploy/README.md).

## Build

Requires Go 1.27.5+ and a C compiler (cgo, because of DuckDB).

```sh
go build -tags duckdb_arrow -ldflags "-s -w" -o bin/curral ./cmd/curral
go test -tags duckdb_arrow ./...
```

The `duckdb_arrow` tag enables Arrow IPC output and is used by the Docker image
and CI. Without it the build works the same, but `format: arrow` responds 400.

See also: [API](api.md) · [Authentication](authentication.md) · [Authorization](authorization.md) · [Security](security.md) · [Operations](operations.md)
