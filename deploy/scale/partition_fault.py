#!/usr/bin/env python3
"""Interrupt a disposable job after one fragment has returned successfully."""

import argparse
from contextlib import closing
from http.client import HTTPConnection
import json
from pathlib import Path
import signal
from tempfile import TemporaryDirectory
from time import monotonic, sleep

from compare_gateway import certificates
from horizontal_load import Target, emit, scalar
from mixed_gateway import SHORT_SQL, metrics, read_audit
from partition_compare import cluster, fixture
from run import HOST, check_ports, executable


def fault(args, root):
    certificates(root)
    common, tokens, jobs, _ = fixture(args, root)
    port = args.base_port
    with cluster(args, root, common, jobs, port + 4) as workers:
        with closing(HTTPConnection(HOST, port, timeout=10)) as client:
            victim = workers[root / "batch-2"]
            victim.send_signal(signal.SIGSTOP)
            try:
                client.request("POST", "/v1/jobs", '{"job":"orders"}', {
                    "Authorization": "Bearer " + tokens["batch-a"],
                    "Content-Type": "application/json",
                })
                deadline = monotonic() + 8
                while monotonic() < deadline:
                    sample = metrics(port + 4)
                    if (sample.get('curral_gateway_requests_total{class="batch",status="200"}') == 1
                            and sample.get('curral_gateway_worker_active{worker="batch-2"}') == 1):
                        break
                    sleep(0.02)
                else:
                    raise RuntimeError("could not establish one completed and one outstanding fragment")
            finally:
                victim.kill()
                victim.wait(timeout=5)
            if victim.returncode != -signal.SIGKILL:
                raise RuntimeError("unexpected exit of the suspended test worker")
            del workers[root / "batch-2"]
            with client.getresponse() as response:
                rid = response.getheader("X-Request-Id")
                payload = json.loads(response.read(4097))
                if response.status != 503 or not rid or payload != {"error": "job failed"}:
                    raise RuntimeError("expected a 503 with no aggregate fields")
        probe = scalar(Target(f"http://{HOST}:{port}", local=True), tokens["interactive"],
                       (SHORT_SQL, 7), monotonic(), 2)
        if probe.outcome != "valid":
            raise RuntimeError("interactive query failed after losing a batch worker")

    parents = list(read_audit(root / "gateway", "job"))
    fragments = [e for e in read_audit(root / "gateway", "dispatch") if e.get("job_id") == rid]
    if (len(parents) != 1 or parents[0]["request_id"] != rid or parents[0]["status"] != 503
            or len(fragments) != 2 or sorted(e["partition"] for e in fragments) != [1, 2]
            or len({e["request_id"] for e in fragments}) != 2
            or {e["worker_id"]: e["status"] for e in fragments} != {"batch-1": 200, "batch-2": 503}):
        raise RuntimeError("missing or repeated dispatch or incorrect failure audit")
    emit({"event": "partition_worker_loss", "job_id": rid, "status": 503,
          "fragment_statuses": [200, 503], "dispatches": len(fragments),
          "interactive_status": probe.status, "cluster_revision": parents[0]["cluster_revision"]})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19850)
    args = parser.parse_args()
    if not 1024 <= args.base_port <= 65531:
        parser.error("need five consecutive nonprivileged ports")
    args.rows, args.startup_timeout, args.group_null_keys, args.threads = 4096, 60, False, 1
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 5))
    with TemporaryDirectory(prefix="curral-partition-fault-") as tmp:
        fault(args, Path(tmp).resolve())


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
