# Starter configurations

Run `curral init --profile PROFILE --dir DIR` to assemble these examples.
The CLI adds the shared inputs and generates a private password for the
read-only `reader` account. Move `.credentials/reader.password` into a
password manager and remove the file. Keep generated directories private.

* **standalone** uses a fresh in-memory database on each start. From DIR,
  run `curral serve --config curral.yaml` and query `SELECT * FROM orders`.
* **gateway** and **worker** are a pair for one machine. Use separate
  directories. Copy the gateway's users.yaml to the worker. Keep policies,
  binary, engine settings and the immutable read-only snapshot at
  `/srv/snapshots/sales.duckdb` identical. Provide a private CA certificate
  as `tls/ca.pem` on both nodes. Supply the gateway client certificate
  (DNS SAN gateway.test), public HTTPS certificate (localhost) and worker
  server certificate (localhost) with the keys named in each curral.yaml.
  Start worker a before the gateway. See [cluster setup](../../docs/sql-gateway.md).
* **kubernetes** supplies values for [the chart](../../charts/curral/README.md).
  Add the private CA public certificate as `config/ca.pem`. Create Secret
  `curral-config` from the files in `config/` only. Provision the chart's
  TLS Secrets, images, audit storage and read-only `curral-snapshot` PVC
  containing sales.duckdb before installing with `-f DIR/values.yaml`.

The sample policies grant SELECT on sales.main.orders and reject table
functions. Create main.orders in the external snapshots before deployment.
