# Local Curral scale reference

Worker autoscaling is available only in
[Kubernetes](../kubernetes/README.md). For other environments, use
[manual registration and drain](../cluster/MANUAL.md).
Use the [single-host test fixture](AUTOSCALE.md) to
exercise growth and drain or the [horizontal benchmark](HORIZONTAL.md)
to measure offered load, interruption and replacement. See the
[M5 local results](../../docs/sql-gateway-m5.md) for scope and limitations.
The [M6 routing comparison](ROUTING.md) exercises cold and trained history,
parameter skew and independently scheduled arrivals. The
[transport lab](../../tools/transport/README.md) compares streaming over mTLS.

Use the [M7 partition pilot](PARTITION.md) for explicit count and sum jobs.
The [M8 local benchmark](../../docs/sql-gateway-m8.md) checks joins, sorting,
windows and distinct counts through the normal SQL gateway.
The [isolated benchmark](ISOLATED.md) compares one larger batch worker
with two smaller ones on a private Podman network.

Run the M1 standalone or Caddy reference on a single host. Each replica runs
the current `curral serve` with one DuckDB thread, eight query slots, and the
same catalog, policy, and fixture credential. Each process seeds its own
100,000-row in-memory database at startup and gets its own spill directory,
audit file, and metrics listener. The fixture policy allows only resolved
reads of the synthetic table.

## Local Iceberg read pilot

Use a separate Python 3.13 virtual environment. Installing the dependencies
may require a package registry. The experiment itself uses loopback only.

```sh
python3.13 -m venv /tmp/curral-iceberg-venv
/tmp/curral-iceberg-venv/bin/python -m pip install -r deploy/scale/iceberg-requirements.txt
/tmp/curral-iceberg-venv/bin/python -B deploy/scale/iceberg_local.py
```

The fixture writes two synthetic Iceberg snapshots and exposes a restricted
table metadata response and immutable objects on a random loopback port.
The reader uses a temporary bearer token, explicit object IDs and bounded
GETs. A simulated five-second metadata TTL exercises stale and refreshed
snapshots. It checks the projected column and DuckDB aggregate, rejects
an unrelated object and a bad credential, and prints JSON lines with
snapshot IDs, transferred payload bytes, GET counts and elapsed times.
The projections limit what reaches DuckDB. The local reader can still
fetch whole objects. Keep it separate from the gateway. This fixture
does not implement R2 authorization, remote scan protections or billing.

## Start

On Linux or macOS, use Python 3 and an existing Curral binary from the revision being
measured. Install Caddy 2 for proxy mode. The examples use `curl` from a second
terminal. Run these commands from the repository root.

```sh
# One standalone Curral, using the curral executable on PATH.
python3 deploy/scale/run.py

# Two replicas behind Caddy, using both executables on PATH.
python3 deploy/scale/run.py --mode caddy --replicas 2

# Direct worker endpoints with no Caddy dependency.
python3 deploy/scale/run.py --replicas 2 --curral-bin /path/to/curral
```

Run one example at a time, or give each run a separate `--base-port` with room
for its listeners. Use `--replicas 1`, `2`, `4`, or `8` in either mode.
`--caddy-bin /path/to/caddy` selects a specific Caddy executable.

| Listener | Default address | Port relative to `--base-port` |
| --- | --- | --- |
| Caddy, in proxy mode | `http://127.0.0.1:18080` | Base |
| Worker 1 through 8, as configured | `http://127.0.0.1:18081` through `18088` | Base + worker number |
| Metrics for worker 1 through 8 | `http://127.0.0.1:18091/metrics` through `18098/metrics` | Base + 10 + worker number |

Every listener binds to IPv4 loopback. Caddy serves HTTP with its admin
endpoint disabled and actively checks each upstream's `/healthz` every two
seconds. The checks exercise Curral's DuckDB ping. Caddy selects the upstream
with the fewest in-flight requests and breaks ties randomly.
[Caddy reverse proxy reference](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)

