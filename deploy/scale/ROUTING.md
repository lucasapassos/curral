# SQL gateway routing experiment

The loopback harness compares `off`, `shadow` and `affinity` with two dedicated workers per class. Every process uses one read-only DuckDB snapshot and the same cluster revision. Every trial launches a fresh gateway and four fresh workers. Workers have one slot, one DuckDB thread, a 128 MiB DuckDB memory limit and a 1 GiB temporary-storage limit. The local driver and all processes share the host. Gateway-to-worker traffic uses fixture mTLS.

## Repeat locally

Use Python 3.11 or later, OpenSSL and six free consecutive IPv4 loopback ports. From the repository root, build Curral and run the unit tests and experiment.

```sh
mkdir -p bin
mise x go@1.27.1 -- go build -tags duckdb_arrow -o bin/curral ./cmd/curral
python3 -B -m unittest discover -s deploy/scale -p 'test_routing*.py'
timeout 180s python3 -B deploy/scale/routing.py --curral-bin bin/curral \
  --repetitions 3 --training 4 --samples 12 > routing-local.jsonl
```

Use `--samples 2` for a shorter smoke run. Both commands execute at least three full repetitions. The default base port is 19700. Set `--base-port` to move the public gateway, metrics listener and four worker ports together. The `fixture` record includes the snapshot SHA-256 and workload settings. The temporary fixture contains the certificates, hashed credentials and audits. The driver cleans up processes and fixture files on exit or SIGTERM.

Each mode runs with two starting conditions. Both start with quick control reads to establish connections to both replicas. In the cold trial the target SQL first runs during measurement. In the trained trial, four narrow parameter executions per class build history on one replica. A control statement between target executions uses the other replica under baseline rotation. With idle workers, the next baseline grant would rotate away from the last target worker. Trial order varies between repetitions.

Both trials then run the same four phases.

1. `first` sends one narrow query per class, which tests the initial decision before further learning.
2. `skew` alternates broad and narrow parameters of the same prepared SQL. The same aggregate can consume up to 6.4 million input pairs with the broad parameter and 512 with the narrow parameter. The history continues learning in this phase. Compare narrow and broad latency separately.
3. `novel` submits a different SQL structure for the first time. Both enabled modes should report `cold` for it.
4. `stable` sends 20 identical short aggregates per class, using a fresh SQL structure. The audited trace must include at least three successful executions on each replica. Each enabled mode must produce at least one cost comparison for each class. The comparison uses up to 12 recent successful samples and requires three matching samples per worker instance. Timing and response-size consistency allow a factor of four with 2 ms and 128 byte noise floors. A candidate median at least 20% faster yields `would_change`.

One interactive request and one batch request can run together. Each round waits for the gateway to count both completions and release both slots. This makes the worker rotation reproducible and allows the training sample to enter history before the next query. JSONL `trial` records include per-phase and per-class p95/p99 latency in milliseconds, valid responses per second, worker counts, and deltas for the routing counters. Latency spans client send through complete body receipt. Throughput uses the phase wall time, including the completion barriers. The first and novel phases have one latency sample per class per trial. Analyze these across repetitions and use the skew phase for within-trial percentile comparisons.

The harness requires the expected integer for every response and matches every request ID with one dispatch and one execution. It checks the authorized class, caller, SQL digest, status, serving worker and instance, and revision. It checks `would_change` at the first trained probe in shadow and `changed` in affinity, and uses the audit to verify that only affinity returns to the trained worker on that probe. Each enabled dispatch must produce exactly one affinity decision and one simulated cost decision. Each `verified` record confirms that shadow and off chose identical workers throughout both histories for that repetition. Expect one fixture record, six trials per repetition and one verification record per repetition. A failed assertion exits nonzero with details about the failing phase. Timing variability during training or the stable phase can cause a failure on a busy host.

Cold and trained describe the gateway history and prior execution of the target on a worker. The fixture shares the kernel page cache and uses local storage. The experiment measures neither physical cache misses nor remote reads. Use the routing delta, distribution and latency jointly when interpreting skew. These trials exercise idle replicas and offer one request per class at a time. They provide no estimate of saturated throughput.

## Compare scheduled arrivals

The second harness uses the [Linux worker scopes](HORIZONTAL.md) and the
same CLI build. It first measures each class alone. The mixed matrix rotates
the order of the three modes, with three repetitions and a fresh gateway and
four workers in each trial. Each worker gets one CPU, 768 MiB and no swap.
Each class gets four warm-up requests before measurement. Keep other load
off the host during both runs.

```sh
python3 -B deploy/scale/compare_routing_load.py --curral-bin bin/curral --isolated > isolated.jsonl
python3 -B deploy/scale/compare_routing_load.py --curral-bin bin/curral > mixed.jsonl
```

The four-second steps schedule 40 interactive arrivals/s and 8 batch
arrivals/s independently, up to 32 concurrent requests per class. Batch
uses a join with 50 million pairs. The client deadline is eight seconds.
The report counts valid results within 250 ms and 3 s against all scheduled
arrivals, with minimum success fractions of 99% and 95% respectively.
It also records gateway CPU seconds, end-of-window RSS and the audited
worker distribution for successful responses. Confirm that every window
meets both objectives before comparing tail latency.

## Activate, observe and roll back

Add `--routing-mode shadow` and a loopback `--metrics-listen` address to the gateway with dedicated pools, preserving its existing pool mappings, worker inventory and policy. Shadow simulates affinity and records decisions while the relative-load selector continues choosing workers. Start with shadow and record per-class tail latency, successful throughput and completed work per worker under comparable load. To apply affinity, restart the gateway with `--routing-mode affinity` and the same dedicated pools and metrics listener. History starts empty on each gateway restart.

```sh
# Append these options to the existing gateway command to observe shadow.
# --routing-mode shadow --metrics-listen 127.0.0.1:19701
curl --fail --silent --show-error http://127.0.0.1:19701/metrics \
  | awk '/^curral_gateway_routing_.*_total[{]/'
```

Use these aggregate series to compare a measurement window.

| Series | Interpretation |
| --- | --- |
| `curral_gateway_routing_total{class,decision}` | `cold` means insufficient recent history. `unstable` means the recent successful samples disagreed. `same` means the preferred worker matched the normal choice. `would_change` reports a shadow override and `changed` an applied override. `blocked` reports a preference that could not be used under eligibility or load limits. |
| `curral_gateway_routing_observations_total{class}` | Successful, complete eligible executions retained for routing. Compare its rate with the query workload when evaluating coverage. |
| `curral_gateway_routing_cost_shadow_total{class,decision}` | Cost simulation on each enabled dispatch. `insufficient` means there was too little comparable history, `keep` means the comparison supported the selected worker, and `would_change` means an eligible alternative crossed the improvement threshold. |

For example, use `sum by (class, decision) (increase(curral_gateway_routing_total[5m]))` and `sum by (class) (increase(curral_gateway_routing_observations_total[5m]))`. Use the hash-only audits for dispatch distribution. Routing history holds up to 4,096 keys with a five-minute lifetime and groups by SQL structure, database, revision, class and authorization domain. Affinity uses a recent worker as a cache proxy after at least three consistent success samples. It requires a ready worker in the authorized pool with a free slot and respects the scheduler load and rotation guards.

Roll back on a p99 regression, concentrated dispatches, reduced completions for either class, or an audit or isolation discrepancy. Restart the gateway with `--routing-mode off`, or remove the option to use the default. Check readiness and send a valid query to each class. Verify normal pool dispatch in the audit and absence of new routing decisions in a direct scrape. Keep the metrics listener if used for regular gateway telemetry.
