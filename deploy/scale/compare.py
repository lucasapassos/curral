#!/usr/bin/env python3
"""Run the local reference matrix and emit one JSON record per scenario."""

import argparse
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import re
from statistics import median
import subprocess
import sys


# SQL, optional expected scalar, requests per measured run.
WORKLOADS = {
    "aggregate": ("SELECT CAST(SUM(amount) AS BIGINT) AS total FROM scale.main.samples", "4950000", 1000),
    "short": ("SELECT amount FROM scale.main.samples WHERE id = 7", "7", 400),
    "large": ("SELECT id, amount FROM scale.main.samples LIMIT 10000", None, 40),
}


def metrics(base, replicas):
    counts = []
    queue_seconds = rss_bytes = 0
    for port in range(base + 11, base + 11 + replicas):
        conn = HTTPConnection("127.0.0.1", port, timeout=5)
        try:
            conn.request("GET", "/metrics")
            reply = conn.getresponse()
            if reply.status != 200:
                raise RuntimeError(f"metrics on {port} returned {reply.status}")
            body = reply.read().decode()
        finally:
            conn.close()
        successes = re.findall(r'^curral_queries_total\{.*status="200".*\} (\S+)', body, re.M)
        counts.append(sum(int(float(n)) for n in successes))
        queue = re.search(r'^curral_query_stage_seconds_sum\{stage="queue"\} (\S+)', body, re.M)
        if queue:
            queue_seconds += float(queue[1])
        rss = re.search(r'^process_resident_memory_bytes (\S+)', body, re.M)
        if rss:
            rss_bytes += float(rss[1])
    return counts, queue_seconds, rss_bytes


def run_workload(args, mode, replicas, name):
    sql, expected, count = WORKLOADS[name]
    port = args.base_port + int(mode == "direct")
    cmd = [args.scale_bin, "--url", f"http://127.0.0.1:{port}/v1/query",
           "--sql", sql, "--count", str(count), "--concurrency", "8",
           "--warmup", str(count // 10)]
    if expected is not None:
        cmd.extend(["--expect", expected])
    env = {"PATH": os.environ.get("PATH", os.defpath),
           "CURRAL_BEARER_TOKEN": "curral_local_scale_fixture"}
    runs = []
    for _ in range(3):
        result = subprocess.run(cmd, env=env, stdout=subprocess.PIPE, timeout=120)
        if result.returncode not in (0, 1):
            result.check_returncode()
        report = json.loads(result.stdout)
        for phase in ("warmup", "measured"):
            if report[phase]["valid_queries"] != report[phase]["requests"]:
                raise RuntimeError(f"{mode}/{replicas}/{name} {phase} failed: {report[phase]['outcomes']}")
        runs.append(report["measured"])
    return {
        "mode": mode, "replicas": replicas, "workload": name,
        "qps": median(r["valid_queries_per_second"] for r in runs),
        "latency_ms": {p: median(r["valid_latency_ms"][p] for r in runs)
                       for p in ("p50", "p95", "p99")},
        "runs": runs,
    }


def measure(args, mode, replicas, name):
    before, queue_start, _ = metrics(args.base_port, replicas)
    report = run_workload(args, mode, replicas, name)
    after, queue_end, rss = metrics(args.base_port, replicas)
    delta = [b - a for a, b in zip(before, after)]
    count = WORKLOADS[name][2]
    if min(delta) <= 0 or sum(delta) != 3 * (count + count // 10):
        raise RuntimeError(f"unexpected successful query counts per replica: {delta}")
    report.update(
        requests_per_replica_including_warmup=delta,
        mean_queue_ms_including_warmup=(queue_end - queue_start) * 1000 / sum(delta),
        worker_rss_bytes_after=rss or None,
    )
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--caddy-bin", default="caddy")
    parser.add_argument("--scale-bin", default="curral-scale")
    parser.add_argument("--base-port", type=int, default=18080)
    args = parser.parse_args()
    for mode, replicas in [("direct", 1), ("caddy", 1), ("caddy", 2), ("caddy", 4), ("caddy", 8)]:
        launcher = [sys.executable, str(Path(__file__).with_name("run.py")),
                    "--mode", mode, "--replicas", str(replicas), "--base-port", str(args.base_port),
                    "--curral-bin", args.curral_bin, "--caddy-bin", args.caddy_bin]
        with subprocess.Popen(launcher, stdout=subprocess.PIPE, text=True) as proc:
            try:
                for line in proc.stdout:
                    if line.startswith(f"Worker {replicas}:"):
                        break
                else:
                    raise RuntimeError("launcher exited before all replicas became ready")
                for name in WORKLOADS:
                    print(json.dumps(measure(args, mode, replicas, name)), flush=True)
            finally:
                proc.terminate()
                proc.wait()
            if proc.returncode:
                raise RuntimeError(f"launcher exited with status {proc.returncode}")


if __name__ == "__main__":
    main()
