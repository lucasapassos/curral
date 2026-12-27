# Local quota coordinator failover drill

From the repository root, use a Curral build with the etcd coordinator flags.
On Linux amd64 the drill needs Python 3.10+, OpenSSL, curl, GNU tar and an
executable temporary filesystem. No cluster, service credentials or sudo required.

```sh
python3 -B deploy/lab/coordination/run.py --curral-bin ./curral
```

By default the drill downloads the official etcd v3.6.5 Linux amd64 archive
from Google Cloud Storage and verifies its pinned SHA-256 before extracting
only the server. For an offline run, append `--etcd-bin /path/to/etcd` with
the executable from that release. Both paths check the executable digest.

Each invocation creates a private temporary directory, two independent CAs
and short-lived client and server identities. A single etcd member (including
its peer port) and two Curral listeners use ephemeral IPv4 loopback ports
with mutual TLS. The drill initializes a fresh key and checks that another
initialization fails. It acts as a gateway over HTTP/1.1 on
`/internal/v1/coordination` and checks the following behavior.

* Simultaneous requests for one slot yield one grant and one HTTP 429.
* A lease and its inspected group limit apply across processes. Killing its
  issuing process leaves the user slot occupied on the survivor and on the
  replacement, which must publish the original epoch.
* A mismatched epoch gets HTTP 409 for readiness, acquisition and release.
  A valid cross-process release frees both limits for the next acquisition.
* After killing etcd, both coordinators return HTTP 503 for readiness and
  acquisition even with available capacity.

Success prints `PASS`. Failures exit nonzero with diagnostics. On completion,
failure, Ctrl-C or SIGTERM the drill stops its children and removes temporary
files. An externally supplied executable stays in place. This exercises
coordinator failover and total store outage on one machine. It does not
exercise etcd quorum recovery, SQL traffic or Kubernetes routing.

## Three-member quorum drill

Use the same prerequisites and optional pinned `--etcd-bin` as above. Run
from the repository root with an output path for the JSON report.

```sh
python3 -B deploy/lab/coordination/quorum.py --curral-bin ./curral \
  --output /tmp/curral-quorum.json
```

The drill creates three voting etcd members and two Curral processes. All
eight listeners use ephemeral IPv4 loopback ports with mutual TLS, including
etcd peer links. Each coordinator knows all three store origins. The drill
initializes one key once and holds an inspected lease across these steps.

1. Query each member's local maintenance status, kill the elected leader
   with SIGKILL and wait for both survivors to agree on a live leader in a
   higher Raft term. Check both the held identity and its group return 429
   while an independent admission and cross-process release still succeed.
2. Kill the new leader. Check the remaining member answers status with no
   leader before and after both coordinators return 503 for readiness and
   acquisition by the otherwise eligible identity.
3. Restart the second crashed member using its original data directory.
   Check election and quota behavior at two voters, then restart the first
   member. Verify the original cluster and member IDs throughout.
4. Crash and replace the issuing coordinator. Check its freshly published
   epoch, repeat the capacity checks, reject a stale-epoch release with 409
   and release the original lease through the other process. Reacquire both
   charges together and release them.

The default `--timeout 180` includes dependency download. Election polling
has a 25-second budget per phase. On timeout, failure, Ctrl-C or SIGTERM the
drill stops children (20 seconds of grace before forced termination) and
removes the private directory. A successful run writes `status: ok`, member
aliases and terms, checked HTTP statuses and recovery flags after cleanup.
Failures exit nonzero and leave any previous report untouched. This checks
local process crashes and intact-disk recovery. Network partitions, permanent
disk loss, SQL traffic and Kubernetes routing are outside the drill.
