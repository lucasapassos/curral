# Curral on Kubernetes

For a disposable local cluster, start with
[`make lab-up lab-deploy`](../../deploy/lab/README.md). It creates a private
kubeconfig and checks cluster ownership. The instructions below target a
separately provisioned cluster.

Run from the repository root. Use a dedicated namespace with the images
and [external inputs](../../deploy/kubernetes/README.md#images-and-prerequisites)
already available. The defaults expect the cluster and operator images tagged
`lab` on eligible nodes. Set both repositories and tags explicitly for a registry.
Prepare the `curral-config` Secret. Unless using [cert-manager](#optional-cert-manager),
also supply `curral-quota` (shared quotas) and
`curral-<index>-{gateway,interactive,batch}`, including worker keys for
every ordinal below each maximum. Supply the read-only `curral-snapshot` PVC
and default storage for 1 GiB audit claims. Only disposable labs should set
`fixture=true` for a ConfigMap snapshot and ephemeral audit logs.

Resource names are fixed. Install at most one application release and one
quota release per namespace. Set the exact kubeconfig path and context in your shell. Inspect the
target before applying changes.

```bash
set -eo pipefail
: "${CURRAL_KUBECONFIG:?select a kubeconfig}" "${CURRAL_CONTEXT:?select a context}"
ns=analytics
kubectl --kubeconfig "$CURRAL_KUBECONFIG" --context "$CURRAL_CONTEXT" cluster-info
h=(helm --kubeconfig "$CURRAL_KUBECONFIG" --kube-context "$CURRAL_CONTEXT" -n "$ns")
k=(kubectl --kubeconfig "$CURRAL_KUBECONFIG" --context "$CURRAL_CONTEXT" -n "$ns")
```

For a single gateway run `"${h[@]}" install curral charts/curral`.
For two gateways use a fresh namespace and at least two eligible nodes.
The following two-release example uses the default in-memory coordinator.
For persistent quota state see [external etcd](#external-etcd).

```bash
"${h[@]}" install curral-quota charts/curral --set quota.only=true --wait
epoch=$("${k[@]}" exec curral-quota-0 -c epoch -- \
  python3 -c 'print(open("/epoch/current").read().strip())')
"${h[@]}" install curral charts/curral --set gateway.replicas=2 \
  --set-string quota.epoch="$epoch" --wait
"${k[@]}" get pods -o wide
"${k[@]}" get endpointslice -l kubernetes.io/service-name=curral
```

If the epoch file is still pending, repeat the read before installing the
application. Verify queries and quotas through both gateways. Route HTTP clients
to HTTPS Service `curral:8443`. Headless Services publish unready addresses
for discovery. Keep them and the internal quota endpoint private.

Each gateway controls two exclusive worker sets. Per class, `min` is the
total floor (renderer warm count plus one), with 1 ≤ min ≤ max ≤ 32.
Only the operator writes worker replica counts. Disable competing autoscalers
and GitOps scale overrides. Keep each gateway StatefulSet at one replica.
`domain` and `forecastBudget` correspond to the renderer's DNS suffix and
forecast worker-seconds per minute. Choose at most one of `hold` and
`predictive`. See [values.yaml](values.yaml) for defaults.

## Gateway MCP

Set `--set gateway.mcp=true` to pass `--mcp` to gateways only. This enables
authenticated Streamable HTTP at `POST /mcp` on `curral:8443`. It defaults
to off and needs no extra port or session affinity. Allow the path only
for intended clients at your HTTP ingress.

## Experimental Flight SQL

With Arrow-enabled gateway and worker images, set `--set gateway.flightPort=31337`
on the application release. This adds `--flight-listen :31337` to each gateway
and names the port `flight` on its private headless Service. Choose 1024–65535
except 8443, 9090 and 9543. The default of zero omits both the flag and port.
With `config.serviceFiles`, leave `gateway.flight.listen` empty in `gateway.yaml`
and configure Flight limits there. A nonzero chart port overrides the file
address. At zero an explicit file address can still open a Pod listener.

Only HTTP, including Arrow IPC, can use the shared `curral:8443` endpoint
without affinity. Target `curral-0-gateway:31337` and, for two gateways,
`curral-1-gateway:31337` separately within the namespace. Follow the
[external proxy routing guidance](../../deploy/kubernetes/README.md#experimental-flight-sql)
to pin every channel of a session to one process. The chart installs no
proxy or affinity mechanism.

## Sizing and configuration

Save overrides in a values file and pass it with `-f profile.yaml` to the
application install. This example keeps two batch workers per gateway and
allows the interactive pool to grow to four. The example assumes a Secret
named `analytics-config` containing all [required files](../../deploy/kubernetes/README.md#images-and-prerequisites)
plus `roles.yaml`.

```yaml
config:
  existingSecret: analytics-config
  policyData: [roles.yaml]
snapshot:
  claimName: analytics-snapshot
audit:
  size: 8Gi
queryTimeout: 2m
gateway:
  resources:
    requests: {cpu: 500m, memory: 512Mi}
    limits: {cpu: "1", memory: 1Gi}
  queue: {perClass: 32, perIdentity: 4, timeout: 10s}
workers:
  interactive:
    autoscaling: {enabled: true, min: 1, max: 4}
  batch:
    autoscaling: {enabled: false, min: 2}
    concurrency: 2
    engine: {threads: 2, memoryMiB: 512, tempMiB: 2048}
    tmpSize: 5Gi
    resources:
      requests: {cpu: "2", memory: 2Gi, ephemeral-storage: 6Gi}
      limits: {cpu: "4", memory: 3Gi, ephemeral-storage: 7Gi}
```

- Both classes support the same settings. Nested `autoscaling.min` and
  `autoscaling.max` override the corresponding legacy `min` and `max`
  independently. Scaling defaults to enabled. When disabled, the operator
  keeps the effective minimum and ignores the maximum for inventory,
  certificates and scaling. Drain excess workers before lowering a maximum
  or pinning below the live count. The operator rejects unexpected ordinals.
- `concurrency` sets worker capacity and operator slots (1–128).
  `userLimit` still caps concurrent work per user and actor. Each gateway and
  worker receives the same ordered engine settings for all worker IDs.
  Coordinate changes to this map, policy files and query timeout across
  the cluster. The StatefulSets use `OnDelete`.
- Size CPU, memory and ephemeral storage for concurrent queries plus process
  overhead. Set `tmpSize` for the /tmp emptyDir on each class or gateway.
  Keep spill within that volume and leave room for logs in ephemeral storage.
  Partial resource overrides inherit unspecified requests and limits.
- Queue limits apply per gateway. Keep `perIdentity` at or below `perClass`.
  Disable queueing with `{perClass: 0, perIdentity: 0, timeout: 0s}`.
  Use positive whole units such as `500ms`, `10s` or `1m30s` for active
  timeouts. `queryTimeout` applies to both gateways and workers.
- Enable `config.serviceFiles` to read `gateway.yaml` and `worker.yaml`
  from the config Secret. Each uses the [curral.yaml format](../../docs/settings.md).
  The init profile enables this option and sets JSON logging. Existing releases
  default to false. Keep settings shared by the revision identical across roles.
  Helm supplies higher-priority flags for identity, TLS, policies, capacity,
  discovery and queueing. Restart affected Pods after changing a Secret.
- List extra JSON or YAML Secret keys in `config.policyData`. Each becomes
  an additional `--policy` file under /config after policy.rego and pools.rego.
  A separate quota release using cert-manager needs the same
  `config.existingSecret` for ca.pem. The chart never creates this Secret.
- `snapshot.claimName` selects an existing read-only snapshot PVC.
  `audit.size` sets each new audit claim. Plan resizing separately because
  Kubernetes restricts changes to StatefulSet claim templates. Fixture
  mode keeps the lab ConfigMap and ephemeral audit storage.

## Released images

Download `curral-0.13.0.tgz` and `SHA256SUMS` from the
[GitHub release](https://github.com/lucasapassos/curral/releases/tag/v0.13.0)
and verify the chart checksum. Set these values in the deployment profile
to use published images in place of the local lab builds.

```yaml
image:
  repository: lucasapassos/curral
  tag: v0.13.0-cluster
operatorImage:
  repository: lucasapassos/curral
  tag: v0.13.0-operator
```

Use the same release on all nodes. Supply the required Secrets, snapshot
and storage described above. Substitute the downloaded chart archive for
`charts/curral` in the Helm commands and pass the profile with `-f`.

## Optional shard isolation

For a fresh two-gateway application install, add `--set gateway.isolateShards=true`
to the application command above. Leave it off for quota-only releases.
By default, a worker can share a node with the other gateway. With isolation,
each gateway and its interactive and batch workers carry a `curral-shard` Pod
label. Required hostname anti-affinity keeps those Pods off every host used by
the other shard in the same namespace. Each worker set still spreads its own
replicas across hosts.

With both worker classes capped at two replicas per shard, plan for **at least
four eligible execution nodes** at full scale, two per shard. Allow extra
capacity for uneven placement and node loss. The snapshot PVC must be readable
across those nodes. Prefer `WaitForFirstConsumer` for topology-sensitive audit
storage. Already bound PVCs can pin Pods to incompatible nodes and leave them
Pending. Enable isolation only on fresh installs. An `OnDelete` upgrade leaves
existing Pods without the new labels and scheduling rules.

Quota Pods retain their own placement rules and can share execution hosts.
Plan coordinator availability and etcd quorum separately. Losing either can
still interrupt both gateways.

## Gateway quota journal

On a fresh coordinated deployment with persistent audit PVCs, set
`gateway.journal=true` on the application release. Set `workerFence=true`
as well to recognize the immediate successor of an interrupted worker.
Leave the journal disabled on quota-only releases. It is off by default.
Each gateway needs its own trusted Linux volume with durable directory
sync and exclusive locking. The gateway stores private lease records in
`/audit/gateway-journal`. A single pending reservation can keep that
gateway out of service until its worker can prove completion.

Deploy the matching operator to retain the worker during recovery. Drain
the old processes and check the journals are empty before changing quota
epoch, revision or storage. Read the [recovery procedure](../../docs/sql-gateway-recovery.md#gateway-restart-recovery)
before enabling the feature. The lab has a [restart drill](../../deploy/lab/README.md#onda-2).

## External etcd

Provision a private, persistent etcd cluster independently. Reserve one
absolute key per deployment. Restrict client credentials to the necessary
read/write access on that key. Use a dedicated Secret named `curral-etcd`
containing `ca.pem`, `client.pem` and `client.key`. Only coordinator Pods
mount it. Keep private keys out of values, command arguments and Helm
history. Check each endpoint against its server certificate and CA.
Use up to eight comma-separated HTTPS origins with lowercase DNS hosts and optional
ports, without paths, spaces, userinfo or query strings. Limit the key to 512 bytes and use simple
segments starting with a letter, digit, underscore or hyphen.

From a trusted admin host with the same Curral version, initialize a
**new, unused** key once. Supply protected files matching the etcd Secret.
The CLI prints a random epoch once. Record it durably with the cluster and
key and retain it across upgrades. The chart never runs initialization.
If the outcome is uncertain, stop and reconcile the existing state before
proceeding. Never delete a key or generate a replacement epoch to retry.

```bash
epoch=$(curral quota-coordinator --etcd-init \
  --etcd-endpoints https://a.example.net:2379,https://b.example.net:2379 \
  --etcd-key /curral/analytics \
  --etcd-ca /secure/ca.pem --etcd-cert /secure/client.pem \
  --etcd-key-file /secure/client.key)
[[ "$epoch" =~ ^[0-9a-f]{32}$ ]] || exit 1
printf '%s\n' "$epoch"
```

For one release save the following as `analytics.yaml`. Set both image
references for your deployment. The two coordinators share a Service and
require distinct hosts. Their local epoch files are ephemeral. The external
key holds the persistent state.

```yaml
gateway:
  replicas: 2
quota:
  backend: etcd
  replicas: 2
  etcdEndpoints: "https://a.example.net:2379,https://b.example.net:2379"
  etcdKey: /curral/analytics
  etcdSecret: curral-etcd
```

```bash
"${h[@]}" install curral charts/curral -f analytics.yaml --set-string quota.epoch="$epoch" --wait
```

For **separate releases**, use the same file with `--set quota.only=true`
on the coordinator release. On the application release supply
`--set gateway.replicas=2 --set-string quota.epoch="$epoch"` and omit the
etcd file and backend settings. This selects the existing Service without
creating another coordinator. Keep image and DNS settings consistent.
Only the in-memory coordinator provides the epoch reader sidecar.

If etcd authentication is enabled, store a scoped Authorization token under
`token` in the etcd Secret and set `quota.etcdAuthToken=true`. Supply the
same authorization during initialization with `--etcd-token-file`. The JSON
gateway requires its own authorization check. Rotate replicas before the
token expires. The readiness probe on port 9538 checks the pinned store.
Keep this probe off public networks. See [coordination](../../docs/sql-gateway-coordination.md).

## Optional one-hop overflow

With two gateways and a shared quota epoch, set `gateway.peerOverflow=true`
to allow eligible SELECTs to use available capacity on the other gateway.
Review [peer authentication and failure semantics](../../docs/sql-gateway-peer.md)
first. The receiving gateway gets the original bearer token and SQL. Keep
port 9543 private to the pair and enforce that boundary in the cluster.

When cert-manager is disabled, add `peer.pem` and `peer.key` to each
`curral-<i>-gateway` Secret. Each server leaf needs the exact DNS SAN
`curral-<i>-gateway.<namespace>.svc.<domain>` for its own Service, signed
by the internal CA. The client identity is `curral-gateway`. With
cert-manager enabled the chart requests the additional server leaves.
Restart both gateway Pods sequentially to activate a compatible change.

## Worker restart fencing

Set `workerFence: true` only with durable per-ordinal Linux audit volumes.
Each worker uses `--worker-fence-file /audit/worker.fence`. The chart rejects
fixture storage. Require exclusive attachment, reliable local file locks
and durable filesystem writes. ReadWriteOnce alone allows multiple Pods on
one node. A local lock cannot fence another host accessing a different copy.
Never share, clone, clear or roll back live fence files. Preserve the same
PVC on restart. Confirm that an old node has lost access and its process
has stopped before reattaching after a partition. Reconcile lost or damaged
state with ingress closed.

## Optional cert-manager

Install cert-manager first and prepare two distinct namespaced Issuers.
Restrict issuance for the private CA to this deployment. Keep the signing
keys outside the workloads. Supply `curral-config` as usual, including the
trusted internal CA bundle in `ca.pem`. The quota projection reads only
that key. Keep the external etcd Secret separate.

```yaml
certManager:
  enabled: true
  internalIssuer: curral-private
  publicIssuer: edge
  publicDNSName: sql.example.net
```

The chart requests separate public server and internal client keys per
gateway. Clients must use the configured public hostname. Internal clients
use the exact DNS SAN `curral-gateway`. Worker server SANs use the full Pod
DNS name for each possible ordinal, including idle capacity. The quota
server SAN uses the full Service DNS name. Set `domain` correctly. A
coordinator-only release needs just `enabled` and `internalIssuer`.
Reserve the generated Secret names (Certificate names) for cert-manager.
These replace the manually supplied gateway, worker and quota TLS Secrets.
Check Certificate readiness, issuers, chains, usages, SANs and expiry before
opening ingress. Schedule drained Pod replacement after renewal because
processes load keys at startup and worker subPath mounts retain old files.

## Maintenance

All StatefulSets use `OnDelete`. Helm upgrade and rollback change templates
without replacing existing Pods, restoring explicit zero counts, reverting
external inputs or recovering in-memory quotas. Keep release ownership fixed.
Switching between combined and separate modes can delete the coordinator.
Keep the full intended values for each release. Changes
to fixture storage can require recreation due to immutable claim templates.

Before changing images, credentials, topology, worker maps or epochs, stop
ingress, drain both gateways and resolve outstanding queries. Stop gateway
sets first, then workers. Verify old processes have exited. Preserve audit
claims. Follow [coordinated recovery](../../deploy/kubernetes/README.md#reconciliation-and-recovery)
for in-memory coordinator replacement, including after failure. Read the fresh
epoch and recreate the drained application sets together. Avoid automatic
rollback to a stale epoch or mixed revisions. Check endpoints, audit
continuity and both query paths before restoring traffic.

For etcd, verify cluster health, backups, key and recorded epoch before
replacement. Preserve the key and epoch. Replace compatible coordinator
Pods one at a time, waiting for each endpoint and checking a quota operation
before the next. Persistent coordinators reuse a local epoch file only
when it matches the loaded epoch. Keep the external ledger intact. For
incompatible changes stop all participants after draining and reconcile
outstanding reservations first. Restore coordinators before workers and
gateways. Explicitly restore any sets scaled to zero and verify operator
ownership of worker scaling. Test shared limits through both gateways
before reopening ingress. On uncertain state, quorum loss or stale backups,
keep traffic stopped until reconciled.

## Offline verification

With Helm 3 on PATH (or set `HELM` to its path), run
`uv run --no-project --with pyyaml python charts/curral/verify.py`.
This runs strict lint, compares all objects with `deploy/kubernetes/render.py`
including argument order and embedded pool JSON, and tests invalid values.
