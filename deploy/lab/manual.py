"""Rehearse deploy/cluster/MANUAL.md with a local gateway and two disposable workers."""

import argparse
from contextlib import ExitStack
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile

from runtime import ROOT, check, run, sha
from compare_gateway import certificates, snapshot, tls
from mixed_gateway import CLOCK, SHORT_SQL, fixture_users, query, verify
from run import FIXTURE, HOST, executable, start, stop, wait_ready

CLUSTER = ROOT / "deploy/cluster"


def ports():
    # Hold the selected ports together so no two nodes get the same port.
    with ExitStack() as stack:
        selected = []
        for _ in range(64):
            sock = stack.enter_context(socket.socket())
            port = 32768 + secrets.randbelow(32768)
            try:
                sock.bind((HOST, port))
            except OSError:
                continue
            selected.append(port)
            if len(selected) == 4:
                return selected
        raise RuntimeError("Could not reserve four high loopback ports")


def prepare(args, root):
    certificates(root, leaves=[("gateway", "gateway.internal", "clientAuth"),
                               ("a", "localhost", "serverAuth"), ("b", "localhost", "serverAuth")])
    snapshot(args, root)
    users, keys = fixture_users(root)
    config = json.loads(users.read_text())
    for user in config["api_keys"]:
        if user["name"] == "interactive":
            user["roles"].append("interactive")
    (root / "users.yaml").write_text(json.dumps(config))
    shutil.copyfile(FIXTURE / "policy.rego", root / "policy.rego")
    shutil.copyfile(CLUSTER / "pools.rego", root / "pools.rego")

    # Restrict the container to its leaf, the shared inputs and its own writable directory.
    inputs = root / "inputs"
    inputs.mkdir()
    for name in ("a.pem", "a.key", "ca.pem", "policy.rego", "pools.rego", "users.yaml", "scale.duckdb"):
        os.link(root / name, inputs / name)
    (inputs / "catalog.yaml").write_text((root / "catalog.yaml").read_text().replace(str(root), "/inputs"))
    return keys


def common(config, node, work):
    return ["--catalog", config / "catalog.yaml", "--users", config / "users.yaml",
            "--policy", config / "policy.rego", "--policy", config / "pools.rego",
            "--policy-pool-query", "data.curral.pool", "--pool-worker", "interactive=a",
            "--pool-worker", "batch=b", "--pool-worker", "batch=c", "--threads", "1",
            "--memory-limit", "128MiB", "--max-temp-size", "1GiB", *tls(config, node),
            "--audit-log", work / "audit.jsonl", "--audit-sql", "hash"]


