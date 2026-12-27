# M6 private transport comparison

This lab transfers immutable result bytes from a loopback server to its client
over HTTP/1.1 or gRPC. Both paths use mutual TLS, a 32 MiB payload cap, 32 KiB
server chunks and a 30-second client deadline in the comparison. Each attempt
reads through the protocol's completion signal and verifies SHA-256. Each lab
holds a single synthetic payload generated with the repository's Arrow library
or Go's JSON encoder. The benchmark uses 262,144 rows with identical values
across formats, with integers, fractional numbers, strings and booleans. Arrow
IPC uses uncompressed batches of 4,096 rows. Compare transport results within
each format, since the same rows occupy different payload byte counts.

Run the correctness checks from the repository root.

```sh
mise x go@1.27.1 -- go test -race -count=1 ./tools/transport
```

`TestCompareTransportParity` compares the received bytes and digest with the
fixture and verifies every decoded row over both transports. It includes an
Arrow batch with a single row after two full batches.
`TestCompareTransportTermination` verifies the full 32 MiB cap with a slow
reader, cancels after reading a valid prefix, and requires a read error after
an injected truncation. `TestLabLimits` verifies rejection above the shared cap.

## Benchmark

Use Linux with a mounted `/proc`. The commands use Bash and `jq`. Each cell gets
one warm-up transfer and one measured transfer on that connection. The slow
reader sleeps for 1 ms after each 64 KiB of application payload, before asking
for more. This pacing is independent of HTTP chunk and gRPC message boundaries.
The matrix uses three separate test processes per cell. Protocol order reverses
on the second pass. Run without the race detector.

```bash
set -euo pipefail
transport_results=$(mktemp -d)
for repetition in 1 2 3; do
  protocols=(http grpc)
  if [[ $repetition == 2 ]]; then protocols=(grpc http); fi
  for format in arrow ndjson; do
    for profile in fast slow; do
      for protocol in "${protocols[@]}"; do
        mise x go@1.27.1 -- go test -json -run '^$' -cpu=2 -count=1 -benchtime=1x \
          -bench "^BenchmarkCompareTransport$/^${format}$/^${protocol}$/^${profile}$" \
          ./tools/transport > "$transport_results/$repetition-$format-$profile-$protocol.json"
      done
    done
  done
done
jq -c '
  select(.Action == "output")
  | input_filename as $file
  | .Output
  | capture("transport_result (?<record>\\{.*\\})").record
  | fromjson
  | . + {run_file: ($file | split("/") | last)}
' "$transport_results"/*.json > "$transport_results/measurements.ndjson"
jq -es '
  all(.[]; .runs == 1)
  and (group_by(.scenario) | length == 8 and all(.[]; length == 3))
  and (group_by(.scenario | split("/")[1])
       | all(.[]; (map([.payload_sha256, .metrics["payload-B/op"], .metrics["rows/op"]])
                   | unique | length == 1)))
' "$transport_results/measurements.ndjson"
printf '%s\n' "$transport_results"
```

Each structured record includes the scenario, iteration count, fixture digest
and measurements. Compare all three repetitions from each protocol and check
for identical fixture digests and byte/row counts within a format.

| Field | Scope |
| --- | --- |
| `first-byte-ns/op` and `last-byte-ns/op` | Time from just before opening the request to the application read containing the first or last payload byte. |
| `complete-ns/op` | Time from request open through successful end-of-stream verification. |
| `payload-MiB/s` | Verified application payload size divided by completion time. Includes pacing and stream verification. |
| `payload-B/op` and `rows/op` | Application bytes and rows transferred. Framing and TLS overhead are outside the byte count. |
| `lab-cpu-ns/op` | User plus system CPU for the combined test process during measured transfers, including client digest work and server transport work. |
| `lab-rss-before-B` and `lab-rss-after-B` | Combined process resident bytes immediately before and after the measurement. |
| `process-peak-before-B` and `process-peak-after-B` | Process-lifetime RSS high-water marks at the same points. Fixture generation and warm-up can establish the peak before measurement begins. |

There is no separate gateway process in this experiment. CPU and RSS cover
both endpoints and the test harness. The warm-up excludes first-connection
setup from steady-state transfer timings. The measurements cover loopback
application throughput with one stream at a time. Host networking, concurrent
queries, gateway relay, database execution and the public endpoint require
separate measurements.
