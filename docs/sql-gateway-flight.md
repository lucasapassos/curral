# Flight SQL listener affinity

The [SQL gateway](sql-gateway.md) and its workers serve HTTP only. Flight
SQL remains an optional standalone service on `curral serve --flight-listen`
with an Arrow build. It uses that server's authentication, policy, limits,
engine and audit configuration. Its executions do not enter the gateway
quota ledger or worker pools. Keep Flight disabled where all SQL must
pass through gateway admission. There is no Flight HA router or shared
execution state.

## Pin the endpoint

Use a direct address or an external TCP proxy with TLS passthrough and a
fixed backend per advertised address. For example, map port 31337 to A
and 31338 to B. Use a server certificate valid for the client-facing
hostname. Choose the address before login and use it for every connection
in the session, including separate channels for fetching and cancelling.
Preserve gRPC over HTTP/2, authentication, delegation metadata and cookies.
Keep the listener private and configure audit on each standalone server.

Disable retries, hedging and automatic failover. Round robin per RPC or
per TCP connection can split a session. If A becomes unavailable, fail
its route closed. A proxy cannot move active work to B.

## What happens on a routing error

- A password handshake normally issues a 12-hour session token. B rejects
  A's token with `Unauthenticated`. API keys and JWTs remain ordinary
  credentials and may authenticate on both listeners. The catalog cookie
  selects a database and conveys no permission.
- Each listener authenticates statement tickets and prepared handles with
  a fresh in-memory key. The binding includes the handle type, request,
  authentication method, issuer, delegating actor and effective name.
  Even with a valid login on B, using A's handle returns `PermissionDenied`.
  The same applies to another identity on A. A new login as the same
  identity on A can reuse the handle. Execution still checks current
  credentials, policy and protections. Treat handles as sensitive because
  they contain SQL and may contain parameters.
- `CancelFlightInfo` looks up the exact statement or prepared handle on
  the receiving listener. B returns `NotCancellable` for A's work. This
  says nothing about completion on A. A different identity cannot cancel
  an active query on A. A valid cancellation signals all currently active
  fetches of that exact handle. It does not prevent later reuse or prove
  that cleanup has finished.
- Metadata requests and fresh SQL submissions can run independently on
  any listener that authorizes them. Handles are reusable and closing a
  prepared statement does not revoke copies. Closing a session clears its
  catalog cookie.

## Drain and recover

Stop assigning new sessions before draining a listener. Keep its route
available for existing clients through fetch and cancellation. On an
interruption discard partial results. If A is reachable, cancel there
and check the original stream and audit outcome. After a restart or loss
of A, reconnect explicitly, authenticate, restore the catalog, prepare
again and rebind parameters. Old handles, including unsigned handles from
earlier releases, are invalid. Reconcile any uncertain writes before
resubmitting. A new request can execute the SQL again.

For validation, run the listener and identity tests together with the
single-listener regression suite from the repository root.

```sh
go test -tags duckdb_arrow -count=1 -run 'Flight' ./internal/server
```
