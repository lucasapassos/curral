#!/usr/bin/env python3
"""Exercise an expensive dashboard, simultaneous batches, and a coordinated policy change."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import selectors
import shutil
import signal
import subprocess
import sys
from tempfile import TemporaryDirectory

from compare_gateway import certificates, snapshot
from mixed_gateway import CLOCK, SHORT_SQL, fixture_users, heavy_workload, query, read_audit
from run import FIXTURE, check_ports, executable, stop


def ready(host):
    with selectors.DefaultSelector() as selector:
        selector.register(host.stdout, selectors.EVENT_READ)
        if selector.select(120):
            message = host.stdout.readline().strip()
            if message.startswith("Ready on "):
                print(message, flush=True)
                return
    raise RuntimeError("pool supervisor failed to start a generation")


def exercise(args, root):
    certificates(root)
    snapshot(args, root)
    users, keys = fixture_users(root)
    users.rename(root / "users.yaml")
    for name in ("a", "b"):
        for ext in ("key", "pem"):
            shutil.copyfile(root / f"worker.{ext}", root / f"{name}.{ext}")
    shutil.copyfile(FIXTURE / "policy.rego", root / "policy.rego")
    state = root / "state"
    rule = '''package curral
import rego.v1

default pool := "batch"
pool := "interactive" if input.user == "interactive"
limits := {"timeout": "150ms", "max_concurrency": 1} if {
    input.user == "interactive"
    count(input.tables) > 0
}
'''
    policy = root / "pools.rego"
    policy.write_text(rule)
    host = subprocess.Popen([sys.executable, "-B", FIXTURE / "run_pools.py", "--release", root,
                             "--state", state, "--curral-bin", args.curral_bin,
                             "--base-port", str(args.base_port), "--startup-timeout", "35"],
                            stdout=subprocess.PIPE, text=True)

    def request(user, workload, expected):
        now = CLOCK()
        result = query(args.base_port, keys, user, *workload, now, now)
        if result["status"] != expected:
            raise RuntimeError(f"unexpected {user} result {result}")
        return result

    try:
        ready(host)
        heavy = heavy_workload(12000)
        with ThreadPoolExecutor(max_workers=2) as executor:
            batches = [executor.submit(request, user, heavy, 200) for user in ("batch-a", "batch-b")]
            dashboard = request("interactive", heavy, 504)
            short = request("interactive", (SHORT_SQL, 7), 200)
            if all(job.done() for job in batches):
                raise RuntimeError("batch window ended before dashboard recovery")
            for job in batches:
                job.result()
        updated = root / "next.rego"
        updated.write_text(rule.replace('input.user == "interactive"', 'input.user == "batch-a"'))
        updated.replace(policy)
        host.send_signal(signal.SIGHUP)
        ready(host)
        after = request("interactive", (SHORT_SQL, 7), 200)
    finally:
        stop([host], 160)
    if host.returncode:
        raise RuntimeError("pool supervisor did not shut down cleanly")
    events = [ev for generation in state.iterdir() for node in ("a", "b")
              for ev in read_audit(generation / node, "query")]
    by_id = {ev["request_id"]: ev for ev in events}
    before = by_id[short["request_id"]]
    current = by_id[after["request_id"]]
    if (len(events) != 5 or len(by_id) != 5 or before["worker_id"] != "a" or current["worker_id"] != "b"
            or before["cluster_revision"] == current["cluster_revision"]
            or by_id[dashboard["request_id"]]["status"] != 504):
        raise RuntimeError("inconsistent pool routing, audit or revision")
    print(f"Dashboard timeout {dashboard['last_byte_ms']:.2f} ms, next lookup {short['last_byte_ms']:.2f} ms, "
          "both batches complete, new revision rerouted lookup from a to b")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19550)
    options = parser.parse_args()
    options.curral_bin = executable(options.curral_bin)
    check_ports(range(options.base_port, options.base_port + 3))
    with TemporaryDirectory(prefix="curral-pool-check-") as tmp:
        exercise(options, Path(tmp).resolve())
