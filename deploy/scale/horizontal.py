#!/usr/bin/env python3
"""Measure Curral HTTP capacity as dedicated worker pools grow."""

import argparse
from contextlib import ExitStack
import hashlib
import math
import os
from pathlib import Path
import shutil
import signal
from tempfile import TemporaryDirectory

from compare_gateway import certificates
from horizontal_load import CLASSES, Target, cost_per_thousand, emit, read_token, run_step, summarize, workloads
from horizontal_local import Cluster, faults, fixture, good_probe
from mixed_gateway import process_sample
from run import FIXTURE, check_ports, executable


def rates(text):
    try:
        a, b = (float(value) for value in text.split(","))
    except ValueError:
        raise argparse.ArgumentTypeError("use INTERACTIVE_RPS,BATCH_RPS") from None
    if not all(math.isfinite(value) and 0 < value <= 10000 for value in (a, b)):
        raise argparse.ArgumentTypeError("each arrival rate must be in (0, 10000]")
    return dict(zip(CLASSES, (a, b)))


def replicas(text):
    try:
        values = [int(value) for value in text.split(",")]
    except ValueError:
        raise argparse.ArgumentTypeError("use comma-separated replica counts") from None
    if values != sorted(set(values)) or values[0] != 1 or values[-1] > 32:
        raise argparse.ArgumentTypeError("replica counts must start at 1 and increase up to 32")
    return values


def load_options(parser, repetitions):
    parser.add_argument("--step", type=rates, action="append", metavar="INTERACTIVE_RPS,BATCH_RPS")
    parser.add_argument("--seconds", type=float, default=8, help="arrival window per step")
    parser.add_argument("--repetitions", type=int, default=repetitions)
    parser.add_argument("--inflight", type=int, default=32, help="maximum simultaneous requests per class")
    parser.add_argument("--request-timeout", type=float, default=8, help="client budget in seconds from arrival")
    parser.add_argument("--batch-rows", type=int, default=1000,
                        help="rows from the right side of the synthetic batch join")
    parser.add_argument("--interactive-deadline-ms", type=float, default=250)
    parser.add_argument("--batch-deadline-ms", type=float, default=3000)
    parser.add_argument("--interactive-success", type=float, default=.99, help="minimum success fraction")
    parser.add_argument("--batch-success", type=float, default=.95, help="minimum success fraction")
    parser.add_argument("--gateway-hourly", type=float, help="total hourly price of the gateway")
    parser.add_argument("--worker-hourly", type=float, help="hourly price per worker")


def validate_load(parser, args):
    if args.step is None:
        args.step = [rates("5,1"), rates("20,2"), rates("40,4")]
    if any(any(current[cls] < previous[cls] for cls in CLASSES) or current == previous
           for previous, current in zip(args.step, args.step[1:])):
        parser.error("steps must increase at least one class without decreasing the other")
    if (not 1 <= args.inflight <= 256 or not 1 <= args.repetitions <= 20
            or not 1 <= args.batch_rows <= 5000 or len(args.step) > 32):
        parser.error("expected 1..256 inflight, 1..20 repetitions, 1..5000 batch rows and up to 32 steps")
    if not 0 < args.seconds <= 300 or not 0 < args.request_timeout <= 60:
        parser.error("expected a step window in (0, 300] seconds and a request timeout in (0, 60] seconds")
    if any(sum(math.ceil(rate * args.seconds) for rate in step.values()) > 100_000 for step in args.step):
        parser.error("a step can schedule at most 100000 arrivals across both classes")
    args.deadline = {cls: getattr(args, f"{cls}_deadline_ms") / 1000 for cls in CLASSES}
    args.objective = {cls: getattr(args, f"{cls}_success") for cls in CLASSES}
    if (any(not 0 < limit <= args.request_timeout for limit in args.deadline.values())
            or any(not 0 < fraction <= 1 for fraction in args.objective.values())):
        parser.error("deadlines must fit within the request timeout and success fractions must be in (0, 1]")
    for price in (args.gateway_hourly, args.worker_hourly):
        if price is not None and (not math.isfinite(price) or not 0 <= price <= 1e12):
            parser.error("hourly prices must be finite and in [0, 1e12]")


