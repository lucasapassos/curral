"""Compare independently installed Kubernetes profiles with the same scheduled arrivals."""

from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
import re
import sys
import time

from autoscale_policy import count, scrape
from deployment import GATEWAYS, deploy, idle, uninstall, validate
from drills import audit_location, fingerprint
from exercises import window
from failures import memory_profile
from runtime import CommandError, FIXTURE, LAB, NS, RESULTS, check, forward, images, isolated_shards, k, name, run, save, until


# Each dedicated shard needs one worker per class. Compare overflow at the
# same fixed size before changing how much capacity the operator provisions.
PROFILES = {
    "single": dict(replicas=1, peer=False, predictive=False),
    "fixed": dict(peer=False, predictive=False, hold=True),
    "overflow": dict(peer=True, predictive=False, hold=True),
    "reactive": dict(peer=True, predictive=False),
    "warm": dict(peer=True, predictive=False, floor=2),
    "predictive": dict(peer=True, predictive=True),
}


def resources():
    records = {}
    for index in range(1, 5 if isolated_shards() else 4):
        suffix = "worker" if index == 1 else f"worker{index}"
        endpoint = f"/api/v1/nodes/{name()}-{suffix}/proxy/stats/summary"
        data = json.loads(k("get", "--raw", endpoint, timeout=8))
        for row in data["pods"]:
            ref = row["podRef"]
            if ref["namespace"] != NS or not re.fullmatch(
                    r"curral-(?:quota-0|[01]-(?:gateway|batch|interactive)-[01])", ref["name"]):
                continue
            cpu = row.get("cpu", {}).get("usageCoreNanoSeconds")
            memory = row.get("memory", {}).get("workingSetBytes")
            if cpu is not None and memory:
                records[ref["uid"]] = cpu, memory
    return records


def resource_summary(samples):
    # Counter deltas need two observations of the same Pod. Newly provisioned
    # or withdrawn Pods can be present for only part of the sampling window.
    last = {}
    cpu = peak = 0
    for sample in samples:
        peak = max(peak, sum(mem for _, mem in sample.values()))
        for uid, (value, _) in sample.items():
            cpu += max(0, value - last.get(uid, value))
            last[uid] = value
    check(peak > 0 and cpu > 0, "No usable kubelet CPU and memory observations")
    return {"cpu_s": round(cpu / 1e9, 4), "peak_working_set_bytes": peak,
            "sampled_pods": len(last), "resource_samples": len(samples)}


def gauges(ports):
    readings = [scrape(port) for port in ports]
    return {key: sum(count(row, key) for row in readings)
            for key in ("capacity", "peer_accepted_total", "peer_local_saturated_total",
                        'active{class="interactive"}', 'active{class="batch"}',
                        'queued{class="interactive"}', 'queued{class="batch"}')}


def distribution(locations):
    counts = Counter()
    for node, path, start in locations:
        # Use byte offsets in private, append-only gateway audits. Never put
        # complete records, user names or SQL into the benchmark report.
        end = int(run("podman", "exec", node, "stat", "-c", "%s", path))
        check(0 <= end - start <= 64 << 20, "Unexpected audit growth or rollover")
        lines = run("podman", "exec", node, "tail", "-c", f"+{start + 1}", path)
        for line in lines.splitlines():
            event = json.loads(line)
            worker = event.get("worker_id")
            if worker and event.get("decided_by") == "gateway" and event["status"] == 200:
                check(re.fullmatch(r"curral-[01]-(?:interactive|batch)-[01]", worker),
                      "Unexpected audit worker")
                counts[worker] += 1
    return dict(counts)


def decisions(gateways):
    events = []
    for pod in gateways:
        for line in k("logs", pod, "-c", "operator", "--tail=300").splitlines():
            entry = json.loads(line)
            if entry["event"] in ("ready", "scale", "decision"):
                events.append({"gateway": pod, **{key: entry[key] for key in
                               ("event", "pool", "action", "reason", "replicas", "seconds") if key in entry}})
    return events


