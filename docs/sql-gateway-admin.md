# Administer a Kubernetes SQL gateway

Use a trusted local `kubectl` and kubeconfig. Pass the context and namespace
explicitly on each invocation. The command ignores `CURRAL_*` defaults.
Each invocation checks the gateway Pod name, namespace, labels, controlling
StatefulSet and container names. It operates on one shard. Reads default to
`curral-0-gateway`. Select `curral-1-gateway` separately in a two-shard deployment.

## Inspect a shard

```bash
target=(--context staging --namespace analytics --gateway curral-0-gateway)
curral cluster status   "${target[@]}"
curral cluster doctor   "${target[@]}"
curral cluster workers  "${target[@]}"
curral cluster queries  "${target[@]}"
curral cluster queues   "${target[@]}"
curral cluster history  "${target[@]}"
curral cluster diagnose "${target[@]}"
```

| Command | What to look for |
| --- | --- |
| `status` | Pod readiness, accepted inventory generation, degradation, uncertain reservations, eligible workers, capacity and demand per class |
| `doctor` | Exits nonzero for an unready Pod, missing or zero generation, degradation, uncertain reservations, or zero capacity in either class |
| `workers` | Eligibility and occupied slots by class and configured ordinal. Unprovisioned ordinals can also show zero readiness |
| `queries` | Aggregate active reservations per class, including unconfirmed executions |
| `queues` | Requests waiting for admission per class |
| `history` | Selected lifecycle, scale, decision and failure events from the current operator container's last 100 log lines, capped at 256 KiB |
| `diagnose` | Status, worker gauges and history together |

All commands require access to get the target Pod. Metrics commands also
need permission to port-forward to Pods. The CLI temporarily binds a random
IPv4 loopback port to the gateway's private port 9090, fetches `/metrics`
without an HTTP proxy or redirects, then stops the forward. History and
diagnose require access to `pods/log`. If metrics are unavailable, run
history separately. Raw logs, arbitrary labels, SQL, user identifiers,
credentials and kubectl diagnostics are excluded from output.

## Request capacity

Both preview and apply require permission to exec into the operator
container (`pods/exec`). This is powerful access. Reserve it for trusted
administrators. The operator must support `ADMIN_REQUESTS=v1` and run with
`HOLD=false`. Scale and drain require an explicit gateway StatefulSet and
one class, `interactive` or `batch`.

```bash
pool=(--context staging --namespace analytics --gateway curral-0-gateway --class batch)
curral cluster scale "${pool[@]}" --replicas 3
curral cluster scale "${pool[@]}" --replicas 3 --apply
```

The first command previews the request. Check the prior target, inventory
count and permitted range before applying. Each invocation reads live state.
The minimum includes warm capacity. Numeric targets must fall between
`min + warm` and `max` in the operator's pool configuration.

Once the previous change has settled, preview and request removal of
the highest ordinal with one drain.

```bash
curral cluster drain "${pool[@]}"
curral cluster drain "${pool[@]}" --apply
```

Drain requests one fewer worker. It refuses to go below the floor or
proceed when the observed manual target or replica count differs from
inventory. The operator controls replica changes one ordinal at a time.
It waits for safe removal, including confirmation of the new inventory and
zero outstanding reservations. Busy or uncertain workers can delay the
change. Check `workers`, `status` and `history`. Never scale worker sets
directly or delete Pods to force a drain.

A successful apply confirms an **asynchronous request**. The CLI runs fixed
Python code via kubectl exec with separate arguments. It atomically installs
a decimal target in `/inventory/<class>.desired`. The override lasts through
sidecar restarts until cleared or the gateway Pod is replaced. To return
the class to automatic control, remove its request through the CLI.

```bash
curral cluster scale "${pool[@]}" --replicas auto
curral cluster scale "${pool[@]}" --replicas auto --apply
```

If the preview reports `previous_target=invalid`, the regular override file
contains a malformed or out-of-bounds target. The preview leaves it intact.
The second command clears it and reports the same prior state. Numeric
scaling and drains stay blocked until recovery. The CLI refuses symlinks
and other nonregular files, even with `--apply`.

The command has a 25-second overall deadline. If interrupted or timed out,
an applied request may already be recorded. Preview `scale --replicas auto`
without `--apply` and check `previous_target` and inventory before retrying.
Repeating a completed drain can request removal of another worker.
