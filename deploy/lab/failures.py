"""Run under lab.py's exclusive lock with external clients disconnected.

A dead gateway cannot release its in-memory coordinator lease. Only this
private kind lab can witness process exit on every affected runtime host
and reset the quota epoch after draining. Never infer exit from a new UID
alone, expire a lease on a timer, or replay an interrupted export.
"""

from contextlib import ExitStack, closing
from http.client import HTTPSConnection, IncompleteRead
import json
import os
import re
import time

import drills
from deployment import GATEWAYS, clients, idle, obj, ready, releases, validate
from runtime import LIVE, NS, check, forward, helm, k, name, run, until, verify
from autoscale_policy import scrape
from smoke import lookup


USERS = ("batch-a", "batch-b")
SQL = ("SELECT a.id AS i, b.id AS j FROM scale.main.samples a "
       "CROSS JOIN scale.main.samples b WHERE b.id < 100")


def memory_profile():
    check(set(releases()) == {"curral", "curral-quota"}, "Expected default lab releases")
    app, quota = (json.loads(helm("get", "values", release, "--all", "-o", "json"))
                  for release in ("curral", "curral-quota"))
    check(quota["quota"]["only"] and quota["quota"].get("backend", "memory") == "memory"
          and app["quota"].get("backend", "memory") == "memory" and app["gateway"]["replicas"] == 2
          and app["workerFence"] and app["predictive"] and app["userLimit"] == 1,
          "Expected fenced two-gateway memory lab")
    check(not obj("ingress")["items"] and obj("service", "curral")["spec"]["type"] == "ClusterIP",
          "Close lab ingress before injecting faults")


def identity(pod):
    data = obj("pod", pod)
    node = data["spec"]["nodeName"]
    ids = {c["containerID"].removeprefix("containerd://") for c in data["status"]["containerStatuses"]}
    check(re.fullmatch(re.escape(name()) + r"-worker[234]?", node)
          and ids and all(re.fullmatch("[a-f0-9]{64}", cid) for cid in ids),
          f"Unexpected runtime identity for {pod}")
    return data["metadata"]["uid"], node, ids


def stopped(node, ids):
    running = run("podman", "exec", node, "crictl", "ps", "-q", "--no-trunc", timeout=10).splitlines()
    check(running and all(re.fullmatch("[a-f0-9]{64}", cid) for cid in running)
          and ids.isdisjoint(running), f"Old container exit unconfirmed on {node}")


def replace(victims):
    # One kubectl invocation submits both deletes before waiting for either replacement.
    k("delete", "pod", *victims, "--grace-period=1", "--wait=true", "--timeout=30s", timeout=35)


def confirm(victims):
    for pod, (uid, node, ids) in victims.items():
        until(lambda: k("get", "pod", pod, "--ignore-not-found", "-o", "jsonpath={.metadata.uid}")
              not in ("", uid), f"replacement of {pod}", 45)
        ready(pod, 60)
        stopped(node, ids)


def stream(stack, client, port, user):
    conn = stack.enter_context(closing(HTTPSConnection("localhost", port, context=client.context, timeout=10)))
    conn.request("POST", "/v1/query", json.dumps({"sql": SQL, "format": "ndjson"}),
                 {"Authorization": "Bearer " + client.keys[user], "Content-Type": "application/json"})
    response = stack.enter_context(closing(conn.getresponse()))
    check(response.status == 200 and response.chunked and set(json.loads(response.readline())) == {"i", "j"},
          f"Missing initial NDJSON row for {user}")
    return response


def interrupted(response, *, client_timeouts=None):
    rows = 1
    deadline = time.monotonic() + 15
    try:
        while block := response.read(65536):
            rows += block.count(b"\n")
            check(time.monotonic() < deadline, "Stream did not terminate promptly")
    except IncompleteRead as error:
        rows += error.partial.count(b"\n")
    except TimeoutError:
        if client_timeouts is None:
            raise
        # kubectl can retain the client socket after its gateway has exited.
        # Count this separately. Runtime proof is still required below.
        client_timeouts.append(True)
    except ConnectionError:
        pass
    else:
        raise RuntimeError("Interrupted query returned a clean HTTP completion")
    check(rows < 10_000_000, "Export finished before the fault")
    return rows


