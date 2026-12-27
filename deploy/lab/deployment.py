"""Helm install, readiness, queries and repeatable teardown on our kind cluster."""

import base64
from hashlib import sha256
import json
import secrets
import os
import shutil
import ssl
import subprocess
import sys
from types import SimpleNamespace

from runtime import (FIXTURE, KUBECONFIG, LIVE, NS, ROOT, check, forward, helm, isolated_shards, k,
                     name, run, until)
from smoke import lookup

CHART = ROOT / "charts/curral"
GATEWAYS = ("curral-0-gateway-0", "curral-1-gateway-0")


def obj(*args):
    return json.loads(k("get", *args, "-o", "json"))


def apply(data):
    k("apply", "-f", "-", data=json.dumps(data))


def burst_users(draft):
    directory = draft / "curral-config"
    users = directory / "users.yaml"
    config = json.loads(users.read_text())
    for kind, count in (("interactive", 20), ("heavy", 3), ("export", 2)):
        for index in range(count):
            user = f"{kind}-{index}"
            token = "curral_" + base64.b32encode(secrets.token_bytes(20)).decode()
            (draft / f"{user}.token").write_text(token + "\n")
            config["api_keys"].append({"name": user, "key_sha256": sha256(token.encode()).hexdigest(),
                                       "roles": ["scale_reader"]})
    users.write_text(json.dumps(config))
    with (directory / "pools.rego").open("a") as policy:
        policy.write('pool := "interactive" if startswith(input.user, "interactive-")\n')


