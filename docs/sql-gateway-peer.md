# One-hop SQL gateway overflow

Peer overflow is off by default. Use it between two trusted gateways that
serve the same cluster revision and have separate worker capacity. Configure
the same complete `--pool-worker` map and policy on both sides. Give each
gateway its own worker inventory covering the capacity it owns. If the same
physical workers appear on both sides, their independent schedulers can
report spare capacity that does not exist. The worker still enforces its cap.

Both gateways and their workers must agree on the
[quota coordinator](sql-gateway-coordination.md), its exact HTTPS origin,
`--quota-epoch`, policy, users, snapshots and other revision inputs.
Keep clocks synchronized. On gateway A add the following flags to the
coordinated dedicated-pool configuration.

```sh
--peer-gateway https://gateway-b.internal:9543 \
--peer-listen :9543 \
--peer-cert /run/curral/peer-server.pem \
--peer-key /run/curral/peer-server.key \
--peer-client-name curral-gateway
```

On B use `https://gateway-a.internal:9543` and B's own server key pair.
Supply all five gateway flags together. The destination is a single direct
lowercase HTTPS DNS origin with an explicit port. The example binds all
interfaces. Restrict that port to the trusted gateways with network policy
or bind a private interface. Keep it separate from public, metrics, worker
and coordinator listeners. No public route exposes peer admission.

## Trust boundary

The peer **receives the original API key and SQL**. Only enable this in
one administrative trust domain. Issue a dedicated server-auth leaf from
the internal `--cluster-ca` with the exact receiving DNS SAN and its own
private key, separate from public TLS and the gateway client. The outgoing
connection uses the existing `--cluster-cert` and `--cluster-key`.
The gateway client certificate must contain the exact `--peer-client-name`
DNS SAN. Reserve that name for gateways. Restrict CA issuance, protect
private keys and avoid TLS termination, request capture and header logging.
A compromised trusted gateway can use credentials it receives.

## Dispatch and failure behavior

* Only an authenticated direct `Bearer curral_…` API-key
  `POST /v1/query` can overflow. The sender parses and normalizes the
  request, refreshes authentication and resolves its class by policy.
  It considers SQL starting with `SELECT` followed by whitespace,
  ignoring case and leading whitespace, with at most a final semicolon.
  This conservative filter excludes CTEs, leading comments and embedded
  semicolons. Worker inspection remains authoritative for read-only
  execution. Dry runs, jobs and their fragments, listings, other credentials,
  delegated identities and caller contexts stay local. A normalized body
  over the configured limit also stays local.
* Before queueing locally, the sender checks that at least one healthy
  worker serves the class and all healthy slots in it are occupied.
  An empty or unhealthy pool does not trigger forwarding. Up to 32 outgoing
  attempts and 32 incoming peer requests run concurrently per gateway.
  The capacity probe has a two-second budget within the public deadline.
  It carries a nonce, the class and a digest covering revision, coordinator
  and epoch. The receiver verifies that domain and checks its coordinator
  and class capacity. The sender checks local saturation again.
* A single-use offer permits one query on the same direct HTTP/1.1 mTLS
  connection. The sender constructs fresh headers and sends no public
  cookies, proxy headers, caller context or caller-selected hop markers.
  The receiver consumes the offer, sets a private in-process hop marker,
  authenticates again and checks the principal digest and policy class.
  It rechecks class health, then uses normal admission, shared quota,
  worker policy and cancellation reconciliation. The offer is a snapshot.
  If another request has taken the slot, the receiver uses its bounded
  queue when enabled. Full queues and expired waits can still cause refusal. The original arrival time and
  absolute deadline constrain admission and execution. No second hop is
  possible.
* A failed probe leaves normal local admission available. Once the sender
  attempts the SQL POST it never retries locally or remotely. There are no
  redirects, environment proxies or replayable request bodies. Loss of a
  response can mean unknown completion. Clients should avoid automatic
  retries. Cancellation propagates through the peer request. The executing
  gateway retains uncertain worker reservations under the normal recovery
  rules. A missing completion proof aborts a committed stream. Valid row
  count and row-limit error trailers pass through to the public client.

## Observability

Correlate dispatch records by the gateway-generated request ID, original
resolved client IP, class, SQL hash and revision. The sender records
`decided_by=peer`. The receiving gateway records worker selection. One
request can therefore appear in both gateways' request and audit totals.
The separate metrics listener exposes two aggregate counters.

| Counter | Meaning |
| --- | --- |
| `curral_gateway_peer_local_saturated_total` | Eligible public reads finding the local class full, including unsuccessful overflow attempts |
| `curral_gateway_peer_accepted_total` | Received peer reads admitted for worker dispatch after quota and audit reservation, including later execution failures |

Remove all five peer flags and restart gateways to disable the feature.
Peer availability does not gate local readiness. There is no peer discovery,
cross-cluster failover or durable replay queue.
