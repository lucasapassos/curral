# Manual worker capacity

An operator starts and stops machines or containers. `membership.py` edits one
gateway's existing `--worker-file` format and reads its local Prometheus endpoint.
It never provisions, stops or automatically scales anything. Autoscaling is
reserved for Kubernetes. These examples use a Linux gateway and two external
workers, one Docker and one bare machine.

## Prepare the revision and identities

* Pin the same Curral executable everywhere, including the binary inside the
  image. Use identical users, identity mapping, ordered policies, shared limits,
  engine settings and immutable read-only snapshot contents. Follow the
  [gateway guide](../../docs/sql-gateway.md) for the catalog and snapshot layout.
  Synchronize clocks. Use private DNS pointing directly to each worker, without
  load balancing or shared aliases.
* On each host place the shared configuration under `/etc/curral`, including
  [pools.rego](pools.rego) alongside your authorization policy. Put closed
  snapshots under `/srv/snapshots` at the catalog paths. Give each process
  a separate writable `/var/log/curral` and workers private spill space.
* Use a private mTLS CA. Install its public `ca.pem` and only the local
  `node.pem` and `node.key` under `/etc/curral`. The gateway client certificate
  must have DNS SAN `gateway.internal`. Worker server SANs must match
  `a.internal` and `b.internal` respectively. Protect the gateway key as an
  identity delegation credential. Restrict worker access to gateway hosts.
  Keep secrets out of arguments, IDs, inventory and logs.
* Declare **all** planned IDs, including spares, on every process before
  rollout. Each ID belongs to exactly one class. Both classes are required.
  Adding a binding changes the revision and needs a coordinated rollout.
  With this module the trusted `interactive` role selects the interactive
  class. Other callers use batch. Configure roles in the trusted
  [identity source](../../docs/authentication.md). SQL authorization, masks
  and filters still apply. A class with no healthy worker returns 503 even
  when the other class is healthy.

Build the dedicated cluster target once from the repository root. Extract the
binary from that exact image for the gateway and bare worker.

```bash
docker build --target cluster -t curral-cluster:manual .
IMAGE=$(docker image inspect --format '{{.Id}}' curral-cluster:manual)
container=$(docker create "$IMAGE")
docker cp "$container:/usr/local/bin/curral" ./curral
docker rm "$container"
sha256sum ./curral
```

Transfer the image to the Docker host and use the recorded immutable image ID
as `IMAGE` there. Install the extracted binary as `/usr/local/bin/curral` on
compatible Linux hosts of the same architecture. On each host, compare
`sha256sum "$(command -v curral)"` with the build output before startup.

Define this Bash array on each host. Include any additional shared policy
and identity flags from your deployment in the same order everywhere.

```bash
common=(
  --catalog /etc/curral/catalog.yaml --users /etc/curral/users.yaml
  --policy /etc/curral/policy.rego --policy /etc/curral/pools.rego
  --policy-pool-query data.curral.pool
  --pool-worker interactive=a --pool-worker batch=b --pool-worker batch=c
  --threads 1 --memory-limit 128MiB --max-temp-size 1GiB
  --cluster-ca /etc/curral/ca.pem --cluster-cert /etc/curral/node.pem
  --cluster-key /etc/curral/node.key --audit-log /var/log/curral/audit.jsonl
)
```

## Gateway host

Run the helper with Python 3.9+ as the gateway service account. Use a private
local directory owned by that account, separate from audit output. The helper
locks the directory with advisory `flock` through verification. Use one writer,
no shared filesystem or competing controller. Replacements use mode 0600,
file and directory fsync and atomic rename. If containerizing the gateway,
mount the **directory** so renames are visible and run the helper where it
can reach that gateway's loopback listener.

```bash
members=(python3 /opt/curral/deploy/cluster/membership.py
         --worker-file /var/lib/curral/membership/workers.json --port 9090)
mkdir -m 700 /var/lib/curral/membership
"${members[@]}" init
curral gateway "${common[@]}" --listen 127.0.0.1:8080 \
  --metrics-listen 127.0.0.1:9090 \
  --worker-file /var/lib/curral/membership/workers.json
```

Use `init` only once for a new empty inventory at generation 1. Skip directory
creation and initialization for an existing installation. Preserve the latest
generation across restarts. Never combine `--worker` with `--worker-file`.
Readiness is initially 503. Use separate public TLS credentials for external
client traffic. Metrics are unauthenticated. Keep them private and verify the
port belongs to this exact gateway. Dedicated pool metrics are required.

