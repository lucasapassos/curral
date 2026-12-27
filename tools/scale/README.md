# Curral SQL HTTP load tool

Use this tool to compare standalone Curral, the local replicas behind Caddy,
and the SQL gateway through the same JSON query API. The tool uses the Go
standard library and builds with the repository's Go toolchain.

```sh
go build -o /tmp/curral-scale ./tools/scale

read -rs CURRAL_BEARER_TOKEN
export CURRAL_BEARER_TOKEN
/tmp/curral-scale --url http://127.0.0.1:8080/v1/query \
  --concurrency 8 --count 1000 --warmup 100 --timeout 5s > run.json
unset CURRAL_BEARER_TOKEN
```

For Basic authentication, export `CURRAL_USER` and `CURRAL_PASSWORD` in place of
`CURRAL_BEARER_TOKEN`. Read secrets into the environment without typing them into
shell command lines. Plain HTTP requires a loopback IP literal such as
`127.0.0.1` or `[::1]`. Other endpoints require HTTPS with normal certificate
verification. The client connects directly and follows no redirects. Use a
dedicated reader and synthetic SQL. The report contains no endpoint, SQL, auth
headers, response data, or error messages.

| Option | Default and behavior |
| --- | --- |
| `--url` | Required full query endpoint, usually ending in `/v1/query`. URL user info, query strings, and fragments are rejected. |
| `--sql` | `SELECT 1 AS value`. A custom statement can be up to 64 KiB and is sent to the server as supplied. |
| `--expect` | JSON scalar, including quoted strings, booleans, and `null`. The default query checks `1`. Custom SQL checks a scalar only when requested. |
| `--concurrency` | 1, with a maximum of 64 in flight. |
| `--count` | 100 measured requests across all workers, from 1 to 1,000,000. |
| `--warmup` | 10 requests before measurement, from 0 to 1,000,000. Uses the same concurrency and connection pool as measurement. |
| `--timeout` | 5s per HTTP attempt, including reading the body. Accepts Go duration syntax, such as `250ms`, up to 5m. |
| `--max-response-bytes` | 1 MiB per body, configurable up to 8 MiB. Concurrency times this limit may not exceed 64 MiB. |

A scalar check requires one row and one column, with the expected JSON type.
Numeric values use their exact JSON spelling so large integers retain precision.
Use the spelling the endpoint emits, such as `1` or `1.0`. For results encoded
as JSON strings by Curral, such as DuckDB `HUGEINT` and `DECIMAL`, include the
JSON quotes in the argument, for example `--expect '"499500"'`.

## Reading the report

Each completed run prints one JSON object with separate `warmup` and `measured`
summaries. `valid_queries_per_second` divides valid responses by the full phase
duration, including failed attempts. `valid_latency_ms` contains nearest-rank
p50, p95, and p99 for valid responses and is `null` when there are none. Attempt
latency covers sending, reading, and validation. `response_body_bytes_read`
includes bytes read from errors and partial responses, up to the body limit
plus one byte per attempt. It excludes headers and HTTP framing.

`outcomes` contains the observed counts. A `valid` response is HTTP 200 with a
complete Curral JSON envelope, a row count matching the number of rows and any
provided count header or trailer, and a matching scalar when enabled.
`http_error` covers every status other than 200, with counts in
`http_errors_by_status` and explicit zeros for 429 and 503. A non-200 status
takes precedence over body errors.

Other outcomes include `timeout`, `transport_error` before receipt of a response,
`truncated_body` for a failed body read, `body_too_large`, `invalid_json` for
malformed or syntactically cut JSON, `invalid_result` for an invalid envelope or
row shape, `unknown_row_count` for absent, invalid, or inconsistent counts,
`incomplete_result` for an error signaled in a result body, header, or trailer,
and `scalar_mismatch`. A server-signaled row limit counts as incomplete.

Exit status 0 means all measured requests were valid. Exit status 1 means the
report includes at least one failed measured request. Exit status 2 means
configuration or output failed. Inspect warmup failures in the report even
when the measured phase succeeds.

This is a closed-loop workload. Each worker sends its next request after its
last attempt finishes, so rising latency reduces the offered rate. Client-side
validation and transport cost contribute to the measurements. The client
reuses connections, sends no application-level retries, and reports aggregate
results from one URL. Use server-side metrics to verify replica distribution,
queueing, and saturation. Keep SQL, limits, counts, and concurrency consistent
when comparing endpoints.

## Milestone checks

Run the package tests with `go test -count=1 ./tools/scale`. The M1 fixture policy
allows reads of its synthetic table. With the fixture token exported as
`CURRAL_BEARER_TOKEN`, use the following against Caddy, then repeat with the
standalone worker on port 18081. Compare the reports against the server-side
request and replica metrics. [Local scale reference](../../deploy/scale/README.md)

```sh
/tmp/curral-scale --url http://127.0.0.1:18080/v1/query \
  --sql 'SELECT CAST(SUM(amount) AS BIGINT) AS total FROM scale.main.samples' \
  --expect 4950000 --concurrency 8 --count 1000 --warmup 100
```
