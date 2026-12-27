# M5 horizontal scale and HTTP fault benchmark

The benchmark drives a real Curral HTTP gateway with two dedicated pools.
The local run starts with one interactive and one batch worker. It adds
replicas to both pools by atomically replacing the live `--worker-file`.
The gateway, snapshot, policy, principals, deadlines and per-worker
budgets stay fixed across load steps. Each worker has one slot, one DuckDB
thread, a 128 MiB DuckDB memory limit and a 1 GiB temporary-storage limit.
Scoped mode verifies one CPU of quota, a 768 MiB memory ceiling and zero
swap per worker on cgroup v2. The driver, gateway and workers still share
the host's CPU, storage and network. Use independent worker hosts for
evidence of horizontal capacity.

## Local validation

Use Linux, Python 3.11 or later, OpenSSL, and a Curral binary with the M5
inventory generation, worker active and worker ready metrics. Scoped mode
requires a systemd user session with delegated CPU and memory controllers.
The fault phase uses Linux pidfds.

Run the unit tests from the repository root.

```sh
python3 -B -m unittest discover -s deploy/scale -p 'test_horizontal*.py'
```

Build the exact revision that will run on each node. Add existing build
tags if required by your checkout.

```sh
mkdir -p bin
mise x go@1.27.1 -- go build -o bin/curral ./cmd/curral
```

The first command is a bounded smoke with worker scopes disabled. The
second runs three scoped repetitions with one, two and three replicas
per pool, followed by the dedicated fault scenario.

```sh
timeout 150s python3 -B deploy/scale/horizontal.py local \
  --curral-bin bin/curral --unscoped --replicas 1,2 --repetitions 1 \
  --seconds 2 --step 3,1 --batch-rows 64 > horizontal-smoke.jsonl

timeout 15m python3 -B deploy/scale/horizontal.py local \
  --curral-bin bin/curral --replicas 1,2,3 --repetitions 3 \
  --seconds 8 --step 5,1 --step 20,2 --step 40,4 --batch-rows 1000 \
  > horizontal-local.jsonl
```

Use `--phase load` or `--phase faults` to run either phase independently.
Local mode also takes `--routing-mode off|shadow|affinity`. Omit it for the
original occupancy baseline. Use the [routing experiment](ROUTING.md) to
verify per-request assignments, parameter skew and cold vs trained history.
The default base port is 19600. The gateway and metrics listener use the
first two ports, and workers use consecutive ports after that. Pick a free
range with `--base-port` for concurrent runs. The harness creates one
private temporary tree for its immutable snapshot, generated mTLS
credentials, hashed caller configuration, inventory and audit logs.
Normal shutdown and SIGTERM clean up the fixture.

### Fault evidence

1. Read one complete NDJSON row, hold the roughly 50 MiB response under
   backpressure and make another batch worker eligible behind the same
   gateway. Observe the streaming worker active and the alternate worker
   idle. Send SIGKILL to the fixture worker's verified PID and require a
   partial response followed by an aborted HTTP stream before the client
   deadline. Confirm that the failed worker is ineligible and its active
   reservation still counts. A fresh batch query succeeds on the survivor.
2. Publish an inventory with a distinct replacement worker ID for batch.
   Measure its time to readiness and to the first valid batch response.
   The original uncertain execution stays charged to the failed worker.
3. Pause a second NDJSON stream on the replacement. Reintroduce the
   survivor to grow batch to two replicas. Publish another generation
   omitting the streaming worker. Require the accepted generation,
   ineligible worker and active count of one in the same observation.
   Send a new query that succeeds on the survivor, then consume and
   verify every row of the paused stream. Wait for zero active on the
   drained worker before terminating it.
4. After shutdown, match the stream request IDs and SQL digests in the
   hash-only gateway and worker audits. Require a single dispatch for each
   stream, including checks for a second request ID with the same fault
   SQL. The killed worker may have emitted no final query audit. The
   drained worker must log successful completion. The failed reservation
   must still be present after drain.

