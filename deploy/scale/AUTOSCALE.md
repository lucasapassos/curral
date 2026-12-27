# Single-host test lab for SQL pool scaling

These scripts are test fixtures for admission, startup and drain behavior.
All workers share the same host. Worker autoscaling is available only in
[Kubernetes](../kubernetes/README.md). For other environments, use
[manual registration and drain](../cluster/MANUAL.md).

`autoscale.py` owns one dynamic, loopback Curral gateway and starts real
workers under Linux systemd user scopes as each pool needs them. It uses the
gateway build with inventory-generation, worker-ready and worker-active
metrics. The gateway and every worker use the same executable and immutable
release. Use the separate gateway HA exercises for multi-gateway deployments.

## Prove growth and drain with a temporary fixture

Run from the repository root in a Linux user session with a working systemd
user manager, delegated cgroup v2 CPU and memory controllers, Python 3.9 or
later, OpenSSL, a local Curral binary, and at least 2 GiB of available memory
and 3 GiB of free temporary disk space for boot headroom checks. The fixture
creates its own snapshot with `curral check`, certificates, policy and API
keys. It uses loopback only and needs no external services or downloads.

```sh
python3 -B deploy/scale/autoscale_demo.py --curral-bin bin/curral --keep
```

The demo reserves five consecutive ports starting at `19600`. Pass
`--base-port` to move them. It checks that a second batch worker becomes
ready and serves new work while the first is tied up by a slow NDJSON client.
The interactive pool remains available. It then keeps a stream open on the
second worker through inventory removal, checks that readiness is zero with
one active request on that worker, and consumes the full stream before the
controller can confirm zero and send SIGTERM. It checks that the worker exited
and that the controller shut down with an empty inventory. The final JSON
reports the generations, the initial queued lookup's status, queue-arrival to
extra capacity, and process-launch to gateway readiness against a five-second
burst budget. On slow hosts the initial lookup can time out with 503 and a
subsequent lookup must succeed while the original stream stays occupied.

The fixture path is printed before startup. `--keep` retains
`controller.jsonl`, `state/workers.json`, and per-process logs and audit files
after success. Failed runs retain the fixture for diagnosis.

