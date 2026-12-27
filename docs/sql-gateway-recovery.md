# Recovering uncertain worker reservations

On Linux, pass `--worker-fence-file /audit/worker.fence` to each worker
that has its own durable local volume. Leave the flag unset to keep the
default cancellation-only behavior. Use a gateway with `--worker-file` for
automatic replacement. Static `--worker` entries can release proven dead
reservations but remain pinned until the gateway restarts.

## Storage and trust requirements

- Bind one worker identity to one private, persistent local filesystem with
  reliable Linux `flock` and file and directory `fsync`. Keep the same
  inode across restarts. A Kubernetes PVC access mode alone does not
  guarantee mutual exclusion. Exclude network storage, split-brain
  mounts, snapshots restored while an old process can run, and clones.
- Trust the parent directories, worker binary, mTLS identities, host and
  volume administrators. Keep the file outside log rotation, backups,
  exports, spill cleanup and SQL-accessible paths. Never copy, replace,
  truncate, unlink or unlock a live fence. Keep the current nonce private.
  The worker creates a regular file with mode 0600. A dedicated Kubernetes
  fsGroup may add group read/write if it matches the worker's effective
  group. The owner must match the effective user.
- Run one worker per process. SQL must execute inside that process.
  The descriptor stays open until process exit, including during failed
  drains, canceled contexts and shutdown. A competing startup fails
  immediately while the lock is held.

## How a restart releases a reservation

Before serving, the worker takes an exclusive nonblocking lock, validates
the previous checksummed record, and writes and syncs its own record in
place. The public 128-bit instance ID is derived from a fresh 256-bit
random nonce, the worker ID and the cluster revision. Only a successor
that acquired the lock and found a matching record advertises the prior
nonce in the private mTLS `/readyz` header `X-Curral-Predecessor`.
Readiness JSON and execution tickets remain unchanged.

The gateway checks a single header against the exact old pin on a fresh
authenticated probe from the old or desired origin. The successor must
have the same worker ID and revision and a different instance ID.
A valid proof permanently retires the old pin. Reconciliation uses the
existing cancellation budget of eight concurrent attempts per gateway.
It waits for any concurrent cancel on the same ticket and releases the
original reservation, including its quota callback, outside the pool lock.
Normal inventory, capacity and quarantine checks still apply. SQL is never
replayed. Clients can still receive an incomplete response.

## Failure handling and monitoring

A fresh, missing or empty file starts a new lineage without proof. A
malformed nonempty record, lock failure or sync failure blocks startup.
A worker ID or revision change provides no proof. Only the immediate
predecessor is recorded. If two restarts occur before a gateway observes
the first successor, the earlier reservation may remain pending. The optional
gateway journal uses the same proof limitations. Storage repair remains an
operator task.

Timeouts, lost connectivity, changed pins, and deletion of a Pod or
inventory entry never establish completion. If proof is lost, retain the
reservation and follow the coordinated shutdown procedure after verifying
that all old engines have stopped. Never manufacture a record to clear
a reservation.

On the gateway metrics listener, `curral_gateway_uncertain_pending` counts
reservations still tracked after the first failed cancel, including
releases in progress. `curral_gateway_uncertain_recovered_total` counts
reservations released using exit proof since gateway startup. Both are
aggregate metrics without worker, instance or request labels. A completed
local release does not guarantee remote quota service availability.

## Gateway restart recovery

On Linux, enable `--gateway-journal /audit/gateway-journal` on each gateway
that uses dedicated pools and an external quota coordinator. The feature
is off by default. The Helm equivalent is `gateway.journal=true` on the
application release. Use one **private, durable directory per gateway**,
under an existing trusted parent. Require reliable exclusive directory
`flock` and file and directory `fsync`. The process owns the directory.
A dedicated Kubernetes fsGroup matching its effective group may also
have access. Protect the entire path from untrusted writers, SQL access,
backups, log rotation, copies and rollback. A checksum detects corruption
but cannot establish authenticity. Do not use shared directories, symlinks
or ephemeral storage.

1. After acquiring a lease and before dispatch, the gateway persists
   an exclusive record containing the epoch, lease ID and worker ticket.
   No SQL, credentials or user identities go into these records. Treat
   lease IDs as private. Persistence adds synchronous I/O per dispatch.
2. A confirmed release removes and syncs the record. On an ambiguous
   release the live process retries the idempotent release. On a restart
   it loads outstanding records and blocks admission, including peer
   traffic, until reconciliation completes.
3. The gateway looks up the worker only in its current inventory and
   checks its identity over mTLS. The original process must acknowledge
   cancellation of the exact ticket. Its immediate successor can instead
   present the worker exit proof described above. Only then does the
   gateway release the original lease in the same coordinator epoch.
   The client must discard any interrupted response. SQL is never replayed.

Monitor `curral_gateway_journal_pending`, `curral_gateway_journal_failed`
and `curral_gateway_journal_recovered_total` on the private metrics listener.
The count includes retries after a missed release acknowledgement. Pending
and failed gauges block admission. With those signals the matching
Kubernetes operator suspends withdrawal and deletion, while allowing an
already requested worker to start. Keep the original inventory and
operator available during recovery. A second healthy gateway may serve
other identities.

A grant committed before the acquire reply or before the journal write
completes can still strand a charge. No SQL is sent before persistence.
An unavailable worker, lost proof, torn record, storage failure, unexpected
file or mismatch of epoch or revision requires investigation. Block traffic,
restore the original volume and inventory if intact and verify the prior
worker has stopped before any coordinated reset. Never clear a charge based
on elapsed time or a Pod replacement. Do not delete records to restore
readiness. Before changing epoch, revision or the journal setting, drain
all traffic, verify all gateway journals are empty and check the
[coordinator procedure](sql-gateway-coordination.md).