## Query the fixture

Use the public local fixture token `curral_local_scale_fixture`. The launcher
starts the processes with private home and temp directories and an isolated
environment. The token works at Caddy and every worker.

```sh
base_url=http://127.0.0.1:18080  # Caddy. Use port 18081 for standalone or direct mode.
curl --noproxy '*' --fail-with-body --silent --show-error \
  -H 'Authorization: Bearer curral_local_scale_fixture' \
  -H 'Content-Type: application/json' \
  --data '{"sql":"SELECT CAST(SUM(amount) AS BIGINT) AS total FROM scale.main.samples","format":"json"}' \
  "$base_url/v1/query"
```

Expect HTTP 200 with one row containing the integer `4950000`.

```json
{"columns":[{"name":"total","type":"BIGINT"}],"data":[{"total":4950000}],"row_count":1}
```

## Check distribution

For a default two-worker run, take a baseline and repeat the following after
issuing fixture queries through Caddy. Adjust the ports for your replica count
and base port.

```sh
for port in 18091 18092; do
  metrics=$(curl --noproxy '*' --fail --silent --show-error "http://127.0.0.1:$port/metrics") || break
  printf 'Metrics port %s, successful queries: ' "$port"
  printf '%s\n' "$metrics" |
    awk '/^curral_queries_total\{/ && /status="200"/ { total += $NF } END { print total + 0 }'
done
```

Subtract each worker's baseline. With only successful fixture queries during
the interval, the deltas should sum to the number of completed requests.
Positive deltas on multiple workers show distribution. A small sample can
land on one worker because ties are random. Health probes do not count as
queries. Each worker's `worker-N/audit.jsonl` under the printed run directory
also records its queries. [Curral metrics](../../docs/operations.md)

## Stop and clean up

Stop sending requests, capture any metrics or logs you need, then press
Ctrl+C in the launcher terminal or send SIGTERM to the launcher. The launcher
first stops Caddy so in-flight requests can drain, then signals the workers
and waits for their audit flush. It force-stops processes that exceed the
shutdown deadlines and removes the run directory after its children exit.
Keep the launcher alive through cleanup. SIGKILL can leave its processes
and run directory behind.

## Compare all configurations

Stop any manual runs first. With Caddy on PATH, run the following from the repository root.

```sh
mkdir -p bin
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
go build -o bin/curral-scale ./tools/scale
python3 deploy/scale/compare.py --curral-bin bin/curral --scale-bin bin/curral-scale > bin/scale.jsonl
```

The script starts one standalone process and then Caddy with 1, 2, 4 and 8
replicas. Each configuration exercises an aggregate, a point lookup and a
10,000-row response at concurrency 8. It runs three repetitions per workload
with a 10% warmup each time. Each JSON line contains the measured runs and
their median throughput and latency percentiles. The server-side queue mean
and per-worker counts include warmups. RSS is summed across workers at the
end of each workload and excludes Caddy. The script stops on invalid responses
or unexpected distribution. See the [load tool](../../tools/scale/README.md)
for response validation details.

## Compare the native gateway

Use the same binaries and workloads with OpenSSL on PATH. The script creates
a temporary read-only snapshot and one-day certificates, then runs one
standalone server, two standalone servers behind Caddy and two workers
behind the gateway. It binds loopback ports 19440–19442 by default.

```sh
python3 -B deploy/scale/compare_gateway.py --curral-bin bin/curral --scale-bin bin/curral-scale > bin/gateway.jsonl
```

Each scenario checks audit IDs and counts after shutdown. For the gateway,
the dispatch and execution must agree on worker, query hash and revision.
Worker timings and counts include warmup. The client measurements exclude
warmup. The fixture shares a worker certificate for localhost only. Use a
separate key for each node in a deployment. These runs measure local HTTP
costs with a fixed number of clients. See the [roadmap](../../docs/sql-gateway-roadmap.md)
for mixed workloads and measurements on independent hosts.

