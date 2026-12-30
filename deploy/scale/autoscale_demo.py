#!/usr/bin/env python3
"""Prove dedicated-pool growth and classic or adaptive draining on loopback."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from http.client import HTTPConnection, HTTPException
import json
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
from tempfile import mkdtemp
import time

from autoscale_policy import View, read_pools, scrape
from compare_gateway import certificates, snapshot
from mixed_gateway import SHORT_SQL, fixture_users, heavy_workload, query
from run import FIXTURE, HOST, check_ports, executable


CONFIG = {"interactive": {"workers": ["dashboard"], "min": 1, "max": 1, "warm": 0, "slots": 1},
          "batch": {"workers": ["batch-1", "batch-2"], "min": 1, "max": 2, "warm": 0, "slots": 1}}
ROWS = 65536
PAYLOAD = "x" * 512
SAMPLE_INTERVAL = 0.25
ADAPTIVE_HOLD_SECONDS = 5


class SlowConnection(HTTPConnection):
    def connect(self):
        super().connect()
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)


def pause(connection, token):
    query_data = {"sql": f"SELECT '{PAYLOAD}' AS payload FROM scale.main.samples LIMIT {ROWS}", "format": "ndjson"}
    connection.request("POST", "/v1/query", json.dumps(query_data), headers={
        "Content-Type": "application/json", "Authorization": "Bearer " + token,
    })
    response = connection.getresponse()
    first = response.readline(2048)
    if response.status != 200 or json.loads(first) != {"payload": PAYLOAD}:
        raise RuntimeError(f"invalid paused stream HTTP {response.status}: {first[:200]!r}")
    return response


def finish(connection, response):
    if connection.sock is not None:
        connection.sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 1 << 20)
    rows = 1
    for block in iter(lambda: response.read(1 << 16), b""):
        rows += block.count(b"\n")
    if rows != ROWS:
        raise RuntimeError(f"paused response ended with {rows} of {ROWS} rows")


def events(path):
    with path.open() as log:
        return [json.loads(line) for line in log if line.endswith("\n")]


def verify_adaptive_events(records, initial_generation, grown_generation, removed_generation, *, cpu=False):
    worker_events = [record for record in records if record.get("worker") == "batch-2"]
    decisions = [record for record in worker_events if record["event"] == "scale_decision"
                 and record.get("action") in ("grow", "shrink")]
    if [record["action"] for record in decisions] != ["grow", "shrink"]:
        raise RuntimeError("expected one adaptive grow and one adaptive shrink for batch-2")
    grow, shrink = decisions
    for record in decisions:
        if (record.get("pool") != "batch" or type(record.get("peak")) is not int
                or record.get("pressure") not in ("hot", "cool", "unknown")):
            raise RuntimeError(f"invalid adaptive {record['action']} decision fields for batch-2")
    if grow.get("generation") != initial_generation:
        raise RuntimeError("adaptive growth did not precede publication")
    if not cpu and (grow.get("reason") != "demand" or grow["peak"] < 2
                    or grow.get("active") != 1 or grow.get("queued") != 1):
        raise RuntimeError("adaptive growth did not record sustained demand behind busy batch-1")
    if (shrink.get("reason") != "quiet" or shrink["peak"] != 0 or shrink.get("pressure") != "cool"
            or shrink.get("active") != 0 or shrink.get("queued") != 0
            or shrink.get("generation") != grown_generation):
        raise RuntimeError("adaptive shrink did not record an idle batch pool")
    lifecycle = [record for record in worker_events
                 if record["event"] in ("worker_draining", "worker_drained", "worker_stopped")]
    if ([record["event"] for record in lifecycle] != ["worker_draining", "worker_drained", "worker_stopped"]
            or lifecycle[0].get("generation") != removed_generation
            or worker_events.index(shrink) >= worker_events.index(lifecycle[0])):
        raise RuntimeError("missing adaptive drain and exit evidence for batch-2")
    fields = ("pool", "action", "reason", "peak", "pressure", "worker")
    return [{field: record[field] for field in fields} for record in decisions]


def hold_adaptive_stream(wait, grown):
    def still_published(view):
        if (view.generation != grown.generation or view.pools["batch"].capacity != 2
                or not view.workers["batch-1"][1] or view.workers["batch-2"] != (1, True)):
            raise RuntimeError("batch capacity changed with the second stream still open")
        return view.workers["batch-1"] == (0, True)

    wait(still_published, "first stream to release its slot")
    started = time.monotonic()
    wait(lambda view: still_published(view) and time.monotonic() - started >= ADAPTIVE_HOLD_SECONDS,
         "both published batch workers throughout the second stream hold")
    return time.monotonic() - started


def exercise_cpu(args, keys, wait, lookup, initial, log_path):
    # Exactly one long-running client for four available slots. Force a
    # real cgroup signal without synthetic gauges or injected CPU loops.
    sql, expected = heavy_workload(3000)
    start = time.monotonic()

    def load():
        count = 0
        while time.monotonic() - start < 20:
            result = query(args.base_port, keys, "batch-a", sql, expected, time.monotonic(), start)
            if result["status"] != 200:
                raise RuntimeError("CPU workload failed")
            count += 1
            if any(e["event"] == "scale_decision" for e in events(log_path)):
                return count
        raise RuntimeError("CPU workload did not trigger growth")

    def cpu_hot(view):
        if view.workers["batch-1"] != (1, True) or view.pressure["batch-1"] is not True:
            return False
        samples = scrape(args.base_port + 1)
        cpu = samples.get('worker_cpu_ratio{worker="batch-1"}', 0)
        if .90 <= cpu <= 1:
            observed.append(cpu)
            return True
        return False

    observed = []
    with ThreadPoolExecutor(max_workers=1) as executor:
        job = executor.submit(load)
        wait(cpu_hot, "CPU pressure on the occupied worker", 20)
        if lookup("interactive")["status"] != 200:
            raise RuntimeError("interactive lookup failed under CPU pressure")
        grown = wait(lambda v: v.pools["batch"].capacity == 8 and v.workers["batch-2"][1]
                     and v.pools["interactive"].capacity == 1, "second batch worker", 20)
        elapsed = time.monotonic() - start
        completed = job.result()
    removed = wait(lambda v: v.generation > grown.generation and v.pools["batch"].capacity == 4
                   and v.workers["batch-2"] == (0, False)
                   and any(e["event"] == "worker_stopped" and e["worker"] == "batch-2"
                           for e in events(log_path)), "CPU recovery and confirmed drain", 25)
    records = events(log_path)
    decisions = verify_adaptive_events(records, initial.generation, grown.generation, removed.generation, cpu=True)
    growth = next(e for e in records if e["event"] == "scale_decision")
    if (growth["reason"] != "pressure" or growth["pressure"] != "hot" or growth["active"] != 1
            or growth["capacity"] != 4 or growth["peak"] != 1 or growth["queued"] != 0
            or grown.generation <= initial.generation or decisions[-1]["reason"] != "quiet"):
        raise RuntimeError("could not isolate pressure-driven growth and recovery")
    if lookup("batch-b")["status"] != 200 or lookup("interactive")["status"] != 200:
        raise RuntimeError("remaining workers failed after CPU recovery")
    return {"event": "cpu_growth_verified", "scaling_mode": "adaptive",
            "generations": [initial.generation, grown.generation, removed.generation],
            "scale_decisions": decisions, "worker_cpu_ratio": observed[0],
            "active_at_growth": growth["active"], "capacity_at_growth": growth["capacity"],
            "queued_at_growth": growth["queued"], "valid_heavy_queries": completed,
            "load_to_capacity_seconds": round(elapsed, 3)}


def exercise_stream(args, keys, wait, lookup, initial, log_path):
    adaptive = args.scaling_mode == "adaptive"
    warm_workers = ("dashboard", "batch-1")
    with ExitStack() as stack:
        first = SlowConnection(HOST, args.base_port, timeout=20)
        stack.callback(first.close)
        first_response = pause(first, keys["batch-a"])
        wait(lambda v: v.workers["batch-1"] == (1, True), "first batch stream")
        with ThreadPoolExecutor(max_workers=1) as executor:
            arrival = time.monotonic()
            queued = executor.submit(lookup, "batch-b")
            if adaptive:
                def queued_behind_first(view):
                    return (view.pools["batch"].queued == 1 and view.workers["batch-1"] == (1, True)
                            and view.pools["batch"].capacity == 1)

                wait(queued_behind_first, "queued lookup behind busy batch-1")
                queue_seen_at = time.monotonic()
                wait(lambda v: time.monotonic() - queue_seen_at >= SAMPLE_INTERVAL and queued_behind_first(v),
                     "sustained queue behind busy batch-1")
            else:
                wait(lambda v: v.pools["batch"].queued == 1, "queued batch lookup")
            grown = wait(lambda v: v.workers["batch-2"][1] and v.workers["batch-1"] == (1, True)
                         and v.pools["batch"].capacity == 2, "new batch worker")
            arrival_to_ready = time.monotonic() - arrival
            first_lookup = queued.result()
        # Cold startup can outlast the queue budget on a slow host.
        if first_lookup["status"] not in (200, 503) or lookup("batch-b")["status"] != 200:
            raise RuntimeError("new batch capacity did not serve a lookup while batch-1 was busy")
        if grown.generation <= initial.generation or grown.pools["interactive"].capacity != 1:
            raise RuntimeError("growth changed the wrong pool or failed to advance the generation")
        if adaptive:
            wait(lambda v: v.generation == grown.generation and v.workers["batch-1"] == (1, True)
                 and v.workers["batch-2"][1] and v.workers["dashboard"][1],
                 "fresh pressure telemetry on both pools after growth", pressure=(*warm_workers, "batch-2"))
            if lookup("interactive")["status"] != 200:
                raise RuntimeError("interactive lookup failed after adaptive growth")
        second = SlowConnection(HOST, args.base_port, timeout=20)
        stack.callback(second.close)
        second_response = pause(second, keys["batch-b"])
        wait(lambda v: v.workers["batch-2"] == (1, True), "stream on new worker")
        finish(first, first_response)
        if adaptive:
            held_seconds = hold_adaptive_stream(wait, grown)
        else:
            removed = wait(lambda v: (v.generation > grown.generation and v.workers["batch-2"] == (1, False)
                                      and v.pools["batch"].capacity == 1), "fenced worker with active stream")
            if lookup("interactive")["status"] != 200 or lookup("batch-a")["status"] != 200:
                raise RuntimeError("remaining workers did not serve both classes during the drain")
        if any(e["event"] == "worker_stopping" and e["worker"] == "batch-2" for e in events(log_path)):
            raise RuntimeError("controller signaled the worker while its stream was still open")
        finish(second, second_response)
        if adaptive:
            removed = wait(lambda v: (v.generation > grown.generation and v.workers["batch-2"] == (0, False)
                                      and v.workers["batch-1"] == (0, True) and v.pools["batch"].capacity == 1),
                           "idle batch worker removed")
        wait(lambda v: (v.workers["batch-2"] == (0, False)
                        and any(e["event"] == "worker_stopped" and e["worker"] == "batch-2"
                                for e in events(log_path))), "confirmed drain and process exit")
        records = events(log_path)
        boot_events = [e for e in records if e["event"] == "worker_ready" and e["worker"] == "batch-2"]
        if len(boot_events) != 1 or grown.generation >= removed.generation:
            raise RuntimeError("missing readiness or generation evidence")
        summary = {"event": "grow_and_drain_verified",
                   "generations": [initial.generation, grown.generation, removed.generation],
                   "initial_queued_lookup_status": first_lookup["status"],
                   "initial_queued_lookup_seconds": round(first_lookup["last_byte_ms"] / 1000, 3),
                   "queue_arrival_to_capacity_seconds": round(arrival_to_ready, 3)}
        if adaptive:
            if lookup("interactive")["status"] != 200 or lookup("batch-a")["status"] != 200:
                raise RuntimeError("remaining workers did not serve both classes after adaptive drain")
            summary.update(scaling_mode="adaptive", busy_worker_hold_seconds=round(held_seconds, 3),
                           pressure_valid_workers=[*warm_workers, "batch-2"],
                           scale_decisions=verify_adaptive_events(records, *summary["generations"]))
        else:
            print(json.dumps({**summary, "boot": boot_events[0]}), flush=True)
    return summary


def fixture(args, directory, pools):
    release = directory / "release"
    release.mkdir()
    certificates(release)
    snapshot(args, release)
    users, keys = fixture_users(release)
    users.rename(release / "users.yaml")
    for pool in pools.values():
        for worker in pool.workers:
            for ext in ("key", "pem"):
                shutil.copyfile(release / f"worker.{ext}", release / f"{worker}.{ext}")
    shutil.copyfile(FIXTURE / "policy.rego", release / "policy.rego")
    (release / "pools.rego").write_text('package curral\nimport rego.v1\n\n'
                                       'default pool := "batch"\n'
                                       'pool := "interactive" if input.user == "interactive"\n')
    return release, keys


def exercise(args, directory):
    adaptive = args.scaling_mode == "adaptive"
    bindings = CONFIG
    if args.scenario == "cpu":
        bindings = {**CONFIG, "batch": dict(CONFIG["batch"], slots=4)}
    pools = read_pools(bindings)
    release, keys = fixture(args, directory, pools)
    config = directory / "pools.json"
    config.write_text(json.dumps(bindings))
    state = directory / "state"
    log_path = directory / "controller.jsonl"
    scaling = ["--cooldown", "0"]
    if adaptive:
        scaling = ["--scaling-mode", "adaptive", "--history-samples", "12", "--cooldown", "2"]
    if args.scenario == "cpu":
        scaling.extend(("--routing-mode", "adaptive"))
    down = "0" if args.scenario == "cpu" else "0.5"
    with log_path.open("w") as log:
        controller = subprocess.Popen([sys.executable, "-B", FIXTURE / "autoscale.py",
                                       "--curral-bin", args.curral_bin, "--release", release, "--state", state,
                                       "--config", config, "--base-port", str(args.base_port),
                                       "--interval", str(SAMPLE_INTERVAL), *scaling, "--up-samples", "4",
                                       "--down-samples", "8", "--down-utilization", down, "--burst-seconds", "5"],
                                      stdout=log, start_new_session=True)

    def wait(predicate, description, timeout=15, *, pressure=()):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if controller.poll() is not None:
                raise RuntimeError(f"autoscaler exited while waiting for {description}")
            try:
                samples = scrape(args.base_port + 1)
                view = View.from_samples(samples, pools)
            except (HTTPException, OSError, ValueError):
                time.sleep(0.1)
                continue
            if predicate(view) and all(view.pressure[w] is not None for w in pressure):
                return view
            time.sleep(0.1)
        raise RuntimeError(f"timed out waiting for {description}")

    def lookup(user):
        now = time.monotonic()
        return query(args.base_port, keys, user, SHORT_SQL, 7, now, now)

    try:
        warm_workers = ("dashboard", "batch-1") if adaptive else ()
        initial = wait(lambda v: v.workers["dashboard"][1] and v.workers["batch-1"][1],
                       "both warm pools with pressure telemetry" if adaptive else "both warm pools",
                       125, pressure=warm_workers)
        scenario = exercise_cpu if args.scenario == "cpu" else exercise_stream
        summary = scenario(args, keys, wait, lookup, initial, log_path)
    finally:
        if controller.poll() is None:
            controller.terminate()
        controller.wait(timeout=190)
    if controller.returncode != 0:
        raise RuntimeError(f"controller shutdown failed ({controller.returncode})")
    inventory = json.loads((state / "workers.json").read_text())
    if inventory["workers"] or (state / "running").exists():
        raise RuntimeError("controller did not finish with an empty inventory")
    if adaptive:
        print(json.dumps({**summary, "final_inventory_workers": 0}), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19600)
    parser.add_argument("--scaling-mode", choices=("classic", "adaptive"), default="classic")
    parser.add_argument("--scenario", choices=("stream", "cpu"), default="stream")
    parser.add_argument("--keep", action="store_true", help="keep the temporary fixture and logs after success")
    args = parser.parse_args()
    if args.scenario == "cpu" and args.scaling_mode != "adaptive":
        parser.error("the cpu scenario requires --scaling-mode adaptive")
    if not 1024 <= args.base_port <= 65531:
        parser.error("expected a base port in 1024..65531")
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 5))
    directory = Path(mkdtemp(prefix="curral-autoscale-")).resolve()
    print(f"Fixture and logs: {directory}", file=sys.stderr if args.scaling_mode == "adaptive" else sys.stdout,
          flush=True)
    exercise(args, directory)
    if not args.keep:
        shutil.rmtree(directory)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
