#!/usr/bin/env python3
"""Synthetic two-gateway check through explicit localhost TLS forwards."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from http.client import HTTPSConnection
import json
from pathlib import Path
import ssl
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scale"))
from autoscale_policy import scrape
from mixed_gateway import SHORT_SQL, heavy_workload


def lookup(args, port, user, status=200, sql=SHORT_SQL, expected=7):
    with closing(HTTPSConnection("localhost", port, context=args.context, timeout=75)) as conn:
        conn.request("POST", "/v1/query", json.dumps({"sql": sql, "format": "json"}),
                     {"Authorization": "Bearer " + args.keys[user], "Content-Type": "application/json"})
        response = conn.getresponse()
        body = response.read()
        allowed = status if isinstance(status, tuple) else (status,)
        if response.status not in allowed:
            raise RuntimeError(f"{user} expected {status}, got {response.status}")
        if response.status == 200 and json.loads(body).get("data") != [{"n": expected}]:
            raise RuntimeError("unexpected result")
        return response.status


def wait(args, count, generation, seconds):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        metrics = scrape(args.metrics)
        if (metrics["inventory_generation"] >= generation
                and metrics['pool_capacity{class="batch"}'] == count
                and metrics['worker_ready{worker="curral-0-batch-1"}'] == count - 1):
            return metrics
        time.sleep(.5)
    raise RuntimeError("timed out waiting for batch capacity")


def exercise(args):
    lookup(args, args.first, "interactive")
    lookup(args, args.second, "batch-a")
    initial = wait(args, 1, 1, 90)["inventory_generation"]
    with ThreadPoolExecutor(max_workers=1) as executor:
        sql, expected = heavy_workload(args.rows)
        started = time.monotonic()
        job = executor.submit(lookup, args, args.first, "batch-a", 200, sql, expected)
        while scrape(args.metrics)['worker_active{worker="curral-0-batch-0"}'] != 1:
            if job.done() or time.monotonic() - started > 8:
                job.result()
                raise RuntimeError("batch did not remain active")
            time.sleep(.1)
        lookup(args, args.second, "batch-a", 429)
        lookup(args, args.first, "interactive")
        metrics = wait(args, 2, initial + 1, 60)
        if metrics['worker_active{worker="curral-0-batch-0"}'] != 1:
            raise RuntimeError("first batch is no longer active")
        lookup(args, args.first, "batch-b")
        print(json.dumps({"event": "grew", "seconds": round(time.monotonic() - started, 3),
                          "cross_gateway_status": 429, "generation": metrics["inventory_generation"]}), flush=True)
        job.result()
    finished = time.monotonic()
    lookup(args, args.second, "batch-a")
    final = wait(args, 1, initial + 2, 125)
    if final['worker_active{worker="curral-0-batch-1"}'] != 0:
        raise RuntimeError("unresolved reservation")
    print(json.dumps({"event": "withdrawn", "seconds": round(time.monotonic() - finished, 3),
                      "generation": final["inventory_generation"]}))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--first", type=int, default=20500)
    parser.add_argument("--second", type=int, default=20501)
    parser.add_argument("--metrics", type=int, default=20502)
    parser.add_argument("--rows", type=int, default=30000)
    options = parser.parse_args()
    options.context = ssl.create_default_context(cafile=str(options.directory / "ca.pem"))
    options.keys = {name: (options.directory / (name + ".token")).read_text().strip()
                    for name in ("interactive", "batch-a", "batch-b")}
    exercise(options)
