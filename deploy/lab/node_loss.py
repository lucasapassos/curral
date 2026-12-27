"""Bounded loss of a kind worker, with no eviction or volume migration."""

import json
import re
import time

from deployment import GATEWAYS, clients, endpoints, idle, obj, validate
from drills import baseline, fingerprint
from failures import memory_profile
from runtime import isolated_shards, check, forward, k, name, run, until, verify
from smoke import lookup


def choose_node(placement):
    # Spare the coordinator and prefer leaving a complete gateway shard alive.
    candidates = {}
    for host in set(placement.values()) - {placement["curral-quota-0"]}:
        affected = {g for i, g in enumerate(GATEWAYS)
                    if any(n == host and p.startswith(f"curral-{i}-") for p, n in placement.items())}
        if affected:
            candidates[host] = affected
    check(candidates, "No separate worker node available")
    host = min(candidates, key=lambda n: (len(candidates[n]), n))
    return host, set(GATEWAYS) - candidates[host]


def exercise():
    verify()
    memory_profile()
    baseline()
    validate()
    idle()
    before = fingerprint()
    placement = {p["metadata"]["name"]: p["spec"]["nodeName"] for p in obj("pods")["items"]}
    host, healthy = choose_node(placement)
    if isolated_shards():
        hosts = [{host for p, host in placement.items() if p.startswith(f"curral-{i}-")} for i in (0, 1)]
        check(hosts[0].isdisjoint(hosts[1]) and len(healthy) == 1, "Shards share a failure domain")
    check(re.fullmatch(re.escape(name()) + r"-worker[234]?", host), "Unexpected worker host")
    node = json.loads(run("podman", "inspect", host))[0]
    labels = node["Config"]["Labels"]
    check(labels.get("io.x-k8s.kind.cluster") == name()
          and labels.get("io.x-k8s.kind.role") == "worker"
          and node["State"]["Running"] and not node["State"]["Paused"], "Unexpected kind container")
    cid = node["Id"]

    def condition():
        return next(c["status"] for c in obj("node", host)["status"]["conditions"] if c["type"] == "Ready")

    check(condition() == "True", "Expected a ready node")
    started = time.monotonic()
    try:
        run("podman", "pause", cid, timeout=15)
        until(lambda: condition() != "True", "missed node heartbeats", 90)
        detected = time.monotonic()
        until(lambda: endpoints() == healthy, "withdrawal of all affected gateways", 40)
        withdrawn = time.monotonic()
        for pod in healthy:
            with forward(pod, 8443) as (port,):
                lookup(clients(), port, "interactive")
                lookup(clients(), port, "batch-b")
    finally:
        if run("podman", "inspect", "--format", "{{.State.Paused}}", cid) == "true":
            run("podman", "unpause", cid, timeout=20)
    resumed = time.monotonic()
    k("wait", "--for=condition=Ready", "node/" + host, "--timeout=120s")
    result = validate()
    check(fingerprint() == before, "Audit continuity lost after node recovery")
    return {"detection_s": round(detected - started, 3),
            "withdrawal_s": round(withdrawn - started, 3),
            "recovery_s": round(time.monotonic() - resumed, 3),
            "surviving_endpoints": len(healthy), "survivor_queries": 2 * len(healthy),
            "audit_preserved": True, **result}