## Start capacity manually

On the Docker host use the pinned cluster image and replace `10.0.0.11`
with the private address for `a.internal`. Give UID 65532 read access to
configuration and snapshots and write access to its log and spill directories.
Use gateway registration to verify worker eligibility.

```bash
docker run -d --name curral-a \
  -p 10.0.0.11:9443:9443 -v /etc/curral:/etc/curral:ro \
  -v /srv/snapshots:/srv/snapshots:ro -v /var/log/curral:/var/log/curral \
  -v /var/lib/curral/tmp:/var/lib/curral/tmp \
  "${IMAGE:?set pinned image}" worker "${common[@]}" --worker-id a --temp-dir /var/lib/curral/tmp \
  --gateway-name gateway.internal --listen 0.0.0.0:9443 --max-concurrency 2
```

On the machine for `b.internal`, run this under the worker service account
using a supervisor or a dedicated terminal. Adjust the private address.

```bash
curral worker "${common[@]}" --worker-id b --listen 10.0.0.12:9443 \
  --gateway-name gateway.internal --max-concurrency 2 --temp-dir /var/lib/curral/tmp
```

Back on the gateway host, reuse the `members` array in a second shell.

```bash
"${members[@]}" status
"${members[@]}" add a=https://a.internal:9443
"${members[@]}" add b=https://b.internal:9443
"${members[@]}" status
```

Each edit verifies the current accepted generation and declared IDs, validates
the complete list, then increments once. The helper limits inventories to
1 MiB, 1,024 entries and generations through 2^53 − 1 for exact metrics.
Use unique printable ASCII IDs without spaces or equals signs (1–253 bytes)
and unique HTTPS DNS origins with explicit ports. Avoid dotted numeric
addresses. Add waits for gateway acceptance and readiness after mTLS, ID,
protocol and revision checks. To expand batch, provision `c` the same way
with its own certificate and origin, then explicitly add it.

## Drain before stopping

Freeze other membership operations and gateway restarts until the worker is
stopped. Run this on **every gateway** that can dispatch to the worker, using
each gateway's own inventory and direct metrics port. Record each published
generation separately. Include standby gateways and fence any stale inventory
before allowing a gateway back into service.

```bash
"${members[@]}" --timeout 300 remove b
```

Only proceed after **Drain confirmed** on every gateway. Removal preserves
other entries and can leave an empty inventory. Before publishing a removal,
the helper atomically saves the target generation, worker ID and gateway
`process_start_time_seconds` in `workers.json.drain.json` beside the
inventory (mode 0600). Preserve this file. Each removal replaces it, so
finish one drain everywhere before starting another. Every verification
scrape must report the original process start time, including on `--resume`.

The helper first observes the
exact generation, then requires another scrape at that generation with both
`curral_gateway_worker_ready` and `curral_gateway_worker_active` zero for
that ID. Status alone never confirms drain.

On failure or interruption keep the worker alive. Check `status` and the
local file. A timeout (default 60 seconds) can occur after publication.
If the removal was published as generation 4 and remains current, retry
verification without another edit using the following command.

```bash
"${members[@]}" --timeout 300 remove b --resume 4
```

Use only the recorded removal ID and generation. If the original edit never
landed, repeat it after correcting the cause. For a published add, check
`desired=1 ready=1` with status. Investigate missing samples, wrong ports,
generation conflicts, TLS failures or unresolved reservations using the
[gateway recovery procedure](../../docs/sql-gateway.md). Never reset the file
or infer completion from elapsed time. Roll back with a new explicit edit.

### Lost reservation history

If a gateway restarted, its zero gauges cannot account for work dispatched
by its predecessor. This also applies to restarts before the first removal
scrape or too close together for the timestamp resolution. If history is
uncertain, the record is missing or mismatched, or process start time cannot
be verified, keep the worker running and block new dispatch to it on every
gateway. Preserve the inventory, record and audit logs. Reconcile requests
against the original worker's execution and cancellation records. Require
independent evidence that each outstanding attempt completed or was cancelled.
If that is unavailable, escalate for coordinated incident recovery. Never
manufacture a record, re-add and remove the worker to reset the check, or
use a restarted gateway's zero counts as clearance.

After all confirmations, manually send SIGTERM through the service supervisor
for `b`. For Docker worker `a`, first perform the same removal and confirmation
for `a` everywhere, then run `docker stop --time 120 curral-a` on its host.
Keep the same capacity when reusing an ID. Resize through a new predeclared ID.
