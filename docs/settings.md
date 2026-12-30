# Configure Curral with YAML

Start with one service directory per process. Keep access rules, connections
and add-ons in their own files. Use `curral.yaml` to select them and size the
service. A standalone deployment needs no inventory, cluster credentials or
Kubernetes components.

| Task | Start here |
|---|---|
| Look up any setting, type, default, flag or environment variable | [Settings reference](settings-reference.md) |
| Rehearse deployment and rollback locally | [Validation procedure](settings-validation.md) |
| Configure databases, storage and extensions | [Catalog guide](configuration.md#catalog) |
| Configure logins and access | [Authentication](authentication.md) and [authorization](authorization.md) |
| Reserve shared capacity for dashboards, ETL and AI clients | [Gateway workloads](sql-workloads.md) |
| Configure optional features | [Semantic documents](documents.md) and [built-in agent](agent.md) |
| Deploy Kubernetes worker pools | [Chart values and upgrades](../charts/curral/README.md) |

## First local query

Use a new, private directory. With the binary on your PATH, run

```sh
curral init --dir ./analytics
cd analytics
curral config show --config curral.yaml
curral doctor --config curral.yaml
curral serve --config curral.yaml
```

In a second terminal, run the following. At the prompt, enter the generated
password from `analytics/.credentials/reader.password`. Store it in a password
manager and remove the file. The account hash stays in `users.yaml`.

```sh
curl --fail --user reader http://127.0.0.1:8080/v1/query \
  -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT * FROM orders ORDER BY id"}'
```

Expect two rows with amounts 25 and 40. Each restart creates a fresh
in-memory demo. Replace the catalog before relying on persistent data.
The sample reader policy permits reads of `sales.main.orders` and denies
writes. An account, a policy grant and a reservation have separate purposes.

## Directory layout

```text
analytics/
├── curral.yaml                 # process settings and references
├── catalog.yaml                # DuckDB connections and initialization
├── users.yaml                  # password hashes, key hashes and role mappings
├── policies/
│   ├── policy.rego             # authorization decisions
│   └── roles.yaml              # policy data
├── addons/
│   ├── documents.yaml          # semantic store, validation and search
│   └── agent.yaml              # model, channels and sessions
└── .credentials/               # first-use password, remove after transfer
```

`curral init` defaults to the standalone profile and the current directory.
It refuses to overwrite managed files or reuse managed subdirectories.
Generate updates in a separate directory and compare before rolling them out.
The [embedded templates](../examples/init/) are also the examples used by CI.

### A complete standalone file

```yaml
version: 1
mode: serve
catalog: catalog.yaml
auth:
  users: users.yaml
authorization:
  policies: [policies/policy.rego, policies/roles.yaml]
server:
  listen: 127.0.0.1:8080
engine:
  threads: 2
  memoryLimit: 512MB
limits:
  maxConcurrency: 2
  queryTimeout: 30s
audit:
  destination: "-"
addons:
  documents:
    enabled: false
    config: addons/documents.yaml
  agent:
    enabled: false
    config: addons/agent.yaml
```

Each `policies` entry is one `--policy`, in order. A policy can load JSON or
YAML data. Keep the top-level data keys the Rego module expects. For example,
the generated module reads `data.roles`. Keep the existing `roles.json` if
it already supplies that object. `authorization.rowFilters` accepts a
separate [row filter file](../examples/rls.yaml).

## Loading and overrides

1. Explicit CLI flags win, including explicit false and zero values.
2. An environment variable such as `CURRAL_THREADS` overrides the file.
3. Service and enabled add-on files supply the remaining values.
4. Unset options keep the defaults of the selected binary and command.

Lists replace lower-priority lists in full. With
`CURRAL_POLICY=policy.rego,roles.yaml`, passing just `--policy extra.rego`
loads only `extra.rego`. A policy override must include all modules and
data needed by the service. Use `curral config show` to inspect the result.

```sh
CURRAL_THREADS=4 curral config show --config curral.yaml --threads 6
CURRAL_CONFIG=/etc/curral/curral.yaml curral check
```

Select the file with `--config PATH` or `CURRAL_CONFIG`. A bare service
command without `CURRAL_CATALOG` also checks `/etc/curral/curral.yaml`.
The current directory is never searched implicitly. Specify the file when
adding CLI overrides. Existing flags and environment-only deployments remain
supported. The standalone Docker image sets `CURRAL_LISTEN`, which wins over
the file. Publish only the intended container ports.

Use a single YAML mapping up to 1 MiB, `version: 1`, exact case-sensitive keys,
and `mode: serve`, `gateway`, `worker` or `quota-coordinator`. Only standalone
can omit the mode. Unknown keys, duplicate keys, aliases and a mismatched
mode fail startup. Use numeric sizes where specified, DuckDB strings such
as `512MiB` for engine sizes, durations such as `250ms` or `2m`, and
`true` or `false` for switches. Quote string options such as `"off"`.
Omit unused lists. Each service accepts only its own settings.

File references in the service YAML resolve beside that file. A path in
`addons/documents.yaml` resolves beside **documents.yaml**. CLI and environment
paths retain the process working directory. Database paths inside the
catalog keep [catalog semantics](configuration.md). Use absolute mount paths
or explicit catalog environment references when deploying. The service file
does not interpolate shell variables. The catalog and agent retain their
own documented substitution rules.

Keep private keys, passwords, salts and provider credentials outside source
control. Prefer `authorization.maskSaltFile` or `CURRAL_MASK_SALT`. Supply
`CURRAL_JEV_KEY` only when external reranking is intended. Store credentials
in mounted private files or a secret manager. Avoid packaging generated
deployments in image build contexts.

## Gateway and workers

Use the gateway for concurrent HTTP, [MCP](agents.md#mcp-on-a-gateway) or [Flight SQL](sql-gateway-flight.md)
reads over identical, immutable DuckDB snapshots. One ordinary statement
executes on one worker. Use standalone for writes, remote catalogs and
built-in add-ons.

```sh
curral init --profile gateway --dir ./edge
curral init --profile worker --dir ./node-a
```

To use both optional interfaces, merge these keys into the existing
`gateway` mapping in `edge/curral.yaml`. Keep the discovery and workload
settings. MCP shares the public HTTP port. Flight SQL needs an Arrow build
and its own TCP port. Both are disabled by default.

```yaml
gateway:
  mcp: true
  flight:
    listen: 127.0.0.1:31337
```

For standalone use `server.mcp` and `flight.listen`. Workers accept neither
public interface. On Kubernetes, use the [chart values](../charts/curral/README.md)
`gateway.mcp` and `gateway.flightPort` to configure the application release.

The [gateway](../examples/init/gateway/curral.yaml) and
[worker](../examples/init/worker/curral.yaml) examples form one loopback
pair. Provision the following before checking the services.

1. Install the same binary everywhere. Copy the gateway's `users.yaml` to
   the worker in place of its empty placeholder. Keep the ordered policy
   files identical. Replicate the same snapshot from a cleanly closed writer
   at the path in each catalog. The sample expects `sales.main.orders`.
2. Supply `tls/ca.pem` on both nodes. Give the worker its own server key and
   certificate for `localhost`, and the gateway a client pair for `gateway.test`
   and a distinct public server pair for `localhost`. Use real private DNS
   names on separate machines. See the [TLS requirements](sql-gateway.md#before-starting).
3. Review `gateway.discovery`, `gateway.queue` and [`gateway.workloads`](sql-workloads.md).
   Use the worker's `limits.maxConcurrency` to size each node. Each process
   needs a writable audit destination. Allow worker spill space separately.

```sh
curral doctor --config node-a/curral.yaml
curral doctor --config edge/curral.yaml
curral worker --config node-a/curral.yaml
# In another terminal
curral gateway --config edge/curral.yaml
```

For dynamic discovery use `gateway.discovery: {type: file, path: cluster/workers.json}`.
Publish a complete inventory atomically under a strictly increasing generation.
Use [manual membership](../deploy/cluster/MANUAL.md) to add and drain machines
or Docker containers. For a static set use the following instead. All static
workers must register at startup.

```yaml
gateway:
  discovery:
    type: static
    workers: ["a=https://a.internal:9443", "b=https://b.internal:9443"]
```

### Dedicated workers and quotas

Use dedicated pools to separate heavy scans from latency-sensitive work.
Remove `gateway.workloads` and legacy slot reservations. Add the following
routing and pool sections on **both** gateway and workers, retaining
discovery only on the gateway. Add [pools.rego](../deploy/cluster/pools.rego)
to the policy list everywhere. Grant the trusted `interactive` role only
where intended. The example rule sends other callers to `batch`.

```yaml
gateway:
  routing:
    policy: data.curral.pool
  pools:
    interactive:
      workers: [a]
    batch:
      workers: [b]
    resources: ["a=2:512:1024", "b=4:2048:4096"]
```

Each resource entry is `id=threads:memoryMiB:tempMiB`. Remove global
`engine.threads`, `engine.memoryLimit` and `engine.maxTempSize` when using
the map. Alternatively omit the map and set all three positive engine
limits on every node. Declare all planned IDs, including spare capacity.
Changing a binding requires rolling out a new shared revision. A class
with no healthy worker cannot serve new requests. See [routing and
capacity](sql-gateway.md) for affinity, telemetry, admission and experiments.

For multiple gateways use [coordinated quotas](sql-gateway-coordination.md).
Each gateway owns independent workers. Run the coordinator first, protect
its private address with cluster TLS, and supply the published epoch as
`cluster.quota.epoch` and its HTTPS origin as `cluster.quota.coordinator`
where shared quotas are used. An example coordinator service file follows.

```yaml
version: 1
mode: quota-coordinator
quota:
  listen: "10.0.0.10:9537"
  gatewayName: gateway.internal
  epochFile: /var/lib/curral/epoch/current
cluster:
  tls: {ca: tls/ca.pem, cert: tls/quota.pem, key: tls/quota.key}
```

Choose the [etcd option](../charts/curral/README.md#external-etcd) for
persistent state. Initialize the ledger separately. Protect the epoch
publication, gateway journal and worker fence files as runtime state.
See [recovery](sql-gateway-recovery.md) before enabling these options.

## Kubernetes

```sh
curral init --profile kubernetes --dir analytics-k8s
helm lint charts/curral -f analytics-k8s/values.yaml
helm template curral charts/curral -n analytics -f analytics-k8s/values.yaml
```

Set the two image references and provision the required TLS, snapshot and
audit storage from the [chart guide](../charts/curral/README.md). Add the public
CA certificate to `config/ca.pem`. Create the config Secret from `config/`
only. Never include the password directory. Use the generated values file
for topology, resource limits, queueing, worker concurrency and autoscaling.
The chart passes these to the binary as higher-priority flags.

The generated profile turns on `config.serviceFiles`. Its `config/gateway.yaml`
and `config/worker.yaml` use this same service format for extra settings,
such as logging, that Helm leaves to the service. Both default to JSON logs.
Existing releases default to `serviceFiles: false`. Use `config.policyData`
for additional role files. The operator maintains its own inventory. The
chart uses dedicated interactive and batch pools. Shared workload reservations
cannot be mixed with that topology.

Only Kubernetes scales worker Pods automatically. Set
`workers.<class>.autoscaling.enabled: false` to pin that pool to its minimum.
Bounds apply per gateway. Two gateways with both minima at one require four
workers. Plan for available node capacity separately. Keep competing
autoscalers off the same StatefulSets.

## Validation, rollout and recovery

| Command | Scope |
|---|---|
| `curral config show --config PATH` | Prints merged flag values and defaults. Hides direct secret values and sensitive URLs. Paths and account names may still be visible. |
| `curral check --config PATH` | Runs service validation without binding listeners. Standalone opens the catalog, runs trusted initialization SQL and can create the documents directory. Cluster checks read snapshots and local TLS inputs. |
| `curral doctor --config PATH` | Adds listener, certificate and output checks. Probes file creation with a temporary file in relevant output directories. Does not prove remote readiness, available ports or capacity. |
| `curral config schema` | Emits the service JSON Schema for editor integration. |

Use [the schemas](../schemas/) for editor validation. Run checks against trusted
inputs under the actual service identity. Test `/healthz` on standalone or
`/readyz` on the gateway and run an authorized query after rollout. Check
audit storage and queue metrics. Restore the previous complete revision on
failure. Publish a newer generation when reverting a manual inventory.

Restart after changing service settings or the documents add-on configuration.
Standalone can [reload selected referenced files](configuration.md) on SIGHUP.
Cluster policy, capacity and snapshot changes require a coordinated revision.
For a clean install with generated files, use
[`make lab-up lab-profile lab-status`](../deploy/lab/README.md#validar-o-perfil-gerado-pelo-cli)
in a dedicated local instance. Follow the lab teardown steps afterwards.
