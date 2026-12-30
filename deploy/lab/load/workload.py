"""Closed-loop fixture clients and allowlisted evidence shared by both CLIs."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from http.client import HTTPConnection, HTTPSConnection, HTTPException
import json
import math
from pathlib import Path
import re
import ssl
import sys
import threading
import time

# Resolve the scale helpers (including their run and compare modules) before the CLI names.
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scale"))
from mixed_gateway import SHORT_SQL, heavy_workload

EXPORT_ROWS = 4096
JOIN_ROWS = 512
USERS = {"interactive": "interactive", "heavy": "batch-a", "export": "batch-b"}
BURST = {"interactive": 20, "heavy": 3, "export": 2}
NUMBERED = [(kind, f"{kind}-{i}") for kind, count in BURST.items() for i in range(count)]
BURST_HZ = 4
EXPORT = f"SELECT id, amount FROM scale.main.samples ORDER BY id LIMIT {EXPORT_ROWS}"
INTERVAL = {"interactive": .05, "heavy": .01, "export": .05}
QUERIES = {"interactive": (SHORT_SQL, 7), "heavy": heavy_workload(JOIN_ROWS), "export": (EXPORT, None)}


def options(description, *, local=False):
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("--directory", type=Path, required=not local)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--seconds", type=int, default=60)
    parser.add_argument("--port", type=int, default=20500)
    parser.add_argument("--metrics", type=int, help="HTTP port for gateway metrics on loopback")
    if local:
        parser.add_argument("--curral-bin", default="curral")
        parser.add_argument("--base-port", type=int, default=20600)
    else:
        parser.add_argument("--burst", action="store_true",
                            help="run 20 interactive, 3 heavy and 2 export clients concurrently")
    args = parser.parse_args()
    if not 1 <= args.seconds <= 3600 or not 1 <= args.port <= 65535:
        parser.error("expected 1 to 3600 seconds and a valid port")
    if args.metrics is not None and (not args.directory or not 1 <= args.metrics <= 65535):
        parser.error("--metrics requires --directory and a valid port")
    if local and not 1024 <= args.base_port <= 65532:
        parser.error("invalid local base port")
    return args


def validate(kind, expected, body):
    if kind == "export":
        lines = body.splitlines()
        return (body.endswith(b"\n") and len(lines) == EXPORT_ROWS and
                all(json.loads(line) == {"id": i, "amount": i % 100}
                    for i, line in enumerate(lines)))
    result = json.loads(body)
    return (isinstance(result, dict) and "error" not in result and
            result.get("row_count") == 1 and result.get("data") == [{"n": expected}])


def quota_outcome(response):
    try:
        body = json.loads(response.read(4097))
    except (ValueError, RecursionError):
        return "unexpected_429"
    if body == {"error": "identity capacity exhausted"}:
        return "identity_limit"
    if body in ({"error": "concurrency limit reached"},
                {"error": "too many concurrent queries for this user"}):
        return "quota"
    return "unexpected_429"


def request(port, context, token, kind, sql, expected, *, burst=False):
    fmt = "ndjson" if kind == "export" else "json"
    mime = "application/x-ndjson" if kind == "export" else "application/json"
    status = None
    try:
        conn = (HTTPSConnection("localhost", port, context=context, timeout=75)
                if context else HTTPConnection("127.0.0.1", port, timeout=75))
        with closing(conn):
            conn.request("POST", "/v1/query", json.dumps({"sql": sql, "format": fmt}),
                         {"Authorization": "Bearer " + token, "Content-Type": "application/json"})
            response = conn.getresponse()
            status = response.status
            if burst and status == 429:
                return status, quota_outcome(response), 0
            if status != 200:
                return status, "refused" if status in (429, 503) else "http", 0
            limit = 1 << 20
            body = response.read(limit + 1)
            if (len(body) > limit or response.length or response.headers.get_content_type() != mime
                    or not validate(kind, expected, body)):
                return status, "invalid", 0
            return status, "ok", len(body)
    except (ValueError, RecursionError):
        return status, "invalid", 0
    except (OSError, HTTPException):
        return status, "transport", 0


def gauges(body, gateway):
    # Never copy arbitrary series, worker names, labels or scrape text into evidence.
    allowed = {"process_resident_memory_bytes", "process_cpu_seconds_total",
               "process_open_fds", "process_start_time_seconds"}
    prefix = "curral_gateway_"
    if gateway:
        allowed.update(prefix + key for key in ("capacity", "ready_workers", "inventory_generation"))
        allowed.update(f'{prefix}{key}{{class="{cls}"}}' for key in ("active", "queued", "pool_capacity")
                       for cls in ("interactive", "batch"))
        allowed.update(f'{prefix}duration_seconds_{suffix}{{class="{cls}",stage="queue"}}'
                       for suffix in ("sum", "count") for cls in ("interactive", "batch"))
    point = {}
    workers = {}
    for line in body.splitlines():
        if line.startswith("#") or not line:
            continue
        key, raw = line.rsplit(maxsplit=1)
        match = re.fullmatch(r'curral_gateway_worker_(pressure_valid|cpu_ratio|memory_ratio|spill_ratio)'
                             r'\{worker="([A-Za-z0-9_-]+)"\}', key)
        if key in allowed or (gateway and match):
            value = float(raw)
            if not math.isfinite(value) or value < 0:
                raise ValueError
            if match:
                workers.setdefault(match[2], {})[match[1]] = value
            else:
                point[key.removeprefix(prefix)] = value
    if ("capacity" if gateway else "process_resident_memory_bytes") not in point:
        raise ValueError
    if gateway:
        fresh = [w for w in workers.values() if w.get("pressure_valid") == 1]
        point["fresh_workers"] = len(fresh)
        for name in ("cpu_ratio", "memory_ratio", "spill_ratio"):
            point["max_worker_" + name] = max((w[name] for w in fresh if name in w), default=None)
    return point


def sample(port, gateway):
    try:
        with closing(HTTPConnection("127.0.0.1", port, timeout=2)) as conn:
            conn.request("GET", "/metrics")
            response = conn.getresponse()
            body = response.read((2 << 20) + 1)
            if response.status == 200 and len(body) <= 2 << 20:
                return gauges(body.decode(), gateway)
    except (OSError, HTTPException, ValueError):
        pass
    return {"scrape_failed": True}


def percentiles(histogram):
    count = histogram.total()
    result = dict.fromkeys(("p50", "p95", "p99"))
    seen = 0
    for ms, n in sorted(histogram.items()):
        seen += n
        for p in (50, 95, 99):
            if result[f"p{p}"] is None and seen * 100 >= count * p:
                result[f"p{p}"] = ms
    return result


class Stats:
    def __init__(self):
        self.outcomes = Counter()
        self.statuses = Counter()
        self.latency = Counter()
        self.bytes = 0

    def record(self, status, outcome, size, elapsed):
        self.statuses[str(status) if status else "no_status"] += 1
        self.outcomes[outcome] += 1
        if outcome == "ok":
            self.latency[math.ceil(elapsed * 1000)] += 1
            self.bytes += size

    def report(self, elapsed):
        passed = self.outcomes["ok"]
        total = self.outcomes.total()
        expected = self.outcomes["quota"] + self.outcomes["identity_limit"]
        return dict(attempts=total, validated=passed, failures=total - passed - expected,
                    expected_429=expected,
                    refused=self.outcomes["refused"], http_status=self.statuses,
                    outcomes=self.outcomes, success_ms=percentiles(self.latency),
                    validated_qps=passed / elapsed, validated_bytes_per_second=self.bytes / elapsed)


def clients(keys, burst):
    if not burst:
        return list(USERS.items())
    if len(keys) == len(NUMBERED):
        return NUMBERED
    return [(kind, USERS[kind]) for kind, _ in NUMBERED]


def measure(seconds, port, keys, metrics, *, context=None, gateway=True, burst=False):
    plan = clients(keys, burst)
    stats = {kind: Stats() for kind in USERS}
    lock = threading.Lock()
    cooldown = {}
    stop = threading.Event()
    ready = threading.Barrier(len(plan)) if burst else None
    trend = []
    start = time.monotonic()
    deadline = start + seconds

    def client(kind, user):
        if ready:
            ready.wait(timeout=10)
        attempts = 0
        while not stop.is_set() and (sent := time.monotonic()) < deadline:
            if burst:
                if attempts >= seconds * BURST_HZ:
                    stop.wait(max(0, deadline - sent))
                    break
                with lock:
                    resume = cooldown.get(user, 0)
                if resume > sent:
                    stop.wait(min(resume, deadline) - sent)
                    continue
            attempts += 1
            result = request(port, context, keys[user], kind, *QUERIES[kind], burst=burst)
            elapsed = time.monotonic() - sent
            with lock:
                stats[kind].record(*result, elapsed)
                if burst and result[0] in (429, 503):
                    cooldown[user] = time.monotonic() + 1
            delay = INTERVAL[kind] - elapsed if result[1] == "ok" else .1
            if burst:
                delay = max(delay, 1 / BURST_HZ - elapsed)
            stop.wait(max(0, min(delay, deadline - time.monotonic())))
        return time.monotonic()

    def observe():
        point = sample(metrics, gateway) if metrics else {}
        point["elapsed_s"] = round(time.monotonic() - start, 3)
        with lock:
            point["validated"] = {k: s.outcomes["ok"] for k, s in stats.items()}
        trend.append(point)

    with ThreadPoolExecutor(max_workers=len(plan)) as pool:
        try:
            jobs = [pool.submit(client, *pair) for pair in plan]
            while time.monotonic() < deadline:
                observe()
                stop.wait(max(0, min(2, deadline - time.monotonic())))
            # A slow final scrape must not depress the client throughput.
            elapsed = max(job.result() for job in jobs) - start
        finally:
            stop.set()
    observe()
    reports = {k: s.report(elapsed) for k, s in stats.items()}
    errors = sum(bool(p.get("scrape_failed")) for p in trend)
    ok = not errors and all(r["validated"] and r["failures"] == (0 if burst else r["refused"])
                            for r in reports.values())
    return dict(ok=ok, seconds=seconds, elapsed_s=elapsed, concurrency=len(plan),
                profile="burst" if burst else "default", identities=len(set(keys.values())),
                clients=Counter(kind for kind, user in plan),
                expected_429=sum(r["expected_429"] for r in reports.values()),
                join_rows=JOIN_ROWS, export_rows=EXPORT_ROWS, workloads=reports,
                failures=sum(r["failures"] for r in reports.values()),
                validated_qps=sum(r["validated_qps"] for r in reports.values()),
                metrics_enabled=metrics is not None, scrape_failures=errors, trend=trend)


def fixture_keys(directory, burst):
    names = list(USERS.values())
    if burst:
        numbered = [name for _, name in NUMBERED]
        if any((directory / (name + ".token")).exists() for name in numbered):
            names = numbered
    keys = {name: (directory / (name + ".token")).read_text().strip() for name in names}
    if not all(keys.values()) or (burst and len(set(keys.values())) != len(names)):
        raise ValueError("expected distinct nonempty fixture tokens")
    return keys


def remote(args):
    context = ssl.create_default_context(cafile=str(args.directory / "ca.pem"))
    burst = getattr(args, "burst", False)
    keys = fixture_keys(args.directory, burst)
    return measure(args.seconds, args.port, keys, args.metrics, context=context, burst=burst)


def save(args, report):
    args.output.write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
    return 0 if report["ok"] else 1