def load(args, target, tokens, counts, repetition, *, cluster=None):
    queries = workloads(args.batch_rows)
    first_queries = {}
    if cluster:
        cluster.load_ready()
    for cls in CLASSES:
        first = good_probe(target, tokens[cls], queries[cls])
        first_queries[cls] = {"first_byte_ms": first.first_byte * 1000, "complete_ms": first.elapsed * 1000}
    if cluster:
        cluster.idle()
    emit({"event": "first_queries", "mode": "local" if cluster else "external",
          "workers_by_class": counts, "repetition": repetition, "first_query_by_class": first_queries})

    passed = set()
    for number, step in enumerate(args.step, 1):
        children = {}
        if cluster:
            cluster.load_ready()
            children = {name: worker.child for name, worker in cluster.workers.items()}
            children["gateway"] = cluster.proxy
        before = process_sample(children)
        results, elapsed = run_step(target, tokens, queries, step, args.seconds, args.inflight, args.request_timeout)
        after = process_sample(children)
        samples = {name: {"cpu_seconds": cpu - before[name][0], "rss_bytes_at_step_end": rss}
                   for name, (cpu, rss) in after.items()}
        classes = {cls: summarize(results[cls], elapsed, args.deadline[cls], args.objective[cls]) for cls in CLASSES}
        valid = sum(item["valid"] for item in classes.values())
        if all(item["meets_objective"] for item in classes.values()):
            passed.add(number)
        emit({
            "event": "load_step", "mode": "local" if cluster else "external", "repetition": repetition,
            "workers_by_class": counts, "step": number, "arrival_rps": step,
            "arrival_window_seconds": args.seconds, "observed_seconds": elapsed,
            "client_max_inflight_per_class": args.inflight, "client_timeout_seconds": args.request_timeout,
            "batch_join_rows": args.batch_rows, "classes": classes,
            "valid_per_second": valid / elapsed,
            "currency_per_1000_valid": cost_per_thousand(elapsed, valid, sum(counts.values()),
                                                        args.gateway_hourly, args.worker_hourly),
            "gateway_hourly": args.gateway_hourly, "worker_hourly": args.worker_hourly,
            "process_samples": samples,
        })
        if cluster:
            cluster.idle()
    return passed


def acceptance(args, counts, repetitions, mode):
    highest = max(set.intersection(*repetitions), default=0)
    emit({
        "event": "capacity_summary", "mode": mode, "workers_by_class": counts,
        "repetitions": len(repetitions), "highest_joint_step_passing_every_run": highest or None,
        "highest_joint_arrival_rps": args.step[highest - 1] if highest else None,
    })


def local(args):
    maximum = max(2 * args.replicas[-1] if args.phase != "faults" else 0,
                  4 if args.phase != "load" else 0)
    check_ports(range(args.base_port, args.base_port + 2 + maximum))
    with TemporaryDirectory(prefix="curral-horizontal-") as tmp:
        root = Path(tmp)
        certificates(root)
        common, tokens = fixture(args, root)
        with (root / "scale.duckdb").open("rb") as file:
            snapshot_sha256 = hashlib.file_digest(file, "sha256").hexdigest()
        emit({"event": "fixture", "snapshot_sha256": snapshot_sha256, "routing_mode": args.routing_mode,
              "snapshot_bytes_per_full_read": (root / "scale.duckdb").stat().st_size,
              "slots_per_worker": 1, "duckdb_threads_per_worker": 1,
              "worker_scope_cpu_cores": None if args.unscoped else 1,
              "worker_scope_memory_max_bytes": None if args.unscoped else 768 << 20})
        if args.phase != "faults":
            declared = {f"{cls}-{index}": cls for index in range(1, args.replicas[-1] + 1) for cls in CLASSES}
            repeats = {count: [] for count in args.replicas}
            for repetition in range(1, args.repetitions + 1):
                with ExitStack() as cleanup:
                    cluster = Cluster(args, root, root / f"load-{repetition}", common, declared)
                    startup = cluster.open(cleanup)
                    previous = 0
                    for replicas_per_pool in args.replicas:
                        added = [f"{cls}-{i}" for i in range(previous + 1, replicas_per_pool + 1) for cls in CLASSES]
                        for name in added:
                            cluster.launch(name)
                        cluster.set_inventory(cluster.workers)
                        counts = dict.fromkeys(CLASSES, replicas_per_pool)
                        emit({"event": "startup", "repetition": repetition, "workers_by_class": counts,
                              "inventory_generation": cluster.generation, "gateway_start_to_healthy_ms": startup,
                              "worker_start_to_registered_ms": cluster.registered(added)})
                        repeats[replicas_per_pool].append(load(args, cluster.target, tokens, counts, repetition,
                                                              cluster=cluster))
                        previous = replicas_per_pool
            for count, repetitions in repeats.items():
                acceptance(args, dict.fromkeys(CLASSES, count), repetitions, "local")
        if args.phase != "load":
            faults(args, root, common, tokens)


