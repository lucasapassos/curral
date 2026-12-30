#!/usr/bin/env python3
"""Run the numbered burst from a disposable Pod against https://curral:8443."""

import argparse
from contextlib import ExitStack
from functools import partial
import json
import os
from pathlib import Path
import re
import secrets
import signal
import subprocess
import sys
import time

import workload


# The operator image has Python but lacks the lab driver. Ship its sources
# separately from the Secret. Only the validated report goes to Pod logs.
DRIVER = """
from http.client import HTTPSConnection
import json
from pathlib import Path
import sys
from types import SimpleNamespace

sys.path.insert(0, "/opt/load")
import workload

def service_connection(host, port, **kwargs):
    return HTTPSConnection("curral", port, **kwargs)

workload.HTTPSConnection = service_connection
args = SimpleNamespace(directory=Path("/fixture"), port=8443, seconds=int(sys.argv[1]),
                       metrics=None, burst=True)
if len(sys.argv) == 4:
    import arrivals
    rates = {"interactive": int(sys.argv[2]), "batch": int(sys.argv[3])}
    report = arrivals.measure(args.directory, args.seconds, rates)
else:
    report = workload.remote(args)
print(json.dumps(report, allow_nan=False), flush=True)
sys.exit(0 if report["ok"] else 1)
"""


def kubectl(command, *args, data=None, timeout=30):
    # Never forward kubectl diagnostics, which can include rejected Secret data.
    result = subprocess.run([*command, *args], input=data, text=True, capture_output=True,
                            timeout=timeout)
    if result.returncode:
        raise RuntimeError(f"kubectl {args[0]} failed")
    return result.stdout.strip()


def lab(image):
    context = os.environ.get("LAB_CONTEXT", "")
    namespace = os.environ.get("LAB_NAMESPACE", "")
    config = os.environ.get("KUBECONFIG", "")
    if (namespace != "curral-lab" or not re.fullmatch(r"kind-curral-lab-[0-9a-f]{8}", context)
            or image != "localhost/curral-operator:" + context.removeprefix("kind-")
            or not Path(config).is_file()):
        raise RuntimeError("expected private lab context, namespace, kubeconfig and matching operator image")
    k = partial(kubectl, ["kubectl", "--kubeconfig", config, "--context", context, "-n", namespace])
    server = k("config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
    if not re.fullmatch(r"https://127\.0\.0\.1:[0-9]+", server):
        raise RuntimeError("expected a local kind control plane")
    return k


def sources():
    here = Path(__file__).resolve().parent
    scale = here.parents[1] / "scale"
    imports = ("horizontal_load.py", "mixed_gateway.py", "run.py", "run_pools.py", "compare.py", "compare_gateway.py")
    return {"driver.py": DRIVER, "arrivals.py": (here / "arrivals.py").read_text(),
            "workload.py": (here / "workload.py").read_text(),
            **{name: (scale / name).read_text() for name in imports}}


def pod(name, image, seconds):
    container = {
        "name": "load", "image": image, "imagePullPolicy": "IfNotPresent",
        "command": ["python3", "-IB", "/opt/load/driver.py", str(seconds)],
        "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                            "capabilities": {"drop": ["ALL"]}},
        "resources": {"requests": {"cpu": "100m", "memory": "64Mi"},
                      "limits": {"cpu": "1", "memory": "256Mi"}},
        "volumeMounts": [{"name": "driver", "mountPath": "/opt/load", "readOnly": True},
                         {"name": "fixture", "mountPath": "/fixture", "readOnly": True}],
    }
    return {
        "restartPolicy": "Never", "automountServiceAccountToken": False, "enableServiceLinks": False,
        "activeDeadlineSeconds": seconds + 120, "terminationGracePeriodSeconds": 3,
        "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "runAsGroup": 65532,
                            "fsGroup": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
        "containers": [container],
        "volumes": [{"name": "driver", "configMap": {"name": name}},
                    {"name": "fixture", "secret": {"secretName": name, "defaultMode": 0o440}}],
    }


def run(args):
    k = lab(args.image)
    keys = workload.fixture_keys(args.directory, True)
    if len(keys) != len(workload.NUMBERED):
        raise RuntimeError("the service burst requires all 25 numbered fixture keys")
    data = {user + ".token": token for user, token in keys.items()}
    data["ca.pem"] = (args.directory / "ca.pem").read_text()
    name = "curral-load-" + secrets.token_hex(8)
    with ExitStack() as cleanup:
        def create(kind, **fields):
            resource = dict(apiVersion="v1", kind=kind, metadata={"name": name}, **fields)
            # Register before submitting so an ambiguous create timeout also gets cleaned up.
            cleanup.callback(k, "delete", kind.lower() + "/" + name, "--ignore-not-found",
                             "--timeout=20s")
            k("create", "-f", "-", data=json.dumps(resource))

        create("ConfigMap", data=sources(), immutable=True)
        create("Secret", stringData=data, type="Opaque", immutable=True)
        spec = pod(name, args.image, args.seconds)
        if args.arrivals:
            spec["containers"][0]["command"].extend(map(str, args.arrivals))
        create("Pod", spec=spec)
        # A named Pod can still be waiting for its Secret when logs are requested.
        deadline = time.monotonic() + args.seconds + 210
        while k("get", "pod/" + name, "-o", "jsonpath={.status.phase}") not in ("Succeeded", "Failed"):
            if time.monotonic() >= deadline:
                raise RuntimeError("load Pod did not finish before deadline")
            time.sleep(1)
        raw = k("logs", "pod/" + name)
        if any(token in raw for token in keys.values()):
            raise RuntimeError("refusing unredacted output")
        report = json.loads(raw)
        if args.arrivals:
            rates = dict(zip(("interactive", "batch"), args.arrivals))
            if (report.get("profile") != "arrivals" or report.get("rates") != rates
                    or report.get("seconds") != args.seconds or type(report.get("ok")) is not bool
                    or any(report["classes"][cls]["scheduled"] != rate * args.seconds for cls, rate in rates.items())):
                raise RuntimeError("unexpected fixed-rate report")
            return workload.save(args, report)
        if (report.get("profile") != "burst" or report.get("identities") != 25
                or report.get("clients") != workload.BURST or type(report.get("ok")) is not bool):
            raise RuntimeError("unexpected service report")
        return workload.save(args, report)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--seconds", type=int, default=30)
    parser.add_argument("--image", required=True)
    parser.add_argument("--arrivals", type=int, nargs=2, metavar=("INTERACTIVE_RPS", "BATCH_RPS"))
    args = parser.parse_args()
    if args.arrivals and (min(args.arrivals) < 1 or sum(args.arrivals) * args.seconds > 100000):
        parser.error("expected positive rates and at most 100000 scheduled queries")
    if not 1 <= args.seconds <= 3600:
        parser.error("expected 1 to 3600 seconds")
    try:
        return run(args)
    except RuntimeError as error:
        print(error, file=sys.stderr)
    except (OSError, ValueError, subprocess.TimeoutExpired, AttributeError):
        print("Lab fixture, kubectl or service report unavailable", file=sys.stderr)
    return 2


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    raise SystemExit(main())
