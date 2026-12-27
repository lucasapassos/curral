# Isolated SQL gateway benchmark

Run this on one Linux host with rootless Podman, cgroup v2 with delegated
CPU and memory controllers, Podman DNS, Python 3.11+, OpenSSL and a local
`docker.io/library/golang:1.27-trixie` image. The harness resolves the
local image ID and never pulls an image. The image must have Python 3,
POSIX awk and a libc compatible with your Curral build. The kernel must
expose `memory.peak`. Use the [external M5 driver](HORIZONTAL.md) for
independent machines. The [local measurements](../../docs/sql-gateway-isolated.md)
explain what is comparable.

## Build and verify

Use a scratch directory and a trusted, populated Go module cache. To avoid
depending on the host libc, build with the same image that runs the nodes.
Run from the repository root. Keep the output outside the checkout.

```sh
OUT=$(mktemp -d)
podman run --rm --http-proxy=false --pull=never --network=none --security-opt=no-new-privileges --cap-drop=all \
  -v "$PWD:/src:ro" -w /src -v "$(go env GOMODCACHE):/modules:ro" \
  -v "$OUT:/out" -e GOMODCACHE=/modules -e GOPROXY=off -e GOCACHE=/out/cache \
  docker.io/library/golang:1.27-trixie go build -p 4 -buildvcs=false -tags duckdb_arrow -o /out/curral ./cmd/curral
python3 -B -m unittest discover -s deploy/scale
python3 -B deploy/scale/isolated.py --curral-bin "$OUT/curral" --phase smoke
```

The local binary must also run on the host for the trusted `curral check`
setup. The driver only submits fixed SELECTs. No production data, credentials
or external services are required. The smoke exercises the real CLI and
all three workers on a 4,096-row input.

## Measure one workload at a time

```sh
python3 -B deploy/scale/isolated.py --curral-bin "$OUT/curral" \
  --phase reference --batch-rps 2 > "$OUT/reference.jsonl"
```

Check the two classes separately before comparing strategies. The reference
alternates three interactive-only and three batch-only windows on one
worker per class. Use the same row count for the mixed phase. The recorded
objectives are 99% within 100 ms for interactive requests and 95% within
500 ms for batch requests. An admission refusal counts against the objective.
Each window must pass for a topology to qualify. The process can exit
successfully with missed objectives. Check `classes.*.meets_objective` and
`valid_in_deadline` in every trial.

```sh
python3 -B deploy/scale/isolated.py --curral-bin "$OUT/curral" \
  --phase mixed --interactive-rps 20 --batch-rps 4 > "$OUT/mixed.jsonl"
```

The mixed phase runs single, horizontal and vertical profiles in that order
on the same snapshot. The driver sends independent arrivals for three
seconds per window by default. `--seconds` accepts 1–30, `--interactive-rps`
1–200, `--batch-rps` 1–40 and `--rows` 4,096–20,000,000. Keep the generator
below its own saturation point. A missing client ID, transport failure,
invalid result, unmatched execution, container OOM or missing measurement
stops the run. Require all three JSON lines, one per completed profile.

To test DuckDB resource limits, point `HTTPFS` at a trusted, signed local
`httpfs.duckdb_extension` matching the pinned DuckDB version and architecture.
The driver computes the SHA-256 digest and each node verifies it at startup.

```sh
python3 -B deploy/scale/isolated.py --curral-bin "$OUT/curral" \
  --phase limits --rows 4000000 --spill-httpfs "$HTTPFS" > "$OUT/limits.jsonl"
```

The limit phase submits three serial window queries at each memory/temporary
space pair in MiB, first 64/1, then 64/256 and finally 384/1. It records
the first request on each fresh cluster. Inspect `audit.valid` and
`audit.resource_limit`. A limit outcome requires a DuckDB allocation error
in the HTTP response and a matching worker audit category. The harness
treats HTTP 400 alone as inconclusive and aborts. If all profiles succeed,
the workload did not reproduce the resource limit on that host.

## Heterogeneous capacity routing

Run the [capacity comparison](../../docs/sql-gateway-capacity.md) at two
batch arrival rates on the same synthetic snapshot.

```sh
python3 -B deploy/scale/isolated.py --curral-bin "$OUT/curral" \
  --phase capacity --seconds 3 --interactive-rps 20 --batch-rps 6 > "$OUT/capacity.jsonl"
```

This phase runs `off`, `capacity-shadow` and `capacity`. Each process
receives the same worker resource map. All workers have one slot each.
The smaller batch worker gets one CPU and the larger one gets two.
After four warmups per class, each repetition offers 2 batch requests/s
and then the selected higher rate. Check the actual batch assignments per
window in `classes.batch.by_worker`. An idle worker is possible under a
preference. Warmups verify coverage and are excluded from measurements.
Compare all three records. Changing the routing mode alone must preserve
the cluster revision.

## Adaptive routing under CPU pressure

Use the same offline build and keep the host otherwise idle.

```sh
python3 -B deploy/scale/isolated.py --curral-bin "$OUT/curral" \
  --phase adaptive --seconds 5 --interactive-rps 20 > "$OUT/adaptive.jsonl"
```

Each mode (`capacity`, `adaptive-shadow`, `adaptive`) runs a baseline,
a pressure window and a recovery window. Each window lasts three to five
seconds at a fixed two batch arrivals per second. The harness starts two
time-limited CPU loops inside the larger batch worker's cgroup, then waits
for pressure to clear before measuring recovery. The loops compete with
the worker for its two CPUs. No container needs additional privileges.
Metrics are scraped on the gateway's loopback interface. Compare the
audit-backed `classes.batch.by_worker` counts with the stage's decision
deltas. Scrapes may repeat the same observation between gateway probes.
See the [local results and limits](../../docs/sql-gateway-adaptive.md).

## Evidence and cleanup

Each JSON line covers a single topology, with the binary, image, snapshot
and extension identifiers, configured budgets, aggregate audit and trials.
Only the load generator receives temporary bearer tokens, over stdin.
Containers have no host port mappings. An internal network isolates the
driver and gateway from other networks. The gateway uses HTTPS and
authenticates to each worker over mTLS. Mounts expose only per-node input,
the binary and private output to each server. The client receives just its
driver modules and the CA certificate. Every database copy is read-only.

CPU and network counters bracket each trial and include measurement
overhead. Memory is the lifetime peak for each cgroup. Traffic includes
health checks and DNS. Adding all received and transmitted bytes would
double-count transfers. The timed request window excludes sampling. Common
host CPU, physical storage and page cache can affect every node.

The harness removes its containers, internal network, credentials, logs and
snapshots on normal exit, exceptions and handled termination. A host crash
or SIGKILL can leave resources behind. Inspect names with the unique
`curral-<random>` prefix before removing any leftovers. Retain the JSONL
and record the revision before deleting your scratch directory.
