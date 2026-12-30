# SQL gateway HTTP contract

**Experimental gateway contract.** See the [operator guide](sql-gateway.md) for
the supported configuration and the [plan](sql-gateway-plan.md) for later
milestones. The private protocol requires matching builds. `curral serve`
and its clients keep their current defaults.

## Processes and endpoints

- `curral gateway --listen ADDR --worker ID=https://HOST:PORT ...` runs one
  public HTTP endpoint. Repeat `--worker` for a static pool or use a versioned
  `--worker-file` for dynamic membership. Require unique IDs
  and origins, public TLS outside loopback and the usual authentication,
  trusted proxy, login throttling and audit settings.
- `curral worker --listen ADDR --worker-id ID --gateway-name DNS --max-concurrency N`
  runs a private HTTPS listener and one engine. Require positive capacity.
  Both commands take `--cluster-ca`, `--cluster-cert` and `--cluster-key` file
  paths, separate from public TLS. Reuse [serve flags](../cmd/curral/main.go)
  for shared inputs. Reject unsupported options at startup.
- Expose authenticated `POST /v1/query` (including `dry_run`), `GET /v1/schema`,
  `GET /v1/databases` and `GET /v1/capabilities`. Answer capabilities locally
  with `surfaceIntro`, docs disabled and the common build's formats. Each
  other call goes whole to one worker. No public worker routes, docs, built-in
  chat, writes or distributed SQL plans. The separate optional
  [Flight listener](sql-gateway-flight.md) shares gateway admission.
  Any reverse proxy and cross-connection affinity are operator-managed.
