# Experimental SQL gateway

Start with one `curral gateway` and multiple `curral worker` processes to run
independent HTTP, [Flight SQL](sql-gateway-flight.md) and
[MCP](agents.md#mcp-on-a-gateway) reads concurrently.
Each SQL statement runs on one worker.
The optional [partition pilot](#partition-jobs) combines multiple statements
for a named batch aggregate.
The gateway authenticates callers and reserves capacity. The worker
inspects and authorizes SQL, applies filters and masks, and streams the
response back through the gateway. Keep using `curral serve` for the
standalone API, writes or remote catalogs.

For a file-based deployment, [generate gateway and worker profiles](settings.md#gateway-and-workers).
Choose [shared workload reservations](sql-workloads.md) for dashboards,
ETL and agents, or [dedicated workers](settings.md#dedicated-workers-and-quotas)
for physical separation. Existing flag-based commands remain supported.

## Before starting

- Use the **same executable** on all nodes. Use the same users, ordered
  policy files, row filters, identity mappings and shared limits. Use
  uniform engine settings or the same [per-worker map](#heterogeneous-workers).
  Supply policy files individually. The cluster checks a revision derived
  from the executable, configuration and snapshot contents.
- Use trusted, immutable DuckDB snapshots. Create each file offline, close
  the writer cleanly and check that no WAL remains. Mount the snapshot
  read-only for the lifetime of the pool. Every process, including the
  gateway, reads each file in full at startup to verify its digest. Identical
  copies can have different local paths. Allow for this cost during rollouts.
- Use a private cluster CA. Each worker needs a server certificate whose
  DNS SAN matches the exact hostname in its HTTPS origin. The gateway needs
  a client certificate with the exact DNS SAN configured on every worker
  via `--gateway-name`. Restrict access to the gateway key. Workers trust the
  authenticated gateway to assert caller identities.
- The gateway requires separate public TLS credentials (`--tls-cert`,
  `--tls-key`) outside loopback. Keep private listeners off public networks.
  Synchronize clocks for request deadlines. Give each process a separate
  writable audit destination and each worker space for temporary files.

## Start two workers on one host

The example assumes a snapshot with a `main.orders` table. Save the following
as `catalog.yaml` and adjust the file path.

```yaml
databases:
  - name: sales
    path: /srv/snapshots/sales.duckdb
    options: { READ_ONLY: true }
default: sales
```

Use your [users file](authentication.md) and [policy](authorization.md).
For the commands below, use server certificates for `localhost` and a client
certificate for `gateway.test`. Start each command in its own terminal in
the same directory. Start the gateway last.

```sh
curral worker --worker-id a --listen 127.0.0.1:9441 --max-concurrency 2 \
  --gateway-name gateway.test --cluster-ca ca.pem \
  --cluster-cert a.pem --cluster-key a.key --audit-log a.jsonl \
  --catalog catalog.yaml --users users.yaml --policy policy.rego

curral worker --worker-id b --listen 127.0.0.1:9442 --max-concurrency 2 \
  --gateway-name gateway.test --cluster-ca ca.pem \
  --cluster-cert b.pem --cluster-key b.key --audit-log b.jsonl \
  --catalog catalog.yaml --users users.yaml --policy policy.rego

curral gateway --listen 127.0.0.1:8080 \
  --worker a=https://localhost:9441 --worker b=https://localhost:9442 \
  --cluster-ca ca.pem --cluster-cert gateway.pem --cluster-key gateway.key \
  --audit-log gateway.jsonl --catalog catalog.yaml --users users.yaml --policy policy.rego
```

Worker IDs and origins must be unique. Use explicit ports and DNS names
in origins. With static `--worker` entries, the gateway waits for every
configured worker to pass registration at startup. Check readiness and
query with an authorized account.

```sh
curl --fail http://127.0.0.1:8080/readyz
curl --fail-with-body -u analyst http://127.0.0.1:8080/v1/query \
  -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT count(*) AS n FROM sales.main.orders"}'
```

## Dedicated worker pools

For separate worker processes per class, append these arguments to the
two workers **and** gateway above. Copy the [sample routing module](../deploy/cluster/pools.rego)
alongside your existing policy. It assigns the interactive role to worker
`a` and routes everyone else to `b`. Set the role in your trusted identity
configuration. The original SQL authorization, row filters and masks still
apply on both workers.

```sh
  --pool-worker interactive=a --pool-worker batch=b \
  --policy pools.rego --policy-pool-query data.curral.pool \
  --threads 1 --memory-limit 128MiB --max-temp-size 1GiB \
  --max-concurrency-per-user 2 --max-concurrency-per-actor 4 \
  --policy-limits-query data.curral.limits
```

Use each ID once, including any standby IDs for dynamic inventory. Include
both classes. Use the same spelling of resource sizes on every process.
Omit `--interactive-principal`, `--interactive-slots` and `--batch-slots`.
Queue settings and the gateway identity cap below remain optional.
Capacity stays in its assigned class even when idle. Check
`curral_gateway_pool_capacity{class="interactive"}` and its batch counterpart.
Readiness stays positive with one healthy class, while a missing class sets
`curral_gateway_degraded` and receives 503.

The decision must yield a single string, `interactive` or `batch`. A missing
or invalid decision returns 403. Both processes evaluate the authenticated
`user`, `auth_method`, `issuer`, `roles`, key `attributes`, delegation
`actor` and `identity` when present, and `operation` (`query`, `schema` or
`databases`). SQL, public headers and audit-only caller context are excluded.
Use deterministic rules. Limit expensive work even for dashboard credentials.
For example, a limits rule in the same Rego package can cap execution time
and concurrent reads of a resolved table.

```rego
limits := {"timeout": "2s", "max_concurrency": 2, "concurrency_group": "orders"} if {
    "sales.main.orders" in input.tables
}
```

By default one gateway enforces the user limit alongside any API key and
delegating actor caps. Delegated subjects are scoped to their actor. A
shared policy group can span actors, operations and both pools. Admission
charges stay active through completion even when inspection adds a new
group. A statement-specific concurrency rule adds a private round trip.
See the [quota protocol](sql-gateway-contract.md#private-quota-decision).

The engine limits above apply to each process. The memory setting covers
DuckDB's managed memory, and the temporary limit covers DuckDB spill.
Set OS limits separately for whole-process memory and CPU. The
[Linux reference host](../deploy/scale/README.md#run-two-dedicated-pools)
applies and verifies separate cgroups and coordinates revision changes.
Disk bandwidth and network throughput still depend on the host.

## Heterogeneous workers

Use a dedicated pool map with different DuckDB budgets for each worker.
A worker still serves exactly one authorized class. The example below
keeps interactive capacity separate and gives the batch pool three sizes.
For a rollout, provision the additional IDs, certificates and origins first.
Use these arguments on the gateway and **every** worker in place of the
dedicated pool example above, keeping the same SQL policy and quotas.

```sh
  --pool-worker interactive=a --pool-worker batch=b \
  --pool-worker batch=c --pool-worker batch=d \
  --worker-resources a=1:128:64 --worker-resources b=1:256:128 \
  --worker-resources c=2:512:256 --worker-resources d=4:1024:512 \
  --policy pools.rego --policy-pool-query data.curral.pool \
  --max-concurrency-per-user 2 --max-concurrency-per-actor 4 \
  --policy-limits-query data.curral.limits
```

Each entry is `ID=THREADS:MEMORY_MIB:TEMP_MIB`. Use positive decimal
integers, up to 65,535 threads and 2,147,483,647 MiB for each size. Those
are parsing limits. Size workers to the available resources, leaving room
for the OS, connections and unmanaged allocations. The memory and spill
budgets apply to the whole DuckDB instance. Set `--max-concurrency` on
each worker separately. Start with one slot for each batch worker in this
example. Set OS CPU and memory limits independently.

Include each pool ID exactly once, even offline standbys. Remove `--threads`,
`--memory-limit`, `--max-temp-size` and their environment equivalents from all
processes. Alternatively set `CURRAL_WORKER_RESOURCES` to the comma-separated
entries. Every process checks the same complete map. Changing any budget
requires a coordinated revision change. Editing the dynamic inventory can
only add or drain IDs with predeclared profiles.

### Enable placement by capacity

1. Run the heterogeneous cluster with the default `--routing-mode off`.
   Record the per-class latency, refusals and audited worker distribution.
2. Restart the gateway with `--routing-mode capacity-shadow` and a loopback
   listener such as `--metrics-listen 127.0.0.1:9091`. Inspect
   `curral_gateway_routing_capacity_total` by `class`, `demand` and `decision`.
   Compare `would_change` with the measured baseline.
3. For a controlled trial switch the gateway to `--routing-mode capacity`.
   Keep the metrics listener. Check `changed`, throughput, errors, admission
   wait and tail latency. The gateway considers the new preference only on
   ties for lowest relative slot occupancy in the authorized pool.
4. Drain and restart the gateway with `--routing-mode off` if the result
   regresses. Keep the resource map unchanged. The workers can stay up.

The estimate uses the last three consistent executions for a query shape
and principal. Light reads favor smaller budgets per slot. Heavy reads
favor larger ones. A cold or uncertain estimate keeps rotation. Demand
does not reserve memory, predict a minimum size or prevent a large query
from reaching a small worker. A failed query is never retried automatically.
See the [decision rules](sql-gateway-contract.md#routing-history) and
[local measurements](sql-gateway-capacity.md).

### Enable adaptive routing

Start with the [capacity comparison](#enable-placement-by-capacity).
Keep the same complete resource map and dedicated pools. Give each worker
its own Linux cgroup v2 with finite CPU and memory limits. Shared cgroups
measure all their processes together. Account for DuckDB, other allocations
and page cache when sizing the memory limit.

1. Start workers with `--worker-telemetry` or `CURRAL_WORKER_TELEMETRY=true`.
   Allow the sampler to observe two readings and the gateway to refresh.
   The flag has no effect on the revision. Follow the usual drain and
   [membership](#change-workers-without-restarting-the-gateway) rules for restarts.
2. With `--metrics-listen 127.0.0.1:9091` on the gateway, check
   `curral_gateway_worker_pressure_valid{worker="batch-2"}` for every
   deployed ID. A zero means that the gateway has no usable reading.
   Fresh observations also expose gauges with the prefix
   `curral_gateway_worker_` and suffixes `cpu_ratio`, `memory_ratio`,
   `memory_headroom_bytes`, `spill_bytes`, `spill_ratio` and `pressure_hot`.
3. Run `--routing-mode adaptive-shadow` to keep normal rotation and
   observe `curral_gateway_routing_adaptive_total`. The `decision` label
   compares the preference with rotation. The `pressure` label compares
   against static capacity ranking. `avoided` means pressure changed the
   preferred worker, even when rotation would select that worker anyway.
   `mixed` means pressure narrowed the candidates but kept the same
   preference. `balanced` covers uniform states, including a single peer.
   `unavailable` uses the static ranking. `skipped` covers missing or
   invalidated history.
4. Try `--routing-mode adaptive` in a controlled window. Compare deadline
   misses, refusals, tail latency and audited placements with `capacity`
   during saturation and recovery. Return to `capacity` to ignore pressure
   or `off` to use normal rotation. Drain and restart the gateway when
   changing modes.

The thresholds are experimental. A worker may still receive work above
a threshold. Memory headroom measures distance to the local cgroup limit.
Spill counts logical file sizes and can miss short peaks. A smaller worker
may take longer or run out of resources. See the [selection rules](sql-gateway-contract.md#routing-history)
and [local experiment](sql-gateway-adaptive.md).

## Partition jobs

The experimental `POST /v1/jobs` endpoint is available only on gateways
started with `--partition-jobs jobs.json` and [dedicated pools](#dedicated-worker-pools).
Add the flag to the gateway command only. Keep identical definitions across
gateways. Supply a trusted regular local file up to 64 KiB, without a final
symlink. Restart to change definitions. Remove the flag and drain the old
gateway to disable the endpoint. Ordinary queries keep their existing route.

For example, to count orders and sum their value in integer cents, save
this definition as `jobs.json`. Use the exact spelling in the catalog.

```json
{
  "jobs": [{
    "name": "orders",
    "database": "sales",
    "schema": "main",
    "table": "orders",
    "key": "id",
    "value": "amount",
    "cuts": [0, 1000000],
    "parallelism": 2
  }]
}
```

```sh
curl --fail-with-body -u batch-user -H 'Content-Type: application/json' \
  -d '{"job":"orders"}' http://127.0.0.1:8080/v1/jobs
```

The request accepts exactly one job name, with a body of at most 1,024 bytes
and no URL parameters. Use the same authentication and delegation headers as
for queries. A successful response for three example rows might be

```json
{"job_id":"1a2b4cd1029f5f931f0cd340e32","partitions":3,"rows_count":"3","values_count":"2","total":"12250"}
```

- Define 1–64 jobs with unique names. Use simple ASCII identifiers of 1–64
  letters, digits or underscores, starting with a letter or underscore.
  Use a stored table without generated columns. Both columns must have
  signed integer types through BIGINT after protection.
- Supply 1–31 strictly increasing signed 64-bit cuts. The first range
  includes NULL keys and values below the first cut. Later ranges include
  the lower bound and exclude the upper bound. The last range is open above.
  Choose cuts for the protected key distribution. An uneven split can leave
  one worker processing most rows. Each worker needs the entire snapshot.
- Set parallelism between 1 and the smaller of 8 and the partition count.
  The gateway limits active jobs to four and reduces parallelism for known
  batch capacity and identity limits. Each fragment takes a real slot and
  all applicable quotas. Other traffic can still exhaust capacity. Use at
  least two batch workers to measure execution across processes.
- The policy must route the identity to `batch` for `query` and allow both
  the [reference SQL and every fragment](../internal/partition/plan.go).
  Require deterministic rules. Each worker verifies the same effective
  limits and protections. The pilot accepts only a narrow
  [subset of filters and masks](../internal/engine/partition_protection.go),
  including quoted boolean columns, integer comparisons on `id` or names
  ending in `_id`, typed null masks and canonical integer masks.
  Unsupported protections cause refusal. Keep the protections in place
  and use the ordinary query endpoint for other expressions.
- `rows_count`, `values_count` and `total` are decimal strings for
  `COUNT(*)`, `COUNT(amount)` and `SUM(amount)` after filters and masks.
  The sum is JSON null if all values are null or the input is empty.
  Counts fit signed 64 bits. Sums use signed 128-bit bounds and exact
  reduction. Inconsistent counts, overflow and incomplete results fail
  the entire job.
- The job runs synchronously. One deadline covers all waves, including
  admission. A disconnect or failure cancels outstanding work. Expect 400
  for malformed input, 401 or 403 for access failures, 404 for an unknown
  job, 429 for quota exhaustion and 503 or 504 for unavailable workers,
  incomplete results or timeouts. No automatic retry or durable job store.
  Treat any incomplete HTTP response as a failed job.

Correlate the gateway `job` event with the public `X-Request-Id`. Join
`dispatch` and worker `query` events by `job_id`, one-based `partition`
and child `request_id`. Check the worker instance and cluster revision.
Dispatch metrics count fragments. Use the parent audit event for elapsed
job time. See the [local experiment](../deploy/scale/PARTITION.md) and
[M7 results](sql-gateway-m7.md) before choosing a workload.
The [M8 decision](sql-gateway-m8.md) keeps joins, sorting, windows and
distinct aggregates on a single worker per SQL request.

## Evaluate routing preferences

The default `--routing-mode off` uses relative occupancy and rotating
ties. To evaluate an alternative on **one gateway**, keep the same
dedicated pool map, immutable release, workers and policies. Add
`--routing-mode shadow --metrics-listen 127.0.0.1:9091` to the gateway
only. Compare `curral_gateway_routing_total` by class and decision with
per-class p99, throughput, refusals and the audited worker distribution.
Shadow records an alternative at admission while preserving normal rotation.
The separate `curral_gateway_routing_cost_shadow_total` simulation never
changes a dispatch in any mode.

For a controlled trial, drain and restart the gateway with
`--routing-mode affinity`. It can reuse the worker from a recent
successful execution only on a tie for lowest relative occupancy.
Every override preserves the skipped turn and the next grant in that pool
uses normal rotation. A previous execution is only a hint that data might
still be warm. All requests go through the same quotas, inspection,
authorization, row filters, masks and audit.

See the [history contract](sql-gateway-contract.md#routing-history),
[reproduction guide](../deploy/scale/ROUTING.md) and
[local results](sql-gateway-m6.md). Revert on concentration,
worse tail latency, increased refusals or lower throughput. Drain the
gateway and restart with `--routing-mode off`. Each process keeps its
own history and loses it at shutdown. A mode change alone needs no new
worker revision. Preserve the existing coordinator epoch during a routine
gateway restart. If the coordinator also changes, follow the full procedure
below.

## Coordinate dedicated pools across gateways

For the in-memory setup below, run exactly one private coordinator for
the release. For persistent coordination and multiple replicas, see
[external etcd](sql-gateway-coordination.md). Issue
its server certificate for the exact DNS name in the HTTPS origin.
Give each trusted gateway its own client key with the agreed client DNS
SAN. Use the same private CA as for worker connections. This example
uses loopback, a private directory and a new epoch file for every boot.

```sh
curral quota-coordinator --listen 127.0.0.1:9537 --gateway-name gateway.test \
  --cluster-ca ca.pem --cluster-cert coordinator.pem --cluster-key coordinator.key \
  --epoch-file release-01.epoch
```

Once the file appears, append these options to **every gateway and worker**
in the dedicated pool example. Keep `--max-active-per-identity` at zero.

```sh
  --quota-coordinator https://localhost:9537 --quota-epoch "$(cat release-01.epoch)"
```

The gateway contacts the coordinator for readiness and quota admission.
Use per-user, API key, actor and policy limits across the fleet. Queue
limits and slot accounting remain local to each gateway. Prefer disjoint
worker inventories under the same complete pool map. With overlapping
inventories, two schedulers can select the same slot and the worker's hard
limit can return 503. Remove a worker from every inventory and confirm
drain on every gateway before stopping it. The [local autoscaler](../deploy/scale/AUTOSCALE.md)
manages a single gateway only.

**Recovery for the in-memory setup.** An unreachable coordinator
or a different boot epoch blocks new admissions. Work already dispatched
can continue. A lost reply or a crashed gateway can leave quota charged
indefinitely. The optional [gateway journal](sql-gateway-recovery.md#gateway-restart-recovery)
can reconcile recorded leases in the original epoch. There is no lease
expiry. If a charge remains stranded and requires a new epoch, follow
the [coordinated recovery procedure](sql-gateway-wave2.md#recuperação-de-cota-retida).
Stop public traffic, drain all surviving gateways, stop all workers and
verify that old processes are gone. Retire the old coordinator, start a
new one with a fresh file, distribute the new epoch, then start the workers
and gateways and check readiness before admitting traffic. Never run two
generations concurrently or put replicas behind the coordinator origin.

## Authenticate snapshot metadata

On a trusted offline machine sign the checked read-only catalog with a
PKCS#8 Ed25519 key. Distribute the public key through a trusted channel
separate from the signed artifact. Keep the private key off serving hosts.

```sh
curral snapshot-manifest --catalog catalog.yaml --private-key signing.pem --manifest release.json
curral snapshot-manifest --public-key trusted.pem --manifest release.json
```

Both commands print the SHA-256 of the signed payload. Verification alone
needs no database files. Compare the digest to the intended release to
detect rollback. Signing requires a new output path. Add
`--snapshot-manifest release.json --snapshot-public-key trusted.pem` to
each gateway to require a match with the locally verified catalog.
Signatures cannot establish freshness or prove which files a worker has.
Every process still hashes the full snapshots. Check `bytes` and
`elapsed_ms` in the startup log for the verification cost.

## Reserve capacity for interactive queries

Add these options to the **gateway only**. Use the actual Basic username
or API key name from your users file. For the example above, the pool has
four slots. One remains available for each class, and both classes can use
the other two.

```sh
  --interactive-principal basic:analyst --interactive-principal api_key:dashboard \
  --interactive-slots 1 --batch-slots 1 --max-active-per-identity 2 \
  --queue-per-class 16 --queue-per-identity 4 --queue-timeout 5s \
  --metrics-listen 127.0.0.1:9091
```

- Only the configured authenticated names get the interactive class.
  All other callers, including OIDC users, enter the batch class. A
  delegating API key owns its classification and budget across all its
  subjects. Worker authorization still evaluates the effective subject.
  Queries, dry runs and metadata listings share the slots. Verify the
  configured names against the users file to avoid reserving idle capacity.
- Reservations remain protected while idle. The scheduler rotates among
  waiting identities within a class and shares contested surplus between
  classes. If healthy capacity falls below the sum of the minima, the
  interactive minimum takes precedence. Batches can stall in this state.
  Already running work keeps its slots. A slot does not guarantee CPU,
  memory, temporary disk or network bandwidth.
- The queue limits and timeout default to zero. Enable all three together.
  Waiting uses memory for the request and the open connection. Size queues
  with `--max-body` and the gateway memory budget in mind. The wait budget
  starts at request arrival. The overall `--query-timeout` includes waiting.
  A disconnected client leaves the queue. Set `--max-active-per-identity`
  separately to limit concurrent executions charged to one principal.
- With queuing enabled, an identity at its active cap can wait within its
  queue limit. An exhausted identity budget returns 429. A full class
  queue, an elapsed queue budget or no eligible workers returns 503. Both
  overload responses include `Retry-After: 1`. An overall deadline reached
  before dispatch returns 504 if the client is still connected.

## Change workers without restarting the gateway

To opt into discovery, replace all `--worker` arguments with
`--worker-file /etc/curral/workers.json`. Protect write access to this
file and its parent directory. An operator or an external controller
maintains the complete list of trusted origins.

```json
{
  "generation": 1,
  "workers": ["a=https://localhost:9441", "b=https://localhost:9442"]
}
```

1. Write a complete replacement file and rename it atomically on the same
   filesystem. Increment the positive generation on every change. Limits
   are 1 MiB and 1,024 workers. Roll back by publishing the old list under
   a new generation. Keep the newest generation on disk across restarts.
2. The gateway checks the file and probes workers every two seconds.
   Invalid, conflicting or older updates leave the last accepted inventory
   in force. A new origin becomes eligible only after mutual TLS, ID,
   protocol and revision checks. A dynamic gateway can start with no
   healthy workers. In this case readiness returns 503.
3. To drain a worker, omit it from the next generation. Use an empty
   `workers` array to drain the entire pool. Allow active requests to
   finish before stopping the worker. A replacement under the same ID
   needs the same capacity and no unresolved reservations for the old
   instance. To resize a worker, drain it and register a new ID.
4. A lost response can leave a slot reserved and the worker quarantined.
   The gateway retries cancellation only against the matching instance.
   If confirmation remains impossible, verify that the original process
   has stopped and restart the gateway under the drain procedure below.
   Instance history is kept for the gateway process lifetime. After 65,536
   distinct instances it refuses new instances until coordinated restart.

## Worker scaling

The [Kubernetes operator](../deploy/kubernetes/README.md) scales each
gateway's dedicated pools through the StatefulSet scale API. Outside
Kubernetes, [start and register workers manually](../deploy/cluster/MANUAL.md)
on Docker or independent machines. Both paths use the
[dynamic inventory](#change-workers-without-restarting-the-gateway).
Running queries stay on their original worker.

The [single-host lab](../deploy/scale/AUTOSCALE.md) exercises scaling
policies for regression tests. Its measurements cover
[adaptive scaling](sql-gateway-autoscaling.md),
[prewarming](sql-gateway-predictive.md) and
[lead calibration](sql-gateway-calibration.md) on shared hardware.

## Observe the gateway

Dedicated pools expose `curral_gateway_inventory_generation` for accepted
generations through 2^53 − 1, plus `curral_gateway_worker_ready{worker="ID"}`
and `curral_gateway_worker_active{worker="ID"}` for every declared ID.
After removing a worker, confirm the new generation, zero readiness and
zero active reservations including uncertain attempts. Missing samples
cannot confirm a drain.

The optional metrics listener accepts a literal loopback IP and port.
Scrape `GET /metrics` locally. Metrics are unauthenticated on that listener.
Track `curral_gateway_ready_workers`, `curral_gateway_capacity` and
`curral_gateway_degraded`. The last gauge reports insufficient healthy
slots for the configured minima. `curral_gateway_active` includes outstanding
reservations even on ineligible workers. `curral_gateway_queued` counts
waiting requests. Both use the `class` label.

`curral_gateway_requests_total` counts attempts that reached admission
by class and final status. `curral_gateway_duration_seconds` measures
admission time (`queue`), elapsed time to the first body write
(`first_byte`) and completion (`total`). A body write at the gateway can
precede receipt by the client. Audit dispatch events carry `workload_class`,
`timing_ms` and, after assignment, `worker_instance`. Use the worker
instance and request ID to correlate executions across restarts.

## Enable encrypted spill for larger reads

DuckDB may need temporary files for large sorts and joins. In the tested
DuckDB 2.0.1 build the default crypto provider cannot write encrypted
temporary files. Queries that require spill can fail even when slots are
available. For these workloads, provision the official signed
`httpfs.duckdb_extension` for your DuckDB version and platform offline.
Verify its provenance and obtain its SHA-256 from your trusted deployment
manifest. Supply both options on the gateway and every worker.

```sh
  --spill-httpfs /srv/curral/extensions/httpfs.duckdb_extension \
  --spill-httpfs-sha256 "$APPROVED_HTTPFS_SHA256"
```

The file must be local and at most 128 MiB. All nodes verify the digest
and include it in the cluster revision. Workers load a private copy during
startup. This option retains temporary file encryption, locked settings
and disabled external access. It does not enable remote catalogs or SQL
extension installation. Use a private writable `--temp-dir` on each
worker, budget disk space with `--max-temp-size` and set an appropriate
`--memory-limit` on all nodes. Allow loading a native library from the
process configuration staging directory under `TMPDIR`.

## Behavior and limits

- Keep the existing [HTTP request format](api.md) for `POST /v1/query`,
  including `dry_run`, and `GET /v1/schema`, `/v1/databases` and
  `/v1/capabilities`. Public probes are `/healthz` and `/readyz`. All
  worker routes, including probes, require mutual TLS. Enable `POST /mcp`
  on the existing gateway HTTP listener with `--mcp`. Flight SQL uses its
  own optional gateway port. Documents and built-in chat require standalone.
- The initial pool accepts local read-only DuckDB files. Omit catalog
  initialization SQL, secrets, catalog extensions, settings and remote storage.
  Workers require a native SELECT and open a read-only transaction.
  EXPLAIN ANALYZE is outside this interface. The worker blocks known calls
  with side effects, including calls through stored macros and views. Review
  snapshot definitions and protection SQL before deployment. The guard
  cannot establish the purity of arbitrary scalar functions.
  Apply read policies even when the snapshot is mounted read-only.
  If using a mask salt, pass the same `--mask-salt-file` and a matching
  lowercase `--mask-salt-sha256` digest of the effective salt on each node.
- Configure capacity with `--max-concurrency` on each worker. The gateway
  chooses the lowest fraction of occupied slots, rotating ties. A slow
  response can keep a slot occupied. By default, excess requests receive
  HTTP 503 immediately. Queues belong to one gateway. Per-user, per-actor,
  per-key and policy limits require dedicated pools. Configure the
  [coordinator](#coordinate-dedicated-pools-across-gateways) to share them.
- The cluster uses hash-only SQL audit. Correlate dispatch and execution
  events by `request_id`, `worker_id` and `cluster_revision`. The gateway
  does not replay dispatched requests. Discard partial responses on
  transport errors. An unconfirmed cancellation can quarantine a worker.
- Arrow IPC clears fixed-width NULL slots, including packed booleans.
  Dense unions, list views and run-end encoded arrays are unsupported in
  the shared IPC and Flight writer. Discard interrupted streams.
- Static membership, admission rules, policies, snapshot versions and
  certificate rotation require a coordinated restart. Stop new
  traffic, send SIGTERM to the gateway, allow it to drain, then shut down
  the workers. Confirm the old processes have stopped before restarting
  the pool or returning traffic to a standalone endpoint.

## Integration fixture

The [CLI integration suite](../cmd/curral/cluster_e2e_test.go) creates its
own temporary snapshots, credentials and certificates. From the repository
root, run the following at the integration milestone with Python 3 available
to include the bundled client's HTTP checks.

```sh
CURRAL_CLUSTER_PYTHON=1 go test -tags duckdb_arrow -count=1 -run '^TestClusterCLI$' ./cmd/curral
```

Set `CURRAL_CLUSTER_MIXED_LOAD=1` as well and use `-run '^TestCluster(CLI|M3|M4|M5)$'`
to exercise occupied streams, bounded queues, overload, recovery after a
disconnect, class metrics, inventory updates and two gateways sharing a
coordinator through a restart. The slow reader test
assumes a 32 MiB response exceeds the combined socket buffers on loopback.
It measures admission under backpressure. A CPU-intensive workload needs
its own measurement.

See the [internal protocol](sql-gateway-contract.md) for the trust model
and the [local comparison](../deploy/scale/README.md#compare-the-native-gateway)
for a repeatable benchmark against standalone and Caddy.
