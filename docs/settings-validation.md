# Validate the configuration journey

These checks exercise the [installation profiles](settings.md) with
synthetic data on one machine. The sample sizes test configuration and
routing. Measure production capacity separately.

## Local processes

From the repository root, build a development binary. Use a temporary
Python environment with DuckDB, PyYAML and jsonschema. The smoke driver
also needs OpenSSL in PATH.

```sh
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
uv run --with duckdb==2.0.1 --with PyYAML==6.0.3 --with jsonschema==4.26.0 \
  python -B tools/config_smoke.py ./bin/curral
```

The driver creates private temporary directories, starts loopback services
and removes them on exit. It validates generated inputs, enables the
documents add-on, queries the standalone service, creates a read-only
snapshot and supplies one-day TLS identities to a worker and gateway. It
then queries as four separate Basic owners. The chat client uses
`curral_query` over HTTPS at `/mcp`, and the other three use `/v1/query`.
The expected audit sequence is
`dashboard`, `etl`, `agent`, `default`. A successful query alone would
not prove the class assignments.

Run the Go suite to cover queue order, identity caps, loss of capacity,
duplicate owners, delegated identities, strict parsing, precedence and
reference drift. Include the agent build for the optional chat runtime.

```sh
go test -tags duckdb_arrow ./...
go test -race -tags 'duckdb_arrow agent' ./cmd/curral ./internal/agent/... \
  ./internal/scaffold ./internal/gateway ./internal/server
go vet ./...
go vet -tags 'duckdb_arrow agent' ./...
```

The chat checks use local fixtures. A provider warning during
`curral doctor` still needs attention before real messages can be served.
Review identity mapping, model credentials and channel permissions in a
separate authorized environment.

## Kubernetes

Run [the profile drill](../deploy/lab/README.md#validar-o-perfil-gerado-pelo-cli)
in a fresh lab. Keep it separate from the two-gateway workload tests.
For offline checks, run `python -B charts/curral/verify.py` with Helm and
PyYAML available. The chart checks include default renderer parity, custom
resource budgets, fixed capacity and optional service files.

For an additional maintenance rehearsal on this disposable instance,
record the Helm revision and the effective queue timeout. With no clients
running, set `gateway.queue.timeout` to `3s`, disable interactive autoscaling
and set its minimum to 2. Keep the previous maximum of 2. The declared
worker set stays the same. Use the [maintenance procedure](../charts/curral/README.md#maintenance)
to replace the gateway after draining. Verify the extra worker, confirm the
effective timeout on the new Pod and repeat the authorized query. Roll
back the release, replace the drained gateway again and allow the operator
to reduce capacity. Do not assume that updating the Helm revision has
replaced a running Pod.

## Observed locally on 2026-12-27

| Check | Observation |
|---|---|
| Standalone and manual cluster | Both returned the two expected order rows. All four shared workload classes appeared in the gateway audit. |
| Optional add-ons | The agent build resolved Pi and a mapped synthetic Slack subject with both add-ons enabled. The default build refused the enabled agent. No live chat or model request was sent. |
| Fresh kind install | One control plane and three worker nodes on rootless Podman. The gateway and two worker Pods ran on separate kind nodes. The generated profile served the two rows over HTTPS. |
| Upgrade and rollback | Active queue timeouts were 5 s, 3 s and 5 s. Interactive replicas went from 1 to 2 and back to 1. Each configuration returned the expected rows. |
| Teardown | Helm uninstalled the release. Five claims remained before deleting the disposable cluster. All four kind nodes were removed. |

Operational follow-up still includes provisioning real certificates and
snapshot storage, arranging identity and credential rotation, and validating
the desired queue budgets against real traffic. In particular, changing a
Secret does not restart the service. Bind settings to a release revision
and retain the previous Secret until rollback has been verified.
