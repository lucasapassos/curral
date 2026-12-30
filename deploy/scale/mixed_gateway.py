#!/usr/bin/env python3
"""Measure CPU or disk spill interference on a two-slot local SQL gateway."""

import argparse
import base64
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
from http.client import HTTPConnection
import json
import math
import os
from pathlib import Path
import secrets
import signal
import stat
from tempfile import TemporaryDirectory
import time

from compare_gateway import certificates, snapshot, tls, wait_private
from run import HOST, check_ports, executable, show_log, start, stop, wait_ready
from run_pools import scoped, worker_budget


MODES = {"isolated": 0, "shared_saturated": 2, "reserved_queued": 2}
POOLS = {"interactive": "a", "batch": "b"}
SHORT_SQL = "SELECT amount AS n FROM scale.main.samples WHERE id = 7"
SHORT_COUNT = 20
SHORT_INTERVAL = 0.05
SHORT_OFFSET = 0.18
WARMUP = 10
CLASSES = ("interactive", "batch")
CLOCK = time.monotonic
MAX_SPILL_HTTPFS_BYTES = 128 * 1024 * 1024


def fixture_users(root):
    keys = {name: "curral_" + base64.b32encode(secrets.token_bytes(20)).decode("ascii")
            for name in ("interactive", "batch-a", "batch-b")}
    config = {"api_keys": [
        {"name": name, "key_sha256": digest(key), "roles": ["scale_reader"]}
        for name, key in keys.items()
    ]}
    path = root / "mixed-users.yaml"
    # JSON is valid YAML. The file contains hashes only and is shared by all nodes.
    path.write_text(json.dumps(config), encoding="utf-8")
    return path, keys


def digest(text):
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def spill_httpfs_digest(path):
    if not path.is_absolute() or path.name != "httpfs.duckdb_extension":
        raise ValueError("--spill-httpfs requires an absolute path to httpfs.duckdb_extension")
    sha256 = hashlib.sha256()
    size = 0
    # Nonblocking open lets the regular-file check reject a FIFO without waiting for a writer.
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NONBLOCK), "rb") as artifact:
        info = os.fstat(artifact.fileno())
        if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= MAX_SPILL_HTTPFS_BYTES:
            raise ValueError("--spill-httpfs requires a nonempty regular file up to 128 MiB")
        for block in iter(lambda: artifact.read(1024 * 1024), b""):
            size += len(block)
            if size > MAX_SPILL_HTTPFS_BYTES:
                raise ValueError("--spill-httpfs file exceeds 128 MiB")
            sha256.update(block)
        if size != info.st_size:
            raise ValueError("--spill-httpfs file changed while being read")
    return sha256.hexdigest()