def prepare(args):
    root = args.directory.resolve()
    root.mkdir(mode=0o700)
    _, tokens = fixture(args, root)
    shutil.copyfile(FIXTURE / "policy.rego", root / "policy.rego")
    for cls, token in tokens.items():
        with os.fdopen(os.open(root / f"{cls}.token", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600),
                       "w", encoding="ascii") as file:
            file.write(token + "\n")
    emit({"event": "prepared", "directory": str(root)})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="mode", required=True)
    local_cli = commands.add_parser("local", help="launch a disposable loopback cluster")
    local_cli.add_argument("--curral-bin", default="curral")
    local_cli.add_argument("--base-port", type=int, default=19600)
    local_cli.add_argument("--startup-timeout", type=int, default=30)
    local_cli.add_argument("--replicas", type=replicas, default="1,2,3", help="replicas per pool at each stage")
    local_cli.add_argument("--phase", choices=("all", "load", "faults"), default="all")
    local_cli.add_argument("--routing-mode", choices=("off", "shadow", "affinity"), default="off")
    local_cli.add_argument("--unscoped", action="store_true", help="functional smoke without systemd resource limits")
    load_options(local_cli, repetitions=3)
    external = commands.add_parser("external", help="drive an existing HTTPS gateway")
    external.add_argument("--origin", required=True)
    external.add_argument("--ca-file", type=Path)
    for cls in CLASSES:
        external.add_argument(f"--{cls}-token-file", type=Path, required=True)
        external.add_argument(f"--{cls}-workers", type=int, required=True)
    load_options(external, repetitions=1)
    assets = commands.add_parser("prepare", help="create the synthetic multi-host snapshot, policy and caller files")
    assets.add_argument("--curral-bin", default="curral")
    assets.add_argument("--directory", type=Path, required=True, help="new private fixture directory")
    args = parser.parse_args()
    if args.mode != "prepare":
        validate_load(parser, args)
    if args.mode in ("prepare", "local"):
        args.curral_bin = executable(args.curral_bin)
    if args.mode == "prepare":
        prepare(args)
    elif args.mode == "local":
        if not 1024 <= args.base_port <= 65470 or not 1 <= args.startup_timeout <= 120:
            parser.error("expected a base port in 1024..65470 and a startup timeout in 1..120 seconds")
        if not args.unscoped and not os.environ.get("XDG_RUNTIME_DIR"):
            parser.error("scoped mode requires a systemd user session, or use --unscoped for a smoke check")
        local(args)
    else:
        counts = {cls: getattr(args, f"{cls}_workers") for cls in CLASSES}
        if any(count < 1 for count in counts.values()) or sum(counts.values()) > 1024:
            parser.error("declare 1 or more workers per class and at most 1024 in total")
        try:
            target = Target(args.origin, args.ca_file)
            tokens = {cls: read_token(getattr(args, f"{cls}_token_file")) for cls in CLASSES}
        except (ValueError, OSError) as error:
            parser.error(str(error))
        acceptance(args, counts, [load(args, target, tokens, counts, repetition)
                                  for repetition in range(1, args.repetitions + 1)], "external")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
