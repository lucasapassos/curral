#!/usr/bin/env python3
"""Run synthetic SQL through a private rootless Podman network, with no published ports."""

import argparse
from collections import Counter
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import subprocess
from tempfile import TemporaryDirectory
from time import monotonic, sleep

from capacity import MODES, RESOURCES, WARMUPS, resource_flags
from compare_gateway import certificates
from horizontal_load import CLASSES, Result, emit, summarize
import isolated_adaptive
from isolated_audit import verify
from isolated_load import queries
from isolated_stats import delta, sample
from m8_local import POLICY
from m8_queries import statements
from mixed_gateway import read_audit, spill_httpfs_digest
from partition_compare import snapshot_fixture
from run import FIXTURE, executable


IMAGE = "docker.io/library/golang:1.27-trixie"
DRIVER_MODULES = ("compare", "compare_gateway", "horizontal_load", "isolated_load", "m8_queries",
                  "mixed_gateway", "run", "run_pools")
USERS = {"interactive": "interactive", "batch": "batch-a"}
RESOURCE_PHASES = ("capacity", "adaptive")


def podman(*args, stdin=None, timeout=60):
    return subprocess.run(["podman", "--remote=false", *args], input=stdin, text=True,
                          stdout=subprocess.PIPE, check=True, timeout=timeout).stdout.strip()


