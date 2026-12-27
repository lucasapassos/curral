"""Offline review of a fixed M5 external ingress matrix."""

import argparse
import json
import math
from pathlib import Path
from statistics import median
import sys


OBJECTIVES = {"interactive": (250, .99), "batch": (3000, .95)}
SETTINGS = ("arrival_window_seconds", "client_max_inflight_per_class",
            "client_timeout_seconds", "batch_join_rows", "gateway_hourly", "worker_hourly")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), "duplicate JSON key")
    return obj


def decode(text):
    return json.loads(text, object_pairs_hook=unique, parse_constant=reject_constant)


def reject_constant(value):
    raise ValueError("non-finite JSON constant")


def number(value, minimum=0, maximum=math.inf):
    require(type(value) in (int, float) and math.isfinite(value)
            and minimum <= value <= maximum, "invalid measurement")
    return value


def integer(value, minimum=0, maximum=math.inf):
    require(type(value) is int and minimum <= value <= maximum, "invalid count")
    return value


def matches(value, expected):
    require(math.isclose(number(value), expected, rel_tol=1e-12), "inconsistent derived metric")


def rates(values):
    require(isinstance(values, dict) and values.keys() == OBJECTIVES.keys(), "invalid rate pair")
    for rate in values.values():
        require(number(rate, 0, 10000) > 0, "zero arrival rate")
    return values


def class_result(cls, row, rate, window, elapsed):
    deadline, target = OBJECTIVES[cls]
    require(row["deadline_ms"] == deadline and row["min_success_fraction"] == target,
            "changed M5 objective")
    count = integer(row["scheduled"], 1)
    expected = math.ceil(rate * window)
    if expected and (expected - 1) / rate >= window:
        expected -= 1
    require(count == expected, "wrong scheduled count")
    valid = integer(row["valid"], 0, count)
    on_time = integer(row["valid_in_deadline"], 0, valid)
    outcomes, statuses = row["outcomes"], row["http_statuses"]
    require(set(outcomes) <= {"valid", "invalid", "rejected", "http_error", "timeout",
                              "transport_error", "client_saturated", "scheduler_miss"}
            and sum(integer(v, 1) for v in outcomes.values()) == count
            and outcomes.get("valid", 0) == valid, "inconsistent outcomes")
    misses = outcomes.get("client_saturated", 0) + outcomes.get("scheduler_miss", 0)
    require(all(len(k) == 3 and k.isascii() and k.isdigit() and 100 <= int(k) <= 599 for k in statuses)
            and valid + outcomes.get("rejected", 0) + outcomes.get("http_error", 0)
            <= sum(integer(v, 1) for v in statuses.values()) <= count - misses
            and statuses.get("200", 0) >= valid
            and sum(statuses.values()) - statuses.get("200", 0)
            >= outcomes.get("rejected", 0) + outcomes.get("http_error", 0)
            and statuses.get("429", 0) + statuses.get("503", 0) >= outcomes.get("rejected", 0),
            "inconsistent HTTP statuses")
    fraction = on_time / count
    matches(row["success_fraction"], fraction)
    matches(row["valid_per_second"], valid / elapsed)
    require(row["meets_objective"] is (fraction >= target), "wrong objective flag")
    for q in (95, 99):
        total, first = row[f"valid_total_p{q}_ms"], row[f"valid_first_byte_p{q}_ms"]
        if valid:
            require(number(first) <= number(total)
                    and (total <= deadline) == (on_time >= math.ceil(valid * (q / 100))),
                    "inconsistent latency percentile")
        else:
            require(total is None and first is None, "unexpected latency")
    if valid:
        for key in ("valid_total", "valid_first_byte"):
            require(row[key + "_p95_ms"] <= row[key + "_p99_ms"], "unordered percentiles")
    lag = row["client_send_lag_p99_ms"]
    if count > misses:
        number(lag)
    else:
        require(lag is None, "unexpected client lag")
    return dict(row, on_time_per_second=on_time / elapsed)