## Measure mixed CPU load

Build the cluster CLI and run this fixture from the repository root with
Python 3 and OpenSSL on PATH.

```sh
mkdir -p bin
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
python3 -B deploy/scale/mixed_gateway.py --curral-bin bin/curral > bin/mixed-gateway.jsonl
```

Each scenario uses the same 100,000-row read-only snapshot, two workers with
one DuckDB thread and one slot each, and three distinct API keys with the
same read policy. The gateway and private metrics listener bind to loopback
ports 19540 and 19543. The workers use 19541 and 19542. Use `--base-port`
to move all four listeners. The script warms up each gateway with ten point
lookups and rotates the scenario order over three repetitions by default.

| Scenario | Workload |
| --- | --- |
| `isolated` | Point lookups with both slots available at the start |
| `shared_saturated` | Two simultaneous CPU-bound aggregations in a shared pool with immediate admission |
| `reserved_queued` | The same arrivals with one slot reserved per class and room for one queued batch |

Each repetition schedules twenty point lookups 50 ms apart, starting 180 ms
after the batch arrival time. The report counts successful lookups fully
consumed within 100 ms of their scheduled arrival. Late successes, timeouts
and refusals all count as misses. Use `--deadline-ms` to set the local
reference deadline and `--repetitions` to set the number of repetitions.
Use the same `--batch-rows` in all three scenarios. Its default of 6000
repeats the M2 CPU workload.

Each JSON line contains per-class counts, p95/p99 time to the first and
last response body byte for successful requests, and p95/p99 last-byte
time across all responses. Individual request records include arrival and
send times, HTTP status, worker instance, and audit timings. Inspect both
batch results and their gateway queue times to compare progress. The script
fully consumes responses, checks scalar values, and correlates dispatches
with worker audit by request ID, instance, SQL hash and revision. It also
checks the gateway's request counters against the client counts.

