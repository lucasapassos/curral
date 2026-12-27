#!/usr/bin/env python3
"""Measure four single-worker SQL plans through a disposable local gateway."""

import argparse
from collections import Counter
import csv
import hashlib
import math
from pathlib import Path
import signal
import sys
from tempfile import TemporaryDirectory
from time import monotonic

from compare_gateway import certificates
from horizontal_load import Target, run_step, scalar, summarize
from m8_queries import cases, statements
from mixed_gateway import SHORT_SQL, read_audit
from partition_compare import (
    Audit, BULK_TIMEOUT, INTERACTIVE_OBJECTIVE, INTERACTIVE_TIMEOUT, cluster, measure, snapshot_fixture,
)
from run import HOST, check_ports, executable


POLICY = """package curral
import rego.v1
default allow := false
allow if {
    "scale_reader" in input.roles
    input.statement_type == "SELECT"
    input.resolved
    count(input.targets) == 0
    count(input.functions) == 0
    count(input.tables) > 0
    every table in input.tables {
        table in {"scale.main.orders", "scale.main.customers", "scale.main.samples"}
    }
}
"""
RATE = 20
DEADLINE_SECONDS = .100
MEMORY_MIB = 1024


def verify_audit(audit, complete):
    if (audit.jobs or len(audit.revisions) != 1
            or any(ev.get("job_id") or (ev.get("status") == 200 and rid not in audit.verified)
                   for events in (audit.queries, audit.dispatches) for rid, ev in events.items())):
        raise RuntimeError("unexpected successful query, job or cluster revision")
    if complete and not (audit.dispatches.keys() == audit.queries.keys() == audit.verified):
        raise RuntimeError("unmatched dispatch or execution on a successful run")
    for rid in audit.verified:
        queue = audit.dispatches[rid].get("timing_ms", {}).get("queue")
        if type(queue) not in (int, float) or not math.isfinite(queue) or queue < 0:
            raise RuntimeError(f"missing or invalid queue time for {rid}")


def run(args, root):
    queries = {name: (f"SELECT answer AS n FROM ({sql}) AS result", expected)
               for name, (sql, expected) in cases(args.rows).items()}
    certificates(root)
    common, tokens, database = snapshot_fixture(args, root, statements(args.rows), POLICY, MEMORY_MIB)
    target = Target(f"http://{HOST}:{args.base_port}", local=True)
    rate = RATE if args.phase == "mixed" else 0
    runs = []

    def batch(name):
        result = scalar(target, tokens["batch-a"], queries[name], monotonic(), BULK_TIMEOUT)
        if result.outcome != "valid":
            raise RuntimeError(f"{name}: {result.outcome}, HTTP {result.status}, ID {result.request_id}")
        return result

    with cluster(args, root, common, None) as workers:
        warmups = {name: (batch(name), batch(name)) for name in queries}
        warm = scalar(target, tokens["interactive"], (SHORT_SQL, 7), monotonic(), INTERACTIVE_TIMEOUT)
        if warm.outcome != "valid":
            raise RuntimeError(f"interactive warmup failed: {warm.outcome}")
        for rep in range(1, 4):
            if args.phase == "baseline":
                samples, elapsed = run_step(
                    target, tokens, {"interactive": (SHORT_SQL, 7)},
                    {"interactive": RATE, "batch": 0}, 2, 8, INTERACTIVE_TIMEOUT,
                )
                runs.append((rep, "interactive", None, samples["interactive"], elapsed))
            for name in (queries if rep % 2 else reversed(queries)):
                result, samples = measure(lambda: batch(name), target, tokens["interactive"], rate)
                runs.append((rep, name, result, samples, result.elapsed))

    gateway = root / "gateway"
    audit = Audit(read_audit(gateway, "dispatch"), read_audit(gateway, "job"),
                  (ev for node in workers for ev in read_audit(node, "query")))
    for name, results in warmups.items():
        warmed = {audit.verify_dispatch(result.request_id, "batch", user="batch-a", sql=queries[name][0])
                  for result in results}
        if warmed != {"batch-1", "batch-2"}:
            raise RuntimeError(f"{name} did not warm both batch workers")
    audit.verify_interactive([warm])
    records = []
    with database.open("rb") as snapshot:
        snapshot_hash = hashlib.file_digest(snapshot, "sha256").hexdigest()
    for rep, name, result, samples, elapsed in runs:
        worker = rid = answer = queue = None
        if result:
            sql, answer = queries[name]
            rid = result.request_id
            worker = audit.verify_dispatch(rid, "batch", user="batch-a", sql=sql)
            queue = audit.max_queue_ms({rid})
        audit.verify_interactive(samples)
        stats = summarize(samples, elapsed, DEADLINE_SECONDS, INTERACTIVE_OBJECTIVE)
        failures = Counter(s.outcome for s in samples if s.outcome != "valid")
        records.append(dict(
            phase=args.phase, threads=args.threads, rows=args.rows, rep=rep, workload=name,
            wall_ms=round(elapsed * 1000, 3), worker=worker, answer=answer, batch_queue_ms=queue,
            arrivals=len(samples), valid=stats["valid"], on_time=stats["valid_in_deadline"],
            interactive_objective_met=stats["meets_objective"] if samples else None,
            p99_ms=round(stats["valid_total_p99_ms"], 3) if stats["valid"] else None,
            interactive_queue_ms=audit.max_queue_ms({s.request_id for s in samples}),
            failures=" ".join(f"{key}={value}" for key, value in sorted(failures.items())),
            batch_request_id=rid, snapshot_bytes=database.stat().st_size, snapshot_sha256=snapshot_hash,
        ))
    complete = all(row["valid"] == row["arrivals"] for row in records)
    verify_audit(audit, complete)
    revision = audit.revisions.pop()
    writer = csv.DictWriter(sys.stdout, fieldnames=[*records[0], "cluster_revision"], lineterminator="\n")
    writer.writeheader()
    writer.writerows(dict(row, cluster_revision=revision) for row in records)
    if not complete:
        raise SystemExit("incomplete interactive workload, see CSV")
    if any(row["interactive_objective_met"] is False for row in records):
        raise SystemExit("interactive deadline objective missed, see CSV")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", required=True)
    parser.add_argument("--phase", choices=("baseline", "mixed", "smoke"), required=True)
    parser.add_argument("--base-port", type=int, default=19872)
    parser.add_argument("--threads", type=int, choices=(1, 2, 4), default=2)
    parser.add_argument("--rows", type=int, default=4_000_000)
    args = parser.parse_args()
    if args.phase == "smoke":
        args.rows = 4096
    if not 1024 <= args.base_port <= 65532 or not 4096 <= args.rows <= 20_000_000:
        parser.error("base port must be 1024..65532 and rows must be 4096..20000000")
    args.startup_timeout = 120
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 4))
    with TemporaryDirectory(prefix="curral-m8-") as tmp:
        run(args, Path(tmp).resolve())


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
