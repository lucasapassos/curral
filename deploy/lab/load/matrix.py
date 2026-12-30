#!/usr/bin/env python3
"""Compare fixed-rate arrivals on standalone and static shared gateways on Linux."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
from pathlib import Path
import secrets
import signal
from tempfile import TemporaryDirectory
from threading import Event
from time import monotonic, sleep

import workload
from arrivals import Credentials, OBJECTIVES
# Use the same scale helpers as load/compare.py. The module named compare
# on workload's import path is scale/compare.py.
from compare_gateway import certificates, snapshot, tls, wait_private
from horizontal_load import Target, percentile_ms, run_step, summarize, workloads
from mixed_gateway import digest, metrics, process_sample
from run import HOST, check_ports, executable, start, stop, wait_ready


WORKERS = (0, 1, 2, 4)
SAMPLE_SECONDS = .25


def options(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--seconds", type=int, default=60)
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--base-port", type=int, default=28040)
    parser.add_argument("--arrivals", type=int, nargs=2, default=(20, 3),
                        metavar=("INTERACTIVE_RPS", "BATCH_RPS"))
    args = parser.parse_args(argv)
    if not 1024 <= args.base_port <= 65530:
        parser.error("expected six consecutive unprivileged ports")
    if not 1 <= args.seconds <= 3600 or not 1 <= args.rounds <= 10:
        parser.error("expected 1 to 3600 seconds and 1 to 10 rounds")
    if min(args.arrivals) < 1 or sum(args.arrivals) * args.seconds > 100000:
        parser.error("expected positive rates and at most 100000 scheduled queries per run")
    return args


def fixture(args, root):
    certificates(root)
    common = snapshot(args, root)
    keys = {name: "curral_" + secrets.token_hex(20) for kind, name in workload.NUMBERED
            if kind in ("interactive", "heavy")}
    users = root / "users.yaml"
    users.write_text(json.dumps({"api_keys": [
        {"name": name, "key_sha256": digest(key), "roles": ["scale_reader"]}
        for name, key in keys.items()
    ]}))
    common[common.index("--users") + 1] = users
    common.extend(["--audit-log", "audit.jsonl", "--query-timeout", "60s",
                   "--memory-limit", "256MiB", "--max-temp-size", "1GiB"])
    return common, keys


def sample(children):
    values = process_sample(children)
    if not values:
        raise RuntimeError("server measurements require Linux procfs")
    values["total"] = tuple(map(sum, zip(*values.values())))
    return monotonic(), values


def resources(samples):
    # Compute concurrent totals before taking maxima. CPU is in cores, so
    # 1.0 means one fully occupied core over a sampling interval.
    report = {}
    for name, (initial, _) in samples[0][1].items():
        report[name] = {
            "cpu_seconds": samples[-1][1][name][0] - initial,
            "peak_cpu_cores": max((end[name][0] - begin[name][0]) / (t1 - t0)
                                  for (t0, begin), (t1, end) in zip(samples, samples[1:])),
            "peak_rss_bytes": max(values[name][1] for _, values in samples),
        }
    return report


def measure(args, children, keys, rates):
    target = Target(f"http://{HOST}:{args.base_port}", local=True)
    queries = workloads(workload.JOIN_ROWS)
    samples = [sample(children)]
    done = Event()

    def monitor():
        while not done.wait(SAMPLE_SECONDS):
            samples.append(sample(children))

    with ThreadPoolExecutor(max_workers=1) as pool:
        monitor_task = pool.submit(monitor)
        try:
            results, elapsed = run_step(target, Credentials(keys), queries, rates, args.seconds, 32, 8)
        finally:
            done.set()
        monitor_task.result()
    last = sample(children)
    # Merge a short final interval to avoid amplifying procfs tick rounding.
    if len(samples) > 1 and last[0] - samples[-1][0] < SAMPLE_SECONDS / 2:
        samples.pop()
    samples.append(last)
    classes = {}
    for cls, rows in results.items():
        stats = summarize(rows, elapsed, *OBJECTIVES[cls])
        stats["valid_total_p50_ms"] = percentile_ms([r.elapsed for r in rows if r.outcome == "valid"], .5)
        stats["failures"] = stats["scheduled"] - stats["valid"]
        classes[cls] = stats
    valid = sum(stats["valid"] for stats in classes.values())
    failures = sum(stats["failures"] for stats in classes.values())
    return {"elapsed_s": elapsed, "classes": classes, "valid_per_second": valid / elapsed,
            "failures": failures, "ok": failures == 0 and all(s["meets_objective"] for s in classes.values()), "resources": resources(samples),
            "samples": len(samples)}


def query_counts(nodes):
    counts = {}
    for node in nodes:
        with (node / "audit.jsonl").open() as lines:
            counts[node.name] = sum(json.loads(line)["event"] == "query" for line in lines)
    return counts


def scenario(args, root, number, workers, common, keys, rates):
    base = args.base_port
    mode = f"shared-{workers}" if workers else "standalone"
    directory = root / str(number) / mode
    nodes, gateway = {}, {}
    listen = ["--listen", f"{HOST}:{base}", "--metrics-listen", f"{HOST}:{base + 5}"]
    with ExitStack() as cleanup:
        cleanup.callback(stop, nodes.values(), 40)
        cleanup.callback(stop, gateway.values(), 40)
        if not workers:
            flags = common.copy()
            for flag, value in (("--threads", "2"), ("--memory-limit", "512MiB"), ("--max-temp-size", "2GiB")):
                flags[flags.index(flag) + 1] = value
            nodes[directory] = start([args.curral_bin, "serve", *flags, *listen,
                                      "--serve-skill", "off", "--max-concurrency", "2"], directory)
        else:
            routing = []
            for name in keys:
                if name.startswith("interactive-"):
                    routing.extend(["--interactive-principal", f"api_key:{name}"])
            for index in range(1, workers + 1):
                name = f"w{index}"
                node = directory / name
                port = base + index
                nodes[node] = start([
                    args.curral_bin, "worker", *common, *tls(root, "worker"),
                    "--listen", f"{HOST}:{port}", "--worker-id", name,
                    "--gateway-name", "gateway.test", "--max-concurrency", "1",
                ], node)
                wait_private(nodes[node], port)
                routing.extend(["--worker", f"{name}=https://localhost:{port}"])
            node = directory / "gateway"
            gateway[node] = start([
                args.curral_bin, "gateway", *common, *tls(root, "gateway"), *listen,
                *routing, "--queue-per-class", "16", "--queue-per-identity", "4",
                "--queue-timeout", "5s",
            ], node)
        children = {**nodes, **gateway}
        wait_ready([(base, "/readyz" if workers else "/healthz"), (base + 5, "/metrics")],
                   children, lambda: False)
        deadline = monotonic() + 30
        while workers and metrics(base + 5).get("curral_gateway_capacity") != workers:
            if monotonic() >= deadline:
                raise RuntimeError(f"{mode} failed to register all workers")
            sleep(.1)
        report = measure(args, {path.name: child for path, child in children.items()}, keys, rates)
    if any(child.returncode for child in children.values()):
        raise RuntimeError(f"unclean shutdown in {mode}")
    counts = query_counts(nodes)
    report.update(round=number, topology=mode, workers=workers, queries_by_executor=counts,
                  idle_workers=[name for name, count in counts.items() if workers and not count])
    return report


def main(argv=None):
    args = options(argv)
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 6))
    rates = dict(zip(("interactive", "batch"), args.arrivals))
    runs = []
    with TemporaryDirectory(prefix="curral-matrix-") as tmp:
        root = Path(tmp).resolve()
        common, keys = fixture(args, root)
        for index in range(args.rounds):
            shift = index % len(WORKERS)
            for workers in WORKERS[shift:] + WORKERS[:shift]:
                runs.append(scenario(args, root, index + 1, workers, common, keys, rates))
    return workload.save(args, {
        "profile": "matrix", "seconds": args.seconds, "rounds": args.rounds, "rates": rates,
        "batch_join_rows": workload.JOIN_ROWS, "sample_interval_s": SAMPLE_SECONDS,
        "runs": runs, "ok": all(run["ok"] for run in runs),
    })


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    raise SystemExit(main())