The occupancy samples show whether two batch slots were active during the
shared run and whether a batch queued while the other ran with reservations.
If the batch jobs finish before the probes, increase `--batch-rows` and
repeat the matrix. CPU deltas and sampled peak RSS are reported per process
when Linux `/proc` is available. These timings include local contention from
the client and all three Curral processes. [M2 CPU reference](../../docs/sql-gateway-m2.md#interferência-de-consultas-que-consomem-cpu)

Exercise class admission and membership changes separately with the opt-in
CLI integration tests.

```sh
CURRAL_CLUSTER_MIXED_LOAD=1 go test -tags duckdb_arrow -count=1 -run '^TestClusterM3$' ./cmd/curral
```

## Measure mixed load with disk spill

Run the same three scenarios with `--spill` and point `TMPDIR` at a writable
directory on the disk you want to measure. Use a disk-backed filesystem for
this comparison and leave room for both workers' spill files, the snapshot
and process logs. Each worker is configured with a 64 MiB DuckDB memory
limit and a 1 GiB spill limit.

Provide a trusted, operator-provisioned, signed `httpfs.duckdb_extension`
for the DuckDB version and platform used by the Curral binary. DuckDB
needs this extension to encrypt its temporary spill files. Pass the
absolute path to a readable regular file of at most 128 MiB and keep it
unchanged for the run. The fixture computes its SHA-256 digest and passes
the path and digest to the gateway and both workers. Provision the file
beforehand. The fixture performs no downloads or installation.

```sh
TMPDIR=/path/to/on-disk-tmp python3 -B deploy/scale/mixed_gateway.py \
  --curral-bin bin/curral --spill \
  --spill-httpfs /path/to/trusted/httpfs.duckdb_extension > bin/mixed-spill.jsonl
```

The batch joins the 100,000-row snapshot with its first 128 rows, sorts the
generated keys by a modular expression and then by key, and skips the
first row before summing the keys. The first key is zero and the client
checks the resulting scalar. Use `--batch-rows` in the range 64–128 to
adjust the sort size. The interactive point lookups, arrival schedule, and
audit checks are the same as in the CPU run.

Each occupancy sample includes `worker_spill_bytes`, the observed sum of
file sizes in each worker's spill directory. `sampled_peak_spill_bytes`
is the largest combined size seen in one sample, and
`sampled_peak_spill_bytes_per_worker` gives each worker's sampled maximum.
A zero peak means the run did not observe spill. The sampling interval is
approximately 50 ms and can miss files created and removed between samples.

## Run two dedicated pools

[run_pools.py](run_pools.py) is a foreground, single-host reference for
Linux with a systemd user session and cgroup v2. It starts one worker per
class, scopes each process to one CPU worth of time, 768 MiB of memory
and zero swap, and reads the kernel values back before starting the gateway.
Each worker has a single slot, one DuckDB thread, a 128 MiB engine budget
and a 1 GiB spill budget. The script uses the default encrypted spill
provider, so reads that require additional crypto support may fail. For
larger reads use the [operator guide](../../docs/sql-gateway.md#enable-encrypted-spill-for-larger-reads).

Prepare a private release directory with a read-only snapshot,
`catalog.yaml`, `users.yaml`, `policy.rego`, [pools.rego](../cluster/pools.rego),
`ca.pem`, and the three certificate and private key pairs `a.pem`/`a.key`,
`b.pem`/`b.key`, `gateway.pem`/`gateway.key`. Follow the
[certificate requirements](../../docs/sql-gateway.md#before-starting)
with worker DNS name `localhost` and gateway DNS name `gateway.test`.
The example uses the `data.curral` package and loads the `allow`, `pool`
and optional `limits` rules. It assumes the sample access model without
extra masks or row filters. Use the direct CLI with all required protection
flags for catalogs that need them.

```sh
python3 -B deploy/scale/run_pools.py --curral-bin bin/curral \
  --release /srv/curral/current --state /srv/curral/host-state --base-port 19540
```

The gateway binds to 127.0.0.1 on the base port. Workers use the next two
ports. Set `--startup-timeout SECONDS` to allow for full snapshot hashing,
engine startup and registration. The default is 120 seconds per listener.
The host retains logs, audit and temporary directories under a new
private generation directory on each start. Plan retention and disk capacity.
Use a separate writable state directory outside the immutable release.

For a coordinated change, publish a complete release and atomically
replace the `current` symlink. Keep both releases intact and send SIGHUP
to the foreground Python supervisor only. It drains and stops the gateway
first, then waits for both workers to exit. A clean shutdown allows the
next generation to start. The gateway requires matching static worker
registrations before binding its public listener. There is a service
interruption. If shutdown or startup fails, inspect the logs, confirm all
old processes stopped and restore the previous link before restarting.
Use SIGTERM for a normal shutdown.

## Compare dedicated pools and reservations

The following commands use synthetic data, ephemeral certificates and
separate worker scopes. The first checks an expensive dashboard query, a
subsequent lookup, batch progress and a coordinated policy change. The
other two compare M3 shared reservations with M4 dedicated routing and an
inspected concurrency group. Both arms use identical engine and OS budgets.

```sh
python3 -B deploy/scale/check_pools.py --curral-bin bin/curral
python3 -B deploy/scale/mixed_gateway.py --curral-bin bin/curral \
  --pools --systemd-limits --batch-rows 12000 > bin/pools-cpu.jsonl
TMPDIR=/var/tmp python3 -B deploy/scale/mixed_gateway.py --curral-bin bin/curral \
  --pools --systemd-limits --spill \
  --spill-httpfs /path/to/trusted/httpfs.duckdb_extension > bin/pools-disk.jsonl
```

The report checks worker class and ID for each dedicated dispatch.
With `--systemd-limits`, each worker's `processes` entry also records
the verified budgets and cgroup peak memory, which includes file cache.
Omit this option on systems without delegated cgroups to measure logical
routing only. The dashboard and reload check requires the Linux scopes.