def seed():
    if not FIXTURE.exists():
        draft = LIVE / "new-fixture"
        if draft.exists():
            shutil.rmtree(draft)
        run(sys.executable, "-B", ROOT / "deploy/kubernetes/fixture.py", "--directory", draft,
            "--curral-bin", LIVE / "curral", "--namespace", NS)
        burst_users(draft)
        draft.rename(FIXTURE)
    check(subprocess.run(["openssl", "x509", "-in", FIXTURE / "ca.pem", "-checkend", "600",
                          "-noout"], stdout=subprocess.DEVNULL).returncode == 0,
          "Lab certificates expiring. Recreate with lab-down and lab-up")
    snapshot = LIVE / "snapshot/scale.duckdb"
    if not snapshot.exists():
        draft = snapshot.with_suffix(".tmp")
        shutil.copyfile(FIXTURE / "scale.duckdb", draft)
        draft.chmod(0o444)
        draft.rename(snapshot)
    apply({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": NS}})
    apply({"apiVersion": "v1", "kind": "PersistentVolume", "metadata": {"name": "curral-snapshot"},
           "spec": {"accessModes": ["ReadOnlyMany"], "capacity": {"storage": "1Gi"},
                    "storageClassName": "", "persistentVolumeReclaimPolicy": "Retain",
                    "hostPath": {"path": "/mnt/curral", "type": "Directory"}}})
    apply({"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": "curral-snapshot"},
           "spec": {"accessModes": ["ReadOnlyMany"], "volumeName": "curral-snapshot", "storageClassName": "",
                    "resources": {"requests": {"storage": "1Gi"}}}})
    for folder in sorted(FIXTURE.glob("curral-*/")):
        if folder.is_dir() and not k("get", "secret", folder.name, "--ignore-not-found", "-o", "name"):
            k("create", "secret", "generic", folder.name, "--from-file=" + str(folder))
    return {"rows": 100000, "snapshot_bytes": snapshot.stat().st_size}


def ready(pod, timeout=150):
    k("wait", "--for=create", "pod/" + pod, "--timeout=45s")
    k("wait", "--for=condition=Ready", "pod/" + pod, f"--timeout={timeout}s", timeout=timeout + 10)


def clients():
    context = ssl.create_default_context(cafile=str(FIXTURE / "ca.pem"))
    return SimpleNamespace(context=context, keys={p.stem: p.read_text().strip() for p in FIXTURE.glob("*.token")})


def endpoints():
    slices = obj("endpointslice", "-l", "kubernetes.io/service-name=curral")
    return {e["targetRef"]["name"] for s in slices["items"] for e in s.get("endpoints", [])
            if e["conditions"].get("ready") is True}


def validate(gateways=GATEWAYS):
    for pod in gateways:
        ready(pod)
        with forward(pod, 8443) as (port,):
            lookup(clients(), port, "interactive")
            lookup(clients(), port, "batch-b")
    until(lambda: endpoints() == set(gateways), "expected Service endpoints")
    return {"ready_endpoints": sorted(endpoints()), "verified_queries": 2 * len(gateways)}


def releases():
    return {item["name"]: item for item in json.loads(helm("list", "--all", "-o", "json"))}


def deploy(*, replicas=2, peer=True, predictive=True, hold=False, floor=1):
    journal = os.getenv("LAB_GATEWAY_JOURNAL", "0")
    check(journal in ("0", "1"), "LAB_GATEWAY_JOURNAL expects 0 or 1")
    seed()
    flags = ["--set-string", f"image.tag={name()},operatorImage.tag={name()}"]
    existing = releases()
    if "curral-quota" not in existing:
        helm("install", "curral-quota", CHART, *flags, "--set", "quota.only=true")
    ready("curral-quota-0")
    epoch = k("exec", "curral-quota-0", "-c", "epoch", "--", "python3", "-c",
              'print(open("/epoch/current").read().strip())')
    if "curral" not in existing:
        settings = {"gateway.replicas": replicas, "gateway.peerOverflow": peer,
                    "predictive": predictive, "hold": hold, "workerFence": True, "gateway.journal": journal == "1",
                    "workers.interactive.min": floor, "workers.batch.min": floor}
        if replicas == 2 and isolated_shards():
            settings["gateway.isolateShards"] = True
        helm("install", "curral", CHART, *flags, "--set",
             ",".join(f"{key}={str(value).lower()}" for key, value in settings.items()),
             "--set-string", "quota.epoch=" + epoch)
    else:
        check(json.loads(helm("get", "values", "curral", "-o", "json"))["quota"]["epoch"] == epoch,
              "Coordinator epoch changed. Drain and run lab-reinstall")
    return validate(GATEWAYS[:replicas])


def idle(gateways=GATEWAYS, *, bindings=None):
    # This lab owns the clients. Keep ingress closed during all maintenance.
    from autoscale_policy import scrape
    for pod in gateways:
        with forward(pod, 9090) as (port,):
            def quiet():
                metrics = scrape(port)
                workers = [v for key, v in metrics.items() if key.startswith("worker_active{")]
                queued = [v for key, v in metrics.items() if key.startswith("queued{")]
                return (len(workers) == (bindings or 4 * len(gateways)) and len(queued) == 2
                        and not any(workers + queued) and not metrics.get("journal_pending")
                        and not metrics.get("journal_failed"))
            until(quiet, f"drain {pod}", 80)


def stop_pools():
    # Stop writers first. Only use on a closed, idle test system.
    gateways = [p.removesuffix("-0") for p in GATEWAYS]
    k("delete", "sts", *gateways, "--cascade=foreground", "--wait", "--ignore-not-found")
    workers = [f"curral-{i}-{cls}" for i in (0, 1) for cls in ("interactive", "batch")]
    k("delete", "sts", *workers, "--cascade=foreground", "--wait", "--ignore-not-found")
    check(not k("get", "pod", "-o", "name").replace("pod/curral-quota-0", "").strip(),
          "Unexpected Pods left after draining")


def uninstall():
    existing = releases()
    if "curral" in existing:
        values = json.loads(helm("get", "values", "curral", "--all", "-o", "json"))
        count = values["gateway"]["replicas"]
        check(count in (1, 2) and values["quota"]["backend"] == "memory", "Unexpected lab topology")
        # A previous uninstall can have removed only some StatefulSets.
        # A surviving controller can still create a gateway, so also wait
        # for its Pod before checking admission and drain.
        sets = {s["metadata"]["name"] for s in obj("sts")["items"]}
        active = []
        for pod in GATEWAYS[:count]:
            if pod.removesuffix("-0") in sets:
                k("wait", "--for=create", "pod/" + pod, "--timeout=45s")
            if k("get", "pod", pod, "--ignore-not-found", "-o", "name"):
                active.append(pod)
        idle(active, bindings=4 * count)
        stop_pools()
        helm("uninstall", "curral", "--wait")
    if "curral-quota" in existing:
        helm("uninstall", "curral-quota", "--wait")
        until(lambda: not k("get", "pod", "curral-quota-0", "--ignore-not-found", "-o", "name"),
              "coordinator removal")
    check(not releases(), "Unexpected Helm release after uninstall")
    return {"retained_claims": len(obj("pvc")["items"])}


def status():
    print(f"Isolated kubeconfig: {KUBECONFIG}")
    print(f"Context: {os.environ['LAB_CONTEXT']}")
    print(helm("list", "--all"))
    print(k("get", "pod,sts,pvc", "-o", "wide"))
    return {"ready_endpoints": sorted(endpoints())}
