#!/usr/bin/env python3
"""Manage one isolated Curral cluster and record its local checks."""

import argparse
from datetime import datetime, timezone
import fcntl
import json
import signal
import subprocess
import sys
import time

import deployment
import exercises
import runtime
from runtime import RESULTS, STATE, check


def report():
    journal = RESULTS / "events.jsonl"
    check(journal.exists(), "No lab events recorded yet")
    events = [json.loads(line) for line in journal.read_text().splitlines()]
    lines = ["# Curral deployment rehearsal", "",
             "Local synthetic traffic on a shared machine. Each row records one command attempt.",
             "", "| UTC | Command | Result | Seconds | Evidence |", "|---|---|---|---:|---|"]
    for event in events:
        evidence = json.dumps(event.get("evidence") or {}, ensure_ascii=False).replace("|", "&#124;")
        lines.append(f'| {event["utc"]} | lab-{event["action"]} | {event["status"]} | '
                     f'{event["elapsed_s"]} | `{evidence}` |')
    path = RESULTS / "report.md"
    path.write_text("\n".join(lines) + "\n")
    print(path.read_text())
    print(f"Report saved to {path}")


def dispatch(action):
    if action == "burst-replay":
        import burst_replay
        return burst_replay.exercise()
    if action in ("tools", "up", "down"):
        return getattr(runtime, action)()
    runtime.verify()
    if action == "profile":
        import init_profile
        return init_profile.exercise()
    if action in ("seed", "deploy", "status", "uninstall"):
        return getattr(deployment, action)()
    if action in ("smoke", "coordination", "storage", "observe", "manual", "service"):
        return getattr(exercises, action)()
    if action in ("quorum", "matrix"):
        return getattr(exercises, action)()
    if action == "recurring":
        import recurring
        return recurring.exercise()
    if action == "node-loss":
        import node_loss
        return node_loss.exercise()
    if action == "failures":
        import failures
        return failures.exercise()
    if action == "gateway-recovery":
        import failures
        return failures.gateway_recovery()
    if action == "pressure":
        import pressure
        return pressure.exercise()
    if action == "capacity":
        import cluster_capacity
        return cluster_capacity.exercise()
    if action == "ha":
        import ha
        return ha.exercise()
    if action == "admin":
        import admin
        return admin.exercise()
    if action == "arrivals":
        return exercises.service(arrivals=True)
    if action in ("benchmark", "stability", "burst"):
        return exercises.load(compare=action == "benchmark", burst=action == "burst")
    if action in ("access", "partition"):
        from access import access
        return access(partition=action == "partition")
    if action == "certificates":
        from certificates import rotate
        return rotate()
    if action == "data":
        from dataset import rehearse
        return rehearse()
    from drills import chaos, peer, recovery, reinstall, upgrade
    return {"peer": peer, "chaos": chaos, "recovery": recovery, "reinstall": reinstall, "upgrade": upgrade}[action]()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=(
        "tools up seed profile deploy status smoke quorum failures gateway-recovery node-loss partition pressure matrix capacity burst-replay recurring peer ha admin coordination benchmark burst service arrivals manual stability storage data observe "
        "certificates access upgrade recovery chaos uninstall reinstall report down").split())
    action = parser.parse_args().action
    runtime.configure()
    with (STATE / "lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError("Another command is using this lab instance") from None
        if action == "report":
            return report()
        event = {"utc": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                 "action": action, "status": "failed"}
        started = time.monotonic()
        print(f"lab-{action}  {STATE}")
        try:
            result = dispatch(action)
            if result:
                print(json.dumps(result, indent=2))
                event["evidence"] = result
            event["status"] = "ok"
        finally:
            event["elapsed_s"] = round(time.monotonic() - started, 3)
            with (RESULTS / "events.jsonl").open("a") as log:
                log.write(json.dumps(event, allow_nan=False) + "\n")
            print(f'{action} {event["status"]} in {event["elapsed_s"]}s')


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        main()
    except KeyboardInterrupt:
        sys.exit("Lab interrupted")
    except subprocess.TimeoutExpired:
        sys.exit("Lab operation timed out. Check make lab-status")
    except (RuntimeError, OSError, ValueError) as exc:
        sys.exit(f"Lab error: {exc}")
