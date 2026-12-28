# Kubernetes worker scaling

For an automated rehearsal run [the local lab](../lab/README.md).
For a Helm release see [the chart](../../charts/curral/README.md). The
standalone renderer below remains the reference for the generated objects.

This experimental deployment scales **workers**. Send HTTPS traffic to
Service `curral` on port 8443. Each gateway has a fixed, single-replica
StatefulSet and owns two exclusive worker StatefulSets, one per class.
The gateway routes a query to one eligible worker. Adding a worker can
serve another query while the first is running. There is no redistribution
of an active query or borrowing idle slots from another gateway.

Use [manual membership](../cluster/MANUAL.md) outside Kubernetes.
The [local measurements](../../docs/sql-gateway-kubernetes.md) cover
functional behavior. For capacity approval follow [ACCEPTANCE.md](ACCEPTANCE.md).

## Images and prerequisites

Build both targets from the same checkout at the repository root. Use a
registry your nodes can access or preload the images on every eligible node.
Pin immutable image references for a deployment. The dedicated cluster
target omits standalone-only environment settings.

```sh
image=localhost/curral:cluster
operator=localhost/curral-operator:cluster
docker build --target cluster -t "$image" .
docker build -f deploy/kubernetes/Dockerfile -t "$operator" .
```

Use Python 3.11+, kubectl and a dedicated namespace. Check your current
context before applying resources. The renderer writes a JSON List to
stdout without accessing the API. Review the output first. It creates
namespaced roles, bindings, service accounts, services and StatefulSets.
The projected API credentials are mounted only in the initializer and
operator. Each role can get and update only its two named
`statefulsets/scale` resources. Restrict Pod creation, exec, secret access,
network traffic and entry to this namespace to trusted principals.

For a real deployment prepare the following inputs in that namespace.
Replace `i` with each gateway index starting at zero and `class` with
`interactive` and `batch`. The default DNS suffix is `cluster.local`.

| Object | Required contents |
| --- | --- |
| Secret `curral-config` | `catalog.yaml` referencing read-only files under `/data`, `users.yaml`, `policy.rego`, `pools.rego` and private CA **public certificate** `ca.pem`. Define authorization, `data.curral.pool` and `data.curral.limits` consistently. |
| Secret `curral-i-gateway` | `public.pem` and `public.key` for the client-facing DNS name. Give each gateway its own `gateway.pem` and `gateway.key` for mTLS with client DNS SAN `curral-gateway`. |
| Secret `curral-i-class` | One server certificate and key per possible ordinal as `<pod>.pem` and `<pod>.key`. The Pod mounts its own pair by name. Example SAN for namespace `analytics` is `curral-0-batch-0.curral-0-batch.analytics.svc.cluster.local`. |
| Secret `curral-quota` for shared quotas | `ca.pem`, `quota.pem` and `quota.key` for `curral-quota.<namespace>.svc.cluster.local`. |
| PVC `curral-snapshot` | Immutable snapshot accessible read-only on **all** eligible nodes. Provide a default StorageClass for a separate 1 GiB ReadWriteOnce audit claim per gateway and worker Pod. Monitor and archive audit logs. |

Keep the signing key outside Kubernetes. Provision leaf certificates for
every ordinal up to the configured maximum minus one. Rotate keys through a
drained replacement. Use identical snapshot contents and release settings
on all Pods. Keep the headless DNS services private. They publish unready
addresses for discovery and must never be used as the public ingress.

## Deploy

For a single gateway with local quotas, set `ns`, `image` and `operator`
and run the following in Bash. The namespace and inputs must already exist.

```bash
set -eo pipefail
render() {
  python3 -B deploy/kubernetes/render.py --namespace "$ns" \
    --image "$image" --operator-image "$operator" "$@"
}
render --interactive-max 3 --interactive-warm 1 --batch-max 2 | kubectl -n "$ns" apply -f -
```

For two gateways use a fresh installation and the following sequence
instead. Define the same `render` function. The coordinator writes a new
epoch once per boot. The helper container sees the read-only epoch volume.
Use the same flags and epoch for the entire release.

```bash
deploy_pair() {
  kubectl -n "$ns" wait --for=create pod/curral-quota-0 --timeout=90s
  kubectl -n "$ns" wait --for=condition=Ready pod/curral-quota-0 --timeout=120s
  epoch=$(kubectl -n "$ns" exec curral-quota-0 -c epoch -- \
    python3 -c 'print(open("/epoch/current").read().strip())')
  render --gateways 2 --epoch "$epoch" "$@" | kubectl -n "$ns" apply -f -
  for i in 0 1; do
    kubectl -n "$ns" wait --for=create "pod/curral-$i-gateway-0" --timeout=90s
    kubectl -n "$ns" wait --for=condition=Ready "pod/curral-$i-gateway-0" --timeout=180s
  done
}
render --quota-only | kubectl -n "$ns" apply -f -
deploy_pair
```