An assertion failure exits nonzero. Typical environmental causes include
missing M5 metrics, a systemd scope with different controller limits, a
slow snapshot verification, or slow transfer under host contention. The
fault sequence reports process loss and recovery at the HTTP gateway.
Gateway failover and cross-gateway quota behavior have their own milestone
checks.

## Multi-host load driver

Use a dedicated load generator host, one fixed HTTPS gateway and at
least one independent worker host per class. For a two-replica stage,
use two equivalent hosts per class. Put the gateway and workers on a
private network, with direct mTLS connections from the gateway to each
worker. Follow the certificate, time synchronization, immutable
read-only snapshot and deployment requirements in the
[SQL gateway guide](../../docs/sql-gateway.md).

On a trusted provisioning machine, generate the fixture in a new private
directory. The command uses a local Curral binary and emits only the
directory path.

```sh
python3 -B deploy/scale/horizontal.py prepare --curral-bin bin/curral \
  --directory /srv/curral-horizontal-fixture
```

Install the identical Curral executable, `scale.duckdb`, `catalog.yaml`,
`mixed-users.yaml`, `policy.rego` and `pools.rego` on the gateway and
workers. If the snapshot has a different path, update only the path in
that node's catalog and preserve `READ_ONLY: true`. Mount the snapshot
read-only. Install `interactive.token` and `batch.token` only on the
load generator, with mode 0600 and ownership matching the driver account.
Deliver them through an approved secret channel. Keep them out of shell
arguments, shell history, gateway configs and reports. The driver checks
gateway TLS with system trust or the supplied public gateway CA,
verifies the hostname and uses the provided origin directly.

Use the same placement declarations on the gateway and every worker.
Declare the complete set of baseline, scale-up and standby IDs before
each run. For a baseline with one worker per class and a target with two,
all nodes use these common flags, given the example asset path.

```sh
common=(
  --catalog /srv/curral-horizontal-fixture/catalog.yaml
  --users /srv/curral-horizontal-fixture/mixed-users.yaml
  --policy /srv/curral-horizontal-fixture/policy.rego
  --policy /srv/curral-horizontal-fixture/pools.rego
  --policy-pool-query data.fixture.pool
  --pool-worker interactive=interactive-1 --pool-worker interactive=interactive-2
  --pool-worker batch=batch-1 --pool-worker batch=batch-2
  --threads 1 --memory-limit 128MiB --max-temp-size 1GiB
  --query-timeout 30s --audit-sql hash
)
```

On each worker host, set `WORKER_ID`, `WORKER_LISTEN`, `WORKER_CERT`,
`WORKER_KEY` and `NODE_AUDIT` to that worker's values. For example,
`batch-1` can listen on its private IP at port 9443 and have a server
certificate with DNS SAN `batch-1.cluster.example`. Set `CLUSTER_CA` to
the private cluster CA certificate. Start each worker in its own scope
and give its audit path a private parent directory.

```sh
systemd-run --user --scope -p CPUQuota=100% -p MemoryMax=768M -p MemorySwapMax=0 \
  curral worker "${common[@]}" --worker-id "$WORKER_ID" --max-concurrency 1 \
  --listen "$WORKER_LISTEN" --gateway-name gateway.cluster.example \
  --cluster-ca "$CLUSTER_CA" --cluster-cert "$WORKER_CERT" --cluster-key "$WORKER_KEY" \
  --audit-log "$NODE_AUDIT"
```

On the gateway host, set `CLUSTER_CERT` and `CLUSTER_KEY` to its private
mTLS client identity, issued for `gateway.cluster.example`. Set
`PUBLIC_CERT` and `PUBLIC_KEY` to the HTTPS listener identity, and
`GATEWAY_AUDIT` to a private writable log. Put the inventory in a private
directory writable only by the authorized operator.

