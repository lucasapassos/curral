# Kubernetes SQL gateway scaling

Each gateway operator reconciles its own interactive and batch StatefulSets.
The operator uses the gateway scrape and the existing named StatefulSet
`/scale` permissions. No new environment variables or RBAC grants are needed.

## When the operator grows a pool

The usual demand, refusal and pressure rules remain active while the operator
learns startup time. After three successful provision-to-ready observations,
the operator can also grow one ordinal with decision reason `backlog`.
It requires a stable, ready pool, at least half the slots occupied, and
nondecreasing demand (occupied slots plus queued requests). Any of these
signals qualifies.

* The queue stays nonempty across scrapes spanning at least one sampling
  interval. This measures observed queue occupancy. Requests can turn over
  between scrapes, so the oldest request's actual age is unknown.
* Mean completed queue wait reaches 50 ms in each of two consecutive
  intervals. The operator divides the change in the queue stage's
  `duration_seconds_sum` by the change in `duration_seconds_count`.
  An interval with no completions breaks the streak.
* Demand rises twice in succession and the slower rate would exhaust spare
  slots before another worker could serve. The horizon is the p95 of the
  last 32 successful starts plus two seconds for probing and one sampling
  interval, capped at 15 seconds. For example, four free slots at half a
  slot per second last eight seconds. A ten-second lead warrants growth.

Gaps over three normal one-second intervals, counter resets, transitions
and readiness loss discard short-term evidence. Automatic decisions retain
the 15-second cooldown, maximum, minimum plus warm floor, quiet shrink
window and drain safeguards. Live demand can trigger growth with prediction
disabled. Optional periodic prewarming still requires forecast confidence
and budget. Startup history is local to the operator process.

## Diagnosing a stalled scale-up

Follow `decision` (published inventory), `scale` (successful scale write)
and `ready` (gateway eligibility and matching slot capacity). A lost write
reply can skip the scale log. The operator reads back the absolute target.
After 120 seconds in a stage, `reconciliation_pending` reports the pool,
StatefulSet, target, desired replicas from Kubernetes, pending count,
elapsed seconds and a hint. It repeats at most once every 120 seconds per
stage. Elapsed time starts at the first observed mismatch in that stage.

| Stage suffix | Meaning of pending | What to check |
| --- | --- | --- |
| `_provision` | Inventory target minus desired replicas | Scale write errors, permissions and other writers |
| `_readiness` | Desired replicas minus gateway-ready workers | Pod events, unschedulable Pods, available nodes, image pulls and worker connectivity |

The operator cannot see Pod phases. A worker waiting for a gateway probe
can look like a Pending Pod. If pending is zero, compare `capacity` with
`expected_capacity` and check gateway membership. Use an administrator's
credentials to inspect Pods and events. Adding replicas requires enough
cluster capacity or a separately configured node autoscaler.

## Temporary administrator target

An administrator with exec access can set a target in the gateway Pod's
operator container. Set `NS` and `POD` to the namespace and gateway Pod.
This example requests two batch workers. Use `interactive.desired` for
the other pool.

```sh
kubectl -n "$NS" exec "$POD" -c operator -- sh -ec '
  tmp=$(mktemp /inventory/.batch.XXXXXX)
  printf "%s\n" 2 > "$tmp"
  mv "$tmp" /inventory/batch.desired
'
kubectl -n "$NS" logs "$POD" -c operator
```

Publish a regular file atomically in the same directory. Use ASCII decimal
digits without leading zeros, optionally followed by one LF. The inclusive
range is the warm floor through the configured maximum. The operator reads
at most six bytes. Invalid or unreadable files freeze new decisions for
that pool and produce `invalid_override` once per observed invalid episode.

The operator holds the requested count and logs each step with reason
`admin`. Explicit steps bypass automatic demand thresholds and cooldown.
Each step waits for accepted inventory and ready capacity. Shrink waits
for an idle highest ordinal, publishes its withdrawal, and verifies drain
on a later scrape before reducing replicas. A busy tail can delay shrink.
`HOLD=true` blocks new decisions, including administrator requests.
Published transitions and floor recovery still reconcile.

To resume automatic decisions, remove the file.

```sh
kubectl -n "$NS" exec "$POD" -c operator -- rm -f /inventory/batch.desired
```

The override survives operator restarts in the same Pod. Pod replacement
clears the temporary inventory volume. Changing or removing the file never
reverses a step already published. Leave `workers.json` and drain markers
under operator control.
