#!/usr/bin/env python3
"""Run the same client against three ephemeral local topologies and optionally a TLS forward."""

from contextlib import ExitStack
from pathlib import Path
import signal
from tempfile import TemporaryDirectory

import workload
from compare_gateway import certificates, snapshot, tls, wait_private
from mixed_gateway import fixture_users
from run import HOST, check_ports, executable, start, stop, wait_ready


def scenario(args, root, mode, common, keys):
    base = args.base_port
    standalone = mode == "standalone"
    directory = root / mode
    children = {}
    gateway = {}
    listen = ["--listen", f"{HOST}:{base}", "--metrics-listen", f"{HOST}:{base + 3}"]
    with ExitStack() as cleanup:
        cleanup.callback(stop, children.values(), 40)
        cleanup.callback(stop, gateway.values(), 40)
        if standalone:
            flags = common.copy()
            flags[flags.index("--threads") + 1] = "2"
            flags[flags.index("--memory-limit") + 1] = "512MiB"
            flags[flags.index("--max-temp-size") + 1] = "2GiB"
            children[directory] = start([args.curral_bin, "serve", *flags, *listen,
                                         "--serve-skill", "off", "--max-concurrency", "2"], directory)
        else:
            routing = ["--interactive-principal", "api_key:interactive"]
            if mode == "dedicated":
                common = [*common, "--policy", root / "pools.rego",
                          "--policy-pool-query", "data.curral.pool", "--policy-limits-query", "data.curral.limits",
                          "--max-concurrency-per-user", "1",
                          "--pool-worker", "interactive=a", "--pool-worker", "batch=b"]
                routing = []
            origins = []
            for index, name in enumerate(("a", "b"), 1):
                port = base + index
                node = directory / name
                children[node] = start([
                    args.curral_bin, "worker", *common, *tls(root, "worker"),
                    "--listen", f"{HOST}:{port}", "--worker-id", name,
                    "--gateway-name", "gateway.test", "--max-concurrency", "1",
                ], node)
                wait_private(children[node], port)
                origins.extend(["--worker", f"{name}=https://localhost:{port}"])
            node = directory / "gateway"
            gateway[node] = start([
                args.curral_bin, "gateway", *common, *tls(root, "gateway"), *listen,
                *origins, *routing, "--queue-per-class", "16", "--queue-per-identity", "4",
                "--queue-timeout", "5s",
            ], node)
        wait_ready([(base, "/healthz" if standalone else "/readyz"), (base + 3, "/metrics")],
                   {**children, **gateway}, lambda: False)
        report = workload.measure(args.seconds, base, keys, base + 3, gateway=not standalone)
    if any(child.returncode for child in [*children.values(), *gateway.values()]):
        raise RuntimeError(f"unclean shutdown in {mode}")
    return report


def main():
    args = workload.options(__doc__, local=True)
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 4))
    results = {}
    with TemporaryDirectory(prefix="curral-lab-load-") as tmp:
        root = Path(tmp).resolve()
        certificates(root)
        common = snapshot(args, root)
        users, keys = fixture_users(root)
        common[common.index("--users") + 1] = users
        common.extend(["--audit-log", "audit.jsonl", "--query-timeout", "60s"])
        common.extend(["--memory-limit", "256MiB", "--max-temp-size", "1GiB"])
        (root / "pools.rego").write_text(
            'package curral\nimport rego.v1\ndefault pool := "batch"\n'
            'pool := "interactive" if input.user == "interactive"\n')
        for mode in ("standalone", "shared", "dedicated"):
            results[mode] = scenario(args, root, mode, common, keys)
    if args.directory:
        results["forwarded"] = workload.remote(args)
    return workload.save(args, {"ok": all(r["ok"] for r in results.values()), "scenarios": results})


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    raise SystemExit(main())