def active(metrics, index):
    busy = {key: value for key, value in metrics.items() if key.startswith("worker_active{") and value}
    workers = [f"curral-{index}-batch-{slot}" for slot in range(2)]
    matches = [w for w in workers if busy == {f'worker_active{{worker="{w}"}}': 1}]
    check(len(matches) == 1 and metrics["uncertain_pending"] == 0, "Expected one local busy batch worker")
    return matches[0]


def gateway_recovery():
    """Keep the original worker alive and unreachable while its gateway restarts."""
    verify()
    memory_profile()
    for pod in GATEWAYS:
        with forward(pod, 9090) as (port,):
            metrics = scrape(port)
            check(metrics.get("journal_pending") == metrics.get("journal_failed") == 0,
                  "Install a fresh lab with LAB_GATEWAY_JOURNAL=1 make lab-deploy")
    drills.baseline()
    validate()
    idle()
    original = drills.fingerprint()
    # No epoch reset on failure. Retain evidence for inspection.
    result = fault(True, {}, partition=True)
    restored = validate()
    check(drills.fingerprint() == original, "Audit lost during gateway recovery")
    return {**result, **restored, "audit_prefix_preserved": True}


def fault(gateway, tracked, *, partition=False):
    client = clients()
    owners = drills.process_ids()
    indices = range(1 if gateway else 2)
    with ExitStack() as stack:
        # Backpressure on the export can block every port sharing its forward.
        probes = [stack.enter_context(forward(pod, 8443, 9090)) for pod in GATEWAYS]
        ports = [stack.enter_context(forward(GATEWAYS[i], 8443))[0] for i in indices]
        if not gateway:
            # The coordinator checks identity *after* acquiring a slot. Reserve
            # spare capacity so a queue timeout cannot mask a quota refusal.
            for pod in GATEWAYS:
                command = [LIVE / "curral", "cluster", "scale", "--context", os.environ["LAB_CONTEXT"],
                           "--namespace", NS, "--gateway", pod.removesuffix("-0"), "--class", "batch",
                           "--apply", "--replicas"]
                run(*command, "2", timeout=60)
                stack.callback(run, *command, "auto", timeout=60)
            until(lambda: all(scrape(metrics)['pool_capacity{class="batch"}'] == 2
                              for _, metrics in probes), "spare quota probe slots", 90)
        streams = [stream(stack, client, ports[i], USERS[i]) for i in indices]
        samples = [scrape(probes[i][1]) for i in indices]
        workers = [active(samples[i], i) for i in indices]
        old = {pod: identity(pod) for pod in workers}
        victims = {GATEWAYS[0]: identity(GATEWAYS[0])} if gateway else old
        tracked.update(old)
        tracked.update(victims)
        for i in indices:
            lookup(client, probes[1 - i][0], USERS[i], 429)
        check([active(scrape(probes[i][1]), i) for i in indices] == workers, "Reservation changed")
        if partition:
            isolation = stack.enter_context(ExitStack())
            policy = {"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
                      "metadata": {"name": "lab-gateway-recovery"},
                      "spec": {"podSelector": {"matchLabels": {"app": "curral-0-batch"}},
                               "policyTypes": ["Ingress"]}}
            k("create", "-f", "-", data=json.dumps(policy))
            isolation.callback(k, "delete", "networkpolicy", "lab-gateway-recovery", "--ignore-not-found")
        replace(victims)
        timeouts = []
        partial = [interrupted(response, client_timeouts=timeouts if gateway else None) for response in streams]
        if gateway:
            lookup(client, probes[1][0], "interactive")
        if partition:
            pod = GATEWAYS[0]
            until(lambda: k("get", "pod", pod, "--ignore-not-found", "-o",
                            "jsonpath={.metadata.uid}") not in ("", victims[pod][0]), "new gateway")
            k("wait", "--for=jsonpath={.status.phase}=Running", "pod/" + pod, "--timeout=60s")
            stopped(victims[pod][1], victims[pod][2])
            def blocked():
                # Running can precede the listener. A connection refused
                # inside a new Pod terminates that entire kubectl forward.
                try:
                    with forward(pod, 9090) as (port,):
                        return scrape(port).get("journal_pending") == 1
                except OSError:
                    return False
            until(blocked, "one inherited reservation", 30)
            time.sleep(3)
            check(blocked() and pod not in drills.endpoints(), "Gateway admitted without proof")
            lookup(client, probes[1][0], USERS[0], 429)
            isolation.close()
            ready(pod, 60)
            with forward(pod, 9090) as (port,):
                metrics = scrape(port)
                check(metrics["journal_recovered_total"] == 1 and metrics["journal_pending"] == 0
                      and metrics["journal_failed"] == 0, "Expected exactly one recovered lease")
            lookup(client, probes[1][0], USERS[0])
            after = drills.process_ids()
            check(after.pop(pod) != owners.pop(pod) and after == owners and identity(workers[0]) == old[workers[0]],
                  "Unexpected worker, gateway or coordinator change")
            return {"partial_lines": partial, "client_read_timeouts": len(timeouts),
                    "isolated_status": 429, "post_recovery_status": 200, "journal_recovered": 1,
                    "same_worker": True, "same_coordinator": True, "gateway_replaced": True}
        confirm(victims)
        if gateway:
            before_cleanup = lookup(client, probes[1][0], USERS[0], (200, 429))
            # Even if cancellation reached the worker, prove exit before resetting quota.
            replace(old)
            confirm(old)
        else:
            for i in indices:
                def recovered():
                    metrics = scrape(probes[i][1])
                    return (metrics["uncertain_pending"] == 0
                            and metrics[f'worker_active{{worker="{workers[i]}"}}'] == 0
                            and metrics[f'worker_ready{{worker="{workers[i]}"}}'] == 1
                            and metrics["uncertain_recovered_total"] == samples[i]["uncertain_recovered_total"] + 1)
                until(recovered, f"automatic reservation recovery on {workers[i]}", 45)
        idle()
        statuses = [lookup(client, probes[1 - i][0], USERS[i], (200, 429) if gateway else 200)
                    for i in indices]
        after = drills.process_ids()
        if gateway:
            lookup(client, probes[1][0], USERS[1])
            check(before_cleanup == statuses[0], "Quota changed during worker cleanup")
            check(after.pop(GATEWAYS[0]) != owners.pop(GATEWAYS[0]), "Gateway process unchanged")
        check(after == owners, "Unexpected gateway or coordinator restart")
    tracked.clear()
    evidence = ({"restarted_gateway": GATEWAYS[0], "survivor_interactive_status": 200,
                 "before_worker_cleanup": before_cleanup} if gateway else {"automatic_releases": len(workers)})
    return {**evidence, "workers": workers, "partial_lines": partial, "old_containers_stopped": True,
            "client_read_timeouts": len(timeouts), "concurrent_status": [429] * len(indices), "post_fault_status": statuses}


