# M7 partition comparison

Use Python 3.11 or later, OpenSSL and four free consecutive IPv4 loopback ports. Build the Curral CLI with M7 support and run from the repository root.

```sh
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
python3 -B deploy/scale/partition_compare.py --curral-bin ./bin/curral --smoke
```

The smoke run uses 4,096 rows. For a larger run, set the input volume and pick a fixed interactive arrival rate and deadline before comparing the aggregate modes. The optional interactive-only window measures that rate on the same dedicated pool before either measured aggregate.

```sh
python3 -B deploy/scale/partition_compare.py --curral-bin ./bin/curral \
  --rows 10000000 --interactive-rps 20 --interactive-deadline-ms 100 \
  --interactive-only-seconds 3 > partition-results.jsonl
```

Repeat with `--group-null-keys` to place the null keys at the start of
the table. The default fixture interleaves one null key every 101 rows.
Both layouts contain the same pairs of keys and amounts. The first
partition includes null keys, so their physical placement can affect how
many blocks DuckDB must read.

Use `--threads 2` in a separate run to measure one query with two DuckDB
threads. Compare this baseline with jobs using two single-thread workers.
The two-worker jobs in the `--threads 2` run have a four-thread budget.
The per-worker DuckDB memory limit is unchanged in both runs.

The script starts a gateway on loopback with `--partition-jobs jobs.json` and three real workers authenticated over mTLS. One worker serves the interactive pool. Two one-slot workers serve the batch pool. By default each worker uses one DuckDB thread, a 128 MiB DuckDB memory limit and a 1 GiB temporary storage limit. The same local read-only snapshot, authenticated batch user and SELECT policy apply to both aggregate paths.

- The baseline uses one `POST /v1/query` with `COUNT(*)`, `COUNT(amount)` and `SUM(amount)`. The query casts the results to strings to preserve exact integer precision.
- The job uses one `POST /v1/jobs` with `{"job":"orders"}`. The configured cut at zero separates negative and nonnegative keys, with null keys in the first partition. Both partitions can execute concurrently. The fixture has signed `BIGINT` keys and values, nulls in both columns and an exact sum beyond signed 64-bit range. The script checks every response against an independent Python calculation.
- An additional untimed job uses an upper cut beyond the last key. Its empty tail must leave the aggregate unchanged and appear in the partition audit.
- After one warmup per mode, the script takes three paired measurements and alternates mode order. It offers interactive requests on a fixed schedule during each aggregate call. The counts include late sends, client saturation, refusals and timeouts. A short run can produce only a few interactive samples. Client timing alone cannot establish simultaneous SQL execution inside the workers.

The JSON lines include wall time, exact aggregate values, interactive outcomes and latency percentiles, audit queue maxima and batch dispatch counts by worker. The summary includes median wall times, the audited cluster revision and snapshot SHA-256. The comparison checks successful job IDs against gateway audits, checks child IDs and 1-based partition coverage against worker query audits, and requires the two-partition job to use both batch workers. Queue maxima use audited queue times where available.

The fixture and logs are temporary. This is a warm single-host comparison with shared CPU, filesystem cache and storage. Both endpoints include HTTP, authorization and dispatch overhead in wall time. The timings describe the chosen fixture and host. The script has no speedup threshold. Use the integrated M7 tests for policy filters and masks, authorization failures, worker loss and cancellation.

## Loss of a worker

On Linux, the fault fixture uses five free loopback ports starting at 19850.
It suspends one of its own disposable batch workers. Once metrics confirm
a completed fragment and an outstanding reservation on the suspended
worker, it terminates that worker. It requires HTTP 503 without aggregate
fields, exactly two dispatches, and a successful interactive probe.

```sh
python3 -B deploy/scale/partition_fault.py --curral-bin ./bin/curral
```

For validation, run the driver unit tests and the smoke command. Inspect the larger run for six comparison records, equal aggregates, both batch workers per measured job, and enough interactive arrivals to interpret latency.

```sh
python3 -B -m unittest discover -s deploy/scale -p 'test_partition*.py'
```