For the [adaptive controller](#adaptive-scaling), use a build that supports
`--worker-telemetry`. The first exercise keeps the second worker occupied for
five seconds, then releases the stream before checking the idle drain. The
second exercises a single CPU-intensive client with four available slots,
no queue and adaptive query routing. It checks the scalar result of each
query, observes a hot CPU and requires the growth reason to be `pressure`.
Both verify interactive service and an empty inventory on shutdown.

```sh
python3 -B deploy/scale/autoscale_demo.py --curral-bin bin/curral --scaling-mode adaptive
python3 -B deploy/scale/autoscale_demo.py --curral-bin bin/curral --scaling-mode adaptive --scenario cpu
```

These fixtures shorten cooldown and use 250 ms polling. See the
[local observations](../../docs/sql-gateway-autoscaling.md) before sizing
a pool. On fast hosts, brief bursts may finish before growth is confirmed.

Run controller unit tests from the repository root.

```sh
python3 -B -m unittest discover -s deploy/scale -p 'test_autoscale*.py'
```

## Configure a test pool

Prepare a trusted release with a read-only DuckDB snapshot, `catalog.yaml`,
`users.yaml`, `policy.rego` and `pools.rego`. The sample supervisor uses
`data.curral.allow`, `data.curral.pool` and optional `data.curral.limits`.
Supply `ca.pem`, `gateway.pem` and `gateway.key` for client DNS SAN
`gateway.test`, and `<worker-id>.pem` and `<worker-id>.key` for each declared
worker, including standbys, with server DNS SAN `localhost`. Follow the
[dedicated-pool configuration](../../docs/sql-gateway.md#dedicated-worker-pools)
and the [Linux reference budgets](README.md#run-two-dedicated-pools).

Save a JSON bindings file such as `pools.json`.

```json
{
  "interactive": {"workers": ["dash-1", "dash-2", "dash-3"], "min": 1, "max": 3, "warm": 1, "slots": 1},
  "batch": {"workers": ["batch-1", "batch-2", "batch-3"], "min": 1, "max": 3, "warm": 0, "slots": 1}
}
```

The controller supplies every declared binding as `--pool-worker` to all
processes and derives the only publishable origins from those IDs and the
local port assignment. The gateway listens at the base port, metrics at
base plus one, and worker ports start at base plus two in interactive then
batch declaration order. The order also specifies scale-up preference and
reverse scale-down preference. After a failed boot, standby selection favors
untried IDs and then the least recently failed ID. A successful registration
clears the failure record. The ID `gateway` is reserved for the client
certificate. `min + warm` is the ready floor, including
extra processes kept registered for bursts. `max` counts workers throughout
boot, service and drain. Each worker has the pool's fixed `slots` value and
gets one CPU, 768 MiB memory and zero swap in its own scope. The controller
verifies these kernel limits before publishing a worker. DuckDB uses one
thread, 128 MiB managed memory and a 1 GiB spill limit per process. The gateway
uses a 60-second overall query deadline, a five-second queue budget and fixed
class and identity queue bounds. Every process writes a separate hash-only
audit log.

```sh
python3 -B deploy/scale/autoscale.py --curral-bin bin/curral \
  --release /srv/curral/current --config pools.json --state /srv/curral/scaler-state
```

The controller resolves the release once. Keep the resolved release and
its snapshots immutable while any of its processes are running. Use a
private state directory on a local filesystem, outside the release. The
controller holds an exclusive lock there and is the sole writer of
`workers.json`. Each update atomically replaces a complete inventory on the
same filesystem and fsyncs the file and parent directory. The generation
continues from the last empty inventory across clean restarts.

### Classic scaling policy (default)

Each pool uses its own queues, 503 counter deltas, mean queue time from
histogram sum/count deltas, and occupied-to-healthy-slot ratio. Sustained
queueing, new 503s, queue wait at or above 50 ms, utilization at or above 85%,
or resource pressure with utilization above the scale-down threshold can
trigger growth. Worker pressure uses CPU at 85% of the scoped quota or
memory at 85% of the scope limit. The host must have enough free memory and
disk for the new worker and pending boots, plus the configured reserves.
These are point-in-time admission checks. Spill, logs, CPU and I/O still
share the host. Size `max` and set `--reserve-memory-mib` and
`--reserve-disk-mib` for the deployment.

The default cadence is one second, with three consecutive high samples for
growth, 30 quiet samples for shrink, and a 15-second cooldown after a
change. Quiet means utilization at or below 40%, room on the remaining
slots for the observed active count, and no queue, recent refusals, elevated
wait or cgroup pressure. Scaling changes one worker per pool at a time under
load. The controller restores the warm floor as space becomes available.
Flags expose the interval, thresholds and cooldown. Compare the measured
`boot_to_ready_seconds` with `--burst-seconds` based on representative
arrivals. Include detection, scope startup, snapshot verification and the
gateway readiness probe when judging the response to a burst. Increase
`warm` when cold capacity becomes eligible too late for the workload.

### Adaptive scaling

Run a single controller with the same release and JSON configuration. Supply
the complete set of worker certificates, including the inactive IDs.

```sh
python3 -B deploy/scale/autoscale.py --curral-bin bin/curral \
  --release /srv/curral/current --config pools.json --state /srv/curral/scaler-state \
  --scaling-mode adaptive --history-samples 12
```

The supervisor supplies a complete resource map with the same budgets as
the classic configuration and enables worker telemetry. Query placement
remains `off` by default. Add `--routing-mode adaptive-shadow` to simulate
or `--routing-mode adaptive` to apply [adaptive placement](../../docs/sql-gateway.md#enable-adaptive-routing).
Drain and stop the old controller before switching modes. Restart with
`--scaling-mode classic` and omit history and routing flags to roll back.

- **Demand.** The same queue, HTTP 503, mean wait and utilization thresholds
  can trigger growth. HTTP 429 is excluded. Counters use successive deltas.
- **Pressure.** With all serving workers reporting consistent fresh gauges
  and each holding at least one reservation, a hot worker can trigger growth
  even below the utilization threshold. CPU at 90%, memory at 85% or spill
  at 75% qualifies. This requires both `--up-samples` consecutive readings
  and at least five seconds of observed pressure to outlast one probe's
  validity. Demand and pressure have separate streaks. If a whole worker is
  idle, the controller ignores pressure as an expansion trigger.
- **Reduction.** Keep the peak of active plus queued requests in the last
  `--history-samples` intervals (2–3600, default 12). Require at least the
  larger of this window and `--down-samples` consecutive quiet readings.
  Dividing that peak by the slots remaining after removal must give a value
  strictly below `--up-utilization`. Select only an idle worker and apply
  the ordinary inventory fence even if it was idle at the last observation.
- **Missing data.** A missing or inconsistent pressure reading blocks
  pressure-based growth and voluntary reduction. Demand and floor recovery
  remain available. Invalid admission or inventory metrics interrupt the
  decision history. A counter reset, capacity change or sampling gap longer
  than the greater of three seconds and three intervals also resets it.
  History lives in memory and is cleared on a scaling change.
- **Evidence.** Each adaptive `scale_decision` event identifies the pool,
  worker, inventory generation, action, reason (`demand`, `pressure` or
  `quiet`), window peak, active and queued requests, slot capacity and
  pressure state. Confirm the outcome with `worker_ready` or `worker_stopped`.
  Warm-floor recovery and failure replacement use ordinary lifecycle events.

The same minimum plus warm reserve, maximum, host headroom checks and
cooldown apply to adaptive scaling. Memory charged for cached pages can
keep a pool hot after queries finish. Check the per-worker gauges if
reduction stalls.

### Predictive scaling

For recurring bursts, try `--scaling-mode predictive --forecast-lead 4`
in place of `--scaling-mode adaptive` in the command above. Keep the same
pool definitions. Leave room above `min + warm` for one extra worker.
A numeric lead is fixed in seconds (default 4, greater than `--interval`
and at most 300). Allow time for sampling, startup, snapshot verification
and gateway readiness. Query placement remains independent.

The controller tracks each pool in memory. It confirms a burst after
two readings at or above the floor's slot count in active eligible plus
queued requests, and confirms its end after two readings below that count.
Three bursts can predict the next start if at least one showed excess
demand or a queue. Both periods must exceed the lead, fit within an hour
each and differ by at most 15% of the earlier period. The next start is
estimated using their mean. A timely recurrence can keep the prediction
alive even if the extra capacity removed the queue.

During the lead window the controller can retain one extra worker or
launch one from the floor. Demand takes priority. A forecast launch
requires a stable inventory, known pressure readings, elapsed cooldown,
room in the pool and sufficient host resources. Look for `reason=forecast`
and `forecast_in_seconds` on `scale_decision`. Confirm actual readiness
separately. A miss beyond the 15% tolerance drops the pattern. Missing
gateway metrics or a sampling gap over three intervals resets learning.
Idle reduction and drain follow the adaptive policy. To roll back, drain
and stop, then restart with `--scaling-mode adaptive` and omit `--forecast-lead`.

To compare reactive, always warm and predictive capacity, use the same
local prerequisites as the demo. Allow 15 consecutive loopback ports,
three gateways and up to nine worker scopes at once, with memory and
temporary disk headroom for all three controllers.

```sh
python3 -B deploy/scale/autoscale_compare.py --curral-bin bin/curral \
  --base-port 19860 > forecast.jsonl
```

The comparison emits one JSON record per profile after clean shutdown.
It requires the expected pre-burst capacity, complete launch and drain
cycles, and a measured unused launch for the omitted sixth burst. Check
HTTP status and latency in each record. Failures retain a private directory
with temporary credentials and logs. See the [local results](../../docs/sql-gateway-predictive.md)
for the measurement window and limitations.

### Automatic lead calibration

Select `auto` to learn each pool's worker startup time independently.
Start with the same immutable release and pool configuration.

```sh
python3 -B deploy/scale/autoscale.py --curral-bin bin/curral \
  --release /srv/curral/current --config pools.json --state /srv/curral/scaler-state \
  --scaling-mode predictive --forecast-lead auto --forecast-budget 20
```

- The controller waits for three successful first-ready observations in
  the pool, including its floor workers. It uses the nearest-rank p95 of
  the last 32 boots plus one gateway probe period (2 s) and one sampling
  interval. The first estimate uses the slowest of the three observations.
  A granted lead stays fixed through that forecast. Both burst periods
  must exceed the estimated lead.
- Timing confidence is one minus the absolute difference between the
  last two burst periods divided by the earlier period. Auto mode
  requires at least 0.93. This measures regularity. A high score can
  still precede an omitted burst.
- Each pool has a rolling 60-second prewarm budget of 0–60 worker-seconds
  (default 20). A grant charges the full lead rounded up to whole seconds
  once per forecast, whether launching a worker or holding a spare.
  Failed launches and resets of the demand history keep the charge.
  A rejected window stays closed for that target. Zero disables speculative
  capacity. Normal reactive growth and floor recovery continue.
- The budget bounds approved advance reservations. Actual allocation
  can last longer during boot, cooldown, service and safe drain.
  History and charges live in memory and are lost on restart.
  A numeric lead keeps the original fixed policy and rejects
  `--forecast-budget`.
- Inspect `forecast_lead_seconds`, `boot_samples`, `forecast_confidence`
  and `budget_remaining_seconds` on forecast decisions. A spare held
  for a burst emits `forecast_retained`. Check `forecast_skipped` for
  `learning`, `confidence` or `budget`. A decision that expires during
  logging emits `forecast_expired`. Only a confirmed `worker_ready`
  establishes availability.

Reproduce the [slow startup and irregular demand experiment](../../docs/sql-gateway-calibration.md)
with the same local prerequisites and 15 free loopback ports. The fixture
uses a private executable wrapper under the temporary directory to delay
each worker by four seconds. Allow execution from that directory.

```sh
python3 -B deploy/scale/autoscale_calibration_demo.py --curral-bin bin/curral \
  --base-port 19910 > calibration.jsonl
```

To roll back, drain and stop the controller. Restart with a numeric lead
and omit `--forecast-budget`, or switch back to adaptive scaling and
omit both forecast flags.

### Drain, stop and recover

Removing a worker stops new assignments when the gateway accepts the new
generation. A subsequent scrape must show worker-ready zero and worker-active
zero before the controller signals the process. The active gauge must include
unconfirmed work. The two scrapes avoid relying on the collection order of
independent gauges. During a drain, the pool can grow in response to demand
on healthy capacity if it has a spare binding and room below `max`. The
draining worker keeps its allocation and outstanding reservations, and
another scale-down waits for it to exit. Utilization uses only reservations
on eligible workers. Missing inventory metrics suspend scaling and cannot confirm a
drain. A long drain emits `drain_pending` and leaves the process alive.

Use SIGTERM or Ctrl+C for normal shutdown. SIGHUP also requests shutdown.
The controller publishes an empty inventory, waits for all published workers
to drain and exit, and then stops the gateway. Start a new controller after
this finishes to activate a new release. If confirmation or process exit
times out, the controller leaves a `running` marker and exits with an error.
The marker records the run directory and `worker_started` events identify
PIDs. Inspect the gateway, audits, workers and scopes before recovering.
After confirming the previous processes and listener have stopped, retain the
highest inventory generation and archive the failed state. If the inventory
still lists workers, publish an empty inventory at a higher generation before
removing the stale marker and restarting. A lost gateway can leave execution
status unknown. Resolve it with the coordinated shutdown procedure in the
[gateway guide](../../docs/sql-gateway.md#change-workers-without-restarting-the-gateway).