def heavy_workload(rows):
    sql = ("SELECT CAST(sum((a.id * b.id) % 97) AS BIGINT) AS n "
           f"FROM scale.main.samples a CROSS JOIN scale.main.samples b WHERE b.id < {rows}")
    # Count residues instead of repeating the query's 100,000 * rows products.
    left = [(100_000 + 96 - i) // 97 for i in range(97)]
    right = [(rows + 96 - i) // 97 for i in range(97)]
    expected = sum(a * b * ((i * j) % 97)
                   for i, a in enumerate(left) for j, b in enumerate(right))
    return sql, expected


def spill_workload(rows):
    size = 100_000 * rows
    # k covers 0..size-1. OFFSET forces the sort, and the tie-breaker puts
    # k=0 first even if the modular sort key has collisions.
    sql = f"""SELECT CAST(sum(k) AS BIGINT) AS n FROM (
        SELECT a.id * {rows} + b.id AS k
        FROM scale.main.samples a CROSS JOIN scale.main.samples b
        WHERE b.id < {rows}
        ORDER BY (k * 127) % {size + 1}, k
        OFFSET 1
    ) sorted"""
    return sql, size * (size - 1) // 2


def spill_sample(paths):
    sample = {}
    for name, directory in paths.items():
        size = 0
        for path in directory.rglob("*"):
            try:
                entry = path.stat()
            except FileNotFoundError:
                continue  # DuckDB can remove spill files between samples.
            if stat.S_ISREG(entry.st_mode):
                size += entry.st_size
        sample[name] = size
    return sample


def query(port, keys, user, sql, expected, due, origin):
    time.sleep(max(0, due - CLOCK()))
    sent = CLOCK()
    conn = HTTPConnection(HOST, port, timeout=35)
    try:
        conn.request("POST", "/v1/query", json.dumps({"sql": sql, "format": "json"}), headers={
            "Content-Type": "application/json", "Authorization": "Bearer " + keys[user],
        })
        response = conn.getresponse()
        first = response.read(1)
        first_at = CLOCK()
        body = first + response.read(65536)
        last_at = CLOCK()
        if not first or len(body) > 65536:
            raise RuntimeError(f"unexpected body length {len(body)} in HTTP {response.status}")
        if response.status == 200:
            value = json.loads(body)
            if value.get("data") != [{"n": expected}] or value.get("row_count") != 1:
                raise RuntimeError(f"wrong scalar result for {user}: {body[:300]!r}")
        elif response.status in (429, 503):
            if response.getheader("Retry-After") != "1":
                raise RuntimeError(f"HTTP {response.status} for {user} without Retry-After: 1")
        elif response.status != 504:
            raise RuntimeError(f"unexpected HTTP {response.status} for {user}: {body[:300]!r}")
        request_id = response.getheader("X-Request-Id")
        if not request_id:
            raise RuntimeError(f"missing request ID in HTTP {response.status} for {user}")
        return {
            "identity": user, "class": "interactive" if user == "interactive" else "batch",
            "request_id": request_id, "sql_sha256": digest(sql), "status": response.status,
            "arrival_ms": (due - origin) * 1000, "sent_ms": (sent - origin) * 1000,
            "first_byte_ms": (first_at - due) * 1000, "last_byte_ms": (last_at - due) * 1000,
        }
    finally:
        conn.close()


def metrics(port):
    conn = HTTPConnection(HOST, port, timeout=2)
    try:
        conn.request("GET", "/metrics")
        response = conn.getresponse()
        body = response.read().decode("utf-8")
        if response.status != 200:
            raise RuntimeError(f"metrics HTTP {response.status}: {body[:200]}")
        return {name: float(value) for name, value in
                (line.split(maxsplit=1) for line in body.splitlines() if line.startswith("curral_gateway_"))}
    finally:
        conn.close()


def process_sample(children):
    if not Path("/proc/self/stat").is_file():
        return {}
    sample = {}
    for name, child in children.items():
        # Linux proc_pid_stat fields 14, 15 and 24 are utime, stime and RSS.
        fields = Path(f"/proc/{child.pid}/stat").read_text().rpartition(")")[2].split()
        sample[name] = ((int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK"),
                        int(fields[21]) * os.sysconf("SC_PAGE_SIZE"))
    return sample


def measure(args, children, keys, heavy, batch_count, spill_paths):
    initial = metrics(args.base_port + 3)
    resources = [process_sample(children)]
    occupancy = []
    with ThreadPoolExecutor(max_workers=SHORT_COUNT + batch_count) as pool:
        origin = CLOCK() + 0.15
        jobs = [pool.submit(query, args.base_port, keys, user, *heavy, origin, origin)
                for user in ("batch-a", "batch-b")[:batch_count]]
        jobs.extend(pool.submit(query, args.base_port, keys, "interactive", SHORT_SQL, 7,
                                origin + SHORT_OFFSET + i * SHORT_INTERVAL, origin)
                    for i in range(SHORT_COUNT))
        while not all(job.done() for job in jobs):
            sample = metrics(args.base_port + 3)
            point = {"offset_ms": (CLOCK() - origin) * 1000,
                     **{name: {cls: sample[f'curral_gateway_{name}{{class="{cls}"}}']
                               for cls in CLASSES} for name in ("active", "queued")}}
            if spill_paths:
                point["worker_spill_bytes"] = spill_sample(spill_paths)
            occupancy.append(point)
            resources.append(process_sample(children))
            time.sleep(0.05)
        requests = [job.result() for job in jobs]

    # Counters are updated in the handler's defer, after writing the response.
    expected = Counter((req["class"], req["status"]) for req in requests)
    names = {f'curral_gateway_requests_total{{class="{cls}",status="{status}"}}': count
             for (cls, status), count in expected.items()}
    deadline = CLOCK() + 3
    while True:
        final = metrics(args.base_port + 3)
        deltas = {name: final.get(name, 0) - initial.get(name, 0) for name in names}
        if deltas == names:
            break
        if CLOCK() >= deadline:
            raise RuntimeError(f"gateway request counters disagree with client: want {names}, got {deltas}")
        time.sleep(0.025)
    resources.append(process_sample(children))
    resource_summary = {name: {
        "cpu_seconds": resources[-1][name][0] - first[0],
        "sampled_peak_rss_bytes": max(sample[name][1] for sample in resources),
    } for name, first in resources[0].items()}
    return requests, occupancy, resource_summary


def read_audit(node, kind):
    with (node / "audit.jsonl").open(encoding="utf-8") as lines:
        for line in lines:
            record = json.loads(line)
            if "sql" in record:
                raise RuntimeError(f"unexpected SQL text in {node.name} audit")
            if record["event"] == kind:
                yield record


def verify(gateway, nodes, warmup, requests, dedicated):
    def by_id(events):
        records = {}
        for record in events:
            key = record["request_id"]
            if not key or key in records:
                raise RuntimeError(f"missing or duplicate audit request ID {key!r}")
            records[key] = record
        return records

    dispatches = by_id(read_audit(gateway, "dispatch"))
    executions = by_id(event for node in nodes for event in read_audit(node, "query"))
    sent = warmup + requests
    ids = {req["request_id"] for req in sent}
    if len(ids) != len(sent) or dispatches.keys() != ids:
        raise RuntimeError("request IDs and gateway dispatch audit disagree")
    if executions.keys() != {key for key, ev in dispatches.items() if ev.get("worker_id")}:
        raise RuntimeError("worker executions and assigned dispatch IDs disagree")

    for req in sent:
        ev = dispatches[req["request_id"]]
        actual = (ev["user"], ev["workload_class"], ev["sql_sha256"], ev["status"])
        expected = (req["identity"], req["class"], req["sql_sha256"], req["status"])
        if actual != expected or "queue" not in ev.get("timing_ms", {}):
            raise RuntimeError(f"unexpected dispatch audit for {req['request_id']}: {actual!r}")
        worker = executions.get(req["request_id"])
        if dedicated and worker and (
            worker.get("workload_class") != req["class"] or worker["worker_id"] != POOLS[req["class"]]
        ):
            raise RuntimeError(f"execution outside authorized pool for {req['request_id']}")
        if req["status"] == 200 and (not worker or worker["status"] != 200 or worker["rows"] != 1):
            raise RuntimeError(f"missing successful scalar execution for {req['request_id']}")
        if req["status"] in (429, 503) and worker:
            raise RuntimeError(f"refused request {req['request_id']} reached a worker")
        if worker and any(not ev.get(field) or ev[field] != worker.get(field) for field in (
            "worker_id", "worker_instance", "cluster_revision", "sql_sha256", "user",
        )):
            raise RuntimeError(f"worker disagrees with dispatch {req['request_id']}")
        timing = ev["timing_ms"]
        if req["status"] == 200 and not 0 < timing["first_byte"] <= timing["total"]:
            raise RuntimeError(f"invalid dispatch timing for {req['request_id']}: {timing!r}")
        req.update(worker=ev.get("worker_id"), worker_instance=ev.get("worker_instance"),
                   gateway_timing_ms=timing, worker_timing_ms=worker.get("timing_ms") if worker else None)


def percentiles(values):
    values = sorted(values)
    return {f"p{p}": values[math.ceil(p * len(values) / 100) - 1] if values else None for p in (95, 99)}


def summarize(requests, deadline_ms):
    report = {}
    for cls in CLASSES:
        arrivals = [req for req in requests if req["class"] == cls]
        completed = [req for req in arrivals if req["status"] == 200]
        within = sum(req["last_byte_ms"] <= deadline_ms for req in completed) if cls == "interactive" else None
        report[cls] = {
            "offered": len(arrivals), "completed": len(completed),
            "statuses": dict(Counter(req["status"] for req in arrivals)),
            "within_deadline": within,
            "missed_deadline": len(arrivals) - within if within is not None else None,
            "success_first_byte_ms": percentiles(req["first_byte_ms"] for req in completed),
            "success_last_byte_ms": percentiles(req["last_byte_ms"] for req in completed),
            "all_last_byte_ms": percentiles(req["last_byte_ms"] for req in arrivals),
            "gateway_queue_ms": percentiles(req["gateway_timing_ms"]["queue"] for req in arrivals),
        }
    return report


def scenario(args, root, common, mode, repetition, keys, heavy):
    directory = root / f"{repetition}-{mode}"
    nodes = [directory / "worker-a", directory / "worker-b"]
    gateway = directory / "gateway"
    children = {}
    spill_paths = {}
    dedicated = mode == "dedicated"
    if dedicated:
        common = [*common, "--policy", root / "pools.rego", "--policy-pool-query", "data.fixture.pool",
                  "--policy-limits-query", "data.fixture.limits", "--max-concurrency-per-user", "1",
                  "--pool-worker", "interactive=a", "--pool-worker", "batch=b"]
    budgets = {}
    try:
        with ExitStack() as cleanup:
            cleanup.callback(stop, children.values(), 40)
            origins = []
            for i, (name, node) in enumerate(zip(("a", "b"), nodes), 1):
                port = args.base_port + i
                options = []
                if args.spill:
                    spill_dir = node / "spill"
                    spill_dir.mkdir(parents=True)
                    spill_paths[node.name] = spill_dir
                    options = ["--temp-dir", spill_dir]
                command = [
                    args.curral_bin, "worker", *common, *tls(root, "worker"), "--listen", f"{HOST}:{port}",
                    "--worker-id", name, "--gateway-name", "gateway.test", "--max-concurrency", "1", *options,
                ]
                children[node] = start(scoped(command) if args.systemd_limits else command, node)
                origins.extend(("--worker", f"{name}=https://localhost:{port}"))
            for i, node in enumerate(nodes, 1):
                wait_private(children[node], args.base_port + i)
            if args.systemd_limits:
                budgets = {node.name: worker_budget(child) for node, child in children.items()}
                if len(set(budgets.values())) != len(children):
                    raise RuntimeError("workers share a resource scope")
            admission = [] if dedicated else ["--interactive-principal", "api_key:interactive"]
            if mode == "reserved_queued":
                admission.extend(["--interactive-slots", "1", "--batch-slots", "1"])
            if mode == "reserved_queued" or dedicated:
                admission.extend(["--queue-per-class", "1", "--queue-per-identity", "1",
                                  "--max-active-per-identity", "1", "--queue-timeout", "25s"])
            proxy = start([
                args.curral_bin, "gateway", *common, *tls(root, "gateway"), *origins, *admission,
                "--listen", f"{HOST}:{args.base_port}", "--metrics-listen", f"{HOST}:{args.base_port + 3}",
            ], gateway)
            cleanup.callback(stop, [proxy], 40)
            wait_ready([(args.base_port, "/readyz"), (args.base_port + 3, "/metrics")],
                       {**children, gateway: proxy}, lambda: False)
            warmup = []
            for _ in range(WARMUP):
                now = CLOCK()
                record = query(args.base_port, keys, "interactive", SHORT_SQL, 7, now, now)
                if record["status"] != 200:
                    raise RuntimeError(f"warmup returned HTTP {record['status']}")
                warmup.append(record)
            # The body can reach the client before the gateway releases the slot.
            deadline = CLOCK() + 3
            while metrics(args.base_port + 3).get('curral_gateway_requests_total{class="interactive",status="200"}') != WARMUP:
                if CLOCK() >= deadline:
                    raise RuntimeError("warmup did not reach gateway metrics")
                time.sleep(0.025)
            processes = {node.name: child for node, child in children.items()}
            processes[gateway.name] = proxy
            requests, occupancy, resources = measure(args, processes, keys, heavy, 2 if dedicated else MODES[mode], spill_paths)
            for name, directory in budgets.items():
                resources[name].update(cpu_quota_cores=1, memory_max_bytes=768 << 20, swap_max_bytes=0,
                                       memory_peak_bytes=int((directory / "memory.peak").read_text()))
        if any(child.returncode for child in (*children.values(), proxy)):
            raise RuntimeError("unclean cluster shutdown")
        verify(gateway, nodes, warmup, requests, dedicated)
    except Exception:
        for node in (*nodes, gateway):
            if (node / "process.log").is_file():
                show_log(node)
        raise

    short_window_end = max(req["arrival_ms"] + req["last_byte_ms"]
                           for req in requests if req["class"] == "interactive")
    during_probes = [sample for sample in occupancy if SHORT_OFFSET * 1000 <= sample["offset_ms"] <= short_window_end]
    batches = [req for req in requests if req["class"] == "batch"]
    report = {
        "mode": mode, "repetition": repetition, "workers": 2, "slots_per_worker": 1, "threads_per_worker": 1,
        "deadline_ms": args.deadline_ms, "batch_rows": args.batch_rows,
        "short_offset_ms": SHORT_OFFSET * 1000, "short_interval_ms": SHORT_INTERVAL * 1000,
        "classes": summarize(requests, args.deadline_ms), "requests": requests,
        "gateway_occupancy": occupancy, "processes": resources, "warmup_queries": len(warmup),
        "batches_completed_after_last_probe": sum(req["status"] == 200 and
                                                 req["arrival_ms"] + req["last_byte_ms"] > short_window_end
                                                 for req in batches),
        "peak_batch_active_during_probes": max((sample["active"]["batch"] for sample in during_probes), default=0),
        "peak_batch_queued_during_probes": max((sample["queued"]["batch"] for sample in during_probes), default=0),
    }
    if args.spill:
        samples = [point["worker_spill_bytes"] for point in occupancy]
        report.update(workload="spill",
                      sampled_peak_spill_bytes=max((sum(sample.values()) for sample in samples), default=0),
                      sampled_peak_spill_bytes_per_worker={
                          name: max((sample[name] for sample in samples), default=0) for name in spill_paths
                      })
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19540)
    parser.add_argument("--repetitions", type=int, default=3)
    parser.add_argument("--pools", action="store_true", help="compare shared reservations and dedicated Rego pools")
    parser.add_argument("--systemd-limits", action="store_true", help="verify per-worker systemd user scopes on cgroup v2")
    parser.add_argument("--deadline-ms", type=float, default=100)
    parser.add_argument("--spill", action="store_true", help="use an external sort with bounded worker memory and temporary disk")
    parser.add_argument("--spill-httpfs", type=Path, help="absolute path to a trusted signed httpfs.duckdb_extension")
    parser.add_argument("--batch-rows", type=int, help="rows on the right side of the join (default 6000, or 128 with --spill)")
    args = parser.parse_args()
    if args.systemd_limits and not os.environ.get("XDG_RUNTIME_DIR"):
        parser.error("--systemd-limits requires a local systemd user session")
    if not 1024 <= args.base_port <= 65532:
        parser.error("base port must be between 1024 and 65532")
    if args.repetitions < 1 or not math.isfinite(args.deadline_ms) or args.deadline_ms <= 0:
        parser.error("repetitions and deadline must be positive and finite")
    if args.batch_rows is None:
        args.batch_rows = 128 if args.spill else 6000
    if args.spill and not 64 <= args.batch_rows <= 128:
        parser.error("batch rows with --spill must be between 64 and 128")
    if not args.spill and not 2 <= args.batch_rows <= 100_000:
        parser.error("batch rows must be between 2 and 100000")
    spill_options = []
    if args.spill:
        if args.spill_httpfs is None:
            parser.error("--spill requires --spill-httpfs FILE")
        try:
            sha256 = spill_httpfs_digest(args.spill_httpfs)
        except (OSError, ValueError) as error:
            parser.error(str(error))
        spill_options = ["--memory-limit", "64MiB", "--max-temp-size", "1GiB",
                         "--spill-httpfs", args.spill_httpfs, "--spill-httpfs-sha256", sha256]
    elif args.spill_httpfs is not None:
        parser.error("--spill-httpfs requires --spill")
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 4))
    with TemporaryDirectory(prefix="curral-mixed-") as tmp:
        root = Path(tmp).resolve()
        certificates(root)
        common = snapshot(args, root)
        users, keys = fixture_users(root)
        common[common.index("--users") + 1] = users
        common.extend(("--audit-log", "audit.jsonl", "--query-timeout", "30s"))
        common.extend(spill_options)
        heavy = spill_workload(args.batch_rows) if args.spill else heavy_workload(args.batch_rows)
        modes = list(MODES)
        if args.pools:
            if not args.spill:
                common.extend(("--memory-limit", "128MiB", "--max-temp-size", "1GiB"))
            # Force concurrency reconciliation after SQL inspection for both
            # classes. One slot in each pool can use this shared group.
            (root / "pools.rego").write_text(
                'package fixture\nimport rego.v1\n'
                'pool := "interactive" if input.user == "interactive"\n'
                'pool := "batch" if input.user in {"batch-a", "batch-b"}\n'
                'limits := {"concurrency_group": "readers", "max_concurrency": 2} if count(input.tables) > 0\n'
            )
            modes = ["reserved_queued", "dedicated"]
        for i in range(args.repetitions):
            shift = i % len(modes)
            for mode in modes[shift:] + modes[:shift]:
                print(json.dumps(scenario(args, root, common, mode, i + 1, keys, heavy)), flush=True)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
