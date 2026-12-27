#!/usr/bin/env python3
"""Compare one authorized aggregate query with the same aggregate as a partition job."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass
import hashlib
from http.client import HTTPConnection
import json
import math
import os
from pathlib import Path
import signal
import statistics
import subprocess
from tempfile import TemporaryDirectory
from threading import BoundedSemaphore, Event
from time import monotonic

from compare_gateway import certificates, tls, wait_private
from horizontal_load import BODY_LIMIT, Result, Target, emit, run_step, scalar, summarize
from horizontal_local import ROUTING_POLICY
from mixed_gateway import SHORT_SQL, digest, fixture_users, read_audit
from run import HOST, check_ports, executable, show_log, start, stop, wait_ready


POOLS = {"interactive-1": "interactive", "batch-1": "batch", "batch-2": "batch"}
TABLE = "scale.main.orders"
AMOUNTS = (None, -(1 << 63), (1 << 63) - 1, (1 << 63) - 1, -11, 7, -3, None)
BASELINE_SQL = (
    'SELECT CAST(COUNT(*) AS VARCHAR) AS rows_count, '
    'CAST(COUNT(amount) AS VARCHAR) AS values_count, '
    f'CAST(SUM(amount) AS VARCHAR) AS total FROM {TABLE}'
)
POLICY = """package curral
import rego.v1
default allow := false
allow if {
    "scale_reader" in input.roles
    input.statement_type == "SELECT"
    input.resolved
    input.tables in [["scale.main.orders"], ["scale.main.samples"]]
    count(input.targets) == 0
    count(input.functions) == 0
}
"""
BULK_TIMEOUT = 60
INTERACTIVE_TIMEOUT = 2
INTERACTIVE_OBJECTIVE = 0.99


def expected_result(rows):
    cycles, tail = divmod(rows, len(AMOUNTS))
    values_per_cycle = [value for value in AMOUNTS if value is not None]
    remainder = [value for value in AMOUNTS[:tail] if value is not None]
    values = cycles * len(values_per_cycle) + len(remainder)
    total = cycles * sum(values_per_cycle) + sum(remainder)
    return {"rows_count": str(rows), "values_count": str(values), "total": str(total) if values else None}


def job_config(rows):
    definition = {"database": "scale", "schema": "main", "table": "orders",
                  "key": "id", "value": "amount", "parallelism": 2}
    return {"jobs": [
        dict(definition, name="orders", cuts=[0]),
        dict(definition, name="orders_empty_tail", cuts=[0, rows]),
    ]}


def fixture(args, root):
    values = ", ".join("NULL::BIGINT" if value is None else f"'{value}'::BIGINT" for value in AMOUNTS)
    source = f"range({args.rows}) src(i)"
    if args.group_null_keys:
        # Same (id, amount) pairs. Enumerate multiples of 101 first, then
        # the other 100 indices per cycle. Avoid sorting the entire fixture.
        nulls = (args.rows + 100) // 101
        source = f"""(SELECT CASE WHEN n < {nulls} THEN n * 101
                      ELSE n - {nulls} + 1 + ((n - {nulls}) // 100) END AS i
                      FROM range({args.rows}) src(n)) input_rows"""
    orders = f"""
        CREATE TABLE {TABLE} AS
        SELECT CASE WHEN i % 101 = 0 THEN NULL
                    ELSE i - {args.rows // 2} END AS id,
               (list_value({values}))[1 + (i % {len(AMOUNTS)})] AS amount
        FROM {source}
    """
    common, keys, database = snapshot_fixture(args, root, [orders], POLICY, 128)
    jobs = root / "jobs.json"
    jobs.write_text(json.dumps(job_config(args.rows)), encoding="utf-8")
    return common, keys, jobs, database


def snapshot_fixture(args, root, statements, policy_text, memory_mib):
    users, keys = fixture_users(root)
    policy, route = root / "policy.rego", root / "pools.rego"
    policy.write_text(policy_text, encoding="utf-8")
    route.write_text(ROUTING_POLICY, encoding="utf-8")
    catalog, database = root / "catalog.yaml", root / "scale.duckdb"
    snapshot = {"databases": [{"name": "scale", "path": str(database)}], "default": "scale"}
    catalog.write_text(json.dumps(dict(snapshot, init_sql=[
        *statements, "CREATE TABLE scale.main.samples AS SELECT 7::BIGINT AS id, 7::BIGINT AS amount",
    ])), encoding="utf-8")
    common = ["--catalog", catalog, "--users", users, "--policy", policy, "--threads", str(args.threads)]
    subprocess.run(
        [args.curral_bin, "check", *common], cwd=root, check=True, stdout=subprocess.DEVNULL,
        timeout=args.startup_timeout,
        env={"PATH": os.environ.get("PATH", os.defpath), "HOME": str(root), "TMPDIR": str(root)},
    )
    database.chmod(0o400)
    snapshot["databases"][0]["options"] = {"READ_ONLY": True}
    catalog.write_text(json.dumps(snapshot), encoding="utf-8")
    common.extend(("--policy", route, "--policy-pool-query", "data.fixture.pool",
                   "--memory-limit", f"{memory_mib}MiB", "--max-temp-size", "1GiB",
                   "--query-timeout", "45s", "--audit-log", "audit.jsonl", "--audit-sql", "hash"))
    for worker, pool in POOLS.items():
        common.extend(("--pool-worker", f"{pool}={worker}"))
    return common, keys, database


@dataclass(frozen=True)
class Aggregate:
    request_id: str
    elapsed: float
    values: dict


def aggregate_values(payload, request_id, partitions, expected):
    if not isinstance(payload, dict) or payload.get("error"):
        raise RuntimeError("aggregate response must be a JSON object without an error")
    if partitions:
        if (payload.get("job_id") != request_id or type(payload.get("partitions")) is not int
                or payload["partitions"] != partitions or not expected.keys() <= payload.keys()):
            raise RuntimeError(f"invalid job envelope for {request_id}")
        actual = {field: payload[field] for field in expected}
    else:
        data = payload.get("data")
        if (type(payload.get("row_count")) is not int or payload["row_count"] != 1
                or not isinstance(data, list) or len(data) != 1):
            raise RuntimeError(f"invalid query envelope for {request_id}")
        actual = data[0]
    if actual != expected:
        raise RuntimeError(f"aggregate mismatch for {request_id}: got {actual!r}, expected {expected!r}")
    return actual


def aggregate(port, token, expected, job=None, partitions=0):
    path = "/v1/jobs" if job else "/v1/query"
    params = {"job": job} if job else {"sql": BASELINE_SQL, "format": "json", "database": "scale"}
    with ExitStack() as cleanup:
        connection = HTTPConnection(HOST, port, timeout=BULK_TIMEOUT)
        cleanup.callback(connection.close)
        started = monotonic()
        connection.request("POST", path, json.dumps(params), {
            "Authorization": f"Bearer {token}", "Content-Type": "application/json",
            "Accept-Encoding": "identity", "Connection": "close",
        })
        with connection.getresponse() as response:
            rid = response.getheader("X-Request-Id")
            if response.status != 200 or not rid:
                raise RuntimeError(f"{path} failed with HTTP {response.status}, request ID {rid!r}")
            body = response.read(BODY_LIMIT + 1)
            elapsed = monotonic() - started
    if len(body) > BODY_LIMIT:
        raise RuntimeError(f"oversized aggregate response for {rid}")
    return Aggregate(rid, elapsed, aggregate_values(json.loads(body), rid, partitions, expected))


def measure(bulk, target, interactive_token, rate):
    """Offer arrivals at fixed offsets from launch until the aggregate call finishes."""
    if not rate:
        return bulk(), []
    done = Event()
    finished = []
    futures, results = [], []
    slots = BoundedSemaphore(8)

    def run_bulk():
        try:
            return bulk()
        finally:
            finished.append(monotonic())
            done.set()

    with ThreadPoolExecutor(max_workers=9) as executor:
        start_at = monotonic()
        result = executor.submit(run_bulk)
        index = 0
        while True:
            due = start_at + index / rate
            done.wait(max(0, due - monotonic()))
            if done.is_set() and due >= finished[0]:
                break
            now = monotonic()
            if done.is_set() or now >= due + INTERACTIVE_TIMEOUT:
                results.append(Result("scheduler_miss", now - due))
            elif not slots.acquire(blocking=False):
                results.append(Result("client_saturated", now - due))
            else:
                future = executor.submit(scalar, target, interactive_token, (SHORT_SQL, 7), due, INTERACTIVE_TIMEOUT)
                future.add_done_callback(lambda _: slots.release())
                futures.append((due, future))
            index += 1
        bulk_result = result.result()
        for due, future in futures:
            sample = future.result()
            if sample.lag is not None and due + sample.lag >= finished[0]:
                # This arrival was offered within the window but dispatched by
                # the client executor only after the aggregate call returned.
                sample = Result("late_send", sample.elapsed, sample.first_byte, sample.lag,
                                sample.status, sample.request_id)
            results.append(sample)
    return bulk_result, results


def index_audit(events):
    by_id = {}
    for event in events:
        rid = event["request_id"]
        if not rid or rid in by_id:
            raise RuntimeError(f"missing or duplicate audit request ID {rid!r}")
        by_id[rid] = event
    return by_id


class Audit:
    def __init__(self, dispatches, jobs, queries):
        self.dispatches = index_audit(dispatches)
        self.jobs = index_audit(jobs)
        self.queries = index_audit(queries)
        self.verified = set()
        self.revisions = set()

    def verify_dispatch(self, rid, cls, *, user, sql=None, job=None):
        event, query = self.dispatches.get(rid, {}), self.queries.get(rid, {})
        worker = event.get("worker_id")
        revision = event.get("cluster_revision")
        if (not rid or rid in self.verified or POOLS.get(worker) != cls or event.get("workload_class") != cls
                or event.get("user") != user or event.get("status") != 200 or query.get("status") != 200
                or query.get("rows") != 1 or not revision
                or any(not event.get(field) or event[field] != query.get(field) for field in (
                    "worker_id", "worker_instance", "cluster_revision", "sql_sha256", "user", "workload_class",
                )) or (sql is not None and event["sql_sha256"] != digest(sql))):
            raise RuntimeError(f"missing or inconsistent {cls} dispatch and execution for {rid!r}")
        if job is not None and (
            query.get("job_id") != event["job_id"] or type(query.get("partition")) is not int
            or query["partition"] != event["partition"] or query.get("job_name") != job["job_name"]
            or revision != job["cluster_revision"]
        ):
            raise RuntimeError(f"inconsistent job linkage for worker execution {rid!r}")
        self.verified.add(rid)
        self.revisions.add(revision)
        return worker

    def verify_bulk(self, rid, partitions, *, job_name=None):
        if not partitions:
            if self.dispatches.get(rid, {}).get("job_id"):
                raise RuntimeError(f"baseline {rid} unexpectedly linked to a job")
            return {self.verify_dispatch(rid, "batch", user="batch-a", sql=BASELINE_SQL): 1}
        job = self.jobs.pop(rid, {})
        if (job.get("status") != 200 or job.get("user") != "batch-a" or job.get("job_id") != rid
                or not job_name or job.get("job_name") != job_name
                or type(job.get("partitions")) is not int or job["partitions"] != partitions
                or not job.get("cluster_revision")
                or rid in self.dispatches or rid in self.queries):
            raise RuntimeError(f"missing or inconsistent parent job audit for {rid}")
        self.revisions.add(job["cluster_revision"])
        children = [ev for ev in self.dispatches.values() if ev.get("job_id") == rid]
        indexes = [ev.get("partition") for ev in children]
        if (any(type(index) is not int for index in indexes)
                or sorted(indexes) != list(range(1, partitions + 1))):
            raise RuntimeError(f"missing, repeated or unexpected partitions for {rid}: {indexes}")
        workers = Counter(self.verify_dispatch(ev["request_id"], "batch", user="batch-a", job=job)
                          for ev in children)
        if partitions == 2 and set(workers) != {name for name, pool in POOLS.items() if pool == "batch"}:
            raise RuntimeError(f"two-partition job {rid} did not reach both batch workers: {dict(workers)}")
        return dict(workers)

    def max_queue_ms(self, ids, *, children=False):
        events = (event for event in self.dispatches.values()
                  if event.get("job_id" if children else "request_id") in ids)
        return max((event["timing_ms"]["queue"] for event in events
                    if "queue" in event.get("timing_ms", {})), default=None)

    def verify_interactive(self, samples):
        workers = Counter()
        for sample in samples:
            if sample.status == 200:
                worker = self.verify_dispatch(sample.request_id, "interactive", user="interactive", sql=SHORT_SQL)
                workers[worker] += 1
        return dict(workers)


@contextmanager
def cluster(args, root, common, jobs, metrics_port=None):
    gateway = root / "gateway"
    workers = {}
    try:
        with ExitStack() as cleanup:
            cleanup.callback(stop, workers.values(), 15)
            origins = []
            for offset, name in enumerate(POOLS, 1):
                node, port = root / name, args.base_port + offset
                workers[node] = start([args.curral_bin, "worker", *common, *tls(root, "worker"),
                                       "--worker-id", name, "--gateway-name", "gateway.test",
                                       "--max-concurrency", "1", "--listen", f"{HOST}:{port}"], node)
                origins.extend(("--worker", f"{name}=https://localhost:{port}"))
            for offset, child in enumerate(workers.values(), 1):
                wait_private(child, args.base_port + offset, timeout=args.startup_timeout)
            extra = [] if metrics_port is None else ["--metrics-listen", f"{HOST}:{metrics_port}"]
            proxy = start([args.curral_bin, "gateway", *common, *tls(root, "gateway"), *origins, *extra,
                           *(["--partition-jobs", jobs] if jobs else []),
                           "--queue-per-class", "16", "--queue-per-identity", "8",
                           "--queue-timeout", "5s", "--listen", f"{HOST}:{args.base_port}"], gateway)
            cleanup.callback(stop, [proxy], 15)
            wait_ready([(args.base_port, "/readyz")], {**workers, gateway: proxy},
                       lambda: False, timeout=args.startup_timeout)
            yield workers
        if proxy.returncode != 0 or any(child.returncode != 0 for child in workers.values()):
            raise RuntimeError("cluster did not shut down cleanly")
    except Exception:
        for node in [*workers, gateway]:
            if (node / "process.log").exists():
                show_log(node)
        raise


def run(args, root):
    certificates(root)
    common, tokens, jobs, database = fixture(args, root)
    expected = expected_result(args.rows)
    gateway = root / "gateway"
    target = Target(f"http://{HOST}:{args.base_port}", local=True)
    results = []
    interactive_only = None
    modes = (("query", None, 0), ("job", "orders", 2))
    with cluster(args, root, common, jobs) as workers:
        warmups = [
            (aggregate(args.base_port, tokens["batch-a"], expected, job, partitions), job, partitions)
            for _, job, partitions in modes
        ]
        edge = aggregate(args.base_port, tokens["batch-a"], expected, "orders_empty_tail", 3)
        warm_interactive = None
        if args.interactive_rps:
            warm_interactive = scalar(
                target, tokens["interactive"], (SHORT_SQL, 7), monotonic(), INTERACTIVE_TIMEOUT,
            )
            if warm_interactive.outcome != "valid":
                raise RuntimeError(f"interactive warmup failed: {warm_interactive.outcome}")
        if args.interactive_only_seconds:
            samples, elapsed = run_step(
                target, tokens, {"interactive": (SHORT_SQL, 7)},
                {"interactive": args.interactive_rps, "batch": 0},
                args.interactive_only_seconds, 8, INTERACTIVE_TIMEOUT,
            )
            interactive_only = samples["interactive"], elapsed
        for rep in range(1, 4):
            for mode, job, partitions in (modes if rep % 2 else reversed(modes)):
                bulk, interactive = measure(
                    lambda: aggregate(args.base_port, tokens["batch-a"], expected, job, partitions),
                    target, tokens["interactive"], args.interactive_rps,
                )
                results.append((rep, mode, job, partitions, bulk, interactive))

    audit = Audit(read_audit(gateway, "dispatch"), read_audit(gateway, "job"),
                  (event for node in workers for event in read_audit(node, "query")))
    for bulk, job, partitions in warmups:
        audit.verify_bulk(bulk.request_id, partitions, job_name=job)
    edge_workers = audit.verify_bulk(edge.request_id, 3, job_name="orders_empty_tail")
    if warm_interactive:
        audit.verify_dispatch(warm_interactive.request_id, "interactive", user="interactive", sql=SHORT_SQL)
    reports = []
    latencies = {"query": [], "job": []}
    deadline = args.interactive_deadline_ms / 1000
    if interactive_only:
        samples, elapsed = interactive_only
        reports.append({
            "event": "interactive_only", "wall_ms": elapsed * 1000,
            "interactive": summarize(samples, elapsed, deadline, INTERACTIVE_OBJECTIVE),
            "interactive_successful_http_by_worker": audit.verify_interactive(samples),
            "interactive_max_queue_ms": audit.max_queue_ms({sample.request_id for sample in samples}),
        })
    for rep, mode, job, partitions, bulk, interactive in results:
        workers_used = audit.verify_bulk(bulk.request_id, partitions, job_name=job)
        latencies[mode].append(bulk.elapsed * 1000)
        reports.append({
            "event": "comparison", "repetition": rep, "mode": mode, "request_id": bulk.request_id,
            "partitions": partitions, "wall_ms": bulk.elapsed * 1000, "result": bulk.values,
            "batch_dispatches_by_worker": workers_used,
            "batch_max_queue_ms": audit.max_queue_ms({bulk.request_id}, children=bool(partitions)),
            "interactive": summarize(interactive, bulk.elapsed, deadline, INTERACTIVE_OBJECTIVE),
            "interactive_successful_http_by_worker": audit.verify_interactive(interactive),
            "interactive_max_queue_ms": audit.max_queue_ms({sample.request_id for sample in interactive}),
        })
    if (audit.jobs or len(audit.revisions) != 1
            or any(rid not in audit.verified for rid, event in audit.queries.items() if event.get("status") == 200)
            or any(rid not in audit.verified for rid, event in audit.dispatches.items()
                   if event.get("job_id") or event.get("status") == 200)):
        raise RuntimeError("extra successful executions or job audit records, or mixed cluster revisions")
    with database.open("rb") as snapshot:
        snapshot_hash = hashlib.file_digest(snapshot, "sha256").hexdigest()
    for report in reports:
        emit(report)
    emit({
        "event": "summary", "rows": args.rows, "repetitions": 3,
        "null_keys": "grouped" if args.group_null_keys else "interleaved",
        "cluster_revision": audit.revisions.pop(), "snapshot_sha256": snapshot_hash,
        "worker_pools": POOLS, "threads_per_worker": args.threads, "worker_memory_limit": "128MiB",
        "host_cpu_count": os.cpu_count(), "interactive_rps": args.interactive_rps,
        "median_wall_ms": {mode: statistics.median(times) for mode, times in latencies.items()},
        "empty_tail": {"job_id": edge.request_id, "partitions": 3, "dispatches_by_worker": edge_workers},
    })


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19840)
    volume = parser.add_mutually_exclusive_group()
    volume.add_argument("--rows", type=int, default=1_000_000)
    volume.add_argument("--smoke", action="store_true", help="use a 4096-row snapshot")
    parser.add_argument("--threads", type=int, default=1, choices=(1, 2),
                        help="DuckDB threads per worker, including the single-query baseline")
    parser.add_argument("--group-null-keys", action="store_true",
                        help="place all null keys first, keeping the same input rows")
    parser.add_argument("--startup-timeout", type=float, default=120)
    parser.add_argument("--interactive-rps", type=float, default=20, help="set to 0 to disable")
    parser.add_argument("--interactive-only-seconds", type=float, default=0,
                        help="duration of an optional interactive-only baseline before the comparison")
    parser.add_argument("--interactive-deadline-ms", type=float, default=100)
    args = parser.parse_args()
    if args.smoke:
        args.rows = 4096
    if not 16 <= args.rows <= 100_000_000 or not 1024 <= args.base_port <= 65532:
        parser.error("rows must be in 16..100000000 and the base port in 1024..65532")
    if not 0 <= args.interactive_rps <= 1000:
        parser.error("interactive request rate must be in 0..1000")
    if not 0 <= args.interactive_only_seconds <= 300 or (args.interactive_only_seconds and not args.interactive_rps):
        parser.error("interactive-only duration must be in 0..300 seconds and requires a positive arrival rate")
    for value in (args.startup_timeout, args.interactive_deadline_ms):
        if not math.isfinite(value) or value <= 0:
            parser.error("timeouts and deadlines must be positive and finite")
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 4))
    with TemporaryDirectory(prefix="curral-partition-") as tmp:
        run(args, Path(tmp).resolve())


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