def exercise(args, root, image):
    keys = prepare(args, root)
    gateway, a, b, state = (root / name for name in ("gateway", "a", "b", "membership"))
    for directory in (gateway, a, b, state):
        directory.mkdir()
    (a / "spill").mkdir()
    inventory = state / "workers.json"
    public, metrics, container, native = ports()
    members = [sys.executable, "-B", CLUSTER / "membership.py", "--worker-file", inventory,
               "--port", str(metrics), "--timeout", "30"]
    report = {"image_id": image, "binary_sha256": sha(Path(args.curral_bin)), "status": []}

    def status(generation, present):
        lines = run(*members, "status").splitlines()
        expected = [f"Accepted generation {generation}"]
        for node in "abc":
            desired = int(node in present)
            expected.append(f'"{node}" desired={desired} ready={desired} active=0')
        check(lines == expected, f"Unexpected membership status {lines}")
        report["status"].append(lines)

    run(*members, "init")
    worker = ["--gateway-name", "gateway.internal", "--max-concurrency", "2"]
    with ExitStack() as stack:
        cid = run("podman", "create", "--pull=never", "--userns=keep-id:uid=65532,gid=65532",
                  "--user", "65532:65532", "--read-only", "--cap-drop=all", "--security-opt=no-new-privileges",
                  "-p", f"{HOST}:{container}:9443", "-v", f"{root / 'inputs'}:/inputs:ro,Z",
                  "-v", f"{a}:/work:Z", image, "worker", *common(Path("/inputs"), "a", Path("/work")),
                  *worker, "--worker-id", "a", "--listen", "0.0.0.0:9443", "--temp-dir", "/work/spill")
        stack.callback(run, "podman", "rm", "--force", cid)
        run("podman", "start", cid)

        def diagnostics():
            if sys.exc_info()[0] is not None:
                subprocess.run(["podman", "logs", "--tail", "10", cid], timeout=10)

        stack.callback(diagnostics)
        stack.callback(run, "podman", "stop", "--time", "120", cid)
        bare = start([args.curral_bin, "worker", *common(root, "b", b), *worker, "--worker-id", "b",
                      "--listen", f"{HOST}:{native}", "--temp-dir", b / "tmp"], b)
        stack.callback(stop, [bare], 120)
        host = start([args.curral_bin, "gateway", *common(root, "gateway", gateway),
                      "--listen", f"{HOST}:{public}", "--metrics-listen", f"{HOST}:{metrics}",
                      "--worker-file", inventory], gateway)
        stack.callback(stop, [host], 120)
        children = {gateway: host, b: bare}
        wait_ready([(metrics, "/metrics")], children, lambda: False)
        status(1, "")
        for generation, node, port in ((2, "a", container), (3, "b", native)):
            entry = f"{node}=https://localhost:{port}"
            check(run(*members, "add", entry).endswith("Worker ready"), f"Worker {node} not ready")
            status(generation, "a" if node == "a" else "ab")
            before = inventory.read_bytes()
            duplicate = subprocess.run([*members, "add", entry], capture_output=True, text=True, timeout=35)
            check(duplicate.returncode == 1 and "existing ID or origin" in duplicate.stderr
                  and inventory.read_bytes() == before, "Duplicate registration was not rejected cleanly")
        report["duplicate_refused"] = True
        wait_ready([(public, "/readyz")], children, lambda: False)
        conn = HTTPConnection(HOST, public, timeout=5)
        try:
            conn.request("POST", "/v1/query", json.dumps({"sql": SHORT_SQL}), {"Content-Type": "application/json"})
            report["anonymous_status"] = conn.getresponse().status
            check(report["anonymous_status"] == 401, "Expected authentication challenge")
        finally:
            conn.close()
        requests = []
        for user in ("interactive", "batch-a"):
            now = CLOCK()
            result = query(public, keys, user, SHORT_SQL, 7, now, now)
            check(result["status"] == 200, f"Query failed for {user}")
            requests.append(result)
        report["drains"] = {}
        for generation, node, remaining in ((4, "b", "a"), (5, "a", "")):
            lines = run(*members, "remove", node).splitlines()
            check(lines == [f"Published generation {generation}", "Drain confirmed"], f"Unconfirmed drain {node}")
            report["drains"][node] = lines
            status(generation, remaining)

    verify(gateway, [a, b], [], requests, dedicated=True)
    report["queries"] = [{"worker": r["worker"], "runtime": "podman" if r["worker"] == "a" else "native",
                          "class": r["class"], "request_id": r["request_id"], "status": r["status"], "n": 7}
                         for r in requests]
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", required=True)
    parser.add_argument("--image", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if not args.output.is_absolute() or not args.image.startswith("localhost/curral:"):
        parser.error("Supply an absolute output path and localhost/curral:TAG")
    os.umask(0o077)
    for key in ("CONTAINER_HOST", "CONTAINER_CONNECTION", "DOCKER_HOST"):
        os.environ.pop(key, None)
    check(os.getuid() != 0 and run("podman", "info", "--format", "{{.Host.Security.Rootless}}") == "true",
          "Expected rootless Podman")
    args.curral_bin = executable(args.curral_bin)
    image = run("podman", "image", "inspect", "--format", "{{.Id}}", args.image)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="curral-manual-") as directory:
        report = exercise(args, Path(directory), image)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=args.output.parent) as directory:
        draft = Path(directory) / "report.json"
        draft.write_text(json.dumps(report, indent=2) + "\n")
        draft.replace(args.output)
    print(f"Manual membership verified. Report saved to {args.output}")


if __name__ == "__main__":
    main()
