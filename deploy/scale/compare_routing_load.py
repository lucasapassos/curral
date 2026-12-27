#!/usr/bin/env python3
"""Compare independent arrival streams on the same immutable local release."""

import argparse
from collections import Counter
from contextlib import ExitStack
import hashlib
from pathlib import Path
import signal
from tempfile import TemporaryDirectory

from compare_gateway import certificates
from horizontal_load import CLASSES, emit, run_step, summarize, workloads
from horizontal_local import Cluster, fixture, good_probe
from mixed_gateway import digest, process_sample, read_audit
from routing import MODES, POOLS
from run import check_ports, executable


def trial(args, root, common, tokens, mode, repetition):
    args.routing_mode = mode
    directory = root / f"{repetition}-{mode}"
    queries = workloads(500)
    windows = []
    with ExitStack() as cleanup:
        cluster = Cluster(args, root, directory, common, POOLS)
        cluster.open(cleanup)
        for name in POOLS:
            cluster.launch(name)
        cluster.set_inventory(POOLS)
        cluster.registered(POOLS)
        for _ in range(4):
            for cls in CLASSES:
                good_probe(cluster.target, tokens[cls], queries[cls])
                cluster.idle()
        for profile in (CLASSES if args.isolated else ("mixed",)):
            rates = {"interactive": 40, "batch": 8}
            if args.isolated:
                rates = {cls: rate if cls == profile else 0 for cls, rate in rates.items()}
            cluster.load_ready()
            client = {"gateway": cluster.proxy}
            before = process_sample(client)["gateway"][0]
            results, elapsed = run_step(cluster.target, tokens, queries, rates, 4, 32, 8)
            cpu, rss = process_sample(client)["gateway"]
            cluster.idle()
            windows.append((profile, rates, results, elapsed, cpu - before, rss))

    dispatches = {}
    revisions = set()
    for event in read_audit(cluster.gateway, "dispatch"):
        rid = event["request_id"]
        if not rid or rid in dispatches:
            raise RuntimeError("invalid dispatch audit")
        dispatches[rid] = event
        revisions.add(event["cluster_revision"])
    if len(revisions) != 1:
        raise RuntimeError("inconsistent revision")
    for profile, rates, results, elapsed, cpu, rss in windows:
        classes = {}
        for cls, rate in rates.items():
            if not rate:
                continue
            samples = results[cls]
            if len(samples) != rate * 4:
                raise RuntimeError("missing scheduled arrivals")
            workers = Counter()
            for sample in samples:
                if sample.outcome != "valid":
                    continue
                event = dispatches.pop(sample.request_id)
                worker = event["worker_id"]
                if (event["status"] != 200 or POOLS.get(worker) != cls or event["workload_class"] != cls
                        or event["sql_sha256"] != digest(queries[cls][0])):
                    raise RuntimeError("unexpected dispatch for successful request")
                workers[worker] += 1
            deadline, fraction = (0.25, 0.99) if cls == "interactive" else (3, 0.95)
            classes[cls] = {**summarize(samples, elapsed, deadline, fraction), "workers": workers}
        emit({"event": "load", "profile": profile, "mode": mode, "repetition": repetition,
              "arrival_rps": rates, "seconds": elapsed, "gateway_cpu_s": cpu,
              "gateway_end_rss_bytes": rss, "classes": classes})
    return revisions.pop()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19750)
    parser.add_argument("--isolated", action="store_true", help="measure each class separately with routing off")
    args = parser.parse_args()
    if not 1024 <= args.base_port <= 65530:
        parser.error("expected --base-port in 1024..65530")
    args.curral_bin = executable(args.curral_bin)
    args.startup_timeout = 30
    args.unscoped = False
    check_ports(range(args.base_port, args.base_port + 6))
    with TemporaryDirectory(prefix="curral-routing-load-") as directory:
        root = Path(directory).resolve()
        certificates(root)
        common, tokens = fixture(args, root)
        with (root / "scale.duckdb").open("rb") as source:
            emit({"event": "fixture", "snapshot_sha256": hashlib.file_digest(source, "sha256").hexdigest()})
        revisions = set()
        for i in range(3):
            modes = ("off",) if args.isolated else MODES[i:] + MODES[:i]
            for mode in modes:
                revisions.add(trial(args, root, common, tokens, mode, i + 1))
                if len(revisions) != 1:
                    raise RuntimeError("cluster revision changed between trials")
        emit({"event": "verified", "revision": revisions.pop()})


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
