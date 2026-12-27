# Mixed load and local comparison

Run from the repository root with Python 3.10+ (standard library only).
Use the private directory created by `deploy/kubernetes/fixture.py` for the
running fixture. Forward the **same gateway pod** to localhost, public TLS
8443 on 20500 and loopback HTTP 9090 on 20502. The driver verifies the
localhost certificate with the fixture CA, reads local token files
and never calls Kubernetes. Keep the fixture private and separate from reports.

```sh
python3 -B deploy/lab/load/run.py --directory "$PRIVATE_FIXTURE_DIR" --output load.json --seconds 60 --port 20500 --metrics 20502
```

Use `--seconds 1800` for a longer soak within the certificate lifetime.
Omit `--metrics` for client counters alone. To compare a fixed and a scaling
deployment, run the command once against each with distinct output files.
Use the same snapshot, policy, gateway, quota, worker budgets and starting
capacity, allow cooldown and record controller settings separately. The
driver makes no scaling changes.

## Concurrent burst

```sh
python3 -B deploy/lab/load/run.py --directory "$PRIVATE_FIXTURE_DIR" --output burst.json --seconds 60 --port 20500 --metrics 20502 --burst
```

The optional profile starts 20 interactive, three heavy and two export clients
together. Each holds at most one outstanding request, with at least 250 ms
between starts and a hard cap of four attempts per client per requested
second (6,000 total for 60 seconds). A 429 or 503 pauses new attempts for that
key for one second, including sibling clients. Already running calls drain.
Concurrency describes client slots. Network scheduling, gateway admission
and available workers determine how many queries execute simultaneously.

With the standard fixture, all 20 interactive clients share one interactive
key, all heavy clients share batch-a and both exports share batch-b. This
exercises per-identity contention. For independent users, provision the
additional keys on the gateway and workers with matching pool policies.
The driver automatically selects `interactive-0.token` through
`interactive-19.token`, `heavy-0.token` through `heavy-2.token` and
`export-0.token` through `export-1.token` if any are present. It requires all
25 tokens to be distinct and nonempty in that case. The report records the
number of distinct keys as `identities`. Verify the server maps those keys to
separate principals. The default profile ignores numbered keys.

For bursts, `attempts = validated + expected_429 + failures` per workload.
Curral 429 responses for concurrency quotas (`outcomes.quota`) and identity
capacity (`outcomes.identity_limit`) count as expected refusals. Other 429s,
503s, other HTTP errors, malformed successes and transport errors count as
failures. Exit 0 requires zero failures, successful requested scrapes and at
least one validated response in every workload. Inspect refusals alongside
throughput, especially when 20 clients compete for the same quota.

## Local matrix

Supply a built Curral executable and OpenSSL on PATH for ephemeral certificates.
Four consecutive loopback ports starting at `--base-port 20600` must be free.
The following runs sequentially for 60 seconds per scenario plus startup,
in-flight drain and shutdown.

```sh
python3 -B deploy/lab/load/compare.py --curral-bin ./curral --output comparison.json --seconds 60
```

Append `--directory "$PRIVATE_FIXTURE_DIR" --port 20500 --metrics 20502` to
include a fourth run named `forwarded` against an already deployed autoscaled
gateway. Verify actual scaling from capacity, inventory generation and
controller events. A forwarded run by itself does not prove scaling.

All local modes reuse one generated read-only 100,000-row snapshot, random
fixture keys and the same binary. Standalone has two slots, two DuckDB threads,
512 MiB memory and 2 GiB temp limits. Both gateway modes use two mTLS workers
with one slot, one thread, 256 MiB and 1 GiB temp each. Shared permits either
worker to serve either class. Dedicated uses Rego to reserve one worker per
class with a one-query per-user limit. Gateway queues allow 16 per class and
four per identity with a five-second timeout. Limits describe DuckDB settings,
not OS isolation. Local clients use loopback HTTP and include cold requests.
Forwarded results include TLS, port forwarding, cluster quotas and potentially
different worker counts. Compare the same workload across modes and report
admission alongside latency. Repeat runs to check ordering and cache effects.

## Fixed-rate comparisons

Use the [lab sequence](../README.md#onda-1--resiliência-e-capacidade)
with no other clients. `make lab-matrix` rotates the starting configuration
each round and uses six consecutive ports starting at 28040. Linux procfs
samples include all servers in a configuration. Memory peaks use simultaneous
RSS totals. Audit counts capture executed queries, including failed executions.

`make lab-capacity` reinstalls the application and coordinator for each
Kubernetes profile and uses the Service from an ephemeral client Pod. The
report records the last completed profile even on interruption. Check the
top-level `ok` and the command journal before comparing runs. Each profile
includes validated responses by worker, observed capacity, sampled idle slots,
queue peaks and operator events. Short peaks may fall between samples.
Kubelet CPU and working-set measurements include startup and removal of the
load client in the observation window, but exclude the client itself.
CPU is the sum of observed counter deltas per Pod UID. Short-lived Pods
can be missed. Compare costs within each environment.

## Reading the evidence

By default three independent closed-loop clients issue at most one query each at a time.
The interactive client looks up id 7, heavy sums modular products over a
100,000 by 512 join, and export checks every ordered id and amount in 4,096
NDJSON rows. Heavy and export use separate batch identities. Minimum successful
start intervals are 50, 10 and 50 ms respectively. Failures incur 100 ms
backoff. Slower responses reduce offered load. This measures end-to-end service
under bounded demand, with client connection setup, decoding and validation.
It cannot measure maximum open-loop capacity or isolate database execution time.

* Each workload records attempts, HTTP status counts, validated queries and
  bytes per second, and nearest-rank p50/p95/p99 success latency rounded up
  to milliseconds. Rates include drain time. A socket operation times out
  after 75 seconds. Response bodies are bounded at 1 MiB.
* In the default profile failures include HTTP 429/503 grouped as refused, other HTTP errors,
  invalid successes and transport errors. A 503 may indicate unavailability.
  Exit 0 requires validated results for all workloads, no failures except
  refusals, and all requested scrapes successful. Check `failures` for a
  strict zero-error gate. A failed measurement exits 1 after writing JSON.
* Trend samples approximately every two seconds and after drain show cumulative
  completions, front process RSS, file descriptors and cumulative CPU seconds.
  For gateways they also show ready capacity, active and queued work, queue
  time counters and maximum fresh worker pressure ratios where available.
  Null means unavailable. Process gauges cover the listening process only.
  Sampling can miss spikes and includes unrelated gateway traffic. Compare
  CPU deltas within a single process lifetime. Trend size grows with duration.
* Evidence excludes token values, paths, SQL, worker names and raw payloads.
  Local scratch data and audit logs are temporary. Supply a separate output
  filename for each run since existing reports are overwritten.

Run the tests (including temporary local TLS and metrics listeners) with
`python3 -B -m unittest discover -s deploy/lab/load`.
