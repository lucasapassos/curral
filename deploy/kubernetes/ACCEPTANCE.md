# M5 external ingress evidence

Use [the external driver](../scale/HORIZONTAL.md#multi-host-load-driver)
against the public HTTPS ingress. The offline reviewer reads files only.
This guide contains examples, with [local results](../../docs/sql-gateway-kubernetes.md) recorded separately. A passing
load comparison covers only part of [M5](../../docs/sql-gateway-m5.md).

## Record the matrix

Choose N, load steps, repetition count, prices and recovery procedure before
collecting data. At stage n keep **n ready interactive and n ready batch
workers** fixed throughout the scan and recovery.
For the [reference operator](README.md), create a fresh single-gateway
stage with `--hold --interactive-warm "$((n-1))" --batch-warm "$((n-1))"`.
Set both maxima to N for all stages, omit `--predictive` and use the same
`--user-limit` throughout. Wait for the operator to restore the floor.

Verify registered workers against ready pods, inventory revision, placement
and per-worker audit counts before and after each run. Discard runs with membership changes. Keep the gateway
configuration, release, snapshot, per-worker budgets and driver fixed.
Archive their identifiers, ingress route, timestamps, hardware, admission
settings and telemetry alongside the files. Exclude secrets.

Example from the repository root using the driver's Python 3.11+ environment.
Set GATEWAY_HOURLY and WORKER_HOURLY to actual prices in one currency.
Run the pair once per stage after checking placement, changing n each time.
Use new output paths for every attempt and keep failed attempts.

```sh
n=1
external_load() {
  python3 -B deploy/scale/horizontal.py external \
    --origin https://query.example:8443 --ca-file /srv/load/gateway-public-ca.pem \
    --interactive-token-file /srv/load/interactive.token \
    --batch-token-file /srv/load/batch.token \
    --interactive-workers "$n" --batch-workers "$n" --seconds 60 \
    --gateway-hourly "${GATEWAY_HOURLY:?}" --worker-hourly "${WORKER_HOURLY:?}" \
    --batch-rows 1000 --inflight 32 --request-timeout 8 "$@"
}
external_load --repetitions 3 --step 5,1 --step 20,2 --step 40,4 > "load-$n.jsonl" &&
  external_load --repetitions 1 --step 5,1 > "recovery-$n.jsonl"
```

Use a monotonic observer to time the interval from the **end of the last
high-load window including outstanding requests** through completion of the
first recovery run. Include delays, startup and probes. Record the elapsed
seconds without rounding down. The recovery run repeats the first rate pair
once. A passing window establishes an upper bound for observing restored
baseline service under this procedure. It cannot locate the first recovered
request. If the last step still passes, label the follow-up a baseline
recheck and extend the matrix to investigate saturation. Never select a
later successful attempt to hide a missed recovery.

## Metadata and review

Save a UTF-8 JSON object as `matrix.json`. The example IDs and elapsed
values are illustrative. Replace them with recorded values.

```json
{
  "max_per_class": 2,
  "repetitions": 3,
  "currency": "USD",
  "driver_host": "machine-d",
  "steps": [
    {"interactive": 5, "batch": 1},
    {"interactive": 20, "batch": 2},
    {"interactive": 40, "batch": 4}
  ],
  "stages": [
    {
      "per_class": 1, "namespace": "trial",
      "nodes": {"node-a": "machine-a"},
      "workers": {
        "interactive": {"interactive-0": "node-a"},
        "batch": {"batch-0": "node-a"}
      },
      "load": "load-1.jsonl", "recovery": "recovery-1.jsonl",
      "recovery_elapsed_seconds": 65.4
    },
    {
      "per_class": 2, "namespace": "trial",
      "nodes": {"node-a": "machine-a", "node-b": "machine-b"},
      "workers": {
        "interactive": {"interactive-0": "node-a", "interactive-1": "node-b"},
        "batch": {"batch-0": "node-a", "batch-1": "node-b"}
      },
      "load": "load-2.jsonl", "recovery": "recovery-2.jsonl",
      "recovery_elapsed_seconds": 66.1
    }
  ]
}
```

- Supply consecutive stages 1 through N (2–512), 2–20 repetitions and
  2–32 increasing rate pairs. Each step increases at least one rate without
  decreasing either. Paths resolve relative to the metadata file.
- Map each unique worker pod to its Kubernetes node and every used node to
  a stable physical machine ID. Use the **same** physical ID for virtual
  nodes on one machine, including local container clusters. Record the load
  generator using the same ID scheme. Unknown placement precludes review.
  One worker from each pool may share a node. Independent scaling requires
  distinct physical hosts within each pool, one node per host and a separate
  generator. The one-host baseline is allowed. Multiple nodes on one host
  are labeled `simulated_single_host`. Other sharing is labeled `shared_hosts`.
- Keep each original external JSONL stream intact. Each repetition starts
  with `first_queries`, followed by ordered `load_step` events. One
  `capacity_summary` ends the file. Reuse identical client settings, batch
  size, arrival window and hourly prices throughout. Missing tariffs are
  invalid. Zero prices mean explicitly free resources.

```sh
python3 -B deploy/kubernetes/acceptance.py matrix.json > review.json
python3 -B -m unittest discover -s deploy/kubernetes -p test_acceptance.py
```

The reviewer uses only Python 3.9+ standard library modules.

| Exit | Meaning |
| --- | --- |
| 0 | The load comparison met the conditions below. HA and rollback remain separate. |
| 1 | Valid measurements with failed conditions. Inspect `load_gate_failures` and all stages. |
| 2 | Missing, malformed or inconsistent evidence. Diagnostics go to stderr and no report is emitted. |

Each repetition needs at least 99% of scheduled interactive arrivals valid
within 250 ms and 95% of batch arrivals within 3000 ms. The denominator
includes refusals, errors, client misses and late responses. The reviewer
recomputes fractions, verifies reported flags and finds the highest joint
step passing every repetition. It checks the driver's summary independently.
Exit 0 requires baseline and recovery success at every stage, eligible
placement, a higher joint step at N than at 1 and no invalid results,
scheduler misses or client saturation anywhere in the matrix.

Read `stages[].steps[].runs[]` for class outcomes, HTTP statuses, latency,
valid and on-time throughput by repetition. Rates divide counts by observed
seconds including outstanding work. Passing steps also show medians.
Cost per thousand valid replies equals
`1000 × (gateway_hourly + 2 × n × worker_hourly) × observed_seconds / (3600 × valid)`.
Zero valid replies give null cost. Budget separately for storage, network,
standby, coordinator and setup. Review every intermediate stage for regressions
and compare identical offered rates. A finite scan cannot establish maximum
capacity, monotonic growth or the cause of saturation. Correlate CPU, memory,
queue, rejections, network, snapshot and catalog I/O with driver lag. The
external format lacks placement, request traces, origin and revision.
Operator records and file provenance require independent review.

## Separate HA failure checks

Use an isolated authorized environment with two gateways, coordinated quotas
and dedicated pools. Record control and failure windows separately from the
fixed matrix. Establish recovery targets and abort criteria before each drill.

1. Confirm both ingress paths serve known answers and enforce combined
   quotas. Capture request IDs, audit records, active work and generation.
2. Separately lose a worker host during a stream, lose a gateway, interrupt
   worker connectivity and isolate the coordinator. Check observable stream
   failure, cancellation, no replay, bounded admissions, readiness and
   retained uncertain quotas. Correlate client outcomes with both gateways.
3. Restore each dependency and time recovery through sustained healthy
   ingress and verified quota accounting. Exercise the documented
   [coordinated generation procedure](../../docs/sql-gateway.md#coordinate-dedicated-pools-across-gateways)
   for retained work. Record evidence for every fault, including failures.

## Separate rollback checks

Record the prior image, configuration, inventory, replica counts, snapshot
and generation. Stop competing reconciliation, restore the approved prior
configuration and drain surplus workers through inventory removal. Confirm
ready zero and active zero before stopping removed workers. Resolve uncertain
work through the coordinated procedure. Verify prior membership, readiness,
quota enforcement and audit continuity across gateways, then repeat the
baseline through ingress and record elapsed time, errors and cost. Resume
the designated controller only after agreement. Missing drills or unresolved
discrepancies leave full acceptance open.
