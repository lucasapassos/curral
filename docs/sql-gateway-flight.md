# Arrow and Flight SQL on the gateway

For v0.12.0 and earlier, Flight SQL is available only on `curral serve`.
The experimental [gateway](sql-gateway.md) adds a separate opt-in gRPC
listener for read-only Flight SQL. Use an Arrow build on every node.

| Client | Public endpoint | Execution |
| --- | --- | --- |
| HTTP client requesting Arrow IPC | Gateway `POST /v1/query` with `"format":"arrow"` | One worker per statement |
| Flight SQL driver | Gateway Flight port over gRPC | One worker per statement, sharing HTTP admission and quotas |
| Standalone Flight SQL driver | `curral serve --flight-listen` | Local engine with its own limits and audit |

HTTP Arrow clients need no extra port. For JDBC or ADBC, merge this block
into the existing `gateway` mapping in [the gateway profile](settings.md#gateway-and-workers).
Keep the discovery, workload, authentication and TLS settings.

```yaml
gateway:
  flight:
    listen: 127.0.0.1:31337
```

An empty listen address disables Flight. The equivalent flag is
`--flight-listen`. Use the gateway's public TLS certificate for the client
hostname. Keep the worker CA and private mTLS credentials separate.
Check the effective [settings](settings-reference.md) with
`curral config show --config edge/curral.yaml` before restarting.

The gateway owns the login, tickets and cancellation registry. Independent
reads in one session can run on different workers. Workers continue to
authorize each query against the same immutable snapshot, apply row
filters and masks, and stream results back through the gateway. Keep
writes, temporary session objects and remote catalogs off this endpoint.

## Capacity and limits

- HTTP, MCP and Flight share worker admission. A prepared read uses one
  dispatch for inspection and another for execution. The worker authorizes
  the query again at execution. Bind one parameter set per read. Flight
  updates and transactions are disabled.
- Flight uses the receiving gateway's workers even when HTTP peer overflow
  is enabled. A full pool can refuse a fetch. Keep enough local capacity
  for sessions pinned to each gateway.
- The gateway limits an individual Arrow IPC message to 16 MiB of metadata
  and 256 MiB of body data. Buffered worker metadata and error responses
  are capped at 64 MiB. These internal bounds are separate from the public
  gRPC receive limit and the SQL request body limit.
- Consume the stream to completion and check the final gRPC status. A
  row limit can return a successful partial result with the
  `x-curral-error: row limit reached` trailer. Discard results on transport
  or worker errors, even when some record batches have already arrived.

## Pin the endpoint

An external reverse proxy is optional and supplied by the operator. It
can balance independent HTTP requests, including Arrow IPC responses,
across healthy gateways without session affinity. For Flight SQL, configure
**session stickiness** at the proxy. Route every RPC of a session to the
same gateway process, including new connections opened to fetch results
or cancel work. Worker selection remains independent for each query.

- **TCP with TLS passthrough.** A simple configuration maps port 31337
  to A and 31338 to B. Choose a healthy address before login and keep
  using it for the session. A connection alone only pins that connection.
- **HTTP/2 with TLS termination.** Use a gRPC-aware proxy with HTTP/2 to
  the upstream, verified upstream TLS and a stable backend selection across
  channels. Preserve authorization, delegation metadata, cookies, trailers
  and cancellation. Disable response buffering and check stream timeouts.
  Verify that the particular driver carries any affinity marker on every
  RPC. A catalog cookie alone cannot identify a session.

Do not replay, hedge or transparently reroute Flight calls. If A fails,
send **new sessions** to B. A fresh login on B cannot retrieve an old
stream or cancel a query on A. A shared quota coordinator accounts for
capacity across gateways but stores no Flight sessions.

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
go test -tags duckdb_arrow -count=1 -run 'Flight|TestClusterMCP' ./internal/server ./cmd/curral
```