def profile(label, opts, seconds, rounds, rates):
    gateways = GATEWAYS[:opts.get("replicas", 2)]
    minimum = 2 * len(gateways) * opts.get("floor", 1)
    ceiling = minimum if opts.get("hold") else 4 * len(gateways)
    print(f"Measuring {label} ({minimum}–{ceiling} workers)", flush=True)
    uninstall()
    deploy(**opts)
    idle(gateways)
    locations = []
    for pod in gateways:
        node, path = audit_location(pod)
        locations.append((node, path, int(run("podman", "exec", node, "stat", "-c", "%s", path))))
    samples, measurements, reports = [], [], []
    with ExitStack() as stack, ThreadPoolExecutor(max_workers=1) as pool:
        ports = [stack.enter_context(forward(pod, 9090))[0] for pod in gateways]
        until(lambda: gauges(ports)["capacity"] == minimum, "initial worker capacity", 90)
        initial = gauges(ports)
        measurements.append(resources())
        started = time.monotonic()
        for index in range(rounds):
            target = RESULTS / f"capacity-{label}-{index + 1}.json"
            target.unlink(missing_ok=True)
            task = pool.submit(run, sys.executable, "-B", LAB / "load/service.py", "--directory", FIXTURE,
                               "--output", target, "--image", images()[1], "--seconds", seconds,
                               "--arrivals", *rates, timeout=seconds + 360)
            while not task.done():
                samples.append((time.time(), gauges(ports)))
                if len(samples) % 4 == 0:
                    measurements.append(resources())
                time.sleep(.5)
            try:
                task.result()
            except CommandError as exc:
                # A failed SLO still provides a valid measurement. Transport,
                # resource cleanup and setup errors must abort the experiment.
                if exc.code != 1 or not target.exists() or json.loads(target.read_text())["ok"]:
                    raise
            reports.append(json.loads(target.read_text()))
        elapsed = time.monotonic() - started
        measurements.append(resources())
        final = gauges(ports)
        # The ephemeral driver and the controller share the host clock.
        # Exclude Pod scheduling and teardown from utilization estimates.
        windows = [(r["load_start_unix"], r["load_start_unix"] + r["elapsed_s"]) for r in reports]
        samples = [row for ts, row in samples if any(start <= ts <= end for start, end in windows)]
        check(samples, "No metric observations overlapped the load window")
        peak = max(row["capacity"] for row in samples)
        check(minimum <= peak <= ceiling, "Capacity outside configured range")
        idle(gateways)
        counts = distribution(locations)
        valid = sum(cls["valid"] for r in reports for cls in r["classes"].values())
        check(sum(counts.values()) == valid, "Worker audit counts differ from validated responses")
        quiet = time.monotonic()
        until(lambda: gauges(ports)["capacity"] == minimum, "automatic capacity reduction", 180)
        reduction = round(time.monotonic() - quiet, 3) if final["capacity"] > minimum else None
    idle_slots = sum(r["capacity"] - r['active{class="interactive"}'] - r['active{class="batch"}']
                     for r in samples)
    return {"gateways": len(gateways), "min_workers": minimum, "max_workers": ceiling,
            "load_s": round(sum(r["elapsed_s"] for r in reports), 3), "load_samples": len(samples),
            "peak_workers": peak, "observation_s": round(elapsed, 3),
            "idle_sample_fraction": round(idle_slots / sum(r["capacity"] for r in samples), 4),
            "peak_queue": max(r['queued{class="interactive"}'] + r['queued{class="batch"}'] for r in samples),
            "scale_in_wait_s": reduction, "operator": decisions(gateways),
            "accepted_overflow": final["peer_accepted_total"] - initial["peer_accepted_total"],
            "local_full": final["peer_local_saturated_total"] - initial["peer_local_saturated_total"],
            "by_worker": counts, "rounds": reports, **resource_summary(measurements)}


def exercise():
    seconds, rounds, rates = window()
    check(sum(rates) * seconds * rounds <= 20000, "Expected at most 20000 arrivals per Kubernetes profile")
    check(k("get", "certificate", "lab-ingress", "--ignore-not-found", "-o", "name"),
          "Run make lab-certificates first")
    memory_profile()
    validate()
    idle()
    original = fingerprint()
    path = RESULTS / "capacity.json"
    report = {"seconds": seconds, "rounds": rounds, "rates": rates, "profiles": {}, "ok": False}
    save(path, report)
    try:
        for label, opts in PROFILES.items():
            report["profiles"][label] = profile(label, opts, seconds, rounds, rates)
            save(path, report)
    finally:
        # The final profile is the original default. Restore it on interruption
        # too, after the operator has drained admitted work.
        if "predictive" not in report["profiles"]:
            uninstall()
            deploy()
    validate()
    memory_profile()
    check(fingerprint() == original, "Audit lost across reinstallations")
    report["ok"] = all(row["ok"] for item in report["profiles"].values() for row in item["rounds"])
    save(path, report)
    check(report["ok"], f"Arrival targets missed, see {path}")
    return {"profiles": list(PROFILES), "rounds": rounds, "report": path.name,
            "default_restored": True, "audit_preserved": True}
