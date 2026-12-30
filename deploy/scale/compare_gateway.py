#!/usr/bin/env python3
"""Compare a local read-only snapshot via standalone, Caddy and the native gateway."""

import argparse
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import signal
import socket
import statistics
import subprocess
from tempfile import TemporaryDirectory
import time

from compare import WORKLOADS, run_workload
from run import FIXTURE, HOST, check_ports, executable, start, start_caddy, stop, wait_ready


def certificates(root, *, leaves=None):
    def openssl(*args):
        subprocess.run(["openssl", *args], cwd=root, check=True, capture_output=True)

    key = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes"]
    openssl("req", "-x509", *key, "-days", "1", "-subj", "/CN=Fixture",
            "-keyout", "ca.key", "-out", "ca.pem", "-addext", "basicConstraints=critical,CA:true",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign", "-addext", "subjectKeyIdentifier=hash")
    if leaves is None:
        leaves = [("worker", "localhost", "serverAuth"), ("gateway", "gateway.test", "clientAuth")]
    for name, dns, usage in leaves:
        # Kubernetes Pod FQDNs can exceed the 64-character CN limit.
        # The SAN below always holds the complete identity.
        openssl("req", *key, "-subj", f"/CN={dns[:64]}", "-keyout", name+".key", "-out", name+".csr")
        (root / "leaf.cnf").write_text(
            f"basicConstraints=critical,CA:false\nsubjectAltName=DNS:{dns}\nextendedKeyUsage={usage}\n"
            "subjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\nkeyUsage=critical,digitalSignature\n"
        )
        openssl("x509", "-req", "-in", name+".csr", "-CA", "ca.pem", "-CAkey", "ca.key",
                "-CAcreateserial", "-days", "1", "-extfile", "leaf.cnf", "-out", name+".pem")


def tls(root, role):
    return ["--cluster-ca", root/"ca.pem", "--cluster-cert", root/(role+".pem"),
            "--cluster-key", root/(role+".key")]


def snapshot(args, root):
    catalog, db = root / "catalog.yaml", root / "scale.duckdb"
    common = ["--catalog", catalog, "--users", FIXTURE/"users.yaml", "--policy", FIXTURE/"policy.rego",
              "--threads", "1", "--audit-sql", "hash"]
    path = json.dumps(str(db))
    catalog.write_text((FIXTURE/"catalog.yaml").read_text().replace('":memory:"', path))
    subprocess.run([args.curral_bin, "check", *common], cwd=root, check=True, stdout=subprocess.DEVNULL,
                   env={"PATH": os.environ["PATH"], "HOME": str(root), "TMPDIR": str(root)})
    db.chmod(0o400)
    catalog.write_text(f"databases:\n  - name: scale\n    path: {path}\n    options: {{ READ_ONLY: true }}\ndefault: scale\n")
    return common


def wait_private(child, port, timeout=30, stopping=None):
    # The gateway performs authenticated registration as soon as both listeners exist.
    deadline = time.monotonic() + timeout
    while child.poll() is None and time.monotonic() < deadline:
        if stopping is not None and stopping():
            return
        try:
            with socket.create_connection((HOST, port), timeout=1):
                return
        except OSError:
            time.sleep(0.1)
    raise RuntimeError(f"worker unavailable on {port}")


def audit(node, kind):
    records = {}
    with (node / "audit.jsonl").open() as lines:
        for line in lines:
            event = json.loads(line)
            if "sql" in event:
                raise RuntimeError("unexpected SQL text in audit")
            if event["event"] != kind:
                continue
            key = event["request_id"]
            if not key or key in records or event["status"] != 200:
                raise RuntimeError(f"invalid {kind} audit in {node.name}")
            records[key] = event
    return records


def verify(nodes, gateway, reports):
    workers = [audit(node, "query") for node in nodes]
    executions = {key: ev for worker in workers for key, ev in worker.items()}
    if len(executions) != sum(map(len, workers)):
        raise RuntimeError("duplicate execution across workers")
    if gateway:
        def identity(events):
            return {key: (ev["worker_id"], ev["sql_sha256"], ev["cluster_revision"]) for key, ev in events.items()}
        if identity(audit(gateway, "dispatch")) != identity(executions):
            raise RuntimeError("dispatch and execution disagree")
    for report in reports:
        sql, _, count = WORKLOADS[report["workload"]]
        digest = hashlib.sha256(sql.encode()).hexdigest()
        counts = [sum(ev["sql_sha256"] == digest for ev in worker.values()) for worker in workers]
        if min(counts) <= 0 or sum(counts) != 3 * (count + count // 10):
            raise RuntimeError(f"unexpected worker counts {counts}")
        times = [ev["timing_ms"]["total"] for ev in executions.values() if ev["sql_sha256"] == digest]
        report.update(requests_per_replica_including_warmup=counts,
                      median_worker_ms_including_warmup=statistics.median(times))
        print(json.dumps(report), flush=True)


def compare(args, root, common, mode):
    private = mode == "gateway"
    ports = [args.base_port + 1] if mode == "direct" else [args.base_port + 1, args.base_port + 2]
    nodes = [root / f"{mode}-{i}" for i in range(len(ports))]
    gateway = root / "gateway" if private else None
    children = {}
    with ExitStack() as cleanup:
        cleanup.callback(stop, children.values(), 40)
        for i, (node, port) in enumerate(zip(nodes, ports)):
            options = [*tls(root, "worker"), "--gateway-name", "gateway.test", "--worker-id", str(i)] if private else ["--serve-skill", "off"]
            children[node] = start([
                args.curral_bin, "worker" if private else "serve", *common, *options,
                "--listen", f"{HOST}:{port}", "--audit-log", "audit.jsonl", "--max-concurrency", "8",
            ], node)
        if private:
            origins = []
            for i, port in enumerate(ports):
                wait_private(children[nodes[i]], port)
                origins.extend(["--worker", f"{i}=https://localhost:{port}"])
            proxy = start([args.curral_bin, "gateway", *common, *tls(root, "gateway"), *origins,
                           "--listen", f"{HOST}:{args.base_port}", "--audit-log", "audit.jsonl"], gateway)
            cleanup.callback(stop, [proxy], 40)
            wait_ready([(args.base_port, "/readyz")], {gateway: proxy}, lambda: False)
        else:
            wait_ready([(port, "/healthz") for port in ports], children, lambda: False)
            if mode == "caddy":
                proxy = start_caddy(args.caddy_bin, root/"caddy", args.base_port, ports)
                cleanup.callback(stop, [proxy], 40)
                wait_ready([(args.base_port, "/healthz")], {root/"caddy": proxy}, lambda: False)
        reports = [run_workload(args, mode, len(ports), name) for name in WORKLOADS]
    if any(child.returncode for child in children.values()) or (mode != "direct" and proxy.returncode):
        raise RuntimeError(f"unclean shutdown in {mode}")
    verify(nodes, gateway, reports)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--scale-bin", default="curral-scale")
    parser.add_argument("--caddy-bin", default="caddy")
    parser.add_argument("--base-port", type=int, default=19440)
    args = parser.parse_args()
    if not 1024 <= args.base_port <= 65533:
        parser.error("base port must be between 1024 and 65533")
    args.curral_bin = executable(args.curral_bin)
    args.caddy_bin = executable(args.caddy_bin)
    check_ports(range(args.base_port, args.base_port + 3))
    with TemporaryDirectory(prefix="curral-gateway-") as directory:
        root = Path(directory).resolve()
        certificates(root)
        common = snapshot(args, root)
        for mode in ("direct", "caddy", "gateway"):
            compare(args, root, common, mode)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
