# Persistent quota coordination

For Linux gateways with private persistent storage, the optional
[gateway journal](sql-gateway-recovery.md#gateway-restart-recovery)
can reconcile leases recorded before dispatch after a gateway restart.
It works with either coordinator backend. The etcd ledger alone preserves
the charge without proving that the worker stopped.

The [dedicated pool](sql-gateway.md) coordinator defaults to a single
in-memory ledger with a fresh epoch per process. For shared quotas across
coordinator replicas, opt into one external etcd v3 cluster. Run multiple
coordinators behind the private HTTPS origin used by gateways. Use TCP
pass-through so each coordinator verifies the gateway client DNS SAN.
Every replica must present a certificate for that origin, trust the same
gateway identity and use the same etcd cluster and key.

etcd elects its own leader and commits writes by quorum. Curral coordinators
are stateless between requests apart from their startup fences. They can
serve concurrently and restart independently. Provision and monitor the
etcd quorum separately. A single etcd member is a single point of failure.

## Bootstrap

Enable the v3 JSON gateway and require client certificates on all etcd
client listeners. Use a dedicated trust domain, restrict network access
and grant only the necessary access to this key. Check the authentication
and authorization supported by your etcd JSON gateway. A client certificate on the HTTPS connection
does not guarantee that a gateway forwards its identity for etcd RBAC.
Use separate credentials for the coordinator listener and store client.

For etcd authentication, provision a user with read and write permission
on the exact key. Obtain its v3 authentication token through a trusted
provisioner using etcd Authenticate over verified TLS. Mount the raw token
as a private file and add `--etcd-token-file /etcd/token` to the store
options for both initialization and serving. Use 1 to 4096 printable ASCII
bytes without whitespace, optionally followed by LF or CRLF. Curral reads
the file at startup and sends it as the Authorization header without a
Bearer prefix to configured HTTPS origins only. Curral never authenticates
with a password or refreshes tokens. Check the server token lifetime,
rotate the file and roll replicas before expiry. An expired or revoked
token blocks store access. Keep mTLS enabled with or without a token.

Use one to eight comma-separated HTTPS origins without paths, credentials,
queries or fragments. Each server certificate must cover its endpoint.
Use a dedicated absolute key with printable ASCII components, no whitespace,
empty components, `.` or `..`. Supply all five store options together.

```bash
store=(
  --etcd-endpoints https://kv1.internal:2379,https://kv2.internal:2379,https://kv3.internal:2379
  --etcd-key /curral/prod/quota-01
  --etcd-ca /etcd/ca.pem
  --etcd-cert /etcd/client.pem
  --etcd-key-file /etcd/client.key
)
curral quota-coordinator "${store[@]}" --etcd-init
```

Run initialization once against the first origin before admitting traffic.
It creates an absent key with a random epoch using a version-zero transaction,
prints only the 32 lowercase hex characters and newline, then exits without
listening. An existing key fails the transaction. Never put initialization
in a replica startup command. If the result is uncertain, verify the store
and load the existing generation through normal startup before proceeding.

On each replica, provide a private writable epoch directory and start with

```bash
curral quota-coordinator "${store[@]}" \
  --listen 0.0.0.0:9537 --gateway-name gateway.internal \
  --cluster-ca /cluster/ca.pem --cluster-cert /cluster/coordinator.pem \
  --cluster-key /cluster/coordinator.key --epoch-file /epoch/current
```

Startup requires an existing valid ledger. After binding, the process
publishes the stored epoch without overwriting a file. A persistent restart
may reuse a regular file containing exactly that epoch and newline. Keep the
directory private to the replica. A file alone cannot prove readiness.

For a Pod readiness probe, optionally add `--etcd-readiness-listen :9538`
when serving with etcd. Restrict this unauthenticated plain HTTP port to
private probe traffic. Only `GET /readyz` is served. It returns 200 after
a linearizable read validates the pinned key and epoch within 1.5 seconds,
or 503 on failure. Allow at least two seconds for the probe. This check
does not pin a fleet revision, verify write permission or guarantee capacity.
Keep it separate from liveness to avoid restarts during quorum loss.

Set `--quota-coordinator https://quota.internal:9537` and the same
`--quota-epoch` on all gateways and workers as in the dedicated pool guide.
Keep `--max-active-per-identity` at zero. The first ready or acquire operation
pins the fleet revision for the generation, even after all charges clear.
Use the same configuration revision on every member. Gateway queues,
scheduling, cancellation and worker slot ownership remain local.

## Failure and recovery

Each operation reads the exact key linearly and validates the cluster ID,
creation revision, key version, checksum, epoch and ledger invariants.
Mutations compare the modification revision before replacing the complete
ledger. User, actor, key and policy limits include all live charges.
Inspection may tighten or add charges once. A denial consumes inspection.
Releases are idempotent. No TTL or background reclamation exists.

A read transport failure can move to another origin. A confirmed compare
conflict permits recomputing against current state. Never replay admission
after a timeout, lost response or ambiguous write. Disable proxy retries
and caching. A committed grant can remain charged indefinitely after a lost
reply or gateway crash. Store failure blocks readiness and new admissions.
Already dispatched work can continue. Missing, leased, corrupt or incompatible
state never causes an automatic reset or fallback to memory.

Recover an intact quorum with its original data to resume the same epoch.
For data loss, rollback, uncertain ownership, stranded capacity requiring a
reset or a revision change, stop ingress, drain all gateways, stop old
workers and coordinators and verify all old work has ended. Initialize a
**new key and epoch**, use fresh publication paths and roll every participant
together. Never restore a stale snapshot into a live fleet, clone a generation
across clusters, edit the key or share it with unrelated writers. The checksum
detects accidental damage. It cannot protect against an authorized writer
or a consistent rollback of the entire store.

## Operating limits

The ledger contains digests, random lease IDs, limits and inspection state.
Protect it and backups as sensitive metadata. Each replica processes one
store operation at a time with a 1.75 second request budget, up to eight
compare attempts and 600 ms per range request. Startup and initialization
have a four second budget. JSON gateway messages are bounded at 768 KiB
and the complete ledger at 512 KiB. The byte bound generally applies well
before the in-memory 65,536 lease ceiling. Growth beyond the bound fails
closed. Allow headroom for inspection. Each mutation rewrites the whole
key, so load-test at expected concurrency and plan etcd compaction, storage
quota and maintenance accordingly. This mode targets modest admission rates.