```sh
curral gateway "${common[@]}" --listen 0.0.0.0:8443 \
  --tls-cert "$PUBLIC_CERT" --tls-key "$PUBLIC_KEY" \
  --cluster-ca "$CLUSTER_CA" --cluster-cert "$CLUSTER_CERT" --cluster-key "$CLUSTER_KEY" \
  --worker-file /srv/curral-gateway-state/workers.json --metrics-listen 127.0.0.1:9091 \
  --audit-log "$GATEWAY_AUDIT"
```

For the baseline, publish a complete inventory like the following with a
same-filesystem atomic rename. Wait for the expected generation and
ready gauges on the gateway host. Keep the metrics listener private.

```json
{
  "generation": 1,
  "workers": [
    "interactive-1=https://interactive-1.cluster.example:9443",
    "batch-1=https://batch-1.cluster.example:9443"
  ]
}
```

Run the driver from the load generator against the gateway's public TLS
name. For the scaled comparison, publish generation 2 with the full
list including both new workers, verify readiness and repeat with
`--interactive-workers 2 --batch-workers 2`. Those arguments describe
the operator-verified topology and price inputs.

```sh
timeout 5m python3 -B deploy/scale/horizontal.py external \
  --origin https://query.example:8443 --ca-file /srv/load/gateway-public-ca.pem \
  --interactive-token-file /srv/load/interactive.token --batch-token-file /srv/load/batch.token \
  --interactive-workers 1 --batch-workers 1 --repetitions 3 --seconds 10 \
  --step 5,1 --step 20,2 --step 40,4 --batch-rows 1000 \
  > horizontal-external-baseline.jsonl
```

Keep topology fixed during each external load run. The driver only sends
public HTTPS reads. The external operator provisions and drains nodes,
records timings from launch to accepted ready and correlates host
telemetry. Before a downscale, publish the smaller inventory and observe
removed workers at ready zero and active zero before stopping them.
Treat uncertain work as described in the gateway contract.

## Reading the results

- `load_step` counts every scheduled arrival, including client saturation
  and scheduler misses. Each class has its own fixed-rate clock and
  in-flight ceiling. Timing begins at scheduled arrival. Valid results
  have the expected scalar, matching row count, complete body and HTTP
  200. The report separates valid results completed within the class
  deadline from all valid results. HTTP statuses include admission
  refusals, which are classified as such when they include `Retry-After: 1`.
- P95 and p99 use nearest rank on valid responses, including valid late
  replies. Use send lag, client saturation and scheduler misses to identify
  load generator limits. Throughput divides valid replies by wall time
  through the end of the arrival window and any outstanding responses.
- `capacity_summary` gives the highest tested joint arrival step meeting
  both class objectives in every repetition. Fix the per-class deadline,
  success targets, batch join size and arrival steps before comparing
  topologies. The defaults are a starting workload. A finite step scan
  gives the capacity achieved at the tested points.
- Supply `--gateway-hourly` and `--worker-hourly` in the same currency.
  Cost per 1,000 valid queries multiplies the gateway plus all declared
  active-topology worker prices by measured step hours and divides by all
  valid replies, scaled to 1,000. The field is null when prices are missing
  or there are no valid replies. Account for idle standby, storage, setup,
  traffic and pricing granularity separately.
- Local `startup` measures worker spawn through observed registration,
  including inventory polling. `first_queries` shows the first scalar
  sent in each class after startup or topology change, from the driver's
  perspective. It can land on an existing worker after scale-up. The fault
  report proves the new worker's first query with audit evidence. Logical
  snapshot size reports bytes per full file read. Filesystem caching affects
  physical I/O.
- Local process samples provide CPU deltas and end-of-step RSS. For
  independent hosts, save revision, snapshot digest, hardware, admission
  settings and observed worker counts. Collect gateway and worker CPU,
  memory, admission queue and reject metrics, network throughput and
  snapshot I/O during each stage to identify the resource that saturates.