def digest(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def launch(stack, network, image, name, budget, mounts, command):
    cpus, memory = budget
    unique = f"{network}-{name}"
    stack.callback(podman, "rm", "--ignore", "--force", "--time", "10", unique)
    container = podman(
        "create", "--name", unique, "--http-proxy=false", "--pull=never",
        "--network", network, "--network-alias", name,
        "--cgroupns=private", "--read-only", "--cap-drop=all", "--security-opt=no-new-privileges",
        "--cpus", str(cpus), "--memory", f"{memory}m", "--memory-swap", f"{memory}m",
        "--env", "HOME=/tmp", "--workdir", "/tmp", *mounts, "--entrypoint", command[0],
        image, *command[1:],
    )
    podman("start", container)
    return container


def wait_workers(containers):
    # The static gateway makes a single registration attempt at startup.
    deadline = monotonic() + 40
    for name, cid in containers.items():
        while monotonic() < deadline:
            state = podman("inspect", "--format", "{{.State.Running}}", cid)
            if state != "true":
                raise RuntimeError(f"{name} stopped before registration")
            listening = podman("exec", cid, "python3", "-c",
                               "import socket\nwith socket.socket() as sock:\n"
                               " sock.settimeout(1)\n print(sock.connect_ex(('127.0.0.1', 8443)))")
            if listening == "0":
                break
            sleep(.1)
        else:
            raise RuntimeError(f"{name} startup timeout")


def configure(root, node, database, snapshot_hash, extension):
    assets, logs = root / node, root / (node + "-logs")
    assets.mkdir(mode=0o700)
    logs.mkdir(mode=0o700)
    for filename in ("policy.rego", "pools.rego", "mixed-users.yaml", "ca.pem"):
        shutil.copyfile(root / filename, assets / filename)
    for leaf in ([node, "public"] if node == "gateway" else [node]):
        for suffix in (".key", ".pem"):
            shutil.copy(root / (leaf + suffix), assets / (leaf + suffix))
    if extension:
        shutil.copyfile(extension, assets / extension.name)
    db = assets / "scale.duckdb"
    shutil.copyfile(database, db)
    db.chmod(0o400)
    if digest(db) != snapshot_hash:
        raise RuntimeError(f"snapshot copy mismatch on {node}")
    catalog = {"databases": [{"name": "scale", "path": "/input/scale.duckdb",
                              "options": {"READ_ONLY": True}}], "default": "scale"}
    (assets / "catalog.yaml").write_text(json.dumps(catalog), encoding="utf-8")
    return assets, logs


def command(args, node, workers):
    gateway = node == "gateway"
    cmd = ["/curral", "gateway" if gateway else "worker", "--listen", "0.0.0.0:8443",
           "--catalog", "/input/catalog.yaml", "--users", "/input/mixed-users.yaml",
           "--policy", "/input/policy.rego", "--policy", "/input/pools.rego",
           "--policy-pool-query", "data.fixture.pool",
           "--query-timeout", "45s", "--audit-log", "/logs/audit.jsonl", "--audit-sql", "hash",
           "--cluster-ca", "/input/ca.pem", "--cluster-cert", f"/input/{node}.pem",
           "--cluster-key", f"/input/{node}.key"]
    if args.phase in RESOURCE_PHASES:
        cmd.extend(resource_flags([]))
        if gateway:
            cmd.extend(("--routing-mode", args.routing_mode,
                        "--metrics-listen", f"127.0.0.1:{isolated_adaptive.METRICS_PORT}"))
        elif args.phase == "adaptive":
            cmd.append("--worker-telemetry")
    else:
        cmd.extend(("--threads", str(args.threads), "--memory-limit", f"{args.memory_mib}MiB",
                    "--max-temp-size", f"{args.temp_mib}MiB"))
    if args.spill_httpfs:
        cmd.extend(("--spill-httpfs", "/input/httpfs.duckdb_extension", "--spill-httpfs-sha256", args.spill_hash))
    for worker in workers:
        cmd.extend(("--pool-worker", f"{worker.split('-')[0]}={worker}"))
    if gateway:
        cmd.extend(("--tls-cert", "/input/public.pem", "--tls-key", "/input/public.key"))
        for worker in workers:
            cmd.extend(("--worker", f"{worker}=https://{worker}:8443"))
    else:
        slots = args.threads if node.startswith("batch-") else 1
        cmd.extend(("--worker-id", node, "--gateway-name", "gateway.test",
                    "--max-concurrency", str(slots), "--temp-dir", "/logs"))
    return cmd


def generate(driver, params, mode, rates=None):
    request = dict(params, mode=mode, rates=rates)
    return json.loads(podman("exec", "-i", driver, "python3", "-B", "/bench/isolated_load.py",
                             stdin=json.dumps(request), timeout=100))


def measure(args, containers, budgets, tokens):
    def observe():
        return {node: sample(cid, *budgets[node]) for node, cid in containers.items()}

    params = {"rows": args.rows, "seconds": args.seconds,
              "tokens": {cls: tokens[name] for cls, name in USERS.items()},
              "workers": {"interactive": 1, "batch": args.batch_count}}
    requests, trials, probes = [], [], []
    driver = containers["driver"]
    tasks = queries(args.rows)

    def collect(response):
        grouped = {}
        for cls in CLASSES:
            grouped[cls] = [Result(**fields) for fields in response["samples"][cls]]
            requests.extend((USERS[cls], tasks[cls][0], item) for item in grouped[cls])
        return grouped

    warmup_ids = set()
    if args.phase != "limits":
        if args.phase in RESOURCE_PHASES:
            params["workers"] = dict.fromkeys(CLASSES, WARMUPS)
        collect(generate(driver, params, "warmup"))
        warmup_ids = {r.request_id for _, _, r in requests}

    def record(step, trial, measure_load=None):
        before = observe()

        def load():
            return generate(driver, params, args.phase, step)

        if measure_load is None:
            response = load()
        else:
            response, trial["metrics"] = measure_load(load)
        after = observe()
        trial["resources"] = {node: delta(before[node], after[node]) for node in before}
        if any(s["oom"] or s["oom_kill"] for s in after.values()):
            raise isolated_adaptive.AdaptiveError("container OOM during experiment")
        if args.phase == "limits":
            probes.append(response)
            trial["probe"] = response
        else:
            results = collect(response)
            elapsed = response["elapsed"]
            trial.update(rates=step, elapsed=elapsed, classes={})
            for cls, samples in results.items():
                if len(samples) != step[cls] * args.seconds:
                    raise isolated_adaptive.AdaptiveError("missing scheduled arrivals")
                if samples:
                    deadline, objective = (.1, .99) if cls == "interactive" else (.5, .95)
                    trial["classes"][cls] = summarize(samples, elapsed, deadline, objective)
                if args.phase in RESOURCE_PHASES and (cls == "batch" or args.phase == "adaptive"):
                    trial[f"{cls}_ids"] = [r.request_id for r in samples if r.outcome == "valid"]
        trials.append(trial)

    rates = {"interactive": args.interactive_rps, "batch": args.batch_rps}
    if args.phase == "adaptive":
        step = dict(rates, batch=isolated_adaptive.BATCH_RPS)
        isolated_adaptive.run_stages(podman, containers, args.routing_mode,
                                     lambda stage, observe_load: record(step, {"stage": stage}, observe_load))
        return requests, trials, probes, warmup_ids

    steps = [rates]
    if args.phase == "reference":
        steps = [dict(rates, batch=0), dict(rates, interactive=0)]
    elif args.phase == "capacity":
        # The lower step can leave both workers idle at admission. The
        # higher one exercises fallback when one still holds a reservation.
        steps = [dict(rates, batch=2), rates]
    for rep in range(1, 2 if args.phase == "smoke" else 4):
        for step in steps:
            record(step, {"repetition": rep})
    return requests, trials, probes, warmup_ids


def capacity_assignments(trials, dispatches, warmup_ids, *, adaptive=False):
    # The active policy can send every serial request to the same worker.
    # Prove readiness separately from the distribution of measured work.
    warm = set()
    served = {}
    for event in dispatches:
        if event["status"] != 200:
            continue
        rid = event["request_id"]
        if rid in warmup_ids:
            warm.add(event["worker_id"])
        else:
            served[rid] = event["worker_id"]
    if warm != RESOURCES.keys():
        raise isolated_adaptive.AdaptiveError("incomplete capacity warmup")
    for trial in trials:
        for cls in CLASSES if adaptive else ("batch",):
            summary = trial["classes"][cls]
            workers = [name for name in RESOURCES if name.startswith(cls + "-")]
            ids = trial.pop(f"{cls}_ids")
            counts = Counter(served.get(rid) for rid in ids)
            if not summary["valid"] or sum(counts.values()) != summary["valid"] or counts.keys() - workers:
                raise isolated_adaptive.AdaptiveError(f"missing or inconsistent measured {cls} assignments")
            summary["by_worker"] = {worker: counts[worker] for worker in workers} if adaptive else dict(counts)


def run(args, root, tokens, database):
    workers = ["interactive-1", *[f"batch-{i+1}" for i in range(args.batch_count)]]
    leaves = [("gateway", "gateway.test", "clientAuth"), ("public", "gateway", "serverAuth")]
    certificates(root, leaves=leaves + [(name, name, "serverAuth") for name in workers])
    snapshot_hash = digest(database)
    network = "curral-" + secrets.token_hex(8)
    image = podman("image", "inspect", "--format", "{{.Id}}", IMAGE)
    bench = root / "bench"
    bench.mkdir(mode=0o700)
    modules = DRIVER_MODULES + (("isolated_limit",) if args.phase == "limits" else ())
    for module in modules:
        shutil.copyfile(FIXTURE / (module + ".py"), bench / (module + ".py"))
    shutil.copyfile(root / "ca.pem", bench / "ca.pem")
    nodes, containers = {}, {}
    budgets = {"gateway": (1, 768), "driver": (1, 384), "interactive-1": (1, 768)}
    for name in workers[1:]:
        cpus = RESOURCES[name]["threads"] if args.phase in RESOURCE_PHASES else args.threads
        budgets[name] = (cpus, 1024 * cpus)

    with ExitStack() as stack:
        stack.callback(podman, "network", "rm", "--ignore", network)
        podman("network", "create", "--internal", network)
        try:
            for name in [*workers, "gateway"]:
                if name == "gateway":
                    wait_workers(containers)
                assets, nodes[name] = configure(root, name, database, snapshot_hash, args.spill_httpfs)
                mounts = ["-v", f"{args.curral_bin}:/curral:ro", "-v", f"{assets}:/input:ro",
                          "-v", f"{nodes[name]}:/logs:rw"]
                containers[name] = launch(stack, network, image, name, budgets[name], mounts,
                                          command(args, name, workers))
            containers["driver"] = launch(stack, network, image, "driver", budgets["driver"],
                                          ["-v", f"{bench}:/bench:ro"],
                                          ["python3", "-c", "import signal,sys\nsignal.signal(signal.SIGTERM, "
                                           "lambda *_: sys.exit(0))\nsignal.pause()"])
            requests, trials, probes, warmup_ids = measure(args, containers, budgets, tokens)
            podman("stop", "--time", "15", *(containers[node] for node in nodes))
            for name in nodes:
                if podman("inspect", "--format", "{{.State.ExitCode}}", containers[name]) != "0":
                    raise RuntimeError(f"{name} exited abnormally")
        except Exception:
            if args.phase != "adaptive":
                for name in nodes:
                    if name in containers:
                        subprocess.run(["podman", "--remote=false", "logs", "--tail", "4", containers[name]],
                                       stdout=2, timeout=10)
            raise

    if args.phase == "limits":
        from isolated_limit import verify_limits
        audit = verify_limits(nodes, probes, args.rows)
    else:
        try:
            audit = verify(nodes, requests, warmup_ids=warmup_ids)
        except (OSError, ValueError, RuntimeError):
            if args.phase == "adaptive":
                raise isolated_adaptive.AdaptiveError("could not reconcile adaptive client and audit records") from None
            raise
        if args.phase in RESOURCE_PHASES:
            capacity_assignments(trials, read_audit(nodes["gateway"], "dispatch"), warmup_ids,
                                 adaptive=args.phase == "adaptive")
        if args.phase == "adaptive" and args.routing_mode != "capacity":
            for trial in trials:
                isolated_adaptive.verify_batch_counter(trial)
        if args.phase != "adaptive" and args.routing_mode != "capacity" and not all(audit["by_worker"].values()):
            raise RuntimeError("at least one worker did not execute a measured query")
    settings = ({"worker_resources": RESOURCES, "routing_mode": args.routing_mode} if args.phase in RESOURCE_PHASES
                else {"memory_mib": args.memory_mib, "temp_mib": args.temp_mib, "threads": args.threads})
    if args.phase == "adaptive":
        settings.update(worker_telemetry=True, stage_seconds=args.seconds)
    return {"phase": args.phase, "topology": args.topology, "rows": args.rows, **settings,
            "image_id": image, "binary_sha256": digest(args.curral_bin), "spill_sha256": args.spill_hash,
            "snapshot_sha256": snapshot_hash, "snapshot_bytes": database.stat().st_size,
            "budgets_cpu_mib": budgets, "audit": audit, "trials": trials}


def profiles(phase):
    # Use the same byte-identical snapshot across all profiles in a phase.
    if phase == "capacity":
        return [("heterogeneous", None, None) for _ in MODES]
    if phase == "adaptive":
        return [("heterogeneous", None, None) for _ in isolated_adaptive.MODES]
    if phase == "limits":
        return [("single", 64, 1), ("single", 64, 256), ("single", 384, 1)]
    if phase == "smoke":
        return [("horizontal", 384, 256)]
    if phase == "reference":
        return [("single", 384, 256)]
    return [("single", 384, 256), ("horizontal", 384, 256), ("vertical", 768, 512)]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", required=True)
    parser.add_argument("--phase", required=True, choices=("smoke", "reference", "mixed", "limits", *RESOURCE_PHASES))
    parser.add_argument("--seconds", type=int, default=3)
    parser.add_argument("--interactive-rps", type=int, default=20)
    parser.add_argument("--batch-rps", type=int, help="batch arrivals/s (default 7, fixed at 2 for adaptive)")
    parser.add_argument("--rows", type=int, default=2_000_000)
    parser.add_argument("--spill-httpfs", type=Path)
    args = parser.parse_args()
    if args.batch_rps is None:
        args.batch_rps = isolated_adaptive.BATCH_RPS if args.phase == "adaptive" else 7
    if args.phase == "adaptive" and args.batch_rps != isolated_adaptive.BATCH_RPS:
        parser.error("adaptive requires two batch arrivals per second")
    if args.phase == "smoke":
        args.rows, args.seconds, args.interactive_rps, args.batch_rps = 4096, 1, 4, 2
    if not (1 <= args.seconds <= 30 and 1 <= args.interactive_rps <= 200 and 1 <= args.batch_rps <= 40
            and 4096 <= args.rows <= 20_000_000):
        parser.error("check rows, duration and rates")
    if args.phase == "capacity" and args.batch_rps <= 2:
        parser.error("capacity requires a second batch rate above 2/s")
    if args.phase == "adaptive" and not 3 <= args.seconds <= 5:
        parser.error("adaptive requires --seconds between 3 and 5")
    if args.phase == "limits" and not args.spill_httpfs:
        parser.error("limits requires --spill-httpfs")
    if os.geteuid() == 0 or podman("info", "--format", "{{.Host.Security.Rootless}}") != "true":
        parser.error("use local rootless Podman")
    args.curral_bin = Path(executable(args.curral_bin)).resolve()
    args.startup_timeout = 120
    args.spill_hash = spill_httpfs_digest(args.spill_httpfs) if args.spill_httpfs else None
    with TemporaryDirectory(prefix="curral-isolated-") as tmp:
        root = Path(tmp).resolve()
        args.threads = 1
        _, tokens, database = snapshot_fixture(args, root, statements(args.rows), POLICY, 384)
        comparison = None
        for index, (topology, memory, temp) in enumerate(profiles(args.phase)):
            trial = root / str(index)
            trial.mkdir(mode=0o700)
            for filename in ("policy.rego", "pools.rego", "mixed-users.yaml"):
                shutil.copyfile(root / filename, trial / filename)
            args.topology, args.memory_mib, args.temp_mib = topology, memory, temp
            args.threads = 2 if topology == "vertical" else 1
            args.batch_count = 2 if topology in ("horizontal", "heterogeneous") else 1
            modes = {"capacity": MODES, "adaptive": isolated_adaptive.MODES}
            args.routing_mode = modes[args.phase][index] if args.phase in modes else "off"
            if args.phase == "adaptive":
                try:
                    report = run(args, trial, tokens, database)
                except isolated_adaptive.AdaptiveError as exc:
                    parser.exit(1, f"isolated adaptive ({args.routing_mode}): {exc}\n")
                except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError) as exc:
                    parser.exit(1, f"isolated adaptive ({args.routing_mode}) failed ({type(exc).__name__})\n")
            else:
                report = run(args, trial, tokens, database)
            if args.phase in RESOURCE_PHASES:
                identity = (report["binary_sha256"], report["snapshot_sha256"], report["image_id"],
                            report["audit"]["revision"])
                if comparison is not None and identity != comparison:
                    parser.exit(1, "different build, snapshot, image or revision across routing modes\n")
                comparison = identity
            emit(report)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
