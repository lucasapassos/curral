#!/usr/bin/env python3
"""Compare off, shadow and affinity routing on one local DuckDB snapshot."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from dataclasses import dataclass
import hashlib
from http.client import HTTPConnection
import json
from pathlib import Path
import re
import signal
from tempfile import TemporaryDirectory
from time import monotonic, sleep

from compare_gateway import certificates, tls, wait_private
from horizontal_load import emit
from horizontal_local import fixture
from mixed_gateway import CLASSES, digest, heavy_workload, metrics, percentiles, read_audit
from run import HOST, check_ports, executable, show_log, start, stop, wait_ready


MODES = ("off", "shadow", "affinity")
HISTORIES = ("cold", "trained")
STABLE_ROUNDS = 20
POOLS = {f"{cls}-{index}": cls for cls in CLASSES for index in (1, 2)}
IDENTITIES = {"interactive": "interactive", "batch": "batch-a"}
DECISIONS = ("cold", "unstable", "same", "would_change", "changed", "blocked")
COST_DECISIONS = ("insufficient", "keep", "would_change")
TARGET_SQL = (
    "SELECT CAST(sum((a.id * b.id) % 97) AS BIGINT) AS n "
    "FROM scale.main.samples a CROSS JOIN scale.main.samples b WHERE a.id < $1 AND b.id < 64"
)
GAP_SQL = "SELECT amount AS n FROM scale.main.samples WHERE id = $1"
NOVEL_SQL = "SELECT CAST(count(*) AS BIGINT) AS n FROM scale.main.samples WHERE id < $1"
STABLE_SQL = "SELECT CAST(sum(amount) AS BIGINT) AS n FROM scale.main.samples WHERE id < $1"
ROUTING = re.compile(r'curral_gateway_routing_total\{class="(interactive|batch)",decision="(' +
                     "|".join(DECISIONS) + r')"\}')
OBSERVATIONS = re.compile(r'curral_gateway_routing_observations_total\{class="(interactive|batch)"\}')
COST_ROUTING = re.compile(r'curral_gateway_routing_cost_shadow_total\{class="(interactive|batch)",decision="(' +
                          "|".join(COST_DECISIONS) + r')"\}')


@dataclass(frozen=True)
class Probe:
    cost: str
    sql: str
    parameter: int
    expected: int


@dataclass(frozen=True)
class Request:
    cls: str
    probe: Probe
    request_id: str
    latency_ms: float


def workload(training, samples, history):
    narrow = Probe("narrow", TARGET_SQL, 8, sum((a * b) % 97 for a in range(8) for b in range(64)))
    broad = Probe("broad", TARGET_SQL, 100_000, heavy_workload(64)[1])
    gap = Probe("control", GAP_SQL, 7, 7)
    novel = Probe("novel", NOVEL_SQL, 8, 8)
    stable = Probe("stable", STABLE_SQL, 8, 28)
    phases = {"primer": [gap, gap]}
    if history == "trained":
        # With idle single-slot workers the intervening control uses the other
        # replica. End on the target so the next normal grant rotates away.
        phases["training"] = [narrow, gap] * (training - 1) + [narrow]
    phases.update(first=[narrow], skew=[broad, narrow] * samples, novel=[novel], stable=[stable] * STABLE_ROUNDS)
    return phases


def request(port, token, cls, probe):
    payload = json.dumps({"sql": probe.sql, "params": [probe.parameter], "format": "json", "database": "scale"})
    connection = HTTPConnection(HOST, port, timeout=5)
    arrived = monotonic()
    try:
        connection.request("POST", "/v1/query", payload, headers={
            "Authorization": "Bearer " + token, "Content-Type": "application/json",
        })
        response = connection.getresponse()
        request_id = response.getheader("X-Request-Id")
        if response.status != 200 or not request_id:
            raise RuntimeError(f"{cls} {probe.cost} failed: HTTP {response.status}, request ID {request_id!r}")
        body = response.read(65537)
        latency = (monotonic() - arrived) * 1000
        if len(body) > 65536:
            raise RuntimeError("unexpectedly large scalar response")
        result = json.loads(body)
        rows = result.get("data")
        if (type(result.get("row_count")) is not int or result["row_count"] != 1 or result.get("error") or
                rows != [{"n": probe.expected}] or type(rows[0]["n"]) is not int):
            raise RuntimeError(f"incorrect scalar result for {cls} {probe.cost}, request ID {request_id}")
        return Request(cls, probe, request_id, latency)
    finally:
        connection.close()


def wait_metrics(port, condition):
    deadline = monotonic() + 5
    while monotonic() < deadline:
        values = metrics(port)
        if condition(values):
            return values
        sleep(0.01)
    raise RuntimeError("gateway counters did not settle")


def run_phases(args, tokens, metrics_port, history):
    reports = {}
    counts = {cls: f'curral_gateway_requests_total{{class="{cls}",status="200"}}' for cls in CLASSES}
    finished = 0
    before = metrics(metrics_port)
    with ThreadPoolExecutor(max_workers=len(CLASSES)) as clients:
        for phase, probes in workload(args.training, args.samples, history).items():
            requests = []
            started = monotonic()
            for probe in probes:
                futures = [clients.submit(request, args.base_port, tokens[cls], cls, probe) for cls in CLASSES]
                requests.extend(future.result() for future in futures)
                finished += 1
                # A public body can arrive before the private trailer and the
                # request completion counter. Keep per-class grants serial.
                after = wait_metrics(metrics_port, lambda values: all(
                    values.get(counts[cls], 0) == finished and values.get(f'curral_gateway_active{{class="{cls}"}}') == 0
                    for cls in CLASSES
                ))
            reports[phase] = (requests, monotonic() - started, routing_delta(before, after))
            before = after
    return reports


def routing_counts(values):
    result = {cls: {"observations": 0, "decisions": dict.fromkeys(DECISIONS, 0),
                    "cost_shadow": dict.fromkeys(COST_DECISIONS, 0)} for cls in CLASSES}
    for name, value in values.items():
        if not name.startswith(("curral_gateway_routing_total", "curral_gateway_routing_observations_total",
                                "curral_gateway_routing_cost_shadow_total")):
            continue
        decision = ROUTING.fullmatch(name)
        observation = OBSERVATIONS.fullmatch(name)
        cost = COST_ROUTING.fullmatch(name)
        if not (decision or observation or cost) or not (0 <= value < 2**53 and value == int(value)):
            raise RuntimeError(f"invalid routing counter {name}")
        if decision:
            cls, label = decision.groups()
            result[cls]["decisions"][label] = int(value)
        elif cost:
            cls, label = cost.groups()
            result[cls]["cost_shadow"][label] = int(value)
        else:
            result[observation[1]]["observations"] = int(value)
    return result


def routing_delta(before, after):
    previous, current = routing_counts(before), routing_counts(after)
    for cls in CLASSES:
        current[cls]["observations"] -= previous[cls]["observations"]
        for group in ("decisions", "cost_shadow"):
            for label in current[cls][group]:
                current[cls][group][label] -= previous[cls][group][label]
        if min(current[cls]["observations"], *current[cls]["decisions"].values(),
               *current[cls]["cost_shadow"].values()) < 0:
            raise RuntimeError(f"routing counter reset for {cls}")
    return current


def validate_routing(mode, history, phase, per_class, rounds):
    for cls, counters in per_class.items():
        decisions = counters["decisions"]
        expected = 0 if mode == "off" else rounds
        cost = counters["cost_shadow"]
        if counters["observations"] != expected or sum(decisions.values()) != expected or sum(cost.values()) != expected:
            raise RuntimeError(f"{mode} {history} {phase} {cls}: unexpected routing counts {counters}")
        impossible = "would_change" if mode == "affinity" else "changed"
        if decisions[impossible]:
            raise RuntimeError(f"{mode} reported {impossible} for {cls}")
        if mode == "off":
            continue
        if phase == "stable" and not (cost["keep"] or cost["would_change"]):
            raise RuntimeError(f"{mode} {history} {cls}: stable phase never compared worker costs")
        if phase == "novel" or (phase == "first" and history == "cold"):
            expected_decision = "cold"
        elif phase == "first":
            expected_decision = "would_change" if mode == "shadow" else "changed"
        else:
            continue
        if decisions[expected_decision] != 1:
            raise RuntimeError(f"{mode} {history} {phase} {cls}: expected {expected_decision}, got {decisions}")


def verify_audits(gateway, nodes, requests):
    def add(records, event):
        key = event.get("request_id")
        if not key or key in records or "params" in event or "parameters" in event:
            raise RuntimeError("invalid, duplicate or unsafe audit record")
        records[key] = event

    dispatches, executions = {}, {}
    for event in read_audit(gateway, "dispatch"):
        add(dispatches, event)
    for name, node in nodes.items():
        for event in read_audit(node, "query"):
            if event.get("worker_id") != name:
                raise RuntimeError(f"unexpected execution worker ID in {name} audit")
            add(executions, event)
    ids = {req.request_id for req in requests}
    if len(ids) != len(requests) or ids != dispatches.keys() or ids != executions.keys():
        raise RuntimeError("client, dispatch and execution request IDs disagree")
    workers, revisions, instances = {}, set(), {}
    for req in requests:
        gateway_event, worker_event = dispatches[req.request_id], executions[req.request_id]
        worker = worker_event["worker_id"]
        revision = worker_event.get("cluster_revision")
        instance = worker_event.get("worker_instance")
        if not revision or not instance or POOLS.get(worker) != req.cls:
            raise RuntimeError(f"execution outside the fixture pool or revision for {req.request_id}")
        for event in (gateway_event, worker_event):
            actual = tuple(event.get(field) for field in ("user", "workload_class", "sql_sha256", "status",
                                                          "worker_id", "worker_instance", "cluster_revision"))
            expected = (IDENTITIES[req.cls], req.cls, digest(req.probe.sql), 200, worker, instance, revision)
            if actual != expected:
                raise RuntimeError(f"query and audit disagree for {req.request_id}")
        if worker_event.get("rows") != 1:
            raise RuntimeError(f"unexpected worker row count for {req.request_id}")
        if instances.setdefault(worker, instance) != instance:
            raise RuntimeError(f"worker {worker} changed instances during the trial")
        revisions.add(revision)
        workers[req.request_id] = worker
    if len(revisions) != 1:
        raise RuntimeError("trial used multiple revisions")
    return workers, revisions.pop()


def summarize(requests, elapsed, workers):
    classes = {}
    for cls in CLASSES:
        completed = [req for req in requests if req.cls == cls]
        costs = sorted({req.probe.cost for req in completed})
        distribution = Counter(workers[req.request_id] for req in completed)
        classes[cls] = {
            "completed": len(completed), "valid_per_second": len(completed) / elapsed,
            "latency_ms": percentiles([req.latency_ms for req in completed]),
            "by_cost": {cost: percentiles([req.latency_ms for req in completed if req.probe.cost == cost])
                        for cost in costs},
            "workers": {name: distribution[name] for name in POOLS if POOLS[name] == cls},
        }
    return classes


def trial(args, root, common, tokens, mode, history, repetition):
    directory = root / f"{repetition}-{mode}-{history}"
    nodes = {name: directory / name for name in POOLS}
    gateway = directory / "gateway"
    children = {}
    metrics_port = args.base_port + 1
    try:
        with ExitStack() as cleanup:
            cleanup.callback(stop, children.values(), 10)
            origins = []
            for index, (name, node) in enumerate(nodes.items(), 2):
                port = args.base_port + index
                children[node] = start([args.curral_bin, "worker", *common, *tls(root, "worker"),
                                        "--listen", f"{HOST}:{port}", "--worker-id", name,
                                        "--gateway-name", "gateway.test", "--max-concurrency", "1"], node)
                origins.extend(("--worker", f"{name}=https://localhost:{port}"))
            for index, node in enumerate(nodes.values(), 2):
                wait_private(children[node], args.base_port + index, timeout=15)
            proxy = start([args.curral_bin, "gateway", *common, *tls(root, "gateway"), *origins,
                           "--listen", f"{HOST}:{args.base_port}", "--metrics-listen", f"{HOST}:{metrics_port}",
                           "--routing-mode", mode], gateway)
            cleanup.callback(stop, [proxy], 10)
            wait_ready([(args.base_port, "/readyz"), (metrics_port, "/metrics")],
                       {**children, gateway: proxy}, lambda: False, timeout=15)
            wait_metrics(metrics_port, lambda values: values.get("curral_gateway_ready_workers") == len(nodes))
            phases = run_phases(args, tokens, metrics_port, history)
        if any(child.returncode for child in (*children.values(), proxy)):
            raise RuntimeError("unclean cluster shutdown")
        all_requests = [req for requests, _, _ in phases.values() for req in requests]
        workers, revision = verify_audits(gateway, nodes, all_requests)
    except Exception:
        for node in (*nodes.values(), gateway):
            if (node / "process.log").is_file():
                show_log(node)
        raise

    reports = {}
    for phase, (requests, elapsed, counters) in phases.items():
        validate_routing(mode, history, phase, counters, len(requests) // len(CLASSES))
        reports[phase] = {"elapsed_seconds": elapsed, "classes": summarize(requests, elapsed, workers),
                          "routing": counters}
    for cls, stats in reports["stable"]["classes"].items():
        if min(stats["workers"].values()) < 3:
            raise RuntimeError(f"{mode} {history} {cls}: stable phase needs three successes per worker")
    if history == "trained":
        last_trained = phases["training"][0][-len(CLASSES):]
        first = phases["first"][0]
        for trained, probe in zip(last_trained, first, strict=True):
            if (workers[trained.request_id] == workers[probe.request_id]) != (mode == "affinity"):
                raise RuntimeError(f"{mode} first trained {probe.cls} dispatch disagrees with the routing decision")
    report = {"event": "trial", "mode": mode, "initial_history": history, "repetition": repetition,
              "cluster_revision": revision, "audited_requests": len(all_requests), "phases": reports}
    return report, [workers[req.request_id] for req in all_requests]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--base-port", type=int, default=19700, help="first of six consecutive loopback ports")
    parser.add_argument("--repetitions", type=int, default=3, help="complete matrices, from 3 to 9")
    parser.add_argument("--training", type=int, default=4, help="narrow training queries per class, from 3 to 8")
    parser.add_argument("--samples", type=int, default=12, help="pairs of narrow and broad probes per class, from 2 to 50")
    args = parser.parse_args()
    if not (1024 <= args.base_port <= 65530 and 3 <= args.repetitions <= 9 and
            3 <= args.training <= 8 and 2 <= args.samples <= 50):
        parser.error("port must be in 1024..65530, repetitions in 3..9, training in 3..8 and samples in 2..50")
    args.curral_bin = executable(args.curral_bin)
    check_ports(range(args.base_port, args.base_port + 6))
    with TemporaryDirectory(prefix="curral-routing-") as tmp:
        root = Path(tmp).resolve()
        certificates(root)
        common, tokens = fixture(args, root)
        for name, cls in POOLS.items():
            common.extend(("--pool-worker", f"{cls}={name}"))
        snapshot = root / "scale.duckdb"
        with snapshot.open("rb") as source:
            sha256 = hashlib.file_digest(source, "sha256").hexdigest()
        emit({"event": "fixture", "snapshot_sha256": sha256, "snapshot_bytes": snapshot.stat().st_size,
              "workers": POOLS, "slots_per_worker": 1, "threads_per_worker": 1,
              "repetitions": args.repetitions, "training_per_class": args.training, "samples_per_cost": args.samples,
              "stable_rounds": STABLE_ROUNDS})
        cases = [(mode, history) for mode in MODES for history in HISTORIES]
        revisions = set()
        for repetition in range(1, args.repetitions + 1):
            shift = 2 * (repetition - 1) % len(cases)
            order = cases[shift:] + cases[:shift]
            if repetition % 2 == 0:
                order = list(reversed(order))
            traces = {}
            for mode, history in order:
                report, traces[mode, history] = trial(args, root, common, tokens, mode, history, repetition)
                revisions.add(report["cluster_revision"])
                emit(report)
            for history in HISTORIES:
                if traces["off", history] != traces["shadow", history]:
                    raise RuntimeError(f"shadow changed dispatches in repetition {repetition}, history {history}")
            if len(revisions) != 1:
                raise RuntimeError("routing trials did not use the same cluster revision")
            emit({"event": "verified", "repetition": repetition, "shadow_matches_off": True})


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