def cleanup(tracked):
    # No clients remain. Never reset the epoch on an unproven process exit,
    # including a Pod lost before the failed assertion or already scaled in.
    if not tracked:
        idle()
        return
    current = {p["metadata"]["name"]: p["metadata"]["uid"] for p in obj("pod")["items"]}
    remaining = {p: info for p, info in tracked.items() if current.get(p) == info[0]}
    if remaining:
        replace(remaining)
    for _, node, ids in tracked.values():
        stopped(node, ids)
    # A failed worker recovery can leave the owning scheduler unable to drain.
    for pod in GATEWAYS:
        ready(pod, 60)
    owners = {pod: identity(pod) for pod in GATEWAYS}
    replace(owners)
    confirm(owners)
    drills.reinstall()


def exercise():
    verify()
    memory_profile()
    drills.baseline()
    validate()
    idle()
    original = drills.fingerprint()
    tracked = {}
    try:
        workers = fault(False, tracked)
        validate()
        gateway = fault(True, tracked)
    except (Exception, KeyboardInterrupt):
        cleanup(tracked)
        raise
    stranded = gateway["post_fault_status"] == [429]
    restored = drills.reinstall() if stranded else validate()
    memory_profile()
    for pod in GATEWAYS:
        with forward(pod, 8443) as (port,):
            for user in USERS:
                lookup(clients(), port, user)
    idle()
    check(drills.fingerprint() == original, "Lost gateway audit history during faults")
    return {"simultaneous_worker_loss": workers, "gateway_restart": gateway,
            "quota_retained": stranded, "coordinated_reinstall": stranded,
            "restored_memory": restored, "audit_prefix_preserved": True}
