#!/usr/bin/env python3
"""Compare reactive, warm and predictive capacity on private loopback fixtures."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing, contextmanager
from http.client import HTTPException
import json
from pathlib import Path
import shutil
import signal
import subprocess
import sys
from tempfile import mkdtemp
from time import monotonic, sleep

from autoscale_cost import worker_cost
from autoscale_demo import CONFIG, SAMPLE_INTERVAL, SlowConnection, events, finish, fixture, pause
from autoscale_policy import View, read_pools, scrape
from mixed_gateway import SHORT_SQL, query
from run import FIXTURE, HOST, check_ports, executable


PROFILES = ("reactive", "warm", "predictive")
PERIOD = 14
LEAD = 4
HOLD = 3
BURSTS = 5
WINDOW = (BURSTS + 1) * PERIOD
OFFSET = 1


@contextmanager
def controller(args, root, release, profile, port, *, lead=None):
    directory = root / profile
    directory.mkdir()
    config = directory / "pools.json"
    bindings = {**CONFIG, "batch": dict(CONFIG["batch"], warm=int(profile == "warm"))}
    config.write_text(json.dumps(bindings))
    pools = read_pools(bindings)
    log_path = directory / "controller.jsonl"
    state = directory / "state"
    flags = ["--scaling-mode", "adaptive"]
    if profile == "predictive" or lead is not None:
        flags = ["--scaling-mode", "predictive", "--forecast-lead", str(LEAD if lead is None else lead)]
    command = [sys.executable, "-B", FIXTURE / "autoscale.py", "--curral-bin", args.curral_bin,
               "--release", release, "--state", state, "--config", config, "--base-port", str(port),
               "--interval", str(SAMPLE_INTERVAL), "--history-samples", "8", "--up-samples", "4",
               "--down-samples", "8", "--down-utilization", "0", "--cooldown", "1", *flags]
    with log_path.open("w") as log:
        proc = subprocess.Popen(command, stdout=log, start_new_session=True)
    try:
        yield proc, pools, log_path
    finally:
        if proc.poll() is None:
            proc.terminate()
        proc.wait(timeout=190)
    if (proc.returncode or (state / "running").exists()
            or json.loads((state / "workers.json").read_text())["workers"]):
        raise RuntimeError(f"unclean shutdown of {profile}")


def wait_ready(proc, pools, port):
    deadline = monotonic() + 125
    while monotonic() < deadline and proc.poll() is None:
        try:
            view = View.from_samples(scrape(port + 1), pools)
            if all(view.pools[name].capacity == pool.floor and
                   all(view.pressure[w] is False for w in pool.workers[:pool.floor])
                   for name, pool in pools.items()):
                return
        except (HTTPException, ValueError, OSError):
            pass
        sleep(.1)
    raise RuntimeError("controller failed to establish warm floor and telemetry")


def burst(port, pools, keys, due):
    sleep(max(0, due - monotonic()))
    before = View.from_samples(scrape(port + 1), pools)
    if before.pools["interactive"].capacity != 1 or before.pools["batch"].active != 0:
        raise RuntimeError("unclean pool before scheduled burst")
    with closing(SlowConnection(HOST, port, timeout=20)) as connection:
        response = pause(connection, keys["batch-a"])
        sent = monotonic()
        if sent - due > .5:
            raise RuntimeError("arrival drift exceeded half a second")
        with ThreadPoolExecutor(max_workers=2) as executor:
            requests = [executor.submit(query, port, keys, user, SHORT_SQL, 7, sent, sent)
                        for user in ("batch-b", "interactive")]
            sleep(max(0, due + HOLD - monotonic()))
            finish(connection, response)
            batch, interactive = [request.result() for request in requests]
    if interactive["status"] != 200 or batch["status"] not in (200, 503):
        raise RuntimeError("unexpected lookup status during burst")
    return {"ready_before": before.pools["batch"].capacity, "batch_status": batch["status"],
            "batch_ms": round(batch["last_byte_ms"], 3), "interactive_ms": round(interactive["last_byte_ms"], 3),
            "arrival_lag_ms": round((sent - due) * 1000, 3)}


def measure(port, pools, keys, start, *, arrivals=None, window=WINDOW):
    if arrivals is None:
        arrivals = [OFFSET + i * PERIOD for i in range(BURSTS)]
    results = [burst(port, pools, keys, start + offset) for offset in arrivals]
    # Intentionally omit the next scheduled burst. Include any wasted
    # speculative launch and its full drain in the same observation window.
    sleep(max(0, start + window - monotonic()))
    final = View.from_samples(scrape(port + 1), pools)
    if (final.pools["batch"].capacity != pools["batch"].floor
            or final.pools["interactive"].capacity != 1 or any(s.active or s.queued for s in final.pools.values())):
        raise RuntimeError("pool did not settle after omitted burst")
    return results


def cost_summary(records, start, end):
    summary = worker_cost(records, start, end)
    # Lifecycle events delimit first registration and withdrawal. They do
    # not measure brief losses of readiness between those events.
    summary["first_ready_to_drain_seconds"] = summary.pop("ready_seconds")
    return summary


def validate_comparison(profile, results, launches, cost, omitted):
    if len(results) != BURSTS:
        raise RuntimeError("incomplete comparison")
    expected = {"warm": [2] * BURSTS, "predictive": [1, 1, 1, 2, 2], "reactive": [1] * BURSTS}
    if [row["ready_before"] for row in results] != expected[profile]:
        raise RuntimeError(f"inconclusive {profile} comparison: unexpected pre-burst capacity")
    if profile == "warm":
        if launches or cost["allocated_seconds"] != WINDOW:
            raise RuntimeError("warm reserve did not cover the measurement")
        return
    if len(cost["boot_seconds"]) != len(launches):
        raise RuntimeError("extra worker did not reach readiness on every boot")
    reasons = ["demand"] * BURSTS if profile == "reactive" else ["demand"] * 3 + ["forecast"] * 3
    if [item["reason"] for item in launches] != reasons:
        raise RuntimeError(f"inconclusive {profile} growth sequence")
    for index, item in enumerate(launches):
        due = OFFSET + index * PERIOD
        offset = item["at_seconds"] - due
        if item["reason"] == "forecast":
            if not -LEAD - 1 <= offset < 0 or offset + cost["boot_seconds"][index] >= 0:
                raise RuntimeError("forecast missed the target readiness window")
        elif not 0 <= offset <= HOLD:
            raise RuntimeError("reactive launch outside the workload window")
    if profile == "predictive" and (omitted["starts"] != 1 or omitted["stops"] != 1
                                    or omitted["first_ready_to_drain_seconds"] <= 0):
        raise RuntimeError("missing speculative boot and drain during omitted burst")


def checked_records(log, start, end):
    records = events(log)
    if any(e["event"] in ("worker_start_abandoned", "worker_budget_failed", "host_headroom_insufficient",
                          "controller_error", "drain_pending", "forecast_expired") for e in records):
        raise RuntimeError("unhealthy controller during comparison")
    if any(e["event"] == "worker_stopped" and e["status"] != 0 for e in records):
        raise RuntimeError("unexpected worker exit")
    if any(e["event"] == "metrics_unavailable" and start <= e["monotonic"] <= end for e in records):
        raise RuntimeError("inconclusive comparison due to a metrics outage")
    decisions = [e for e in records if e["event"] == "scale_decision" and start <= e["monotonic"] <= end]
    if any(e["pool"] != "batch" or e["worker"] != "batch-2" for e in decisions):
        raise RuntimeError("unexpected pool or worker transition")
    return records, decisions


def check_readiness(records, start, end, launches, targets):
    """Compare actual controller confirmation with the intended arrival."""
    ready = [e["monotonic"] - start for e in records
             if e["event"] == "worker_ready" and e["worker"] == "batch-2" and start <= e["monotonic"] <= end]
    if len(ready) != len(launches) or len(ready) > len(targets):
        raise RuntimeError("unmatched readiness events")
    for at, action, due in zip(ready, launches, targets):
        if action["reason"] == "forecast" and at >= due:
            raise RuntimeError("worker readiness confirmed after forecast target")
        action["ready_at_seconds"] = round(at, 3)


def report(profile, log, start, results):
    end = start + WINDOW
    records, decisions = checked_records(log, start, end)
    launches = [{"at_seconds": round(e["monotonic"] - start, 3), "reason": e["reason"]}
                for e in decisions if e["action"] == "grow"]
    cost = cost_summary(records, start, end)
    if cost["starts"] != len(launches) or cost["starts"] != cost["stops"]:
        raise RuntimeError("unmatched launches or incomplete drain")
    omitted = cost_summary(records, start + OFFSET + BURSTS * PERIOD - LEAD - 1, end)
    validate_comparison(profile, results, launches, cost, omitted)
    check_readiness(records, start, end, launches, [OFFSET + i * PERIOD for i in range(BURSTS + 1)])
    return {"profile": profile, "window_seconds": WINDOW, "period_seconds": PERIOD,
            "hold_seconds": HOLD, "bursts": results, "launches": launches, "extra_worker": cost,
            "omitted_window": omitted}


def compare(args, root, *, profiles=PROFILES, leads=None, schedules=None, window=WINDOW, summarize=report):
    release, keys = fixture(args, root, read_pools(CONFIG))
    ports = [args.base_port + 5 * i for i in range(len(profiles))]
    with ExitStack() as stack:
        nodes = [stack.enter_context(controller(args, root, release, profile, port,
                                                lead=(leads or {}).get(profile)))
                 for profile, port in zip(profiles, ports)]
        for (proc, pools, _), port in zip(nodes, ports):
            wait_ready(proc, pools, port)
        # Stagger the large reads by a multiple of the gateway's two-second
        # polling period. Fractional offsets can bias cold-start latency.
        base = monotonic()
        starts = [base + i * 4 for i in range(len(nodes))]
        with ThreadPoolExecutor(max_workers=len(nodes)) as executor:
            jobs = [executor.submit(measure, port, pools, keys, start,
                                    arrivals=(schedules or {}).get(profile), window=window)
                    for profile, port, (_, pools, _), start in zip(profiles, ports, nodes, starts)]
            results = [job.result() for job in jobs]
        if any(proc.poll() is not None for proc, _, _ in nodes):
            raise RuntimeError("controller exited before shutdown")
    return [summarize(profile, log, start, rows)
            for profile, (_, _, log), start, rows in zip(profiles, nodes, starts, results)]


def run_comparison(experiment, description):
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19860)
    args = parser.parse_args()
    if not 1024 <= args.base_port <= 65521:
        parser.error("need 15 consecutive unprivileged ports")
    check_ports(range(args.base_port, args.base_port + 15))
    args.curral_bin = executable(args.curral_bin)
    root = Path(mkdtemp(prefix="curral-forecast-")).resolve()
    try:
        reports = experiment(args, root)
    except BaseException:
        print(f"Retained private diagnostic directory: {root}", file=sys.stderr)
        raise
    shutil.rmtree(root)
    for record in reports:
        print(json.dumps(record, allow_nan=False))


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    run_comparison(compare, __doc__)
