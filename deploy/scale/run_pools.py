#!/usr/bin/env python3
"""Run two dedicated local workers under systemd user scopes. SIGHUP replaces the whole revision."""

import argparse
from contextlib import ExitStack
import os
from pathlib import Path
import signal
from tempfile import mkdtemp
import time

from compare_gateway import tls, wait_private
from run import HOST, check_ports, executable, show_log, start, stop, wait_ready


def scoped(command):
    # A transient scope execs the worker in the caller's environment. Supply
    # only the session bus location needed to contact the user manager.
    return ["env", "XDG_RUNTIME_DIR=" + os.environ["XDG_RUNTIME_DIR"], "systemd-run",
            "--user", "--quiet", "--scope", "-p", "CPUQuota=100%", "-p", "MemoryMax=768M",
            "-p", "MemorySwapMax=0", "--", *command]


def worker_budget(child):
    entry = Path(f"/proc/{child.pid}/cgroup").read_text().strip()
    if not entry.startswith("0::/"):
        raise RuntimeError("expected a unified cgroup v2 hierarchy")
    directory = Path("/sys/fs/cgroup") / entry[4:]
    quota, period = (directory / "cpu.max").read_text().split()
    memory = (directory / "memory.max").read_text().strip()
    swap = (directory / "memory.swap.max").read_text().strip()
    if quota != period or memory != str(768 << 20) or swap != "0":
        raise RuntimeError("worker scope has incorrect CPU, memory or swap limits")
    return directory


def serve(args, stopping, reloading):
    # Resolve a release symlink once. The release and its snapshot must stay
    # immutable until the previous processes have all drained.
    root = args.release.resolve(strict=True)
    run_dir = Path(mkdtemp(dir=args.state, prefix="generation-"))
    common = ["--catalog", root / "catalog.yaml", "--users", root / "users.yaml",
              "--policy", root / "policy.rego", "--policy", root / "pools.rego",
              "--pool-worker", "interactive=a", "--pool-worker", "batch=b",
              "--policy-pool-query", "data.curral.pool", "--policy-limits-query", "data.curral.limits",
              "--max-concurrency-per-user", "1", "--max-concurrency-per-actor", "1",
              "--query-timeout", "30s", "--threads", "1", "--memory-limit", "128MiB",
              "--max-temp-size", "1GiB", "--audit-log", "audit.jsonl", "--audit-sql", "hash"]
    check_ports(range(args.base_port, args.base_port + 3))
    children = {}
    try:
        with ExitStack() as cleanup:
            workers = {}
            cleanup.callback(stop, workers.values(), 75)
            origins = []
            for i, name in enumerate(("a", "b"), 1):
                node = run_dir / name
                port = args.base_port + i
                command = [args.curral_bin, "worker", *common, *tls(root, name),
                           "--worker-id", name, "--gateway-name", "gateway.test",
                           "--max-concurrency", "1", "--listen", f"{HOST}:{port}"]
                children[node] = workers[port] = start(scoped(command), node)
                origins.extend(("--worker", f"{name}=https://localhost:{port}"))
            for port, child in workers.items():
                wait_private(child, port, timeout=args.startup_timeout, stopping=stopping)
                if stopping():
                    return
            if len({worker_budget(child) for child in workers.values()}) != len(workers):
                raise RuntimeError("workers share a resource scope")
            if stopping():
                return
            # Static gateway registration checks both mTLS identities and
            # revisions before opening the public socket.
            gateway = run_dir / "gateway"
            proxy = start([args.curral_bin, "gateway", *common, *tls(root, "gateway"), *origins,
                           "--queue-per-class", "16", "--queue-per-identity", "4", "--queue-timeout", "5s",
                           "--listen", f"{HOST}:{args.base_port}"], gateway)
            children[gateway] = proxy
            cleanup.callback(stop, [proxy], 75)
            if wait_ready([(args.base_port, "/readyz")], children, stopping, timeout=args.startup_timeout):
                print(f"Ready on {HOST}:{args.base_port} with logs in {run_dir}", flush=True)
            while not stopping() and not reloading():
                if any(child.poll() is not None for child in children.values()):
                    raise RuntimeError("a cluster process exited")
                time.sleep(0.2)
        if any(child.returncode != 0 for child in children.values()):
            raise RuntimeError("unclean shutdown, refusing to start another revision")
    except Exception:
        for directory in children:
            show_log(directory)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19540)
    parser.add_argument("--startup-timeout", type=int, default=120,
                        help="seconds to wait per listener, including snapshot verification (default 120)")
    parser.add_argument("--release", type=Path, required=True)
    parser.add_argument("--state", type=Path, required=True)
    args = parser.parse_args()
    if args.startup_timeout <= 0:
        parser.error("--startup-timeout must be positive")
    if not 1024 <= args.base_port <= 65533 or not os.environ.get("XDG_RUNTIME_DIR"):
        parser.error("expected a systemd user session and base port in 1024..65533")
    args.curral_bin = executable(args.curral_bin)
    args.state = args.state.resolve()
    args.state.mkdir(mode=0o700, parents=True, exist_ok=True)
    stopping = False
    reloading = False

    def request(signum, frame):
        nonlocal stopping, reloading
        if signum == signal.SIGHUP:
            reloading = True
        else:
            stopping = True

    for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, request)
    while not stopping:
        reloading = False
        serve(args, lambda: stopping, lambda: reloading)


if __name__ == "__main__":
    main()
