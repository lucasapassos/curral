# curral

[![ci](https://github.com/lucasapassos/curral/actions/workflows/ci.yml/badge.svg)](https://github.com/lucasapassos/curral/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/lucasapassos/curral)](https://github.com/lucasapassos/curral/releases)
[![docker](https://img.shields.io/docker/pulls/lucasapassos/curral)](https://hub.docker.com/r/lucasapassos/curral)
[![license](https://img.shields.io/github/license/lucasapassos/curral)](LICENSE)

**A secure SQL gateway for DuckDB.** curral puts your DuckDB databases and
Iceberg lakes behind an HTTP API, with authentication, a policy that decides
what each user may read or write, row-level security and column masking.

*Curral* is Portuguese for "corral": the place where you keep the herd in and
decide who gets through the gate.

```
client ──HTTP──▶ curral
                  ├─ authenticate      Basic (bcrypt) · API keys · OIDC/JWT
                  ├─ queue             global and per-user concurrency limits
                  ├─ inspect           DuckDB's own planner: statement type, tables read and written
                  ├─ authorize         embedded OPA policy (Rego) → allow / deny
                  ├─ protect           rewrite the query with row filters and column masks
                  └─ execute & stream  JSON · CSV · NDJSON · Arrow IPC
```

## Why curral?

DuckDB is a great engine, but it has no users, no permissions and no network
protocol. Sharing a DuckDB file or an Iceberg lake usually means either
handing out raw storage credentials or building a custom API per use case.
curral is the missing layer in between:

- **One binary, no moving parts.** DuckDB is embedded; databases and
  catalogs declared in a config file are attached at startup.
- **Policy as code.** Access rules are written in [Rego](https://www.openpolicyagent.org/docs/latest/policy-language/)
  and evaluated by an embedded OPA. The policy sees the base tables each
  statement *really* reads (views, CTEs and joins included), taken from
  DuckDB's own planner rather than a regex.
- **Row-level security and column masking.** Each user sees only their rows,
  and sensitive columns arrive masked, enforced by rewriting the query before
  it runs, so filters and joins cannot be used to guess hidden values.
- **Works with your lake.** Anything DuckDB can `ATTACH`: DuckDB files,
  Iceberg REST catalogs (including Cloudflare R2 Data Catalog, with a
  built-in metadata cache), Postgres, S3…
- **Built for production.** TLS, brute-force lockout, per-user and per-role
  limits, a fail-closed JSONL audit log, Prometheus metrics and hot reload
  with `SIGHUP`.
- **Friendly to tools and AI agents.** `GET /v1/schema` lists only what the
  caller may query, `dry_run` explains a policy decision without executing
  anything, semantic documents tell agents what the tables mean, the server
  hands out its own agent skill at `GET /skill`, Arrow output streams
  straight into pandas, polars or DuckDB, and an optional Flight SQL port
  lets DBeaver, DataGrip and ADBC clients connect under the same rules.
- **A chat agent built in.** With `--agent`, people ask questions in Slack
  or Telegram and an agent answers with SQL and charts, running every query
  as the person who asked, read-only, under their policy, row filters and
  masks; documentation it proposes is saved only when a person approves it.
  It is a build-time option: the `-agent` image, or `go build -tags agent`;
  the default binary and image do not contain it.

## Quickstart

With a local Curral binary, start a private demo with two order rows and
a generated reader password. See [your first query](docs/settings.md#first-local-query)
and [the settings reference](docs/settings-reference.md).

```sh
curral init --dir analytics
curral doctor --config analytics/curral.yaml
curral serve --config analytics/curral.yaml
```

### Docker with the repository examples

Run curral with the example configuration (two local DuckDB databases and
three users: `admin`, `analyst` and `etl`):

```sh
git clone https://github.com/lucasapassos/curral && cd curral

docker run --rm -p 127.0.0.1:8080:8080 \
  -v "$PWD/examples:/etc/curral:ro" -e CURRAL_DATA=/var/lib/curral \
  lucasapassos/curral serve \
    --catalog /etc/curral/catalog.yaml \
    --users   /etc/curral/users.yaml \
    --policy  /etc/curral/policy.rego --policy /etc/curral/roles.json
```

In another terminal, create a table as `admin` and read it as `analyst`:

```sh
curl -u admin:admin-pw localhost:8080/v1/query \
  -d '{"sql": "CREATE TABLE orders AS SELECT range AS id, range * 10 AS amount FROM range(5)"}'

curl -u analyst:analyst-pw 'localhost:8080/v1/query?format=csv' \
  -d '{"sql": "SELECT * FROM orders"}'
```

The analyst can read but not write. Ask the policy why, without running
anything:

```sh
curl -u analyst:analyst-pw localhost:8080/v1/query \
  -d '{"sql": "DELETE FROM orders", "dry_run": true}'
# {"dry_run":true,"decision":"deny","decided_by":"policy","statement_type":"DELETE",
#  "tables":["sales.main.orders"],"targets":["sales.main.orders"], ...}
```

The example passwords and API key are public: never use `examples/users.yaml`
outside local tests.

## Installation

| Option | |
|---|---|
| **Docker** | `docker pull lucasapassos/curral` (linux/amd64 and linux/arm64, distroless, non-root, ~190 MB) |
| **Binary** | Linux amd64/arm64 tarballs (glibc 2.35+) on the [releases page](https://github.com/lucasapassos/curral/releases), with the `httpfs`, `avro` and `iceberg` extensions bundled so it runs offline |
| **From source** | Go 1.27.5+ and a C compiler: `go install -tags duckdb_arrow github.com/lucasapassos/curral/cmd/curral@latest` |

With the release tarball, point curral at the bundled extensions:

```sh
tar xzf curral_vX.Y.Z_linux_amd64.tar.gz && cd curral_vX.Y.Z_linux_amd64
./curral serve --extension-dir ./extensions --catalog ... --users ... --policy ...
```

## Querying

**HTTP.** One statement per `POST /v1/query`; parameters are bound
server-side:

```sh
curl -u analyst:analyst-pw localhost:8080/v1/query \
  -d '{"sql": "SELECT * FROM orders WHERE id = $1", "params": [3], "format": "json"}'
```

**CLI.** The same binary is also a client:

```sh
export CURRAL_URL=http://localhost:8080 CURRAL_USER=analyst CURRAL_PASSWORD=analyst-pw
curral query "SELECT count(*) FROM orders"                  # CSV on stdout
curral query -f arrow -o orders.arrow "SELECT * FROM orders"
```

**Python.** A single-file client in [`clients/python`](clients/python):

```python
from curral import Client
c = Client("http://localhost:8080", user="analyst", password="analyst-pw")
df = c.query("SELECT * FROM orders").to_pandas()   # Arrow under the hood
```

**Database IDEs.** With `--flight-listen :31337`, DBeaver and DataGrip
connect through the Arrow Flight SQL JDBC driver
(`jdbc:arrow-flight-sql://localhost:31337?useEncryption=false`), browse only
what the user may query and run SQL under the same policy; see
[API](docs/api.md#flight-sql-dbeaver-datagrip-jdbc-adbc).

**AI agents.** [`skills/curral`](skills/curral) is an agent skill (Claude
Code, Codex, Hermes, OpenClaw, omp...) that teaches an assistant to discover
the schema, read the semantic documents, validate with `dry_run` and query
within its permissions, without the credentials ever passing through the
conversation. Every server also describes itself and hands out the skill's
documentation, so an agent needs nothing but the URL:

```sh
curl -s http://localhost:8080/        # endpoints, authentication and the command that installs the skill
```

See [AI agents](docs/agents.md).

## Trusted service delegation

A trusted service can query on behalf of its own users: the policy, row
filters and masks then apply to the effective identity it names, never to
its API key. See [execution delegation](docs/delegation.md).

## Writing a policy

The policy receives what the statement does and returns `allow`:

```rego
package curral
import rego.v1

default allow := false

allow if "admin" in input.roles

allow if {
	"analyst" in input.roles
	input.resolved
	input.statement_type == "SELECT"
	every t in input.tables { startswith(t, "sales.") }
}
```

Optional rules add per-role limits (timeout, max rows, concurrency) and
column masks; a separate file defines row filters. See
[`examples/policy.rego`](examples/policy.rego) for a complete role-based
model and [docs/authorization.md](docs/authorization.md) for every input
field.

## Connecting a lake

The catalog file declares extensions, secrets and databases. Values can come
from the environment, and a missing variable aborts startup:

```yaml
extensions: [httpfs, iceberg]
secrets:
  - name: lake_catalog
    type: iceberg
    params: { TOKEN: "${LAKE_TOKEN}" }
databases:
  - name: lake
    path: ${LAKE_WAREHOUSE}
    schema: analytics
    cache_ttl: 30s          # cache catalog metadata: ~8 ms instead of 250–900 ms per query on R2
    options: { TYPE: iceberg, SECRET: lake_catalog, ENDPOINT: "${LAKE_CATALOG_URI}" }
```

[`docker-compose.yml`](docker-compose.yml) runs curral against a Cloudflare
R2 Data Catalog, and [`deploy/`](deploy) shows a production setup with Caddy
and automatic HTTPS.

## Documentation

| | |
|---|---|
| [YAML deployment profiles](docs/settings.md) | generate a standalone, gateway, worker or Kubernetes installation and [look up settings](docs/settings-reference.md) |
| [Workload reservations](docs/sql-workloads.md) | configure dashboard, ETL and agent concurrency on shared workers |
| [Semantic documents](docs/documents.md) | store configuration, schema scope, validation and search |
| [Configuration](docs/configuration.md) | flags, environment variables, catalog file, R2/Iceberg, Docker, reload |
| [Gateway operations](docs/sql-gateway-operations.md) | [manage pools from the CLI](docs/sql-gateway-admin.md), recover worker reservations, share quotas through etcd and route overflow between trusted gateways |
| [Gateway resilience and capacity](docs/sql-gateway-wave1.md) | reproduce local failover drills, isolate gateway shards on Kubernetes and compare scheduled workloads across ten configurations |
| [Gateway recovery and short bursts](docs/sql-gateway-wave2.md) | recover journaled quota leases on Linux and measure Kubernetes prewarming and deferral |
| [Local deployment lab](deploy/lab/README.md) | rehearse Helm installation, worker scaling, monitoring, certificate rotation and recovery on rootless kind |
| [Experimental SQL gateway](docs/sql-gateway.md) | route HTTP, [Flight SQL](docs/sql-gateway-flight.md) and [MCP](docs/agents.md#mcp-on-a-gateway) reads to workers over mutual TLS, dedicate workers by policy, coordinate quotas across gateways and [scale pools on Kubernetes](deploy/kubernetes/README.md) or [manage workers manually](deploy/cluster/MANUAL.md) |
| [API](docs/api.md) | `/v1/query`, `/v1/schema`, formats, errors, dry-run, CLI, Flight SQL for IDEs |
| [Authentication](docs/authentication.md) | users, API keys, OIDC (Keycloak, Auth0, Entra, Google), TLS, brute-force protection |
| [Authorization](docs/authorization.md) | policy input, per-role limits, fairness, row-level security and masking |
| [AI agents](docs/agents.md) | the agent skill, zero-install from the server, installing it in Claude Code, Codex, Hermes, OpenClaw and omp, making a server agent-friendly |
| [Built-in chat agent](docs/agent.md) | Slack and Telegram setup, identity mapping, approving documentation, charts, the `-agent` image |
| [Query logging](docs/logging.md) | [Docker Compose demo](docs/logging.md#try-it-with-docker-compose), exports, SQL history and [Python and JavaScript SSE clients](docs/logging.md#python-and-javascript-clients) |
| [Security](docs/security.md) | built-in guarantees, audit log, how inspection is verified, known limitations |
| [Operations](docs/operations.md) | metrics, alerts, performance, releasing |
| [Deployment](deploy/README.md) | Docker Compose behind Caddy on a single server |

## Status

curral is pre-1.0: the API and configuration may still change between minor
versions, and every change is listed in the [CHANGELOG](CHANGELOG.md).
Security fixes are released as soon as they are ready.

## Contributing

Issues and pull requests are welcome; see [CONTRIBUTING.md](CONTRIBUTING.md).
Please report vulnerabilities privately as described in
[SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE).