def step_result(row, pair, settings, workers):
    require(rates(row["arrival_rps"]) == pair and row["classes"].keys() == OBJECTIVES.keys(),
            "changed load matrix")
    window = number(row["arrival_window_seconds"], 0, 300)
    require(window > 0 and row["process_samples"] == {}, "invalid external window")
    integer(row["client_max_inflight_per_class"], 1, 256)
    integer(row["batch_join_rows"], 1, 5000)
    number(row["client_timeout_seconds"], 3, 60)
    gateway = number(row["gateway_hourly"], 0, 1e12)
    worker = number(row["worker_hourly"], 0, 1e12)
    for key in SETTINGS:
        require(settings.setdefault(key, row[key]) == row[key], "changed " + key)
    elapsed = number(row["observed_seconds"], window)
    classes = {c: class_result(c, row["classes"][c], pair[c], window, elapsed)
               for c in OBJECTIVES}
    require(sum(c["scheduled"] for c in classes.values()) <= 100000, "too many arrivals")
    valid = sum(c["valid"] for c in classes.values())
    matches(row["valid_per_second"], valid / elapsed)
    cost = row["currency_per_1000_valid"]
    if valid:
        matches(cost, (gateway + workers * worker) * (elapsed / 3600) * (1000 / valid))
    else:
        require(cost is None, "unexpected cost with zero valid replies")
    return {"repetition": row["repetition"], "classes": classes, "observed_seconds": elapsed,
            "joint_pass": all(c["meets_objective"] for c in classes.values()),
            "valid_per_second": valid / elapsed, "currency_per_1000_valid": cost,
            "on_time_per_second": sum(c["valid_in_deadline"] for c in classes.values()) / elapsed}


def scan(path, n, pairs, repetitions, settings):
    steps = [{"arrival_rps": pair, "runs": []} for pair in pairs]
    with path.open(encoding="utf-8") as lines:
        def event(name):
            line = next(lines, None)
            require(line is not None, "truncated file")
            row = decode(line)
            require(row["event"] == name and row["mode"] == "external", "unexpected event")
            counts = row["workers_by_class"]
            require(counts.keys() == OBJECTIVES.keys()
                    and all(integer(v) == n for v in counts.values()), "wrong topology")
            return row

        for rep in range(1, repetitions + 1):
            first = event("first_queries")
            probes = first["first_query_by_class"]
            require(integer(first["repetition"]) == rep and probes.keys() == OBJECTIVES.keys(),
                    "wrong probe sequence")
            for probe in probes.values():
                require(number(probe["first_byte_ms"]) <= number(probe["complete_ms"]), "bad probe")
            for index, step in enumerate(steps, 1):
                row = event("load_step")
                require(integer(row["step"]) == index and integer(row["repetition"]) == rep,
                        "wrong step sequence")
                step["runs"].append(step_result(row, step["arrival_rps"], settings, 2 * n))
        summary = event("capacity_summary")
        require(integer(summary["repetitions"]) == repetitions and next(lines, None) is None,
                "unexpected repetition count or trailing data")

    highest = None
    for index, step in enumerate(steps, 1):
        step["passes_every_run"] = all(r["joint_pass"] for r in step["runs"])
        if step["passes_every_run"]:
            highest = index
            for metric in ("valid_per_second", "on_time_per_second", "currency_per_1000_valid"):
                step["median_" + metric] = median(r[metric] for r in step["runs"])
    reported = summary["highest_joint_step_passing_every_run"]
    offered = summary["highest_joint_arrival_rps"]
    if highest is None:
        require(reported is None and offered is None, "false capacity summary")
    else:
        require(integer(reported) == highest and rates(offered) == pairs[highest - 1],
                "wrong capacity summary")
    return {"highest_joint_step": highest, "steps": steps}


def label(value):
    require(isinstance(value, str) and value and value.strip() == value, "missing placement ID")
    return value


