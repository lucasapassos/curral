#!/usr/bin/env python3
"""Exercise auto lead, confidence and budget with deliberately slow local workers."""

import shlex
import signal

from autoscale_compare import HOLD, check_readiness, checked_records, compare, cost_summary, run_comparison


DELAY = 4
WINDOW = 115
REGULAR = (1, 21, 41, 61, 81)
ARRIVALS = {"fixed": REGULAR, "auto": REGULAR, "irregular": (1, 21, 43.5, 63.5, 86)}
LEADS = {"fixed": 4, "auto": "auto", "irregular": "auto"}


def validate(profile, rows, cost, actions, skipped):
    expected = {
        "fixed": ["demand"] * 3 + ["forecast"] * 3,
        "auto": ["demand"] * 3 + ["forecast"] * 2,
        "irregular": ["demand"] * 5,
    }[profile]
    if len(rows) != 5 or any(row["batch_status"] != 200 for row in rows):
        raise RuntimeError("incomplete workload")
    if [action["reason"] for action in actions] != expected:
        raise RuntimeError(f"unexpected growth sequence for {profile}")
    if (cost["starts"] != len(actions) or cost["stops"] != len(actions)
            or len(cost["boot_seconds"]) != len(actions) or min(cost["boot_seconds"]) < DELAY):
        raise RuntimeError("missing slow boot or incomplete drain")
    if profile == "auto":
        if ([row["ready_before"] for row in rows] != [1, 1, 1, 2, 2]
                or [e["reason"] for e in skipped] != ["budget"] or skipped[0]["at_seconds"] <= 81):
            raise RuntimeError("missing timely prewarm or budget refusal")
    elif any(row["ready_before"] != 1 for row in rows):
        raise RuntimeError("unexpected spare before burst")
    if profile == "irregular" and not any(e["reason"] == "confidence" and e["at_seconds"] < 63.5 for e in skipped):
        raise RuntimeError("inconclusive confidence check")
    for i, action in enumerate(actions):
        due = (ARRIVALS[profile] + (101,))[i]
        elapsed = action["at_seconds"] - due
        if action["reason"] == "demand" and not 0 <= elapsed <= HOLD:
            raise RuntimeError("unexpected reactive timing")
        if action["reason"] == "forecast" and (elapsed >= 0 or
                (profile == "auto" and elapsed + cost["boot_seconds"][i] >= 0)):
            raise RuntimeError("missed forecast window")


def report(profile, log, start, results):
    records, decisions = checked_records(log, start, start + WINDOW)

    def details(record):
        return {"at_seconds": round(record["monotonic"] - start, 3),
                **{key: record[key] for key in ("reason", "forecast_confidence", "forecast_lead_seconds",
                                                "boot_samples", "budget_remaining_seconds") if key in record}}

    actions = [details(e) for e in decisions if e["action"] == "grow"]
    skipped = [details(e) for e in records if e["event"] == "forecast_skipped" and e["pool"] == "batch"
               and start <= e["monotonic"] <= start + WINDOW]
    cost = cost_summary(records, start, start + WINDOW)
    validate(profile, results, cost, actions, skipped)
    if profile == "auto":
        check_readiness(records, start, start + WINDOW, actions, REGULAR)
    return {"profile": profile, "window_seconds": WINDOW, "startup_delay_seconds": DELAY,
            "arrivals_seconds": ARRIVALS[profile], "bursts": results,
            "launches": actions, "skipped": skipped, "extra_worker": cost}


def experiment(args, root):
    # Delay only the fixture workers inside their real scopes. exec preserves
    # the PID used by the supervisor for cgroup verification and shutdown.
    wrapper = root / "slow-curral"
    wrapper.write_text(f'#!/bin/sh\nset -e\nif [ "$1" = worker ]; then sleep {DELAY}; fi\n'
                       f'exec {shlex.quote(args.curral_bin)} "$@"\n')
    wrapper.chmod(0o700)
    args.curral_bin = str(wrapper)
    return compare(args, root, profiles=tuple(ARRIVALS), leads=LEADS, schedules=ARRIVALS,
                   window=WINDOW, summarize=report)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    run_comparison(experiment, __doc__)
