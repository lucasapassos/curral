#!/usr/bin/env python3
"""Compara o roteamento por capacidade em loopback e emite JSONL."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass
import hashlib
from pathlib import Path
import signal
from statistics import median
from tempfile import TemporaryDirectory
from time import monotonic

from compare_gateway import certificates, tls, wait_private
from horizontal_load import Target, emit, run_step, scalar
from isolated_audit import verify
from isolated_load import queries
from m8_local import MEMORY_MIB, POLICY, RATE
from m8_queries import statements
from mixed_gateway import metrics, read_audit
from partition_compare import BULK_TIMEOUT, INTERACTIVE_TIMEOUT, POOLS, snapshot_fixture
from routing import wait_metrics
from run import HOST, check_ports, executable, show_log, start, stop, wait_ready


MODES = ("off", "capacity-shadow", "capacity")
RESOURCES = {
    "interactive-1": {"threads": 1, "memory_mib": 128, "temp_mib": 64},
    "batch-1": {"threads": 1, "memory_mib": 256, "temp_mib": 128},
    "batch-2": {"threads": 2, "memory_mib": 512, "temp_mib": 256},
}
WARMUPS = 4
REPETITIONS = 3
INTERACTIVE_SECONDS = 1


@dataclass(frozen=True)
class Probe:
    user: str
    pool: str
    query: tuple[str, int]
    timeout: float


def resource_flags(common):
    # Cluster nodes use the same resource map with no uniform engine flags.
    flags = []
    for flag, value in zip(common[::2], common[1::2], strict=True):
        if flag not in {"--threads", "--memory-limit", "--max-temp-size"}:
            flags.extend((flag, value))
    for worker, budget in RESOURCES.items():
        resources = "{threads}:{memory_mib}:{temp_mib}".format(**budget)
        flags.extend(("--worker-resources", f"{worker}={resources}"))
    return flags


@contextmanager
def cluster(args, root, common, mode):
    directory = root / mode
    nodes = {name: directory / name for name in (*POOLS, "gateway")}
    children = {}
    metrics_port = args.base_port + 4
    try:
        with ExitStack() as cleanup:
            cleanup.callback(stop, children.values(), 15)
            origins = []
            for offset, worker in enumerate(POOLS, 1):
                port = args.base_port + offset
                node = nodes[worker]
                children[node] = start([
                    args.curral_bin, "worker", *common, *tls(root, "worker"),
                    "--worker-id", worker, "--gateway-name", "gateway.test",
                    "--max-concurrency", "1", "--listen", f"{HOST}:{port}",
                ], node)
                origins.extend(("--worker", f"{worker}=https://localhost:{port}"))
            for offset, child in enumerate(children.values(), 1):
                wait_private(child, args.base_port + offset, timeout=args.startup_timeout)
            gateway = nodes["gateway"]
            proxy = start([
                args.curral_bin, "gateway", *common, *tls(root, "gateway"), *origins,
                "--routing-mode", mode, "--metrics-listen", f"{HOST}:{metrics_port}",
                "--queue-per-class", "16", "--queue-per-identity", "8", "--queue-timeout", "5s",
                "--listen", f"{HOST}:{args.base_port}",
            ], gateway)
            cleanup.callback(stop, [proxy], 15)
            wait_ready([(args.base_port, "/readyz"), (metrics_port, "/metrics")],
                       {**children, gateway: proxy}, lambda: False, timeout=args.startup_timeout)
            wait_metrics(metrics_port, lambda values: (
                values.get('curral_gateway_pool_capacity{class="batch"}') == 2
                and values.get('curral_gateway_pool_capacity{class="interactive"}') == 1
            ))
            yield nodes, metrics_port
        if any(child.returncode != 0 for child in (*children.values(), proxy)):
            raise RuntimeError("cluster did not shut down cleanly")
    except Exception:
        for node in nodes.values():
            if (node / "process.log").is_file():
                show_log(node)
        raise


def require_valid(mode, workload, sample):
    if sample.outcome != "valid" or sample.status != 200 or not sample.request_id:
        raise RuntimeError(
            f"{mode} {workload}: {sample.outcome}, HTTP {sample.status}, ID {sample.request_id}"
        )


def settled(port, **finished):
    # Wait for the private trailer and routing observation before counting
    # the sample or presenting the next serial request to the same pool.
    return wait_metrics(port, lambda values: all(
        values.get(f'curral_gateway_requests_total{{class="{pool}",status="200"}}', 0) == count
        and values.get(f'curral_gateway_active{{class="{pool}"}}') == 0
        for pool, count in finished.items()
    ))


def counter_delta(before, after):
    return {
        key: value - before.get(key, 0)
        for key, value in after.items()
        if key.startswith(("curral_gateway_requests_total{", "curral_gateway_routing_"))
    }


def report(samples, probes, dispatches):
    workloads = {}
    for name, results in samples.items():
        probe = probes[name]
        events = [dispatches[result.request_id] for result in results]
        counts = Counter(event["worker_id"] for event in events)
        workloads[name] = {
            "user": probe.user,
            "pool": probe.pool,
            "expected_value": probe.query[1],
            "valid": len(results),
            "by_worker": {worker: counts[worker] for worker, pool in POOLS.items() if pool == probe.pool},
            "max_queue_ms": max(event["timing_ms"]["queue"] for event in events),
            "client_median_ms": round(1000 * median(result.elapsed for result in results), 3),
            "client_max_ms": round(1000 * max(result.elapsed for result in results), 3),
        }
    return workloads


def trial(args, root, common, tokens, probes, mode):
    target = Target(f"http://{HOST}:{args.base_port}", local=True)
    finished = Counter()
    repetitions = []
    with cluster(args, root, common, mode) as (nodes, port):
        def request(name):
            probe = probes[name]
            result = scalar(target, tokens[probe.user], probe.query, monotonic(), probe.timeout)
            require_valid(mode, name, result)
            finished[probe.pool] += 1
            settled(port, **{probe.pool: finished[probe.pool]})
            return result

        initial_metrics = metrics(port)
        started = monotonic()
        warmup = {name: [request(name) for _ in range(WARMUPS)] for name in probes}
        warmup_ms = round(1000 * (monotonic() - started), 3)
        trained_metrics = settled(port, **finished)

        started = monotonic()
        with ThreadPoolExecutor(max_workers=1) as clients:
            for rep in range(1, REPETITIONS + 1):
                rep_start = monotonic()
                # A fixed interactive stream makes the offered load independent
                # of the batch worker selected or how fast the window completes.
                interactive = clients.submit(
                    run_step, target, tokens, {"interactive": probes["interactive_short"].query},
                    {"interactive": RATE, "batch": 0}, INTERACTIVE_SECONDS, 8, INTERACTIVE_TIMEOUT,
                )
                order = ("window", "batch_short") if rep % 2 else ("batch_short", "window")
                samples = {name: [request(name)] for name in order}
                results, _ = interactive.result()
                short = results["interactive"]
                if len(short) != RATE * INTERACTIVE_SECONDS:
                    raise RuntimeError(f"{mode} repetition {rep}: interactive arrivals missing")
                for result in short:
                    require_valid(mode, "interactive_short", result)
                finished["interactive"] += len(short)
                samples["interactive_short"] = short
                final_metrics = settled(port, **finished)
                repetitions.append((rep, round(1000 * (monotonic() - rep_start), 3), samples))
        measured_ms = round(1000 * (monotonic() - started), 3)

    measured = {name: [sample for _, _, samples in repetitions for sample in samples[name]]
                for name in probes}
    requests = [(probes[name].user, probes[name].query[0], sample)
                for phase in (warmup, measured) for name, samples in phase.items() for sample in samples]
    warmup_ids = {sample.request_id for group in warmup.values() for sample in group}
    audit = verify(nodes, requests, warmup_ids=warmup_ids)
    dispatches = {event["request_id"]: event for event in read_audit(nodes["gateway"], "dispatch")}
    return {
        "event": "trial",
        "mode": mode,
        "cluster_revision": audit["revision"],
        "correct": True,
        "warmup": {
            "elapsed_ms": warmup_ms,
            "workloads": report(warmup, probes, dispatches),
            "metrics_delta": counter_delta(initial_metrics, trained_metrics),
        },
        "measured": {
            "elapsed_ms": measured_ms,
            "workloads": report(measured, probes, dispatches),
            "metrics_delta": counter_delta(trained_metrics, final_metrics),
            "repetitions": [
                {"rep": rep, "elapsed_ms": elapsed, "workloads": report(samples, probes, dispatches)}
                for rep, elapsed, samples in repetitions
            ],
        },
    }


def run(args, root):
    certificates(root)
    common, tokens, snapshot = snapshot_fixture(args, root, statements(args.rows), POLICY, MEMORY_MIB)
    common = resource_flags(common)
    sql = queries(args.rows)
    probes = {
        "window": Probe("batch-a", "batch", sql["batch"], BULK_TIMEOUT),
        "batch_short": Probe("batch-a", "batch", sql["interactive"], BULK_TIMEOUT),
        "interactive_short": Probe("interactive", "interactive", sql["interactive"], INTERACTIVE_TIMEOUT),
    }
    with snapshot.open("rb") as source:
        snapshot_hash = hashlib.file_digest(source, "sha256").hexdigest()
    emit({
        "event": "fixture",
        "rows": args.rows,
        "snapshot_sha256": snapshot_hash,
        "snapshot_bytes": snapshot.stat().st_size,
        "workers": {name: {**RESOURCES[name], "pool": pool, "slots": 1} for name, pool in POOLS.items()},
        "warmups_per_workload": WARMUPS,
        "repetitions": REPETITIONS,
        "interactive_requests_per_second": RATE,
        "interactive_seconds_per_repetition": INTERACTIVE_SECONDS,
        "routing_demand": {"recent_samples": 3, "light_max_ms": 25, "heavy_min_ms": 100},
    })
    for mode in MODES:
        emit(trial(args, root, common, tokens, probes, mode))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", required=True, help="caminho do executável Curral")
    parser.add_argument("--rows", type=int, default=2_000_000, help="linhas da tabela orders (padrão: 2000000)")
    parser.add_argument(
        "--base-port", type=int, default=19900, help="primeira de cinco portas locais (padrão: 19900)",
    )
    args = parser.parse_args()
    if not 4096 <= args.rows <= 20_000_000:
        parser.error("--rows deve estar entre 4096 e 20000000")
    if not 1024 <= args.base_port <= 65531:
        parser.error("--base-port deve estar entre 1024 e 65531")
    args.curral_bin = executable(args.curral_bin)
    args.threads = 1
    args.startup_timeout = 120
    check_ports(range(args.base_port, args.base_port + 5))
    with TemporaryDirectory(prefix="curral-capacity-") as directory:
        run(args, Path(directory).resolve())


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