def placement(stage, n, driver):
    label(stage["namespace"])
    nodes, pools = stage["nodes"], stage["workers"]
    require(pools.keys() == OBJECTIVES.keys(), "missing pool")
    used, names = set(), set()
    independent = True
    for pool in pools.values():
        require(len(pool) == n and not names.intersection(pool), "wrong worker mapping")
        hosts = set()
        for pod, node in pool.items():
            names.add(label(pod))
            used.add(label(node))
            hosts.add(label(nodes[node]))
        independent &= len(hosts) == n
    require(used == nodes.keys(), "unmapped worker node")
    hosts = set(nodes.values())
    if len(hosts) == 1 and len(nodes) > 1:
        return "simulated_single_host"
    if not independent or len(hosts) != len(nodes) or driver in hosts:
        return "shared_hosts"
    return "single_worker_host" if len(hosts) == 1 else "independent_hosts"


def summarize(metadata):
    plan = decode(metadata.read_text(encoding="utf-8"))
    maximum = integer(plan["max_per_class"], 2, 512)
    repetitions = integer(plan["repetitions"], 2, 20)
    pairs = plan["steps"]
    require(isinstance(pairs, list) and 2 <= len(pairs) <= 32, "invalid steps")
    for i, pair in enumerate(pairs):
        rates(pair)
        if i:
            previous = pairs[i - 1]
            require(previous != pair and all(pair[c] >= previous[c] for c in OBJECTIVES),
                    "steps must increase")
    driver = label(plan["driver_host"])
    require(isinstance(plan["stages"], list) and len(plan["stages"]) == maximum,
            "incomplete stage matrix")
    settings, stages, files, node_hosts = {}, [], set(), {}
    for n, stage in enumerate(plan["stages"], 1):
        require(integer(stage["per_class"]) == n, "expected consecutive stages from one")
        topology = placement(stage, n, driver)
        for node, host in stage["nodes"].items():
            require(node_hosts.setdefault(node, host) == host, "node changed physical host")
        results = {}
        for key, matrix, reps in (("load", pairs, repetitions), ("recovery", pairs[:1], 1)):
            path = (metadata.parent / label(stage[key])).resolve()
            stat = path.stat()
            identity = stat.st_dev, stat.st_ino
            require(identity not in files, "reused run file")
            files.add(identity)
            try:
                results[key] = scan(path, n, matrix, reps, settings)
            except (ValueError, KeyError, TypeError, AttributeError) as exc:
                raise ValueError(f"stage {n} {key}: {exc}") from exc
        recovery = results["recovery"]["steps"][0]["runs"][0]
        seconds = number(stage["recovery_elapsed_seconds"], recovery["observed_seconds"])
        stages.append({"per_class": n, "placement": topology, "namespace": stage["namespace"],
                       "nodes": stage["nodes"], "workers": stage["workers"], **results["load"],
                       "recovery": recovery, "recovery_elapsed_seconds": seconds})
    reasons = []
    for stage in stages:
        if stage["placement"] in ("shared_hosts", "simulated_single_host"):
            reasons.append("shared placement")
        if not stage["steps"][0]["passes_every_run"] or not stage["recovery"]["joint_pass"]:
            reasons.append("baseline or recovery missed objectives")
        for step in stage["steps"] + [{"runs": [stage["recovery"]]}]:
            for run in step["runs"]:
                if any({"invalid", "scheduler_miss", "client_saturated"} & c["outcomes"].keys()
                       for c in run["classes"].values()):
                    reasons.append("invalid response or driver limitation")
    if (stages[-1]["highest_joint_step"] or 0) <= (stages[0]["highest_joint_step"] or 0):
        reasons.append("no higher sustained joint step at N")
    return {"scope": "external_load_only", "currency": label(plan["currency"]),
            "driver_host": driver, "settings": settings, "stages": stages,
            "load_gate_failures": sorted(set(reasons))}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("metadata", type=Path)
    args = parser.parse_args(argv)
    try:
        report = summarize(args.metadata)
        print(json.dumps(report, allow_nan=False, indent=2))
    except (OSError, ValueError, TypeError, KeyError, AttributeError, OverflowError, RecursionError) as exc:
        print(f"Invalid evidence: {exc}", file=sys.stderr)
        return 2
    return int(bool(report["load_gate_failures"]))


if __name__ == "__main__":
    sys.exit(main())