- With `--mcp`, serve authenticated [`POST /mcp`](agents.md#mcp-on-a-gateway)
  on the gateway HTTP listener. The four tools use capabilities, schema
  and query handlers in process, including the existing dry-run path.
  No MCP session affinity or additional worker listener is required.
- With `--partition-jobs`, add authenticated [`POST /v1/jobs`](sql-gateway.md#partition-jobs).
  Each job generates bounded independent reads of a single snapshot.
  Job definitions are local gateway configuration outside the cluster
  revision. The private request carries the whole definition.

## Agreement and admission

Pin one immutable configuration per process. Compute `revision` as lowercase
SHA-256 hex of the same canonical JSON manifest (sorted keys, compact UTF-8,
explicit defaults, ordered rule lists). Include build ID and Arrow support,
catalog definitions, default database, immutable snapshot IDs, read-only
settings, policy module digests and query names, RLS, masks, identity mappings,
issuer and delegation rules, body, row, timeout and concurrency limits, and
audit requirements. Use verified immutable secret version references for
shared secrets such as mask salt. If configured, pin the digest of the
offline httpfs artifact used for encrypted temporary files. In dedicated mode,
include the complete worker ID to pool map, pool query and limits query.
With heterogeneous workers the manifest replaces the three uniform engine
settings with the complete worker resource map, keyed by ID. The selected
worker applies its own entry when it opens DuckDB. Its boot settings must
match that entry. Admission capacity remains the worker's pinned slot count.
When enabled, include the coordinator HTTPS origin and boot epoch.
Exclude node paths, listener keys, the local process ID,
slot counts, gateway-only scheduling options and inventory generations.
Refuse unverifiable inputs. A policy hash alone cannot detect
different row filters. Change revisions by draining and restarting the pool.

Both listeners serve `GET /healthz` for process liveness and `GET /readyz`
for readiness (200 or 503). All private routes require mTLS. Worker readiness
requires engine ping, accessible catalog, validated policy and protections,
working audit and configured capacity. On 200 return JSON with `version: 1`,
`worker_id`, `instance_id` (random 128-bit hex string fresh at each worker
start), `revision` and integer `capacity`. Probe at startup and every
2 s with a 2 s timeout. Exclude failed, stale (10 s or older), mismatched or
quarantined workers immediately. Gateway readiness requires working local
auth, policy and audit, at least one eligible worker and, when configured,
a successful coordinator check for the pinned epoch and revision. Public
probes return only status. Busy workers remain healthy.

An opted-in worker may include one private `X-Curral-Pressure` header
on a successful readiness probe. Version 1 uses six colon-separated
canonical unsigned decimal values in the order `1`, age in milliseconds
(rounded up, at most 3000), CPU per mille (0–1000), memory bytes, positive
memory limit in bytes and logical spill bytes. Limit the value to 96 bytes
and each number to 63 bits. Ignore absent, malformed or duplicate samples.
Use only a matching, eligible pin. Expire the sample five seconds after
observation, charging the full probe round trip against this budget.
Never forward it publicly or include it in identity or readiness checks.

Pin each origin's ID, instance and capacity at registration. Static
membership requires all workers at startup and holds those exact pins.
Dynamic membership accepts complete inventories with increasing generations.
Fence a removed instance in the [scheduler](../internal/gateway/scheduler.go)
before checking its outstanding reservations. A new instance for the same
ID requires zero outstanding work and the original capacity. Reject
retired instances and stale probe results. Inventory changes never update
the policy, credentials or snapshot revision.

Reserve one slot atomically on the eligible worker with the lowest
`(running + reserved) / capacity`, rotating ties. Count a dispatch once
across the reserved-to-running transition. Include dry runs and listings,
even on cache hits. Independently of probes and gateway reservations, every
worker execution handler must atomically acquire a local slot before engine
access and hold it through cleanup and audit. No free slot means
503 with `Retry-After: 1` without queuing. Ignore client routing hints.

### Routing history

The optional [gateway history](../internal/server/cluster_routing.go) runs
after authentication and policy pool selection. Enable it only on a gateway
with dedicated pools and loopback metrics. `off` is the default. `shadow`
observes an alternative placement. `affinity` may apply that preference
within the selected pool. Both affinity modes also simulate a cost decision.
`capacity-shadow`, `capacity`, `adaptive-shadow` and `adaptive` require a
complete worker resource map and use the same bounded history for resource
ranking.
Transport remains HTTP/1.1. The [gRPC lab](../tools/transport/README.md)
is independent of the server and has no deployment flag.

- Keep up to 4,096 digests per gateway, in insertion order, each with up
  to 12 measurements. Windows have a fixed five-minute lifetime from first
  completion. Expired records are ignored immediately and swept on insertion
  or by a one-minute timer. Neither raw SQL nor parameter values are retained.
- The key covers the complete authenticated cluster principal, revision,
  class, database, format, requested row cap and a [lexical shape](../internal/engine/routing.go).
  The lexer skips comments, folds ASCII bare words, and removes values of
  string and number literals. Unrecognized input, SQL over 8,192 bytes,
  multiple statements, listings and dry runs bypass history. Matching shapes
  convey no authority and cannot be used to reuse a result or an inspection.
- Record the serving ID and instance, wall time for the private relay and
  response bytes only after a complete successful stream without a reported
  error. Relay time includes client backpressure and cleanup. Per-query
  memory and spill are unavailable at the gateway.
- Require three recent consistent samples before preferring the last worker.
  Compare the maximum duration and response size against four times their
  respective minima with floors of 2 ms and 128 bytes on the minima.
  The [scheduler](../internal/gateway/preference.go) checks eligibility,
  physical capacity and relative load under the admission lock. A changed
  window, expired original worker probe or replaced pin invalidates a
  queued preference. Every applied affinity override must yield the next turn.
- For capacity routing, check all three contributing instances, including
  the oldest probe deadline. Losing eligibility, draining or replacement
  invalidates an outstanding hint even if a probe succeeds again. Classify
  the median relay duration as light at or below 25 ms, heavy at or above
  100 ms and medium in between. Cold, unstable and blocked histories use
  normal selection. Timings can include slow readers and parameter skew.
- Among ready peers tied at the lowest relative load, rank the configured
  budgets by `threads × memory_MiB / slots²`. The score multiplies CPU
  threads per slot by managed memory per slot. The live pressure signal is
  the gateway's reserved and running slots. Host CPU utilization, free RAM,
  other gateways' reservations and spill usage are outside the score.
  Select the minimum, a central value (either central value for even counts)
  or maximum for light, medium or heavy demand. Rotate equal scores from the
  last actual grant. Shadow keeps the original selection. Applied preferences
  can select the same worker repeatedly if its score is unique. Quotas,
  cancellation, authorization and request deadlines are unchanged.
- Adaptive modes consider a single fresh view at grant time. Require
  telemetry for every peer tied at the lowest relative load. Otherwise
  use the static ranking. Treat a peer as under pressure at 90% of CPU
  quota, 85% of memory limit or 75% of its temporary space budget. When
  only some peers are under pressure, apply the same demand ranking to
  the others. If all peers are under pressure, retain the full ranking.
  `adaptive-shadow` leaves ordinary rotation in control. A hot sample
  never changes admission, slot counts or a worker's health.
- The [sampler](../internal/telemetry/telemetry.go) reads cgroup v2 once
  per second. Compute CPU usage from two consecutive `usage_usec` readings
  at most three seconds apart with identical finite CPU quota and period.
  Use `memory.current` and finite `memory.max`. Scan at most 4,096 entries
  in the private spill directory, counting regular files directly inside it.
  An incomplete observation or unsupported host yields no sample.
- Cost simulation compares the median of three recent durations per current
  instance when the retained samples are consistent. An eligible peer with
  free capacity and a median at least 20% lower produces `would_change`.
  This estimate samples occupancy after the actual grant. It cannot reserve
  capacity, change a destination or establish the latency of an untried plan.

### Concurrency limits

Before dispatch, the gateway applies optional per-class reservations,
per-identity active caps and bounded queues. Charge a delegated key for
all its subjects. Check credentials again after queue admission and refuse
changed identities. Queue deadlines start with the public request and
cannot extend the overall deadline. Owner exhaustion returns 429, class
exhaustion or queue timeout returns 503. Without queues, saturation is
refused immediately. See [admission settings](sql-gateway.md#reserve-capacity-for-interactive-queries).

Shared mode still rejects configured per-user, per-actor, key and Rego
quotas at startup. Unexpected concurrency rules make a shared node unready.

In [dedicated mode](sql-gateway.md#dedicated-worker-pools), both sides evaluate
the same pool decision. The worker recomputes API key limits and checks the
selected class against its ID. Require an explicit match. Never fall back
to a different pool. The gateway evaluates [admission limits](../internal/server/concurrency.go)
for queries and listings (SELECT for listings) and acquires all charges
atomically after slot admission. The [quota ledger](../internal/server/cluster_quota.go)
counts users even before a rule supplies a cap. It retains the actor across
delegated subjects and pools. An inspected query or dry run may add a
second group or tighten a limit. All initial charges remain. Apply the
strictest positive cap among live charges. A group without a cap uses
the configured user limit. Release the lease and slot together, including
after uncertain cancellation.

### Shared quota ledger

The optional [coordinator](../internal/server/cluster_quota_coordinator.go)
serves only `POST /internal/v1/coordination` over direct HTTP/1.1 with
mutual TLS and an exact gateway client DNS SAN. Use fixed-length JSON
up to 2048 bytes. Each call binds a random nonce, the pinned boot epoch
and configuration revision. The first valid readiness or acquire call
pins the revision. User, actor and group names travel as SHA-256 digests.
Keep this link private. Names with low entropy remain guessable.

Acquire returns a random lease ID. Inspect can tighten the charge once.
Release is idempotent. At most 65,536 leases can coexist. Exhausted quotas
return 429. A full ledger, partition, invalid response or mismatch blocks
admission with 503. The gateway never substitutes its own ledger after a
coordination failure. Preserve charges for unconfirmed executions and follow
the [recovery procedure](sql-gateway.md#coordinate-dedicated-pools-across-gateways)
when a generation loses state.

### Private quota decision

For a positive concurrency cap or a named group on the inspected statement,
the worker pauses before execution. The [quota exchange](../internal/server/cluster_quota_wire.go)
uses the direct HTTP/1.1 connection and a second mTLS connection to the same
pinned origin. Keep both connections available.

1. The worker sends one HTTP 103 with an `X-Curral-Quota` value of at most
   8 KiB. It contains unpadded URL-safe base64 of canonical JSON with
   `nonce` (16 random bytes as lowercase hex), `group` and integer `max`.
2. The gateway checks the challenge and reconciles its existing lease.
   It sends a single JSON `POST /internal/v1/quota` of at most 64 KiB with
   the execution ticket, nonce and boolean `grant`. The worker consumes
   the decision on the matching active slot exactly once and replies 204.
3. The worker waits up to five seconds within the original deadline.
   No grant means no execution. Exhaustion returns 429 with `Retry-After: 1`.
   Expired, duplicate or mismatched decisions cannot release work.
   A lost acknowledgment after a grant is an uncertain execution and uses
   the usual cancellation path. Never replay SQL or forward the challenge.

## Private request

Use direct HTTPS with verified chains and client/server key usages. Check the
worker DNS SAN against the registered host and the client DNS SAN against
`--gateway-name` exactly. No forwarded certificates, plaintext fallback,
redirects, automatic retries or intermediary caches. Bind the registered ID
to the authenticated origin and verify it on probes and dispatch.

At the gateway generate a fresh unique `X-Request-Id`, authenticate and apply
[`executionPrincipal`](../internal/server/delegation.go) on `surfaceRead`.
Preserve the principal refresh after reading the public body. Build a fresh
`POST /internal/v1/execute` with `Content-Type: application/json` and
`Accept-Encoding: identity`. Never forward credentials, cookies, raw context
headers, forwarding headers or client-supplied internal fields.

| Required JSON field | Value |
|---|---|
| `version`, `revision`, `worker_id`, `instance_id` | Integer 1 and the three pinned strings |
| `request_id`, `client_ip` | Gateway request ID and address resolved by `clientIP` |
| `deadline_ms` | Absolute Unix milliseconds, UTC |
| `principal` | Effective identity below |
| `op`, `args` | `query`, `partition`, `schema` or `databases` and its argument object |

For `partition`, require the parent `job_id`, zero-based `index`, complete
`job` definition and policy `timeout_ns` (zero if unset). Issue a unique
request ID for every fragment. Preserve the same effective principal,
revision and absolute deadline across waves. Only a batch worker may
regenerate the SQL and execute it under normal query authorization.
Require agreement on the timeout and on protections and limits for both
the unsplit statement and the fragment. For successful fragments, the
private `X-Curral-Partition-Policy` header carries a digest of those limits
and protections. Reject any mismatch across workers. Consume one NDJSON
record of at most 4 KiB with the expected fragment index, row-count trailer
of one and authenticated completion. Never forward private headers or
partial values to the public client. A failure cancels remaining work.

For `query` send all six [queryRequest](../internal/server/server.go) fields,
with omitted public values normalized to empty string, empty array, false
or zero as appropriate. Require nonblank `sql`, scalar `params` (including
null), `database`, canonical `format` from `pickFormat` (body, URL, Accept,
then JSON), boolean `dry_run` and nonnegative int64 `max_rows`. Keep JSON
numbers through `UseNumber` and apply `convertParams` without a float round
trip. For `schema` send string filters `database`, `schema`, `table` (empty
means all). For `databases` send `{}`.

Require principal strings `name`, `method`, `issuer`, `actor`, string arrays
`roles`, `allowed_roles`, nullable string array `roles_before_ceiling`, string map `attributes`,
nonnegative integer `actor_max_concurrency` and nullable objects `identity`
and `caller`. Require all fields, using null for absent nullable values. Accept
only `basic`, `api_key` or `jwt`, a nonempty name and a configured issuer exactly
for JWT. Only API keys can carry key attributes, ceilings or context.
Validate context fields with the [delegation rules](../internal/auth/delegation.go).
An actor requires identity and vice versa. Its subject must equal the name.
For delegated keys, load the actor from pinned configuration, rerun
`Authenticator.Delegate` on the validated identity and require exact agreement
on actor settings and all role lists, including order. Use the recomputed
principal. Encode an empty effective role set as `roles: []`.
`roles_before_ceiling` must be null (Go nil) unless the ceiling removed at
least one role. In that case send the complete original mapped list, even
when no effective roles remain. Reject `[]` for this field in every case.
[`protections` and `runQuery`](../internal/server/server.go) use a non-nil
list to preserve RLS, masks and SQL role context.

Caller context is audit context only and excludes identity.
Preserve both context types in the existing policy inputs. Never fall back
to the key. The authenticated gateway vouches for login and JWT claims.

Enforce public `MaxBody` before dispatch. Bound private JSON to
`6 * MaxBody + 64 KiB` including escaping and identity. Reject oversized,
malformed, duplicate, unknown, missing or inconsistent private fields and
trailing input before engine access. Recheck revision, both IDs, version and
readiness on every request. Signal protocol or identity rejection with
private 400/403/409 and `X-Curral-Internal-Reject: 1`. Quarantine that origin
and return generic 503 publicly. Never pass private diagnostics through.

## Execution and audit

Use the earlier of the incoming context deadline and a finite positive
`--query-timeout` starting at gateway ingress. Require synchronized clocks.
Apply the transmitted deadline to the worker context, reject expired work
and retain stricter local and policy timeouts. Bound reads, blocked writes
and audit waits by the remaining budget. Cancel upstream on disconnect.

Keep preparation, inspection, OPA, limits, protections, audit reservation
and execution in one [Engine.Query](../internal/engine/engine.go) flow.
Require one resolved SELECT with no write targets and only approved
read functions and sources, including through views and macros. Deny
unknown effects, dynamic SQL, external writes and catalog enumeration even
for admin. Enforce this independently of OPA and SQL spelling. Restrict
filesystem, extensions and network access before binding. Mount immutable
snapshots read-only, use read-only attachments and credentials, and isolate
spill and logs per worker. Keep remote catalog caching off pending separate
Iceberg/R2 validation and a staleness budget.

Reuse `finishDryRun` without executing, and `listSchema` and `listDatabases`
with their visibility, listing admission and audit paths. Preserve explicit
database checks, filtered defaults, RLS and mask flags. Never merge listings
or cache authorized responses across principals.

Require audit on both sides. The gateway records login, refusals and dispatch
outcome. The worker owns the query, dry run or listing event. Preserve
`Audit.Reserve` before query execution (503 on failure) and `recordUnfinished`
on panic. Correlate by request ID, worker ID and revision, retaining subject,
issuer, actor, policy hash and outcome. Keep credentials, parameters and raw
SQL out of operational logs, metrics and reports. Use hash-only SQL audit.

## Response and completion

Follow the [HTTP API](api.md). Preserve public authentication challenges,
`X-Request-Id` and delegated `X-Curral-Effective-Subject` at the gateway.
Relay worker application status, sanitized body, `Content-Type`, `Retry-After`,
`X-Curral-Statement-Type` and `X-Curral-Max-Rows`. Preserve `publicError`,
`statusOf`, dry-run decision bodies and 501 for unavailable Arrow builds.
Before headers use JSON `{"error":"..."}` for transport failure (503) or
deadline (504). Record client cancellation as 499.

Stream with a fixed-size copy buffer and periodic flushes. Apply
[compression](../internal/server/compress.go) only at the gateway. Drop
hop-by-hop headers and content length. For successful non-dry query streams
announce `X-Curral-Row-Count` and `X-Curral-Error` before 200. After clean
upstream EOF require a nonnegative decimal row count and copy the trailers.
Only `row limit reached` may end cleanly with an error trailer. Preserve
the JSON error field. On missing count, other errors, timeout or broken
stream after commitment abort downstream with `http.ErrAbortHandler`, even
for gzip. Never finish a partial result normally.

For every accepted dispatch, including listings and application errors,
declare a private `X-Curral-Complete` trailer and set it to
`<instance_id>/<request_id>` only after engine cleanup and audit finalization.
Strip it at the gateway. Require clean EOF and that matching trailer for
normal completion. Never replay a possibly dispatched operation. Release
each reservation once on definite non-dispatch or confirmed completion.

### Lost completion and cancellation

On disconnect, timeout or lost confirmation, cancel the upstream stream.
Keep its reservation and leave other healthy slots eligible. Send one
independent mTLS `POST /internal/v1/cancel` to the pinned origin with the
original `version`, `revision`, `worker_id`, `instance_id`, `request_id` and
`deadline_ms` as JSON. Allow 5 seconds total from cancellation, independent
of the client context. This idempotent route needs no execution slot and
remains available during drain. It cannot extend the execution deadline.

Serialize cancellation and execution admission by instance and request ID.
Register active work before any engine access and remove it only after
cleanup, audit finalization and local slot release. Cancel active work and
wait for removal within the cancellation budget. If the ID is absent at
lookup, atomically block late admission of
that ID through its original deadline before confirming. Check expiry inside
the same admission lock. Bound these cancellation records, expire them at
the deadline and refuse confirmation if a needed record cannot be stored.
An empty lookup alone cannot rule out a dispatch still in transit.

Only HTTP 200 echoing the matching `instance_id` and `request_id` as JSON
confirms that work has stopped or cannot start. This releases capacity,
never repairs a failed response. On timeout, mismatch, or any other
unconfirmed outcome, quarantine that worker and retain the reservation.
An authenticated probe matching the complete original pin permits retrying
the idempotent cancellation with a fresh five-second control deadline.
Limit concurrent retries and keep the node out of service until all tickets
are confirmed. Neither a healthy probe nor a new instance proves completion. Verify the
old process has stopped before releasing outstanding reservations and
rebuilding the static pool. Drain before restart or rollback to standalone.
After a gateway crash stop the old workers before admitting a new pool.

## M2 acceptance

Compare two workers behind one URL with standalone on the same read-only
fixture, using HTTP and the Python client.

1. Exercise `pickFormat` precedence and `convertParams` with `SELECT $1`,
   `9007199254740993`, null and invalid nested values. Compare all five
   formats, unsupported builds, database selection and dry-run policy hash.
2. Compare delegated reads, masked columns, hidden databases and denied dry
   runs. Repeat with missing or duplicate contexts and forged actor headers.
   Extend [TestRoleCeilingKeepsRowFilters](../internal/server/delegation_test.go)
   with uncapped, unchanged, partially capped and fully removed roles.
   Compare authorization, RLS, masks, SQL role predicates and audit IDs.
   Reject empty, missing or forged pre-ceiling lists and altered effective roles.
3. Try admin DDL, COPY TO, a multi-statement request and dynamic SQL behind
   a view. Verify no files or data change. Exhaust audit reservations and
   verify 503 before execution. Check protected errors for leaked hints.
4. Change only RLS after a good probe, present a different client certificate
   and expire a deadline. Verify no execution. Saturate both nodes and check
   bounded 503 responses, including direct concurrent mTLS dispatches with
   stale probes. Exclude a worker advertising changed capacity and reject
   incompatible quota settings at startup. Inject a new group or lower cap in authorization
   and verify refusal before execution against the
   [admission cases](../internal/server/admission_test.go).
5. Stream a large result to a slow reader. Check bounded memory, clean
   row-limit trailers and gzip. Disconnect repeatedly before headers and
   mid-body. Hold cleanup open and verify another slot stays usable, then
   confirm full capacity returns exactly once. Race cancellation ahead of
   execute and verify late work cannot start.
6. Drop the completion trailer, then separately lose the cancel reply,
   exhaust cancellation storage and restart the worker with the same ID.
   Verify observable stream failure, no replay, recovery on valid confirmation
   and quarantine on uncertainty. A replacement cannot confirm old work.
