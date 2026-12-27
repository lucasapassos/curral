"""Destructive rehearsals confined to the private, verified lab cluster."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import hashlib
from http.client import HTTPSConnection, HTTPException
import json
import re
import time

from deployment import (CHART, GATEWAYS, clients, deploy, endpoints, idle, obj,
                        ready, releases, uninstall, validate)
from runtime import check, forward, helm, k, name, run, until
from autoscale_policy import scrape
from mixed_gateway import heavy_workload
from smoke import lookup


def audit_location(pod):
    node = obj("pod", pod)["spec"]["nodeName"]
    check(re.fullmatch(re.escape(name()) + r"-worker[234]?", node), "Unexpected audit host")
    volume = obj("pvc", "audit-" + pod)["spec"]["volumeName"]
    directory = obj("pv", volume)["spec"]["hostPath"]["path"]
    check(directory == f"/var/local-path-provisioner/{volume}_curral-lab_audit-{pod}",
          "Unexpected audit path")
    return node, directory + "/events.jsonl"


def audit(pod):
    """Read a prefix from a kind local-path PV without exporting audit data."""
    node, path = audit_location(pod)
    return run("podman", "exec", node, "head", "-c", "4096", path)


def fingerprint():
    result = {}
    for pod in GATEWAYS:
        # The audit_reopened header is shared by fresh volumes. Require an
        # actual request from before maintenance to witness continuity.
        first = next((line for line in audit(pod).splitlines()[:-1]
                      if json.loads(line).get("request_id")), None)
        check(first, f"Missing audit record for {pod}")
        result[pod] = hashlib.sha256(first.encode()).hexdigest()
    return result


def restart(pod):
    before = obj("pod", pod)["metadata"]["uid"]
    k("delete", "pod", pod, "--wait=true")
    ready(pod)
    check(obj("pod", pod)["metadata"]["uid"] != before, f"Pod not replaced: {pod}")


def cycle_gateways():
    for pod in GATEWAYS:
        check(endpoints() == set(GATEWAYS), "Both gateways must be ready before maintenance")
        idle()
        restart(pod)
        until(lambda: endpoints() == set(GATEWAYS), "return to Service")
        with forward(pod, 8443) as (port,):
            lookup(clients(), port, "interactive")


def predictive(pod):
    operator = next(c for c in obj("pod", pod)["spec"]["containers"] if c["name"] == "operator")
    return next(v["value"] for v in operator["env"] if v["name"] == "PREDICTIVE")


def upgrade():
    validate()
    idle()
    original = fingerprint()
    revision = releases()["curral"]["revision"]
    check(all(predictive(p) == "true" for p in GATEWAYS), "Expected default lab settings")
    helm("upgrade", "curral", CHART, "--reuse-values", "--set", "predictive=false")
    try:
        check(all(predictive(p) == "true" for p in GATEWAYS), "Expected OnDelete behavior")
        cycle_gateways()
        check(all(predictive(p) == "false" for p in GATEWAYS), "Upgrade not active")
        validate()
    finally:
        helm("rollback", "curral", revision)
        cycle_gateways()
    check(all(predictive(p) == "true" for p in GATEWAYS), "Rollback not active")
    check(fingerprint() == original, "Audit prefix changed")
    return {"before": revision, "after": releases()["curral"]["revision"],
            "predictive": [True, False, True], "audit_prefix_preserved": True, **validate()}


def reinstall():
    if "curral" not in releases():
        return deploy()
    original = fingerprint()
    retained = uninstall()
    restored = deploy()
    check(fingerprint() == original, "Lost prior gateway audit events")
    return {**retained, **restored, "audit_prefix_preserved": True}


def process_ids():
    """A restarted coordinator or gateway could hide a leaked reservation."""
    return {pod: tuple(sorted(c["containerID"] for c in obj("pod", pod)["status"]["containerStatuses"]))
            for pod in (*GATEWAYS, "curral-quota-0")}


def stream_loss():
    """Hold a large response at the client, then lose its assigned worker."""
    owners = process_ids()
    c = clients()
    sql = ("SELECT a.id AS i, b.id AS j FROM scale.main.samples a "
           "CROSS JOIN scale.main.samples b WHERE b.id < 100")
    # A backpressured stream can block every port on the same kubectl connection.
    with forward(GATEWAYS[0], 8443) as (port,), forward(GATEWAYS[0], 9090) as (metrics,):
        with closing(HTTPSConnection("localhost", port, context=c.context, timeout=20)) as conn:
            conn.request("POST", "/v1/query", json.dumps({"sql": sql, "format": "ndjson"}),
                         {"Authorization": "Bearer " + c.keys["batch-a"], "Content-Type": "application/json"})
            response = conn.getresponse()
            check(response.status == 200 and set(json.loads(response.readline())) == {"i", "j"},
                  "Stream failed before worker loss")
            snapshot = scrape(metrics)
            recovered_before = snapshot["uncertain_recovered_total"]
            active = [w for w in ("curral-0-batch-0", "curral-0-batch-1")
                      if snapshot.get(f'worker_active{{worker="{w}"}}') == 1]
            check(len(active) == 1, "Missing active stream reservation")
            victim = active[0]
            with forward(GATEWAYS[1], 8443) as (second,):
                lookup(c, second, "batch-a", 429)
                lookup(c, second, "interactive")
            old = obj("pod", victim)
            old_uid = old["metadata"]["uid"]
            check("--worker-fence-file" in old["spec"]["containers"][0]["args"],
                  "Expected a fencing-enabled lab. Reinstall before the drill")
            node = old["spec"]["nodeName"]
            container = old["status"]["containerStatuses"][0]["containerID"].removeprefix("containerd://")
            check(re.fullmatch(re.escape(name()) + r"-worker[234]?", node)
                  and re.fullmatch("[a-f0-9]{64}", container), "Unexpected worker identity")
            # Keep the client's receive window full until kubelet has stopped
            # the old Pod. Reading during its grace period can finish the export.
            check(scrape(metrics).get(f'worker_active{{worker="{victim}"}}') == 1,
                  "Stream ended before the fault")
            k("delete", "pod", victim, "--grace-period=1", "--wait=true")
            removed = time.monotonic()
            rows = 1
            try:
                while block := response.read(65536):
                    rows += block.count(b"\n")
                    check(rows < 10000000, "Expected worker loss during the stream")
            except TimeoutError:
                raise RuntimeError("Timed out reading interrupted stream") from None
            except (HTTPException, OSError):
                pass
    until(lambda: k("get", "pod", victim, "--ignore-not-found", "-o", "jsonpath={.metadata.uid}")
          not in ("", old_uid),
          "replacement of interrupted worker")
    ready(victim)
    # Only this isolated lab can witness termination on the runtime host.
    # A replacement Pod's readiness alone would not prove that the job ended.
    running = run("podman", "exec", node, "crictl", "ps", "-q", "--no-trunc").splitlines()
    check(running and all(re.fullmatch("[a-f0-9]{64}", cid) for cid in running)
          and container not in running, "Old worker termination not confirmed")
    with forward(GATEWAYS[0], 9090) as (metrics,):
        def recovered():
            counters = scrape(metrics)
            check(sum(k.startswith("worker_active{") for k in counters) == 8
                  and sum(k.startswith("queued{") for k in counters) == 2,
                  "Incomplete gateway metrics after interruption")
            active = {k: v for k, v in counters.items() if v and k.startswith(("worker_active{", "queued{"))}
            check(not active or active == {f'worker_active{{worker="{victim}"}}': 1},
                  "Unexpected pending work after interruption")
            return (not active and counters.get(f'worker_ready{{worker="{victim}"}}') == 1
                    and counters.get("uncertain_pending") == 0
                    and counters.get("uncertain_recovered_total") == recovered_before + 1)

        until(recovered, "automatic release and worker re-admission", 45)
    # Verify global quota separately from the local scheduler. No replay of the export.
    with forward(GATEWAYS[1], 8443) as (port,):
        lookup(c, port, "batch-a")
    elapsed = round(time.monotonic() - removed, 3)
    check(process_ids() == owners, "Gateway or coordinator restarted during automatic recovery")
    return {"interrupted": True, "partial_lines": rows, "concurrent_quota": 429,
            "reservation_after_loss": False, "old_container_stopped": True,
            "recovered_reservations": 1, "post_recovery_status": 200, "automatic_recovery_s": elapsed,
            "within_15s": elapsed <= 15}


def peer():
    """Verify one-hop spillover before local scale-out adds a slot."""
    baseline()
    validate()
    idle()
    c = clients()
    with (forward(GATEWAYS[0], 8443, 9090) as (first, local),
          forward(GATEWAYS[1], 8443, 9090) as (second, remote),
          ThreadPoolExecutor(max_workers=1) as executor):
        before = scrape(local)
        accepted = scrape(remote)["peer_accepted_total"]
        check(before['pool_capacity{class="batch"}'] == 1, "Expected one local batch slot")
        sql, expected = heavy_workload(65000)
        job = executor.submit(lookup, c, first, "batch-a", 200, sql, expected)
        until(lambda: scrape(local)['worker_active{worker="curral-0-batch-0"}'] == 1,
              "active local batch", 8)
        started = time.monotonic()
        lookup(c, first, "batch-b")
        elapsed = round(time.monotonic() - started, 3)
        lookup(c, second, "batch-a", 429)
        lookup(c, first, "interactive")
        after = scrape(local)
        check(not job.done() and after['worker_active{worker="curral-0-batch-0"}'] == 1,
              "Local batch finished before the second query")
        check(scrape(remote)["peer_accepted_total"] == accepted + 1
              and after["peer_local_saturated_total"] == before["peer_local_saturated_total"] + 1
              and after["peer_accepted_total"] == before["peer_accepted_total"],
              "Expected exactly one hop to the idle gateway")
        job.result()
    return {"remote_queries": 1, "overflow_s": elapsed, "local_batch_active": True,
            "concurrent_quota": 429, "interactive_status": 200}


def recovery():
    baseline()
    validate()
    idle()
    before = fingerprint()
    result = stream_loss()
    validate()
    check(fingerprint() == before, "Audit lost during automatic recovery")
    return result


def baseline():
    until(lambda: all(v["spec"]["replicas"] == 1 for v in obj("sts")["items"]),
          "pool cooldown after load", 180)


def chaos():
    baseline()
    validate()
    idle()
    original = fingerprint()
    # A pinned local volume cannot move while its node is cordoned.
    print("Checking unschedulable worker and gateway replacement")
    victim = "curral-0-interactive-0"
    host = obj("pod", victim)["spec"]["nodeName"]
    check(not obj("node", host)["spec"].get("unschedulable"), "Unexpected cordoned node")
    k("cordon", host)
    try:
        k("delete", "pod", victim)
        until(lambda: endpoints() == {GATEWAYS[1]}, "withdrawal of degraded gateway")
        check(obj("pod", victim)["status"]["phase"] == "Pending", "Expected unscheduled worker")
        with forward(GATEWAYS[1], 8443) as (port,):
            lookup(clients(), port, "interactive")
    finally:
        k("uncordon", host)
    validate()
    restart(GATEWAYS[0])
    validate()
    print("Interrupting an active NDJSON stream")
    stream = stream_loss()
    print("Checking coordinator outage and recovery")
    # Drain surviving work before testing a lost in-memory coordinator.
    idle()
    restart("curral-quota-0")
    until(lambda: not endpoints(), "withdrawal on epoch mismatch")
    for pod in GATEWAYS:
        with forward(pod, 8443) as (port,):
            lookup(clients(), port, "interactive", 503)
    start = time.monotonic()
    result = reinstall()
    check(fingerprint() == original, "Audit records lost during faults")
    return {**result, **stream, "peer_status": 200, "lost_epoch_status": 503,
            "coordinated_recovery_s": round(time.monotonic() - start, 2)}