If the epoch file has not appeared, inspect the coordinator and repeat
`deploy_pair` after the file is available. Check the Service endpoints,
worker placement and actual query results before admitting clients.

The following sizes and file names are reference renderer defaults.
For custom resources, engine limits, queues, Secret keys, persistent storage
and per-class scaling, use the [Helm profile settings](../../charts/curral/README.md#sizing-and-configuration).

* Each pool starts with a floor of one plus `--interactive-warm` or
  `--batch-warm` (default zero). Maxima default to two each, range 1–32.
  Changes to the global ID map require a coordinated rollout. Use
  `--domain` for a custom DNS suffix. The default `--user-limit 1`
  sets both user and actor concurrency limits. Queue bounds are 16 per
  class, four per identity and five seconds of waiting per gateway.
* A worker requests and limits one CPU, 768 MiB RAM and 1536 MiB temporary
  storage. One slot runs DuckDB with one thread, 128 MiB memory and
  1024 MiB spill. Required hostname anti-affinity separates replicas of
  the same worker set and separates gateway Pods. Different sets may
  share a host. Verify physical placement and provision enough nodes.
* The operator changes replica counts. Configure a node autoscaler and
  suitable machine pools separately if pending Pods should trigger new
  machines. Without eligible capacity they remain pending. Choose warm
  capacity for requests whose deadlines are shorter than startup.
* By default scaling reacts to sustained demand, queue and resource
  pressure. `--predictive --forecast-budget 20` additionally allows
  forecast prewarming with a per-pool budget in worker-seconds per
  rolling minute. History and charges reset on sidecar restart. Use
  `--hold` without prediction for a fresh fixed-capacity benchmark.
  It still reconciles the declared floor and outstanding changes.

## Gateway MCP

Add `--mcp` to the application render command to enable authenticated
`POST /mcp` on the existing gateway HTTPS listener. This option defaults
to off. Use the shared `curral:8443` Service without session affinity.
No additional Service, worker listener or Flight port is required.

## Experimental Flight SQL

Add `--flight-port 31337` to the application render command with Arrow-enabled
images on gateways and workers. Zero (default) disables Flight. Use a port
from 1024 through 65535 except 8443, 9090 and 9543. The renderer passes
`--flight-listen :31337` only to gateways. Ordinary HTTP requests, including
Arrow IPC, can use the shared `curral:8443` Service without affinity.

For Flight, use separate private targets. For example, in namespace `analytics`
with two gateways and the default cluster domain, an operator-managed proxy
can assign one stable client endpoint per upstream.

| Client endpoint | Private upstream |
| --- | --- |
| `sql.example.com:31337` | `curral-0-gateway.analytics.svc.cluster.local:31337` |
| `sql.example.com:31338` | `curral-1-gateway.analytics.svc.cluster.local:31337` |

Keep each gateway StatefulSet at one replica. Restrict Flight ingress to
trusted callers with network policy and keep worker and peer ports private.
Use TLS passthrough with the client hostname on the gateway certificate,
or gRPC over HTTP/2 with verified upstream TLS. Check HTTPS `/readyz` on
each gateway before assigning sessions because headless DNS includes
unready Pods.

The manifests supply no proxy or session affinity. Keep login, prepare,
fetch and cancellation on the same gateway process across all channels.
Round robin and connection-only pinning can split a session. Drain old
sessions before replacing a Pod. After a failure, start a fresh session
and recreate handles. See [Flight routing and recovery](../../docs/sql-gateway-flight.md).

## Reconciliation and recovery

With the optional [gateway journal](../../docs/sql-gateway-recovery.md#gateway-restart-recovery),
the operator suspends inventory withdrawal and replica deletion while
recovery is pending or the journal reports failure. It may still provision
an already published target needed to reach an original worker. Reconciliation
requires fresh acknowledgements before any later deletion.

After three successful boots the policy can defer growth due solely to
high utilization with free slots, for up to the measured startup horizon
from the first high sample, capped at 15 seconds. Saturation, slow waits,
backlog, refusals and resource pressure can still drive growth. With one
slot per worker and a maximum of two workers, full utilization triggers
the normal reaction. Forecasting still requires recurring demand, a
measured startup horizon, confidence and budget. Compare `decision`,
`growth_deferred` and `ready` events in the operator log. A forecast is
useful only if the new capacity can serve the next burst.

The initializer reads replica counts and writes generation 1 on a new
gateway Pod. A sidecar restart reuses the same Pod's inventory. The
operator atomically publishes the desired inventory, writes an absolute
replica count with the API resource version and rereads after ambiguous
responses. The gateway checks worker identity, mTLS, revision and readiness
before dispatch. Kubernetes TCP readiness alone cannot authorize a worker.

Only the idle highest ordinal is eligible for removal. The operator records
the gateway start time, withdraws the ID, waits for accepted generation
and verifies zero readiness and zero active reservations on a later scrape.
Keep exactly one writer. Do not scale gateway StatefulSets above one,
attach HPA/KEDA, override worker replicas via GitOps or edit inventory by
hand. StatefulSets use `OnDelete`. Drain before planned maintenance.

```sh
kubectl -n "$ns" get pods -o wide
kubectl -n "$ns" get sts
kubectl -n "$ns" get endpointslice -l kubernetes.io/service-name=curral
kubectl -n "$ns" logs curral-0-gateway-0 -c operator --tail=50
```

Alert on repeated `reconcile_failed`, `reconciliation_pending` (120 seconds),
missing endpoints, stalled Pods and exhausted storage. A gateway loses
Service readiness if a class loses all capacity or quota readiness fails.
Check gateway metrics on Pod loopback port 9090. If drain history is lost,
keep the worker alive, block dispatch and reconcile outstanding attempts
from worker and audit records. A gateway restart alone cannot prove completion.
For recorded leases, restore the [gateway journal and original inventory](../../docs/sql-gateway-recovery.md#gateway-restart-recovery).
Avoid forced Pod deletion and concurrent old and
new instances. Never retry a query of uncertain outcome automatically.

**In-memory quota recovery.** One in-memory coordinator serves both
gateways. Losing it or changing its epoch blocks new admissions. A
container restart cannot overwrite the existing epoch. Follow the
[recovery procedure](../../docs/sql-gateway.md#coordinate-dedicated-pools-across-gateways).
Stop ingress, drain both gateways and resolve outstanding work. Stop their
StatefulSets first to stop reconciliation, then stop all worker sets.
Verify all old processes have exited before replacing the coordinator Pod.
Read the fresh epoch and recreate the drained gateway and worker sets with
the new configuration. Preserve audit claims. Reapplying a template alone
does not replace running Pods or undo explicit zero replica counts. Verify
both paths, quotas and audit continuity before restoring ingress.

## Disposable two-gateway lab

Use an isolated cluster with two schedulable nodes, the two preloaded images,
a matching local Curral binary, OpenSSL and the Bash functions above.
For rootless local nodes see the [kind setup guide](https://kind.sigs.k8s.io/docs/user/rootless/).
The lab uses short-lived credentials, a small ConfigMap snapshot, ephemeral
audit and public TLS for localhost. Keep the fixture directory private.

```bash
ns=curral-lab
lab=$(mktemp -d)
d="$lab/inputs"
python3 -B deploy/kubernetes/fixture.py --directory "$d" --namespace "$ns" \
  --curral-bin "${CURRAL_BIN:-curral}"
kubectl create namespace "$ns"
for folder in "$d"/curral-*/; do
  folder=${folder%/}
  kubectl -n "$ns" create secret generic "${folder##*/}" --from-file="$folder"
done
kubectl -n "$ns" create configmap curral-snapshot --from-file="$d/scale.duckdb"
render --quota-only | kubectl -n "$ns" apply -f -
deploy_pair --fixture --predictive
```

In separate terminals forward the two gateways for direct checks.
For the optional restart drill, while the extra worker is serving, run
`kubectl -n curral-lab exec curral-0-gateway-0 -c operator -- python3 -c 'import os,signal; os.kill(1,signal.SIGTERM)'`
in a third terminal. Use this only in the disposable lab. Check the
operator restart count and the previous and current logs for a single
expansion followed by a confirmed reduction.

```sh
kubectl -n curral-lab port-forward pod/curral-0-gateway-0 20500:8443 20502:9090
kubectl -n curral-lab port-forward pod/curral-1-gateway-0 20501:8443
```

In the original shell run the smoke check. Adjust rows so the first batch
stays active until expansion, within the query timeout.

```bash
python3 -B deploy/kubernetes/smoke.py --directory "$d" --rows 65000
kubectl -n "$ns" wait --for=delete pod/curral-0-batch-1 --timeout=90s
kubectl -n "$ns" get sts
```

Expect an interactive success during the long batch, a cross-gateway 429
for the same identity, a second batch success and quota release. Confirm
the pool actually returns to one replica. The `grew` timer starts at the
first batch submission and includes the second batch probe. The `withdrawn`
timer starts after the first batch finishes and ends once the gateway
reports one ready batch slot again. Confirm Pod deletion separately.
After the test stop both forwards,
delete only the disposable namespace and securely discard its private
fixture directory.
