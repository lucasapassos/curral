"""Checks performed against the live disposable application."""

from contextlib import redirect_stdout
from io import StringIO
import json
import os
import sys

from deployment import GATEWAYS, clients, obj
from runtime import FIXTURE, LAB, LIVE, RESULTS, check, forward, images, k, run, save, until
from smoke import exercise


def smoke():
    until(lambda: obj("sts", "curral-0-batch")["spec"]["replicas"] == 1,
          "return to baseline before smoke", 150)
    with forward(GATEWAYS[0], 8443, 9090) as (a, m), forward(GATEWAYS[1], 8443) as (b,):
        c = clients()
        c.first, c.second, c.metrics = a, b, m
        c.rows = int(os.environ.get("LAB_ROWS", "65000"))
        output = StringIO()
        with redirect_stdout(output):
            exercise(c)
    k("wait", "--for=delete", "pod/curral-0-batch-1", "--timeout=90s")
    check(obj("sts", "curral-0-batch")["spec"]["replicas"] == 1, "Extra batch replica retained")
    return {"events": [json.loads(line) for line in output.getvalue().splitlines()], "replicas": 1}


def load(compare=False, burst=False):
    seconds = int(os.environ.get("LAB_SECONDS", "20" if compare or burst else "600"))
    check(1 <= seconds <= 3600, "Expected LAB_SECONDS from 1 to 3600")
    report = RESULTS / ("comparison.json" if compare else "burst.json" if burst else "soak.json")
    cmd = [sys.executable, "-B", LAB / "load" / ("compare.py" if compare else "run.py")]
    if burst:
        cmd += ["--burst"]
    if compare:
        cmd += ["--curral-bin", LIVE / "curral"]
    with forward(GATEWAYS[0], 8443, 9090) as (port, metrics):
        run(*cmd, "--directory", FIXTURE, "--port", port, "--metrics", metrics, "--seconds", seconds,
            "--output", report, timeout=seconds * (4 if compare else 1) + 360, capture=False)
    result = json.loads(report.read_text())
    check(result["ok"], f"Load check failed. See {report}")
    modes = result["scenarios"] if compare else {"forwarded": result}
    return {mode: {"valid_qps": round(row["validated_qps"], 2), "failures": row["failures"],
                   "elapsed_s": round(row["elapsed_s"], 2)} for mode, row in modes.items()}


def service(arrivals=False):
    check(k("get", "certificate", "lab-ingress", "--ignore-not-found", "-o", "name"),
          "Run make lab-certificates for the Service TLS name")
    seconds = int(os.environ.get("LAB_SECONDS", "30"))
    flags = []
    if arrivals:
        flags = ["--arrivals", os.getenv("LAB_INTERACTIVE_RPS", "20"), os.getenv("LAB_BATCH_RPS", "3")]
    report = RESULTS / ("arrivals.json" if arrivals else "service.json")
    run(sys.executable, "-B", LAB / "load/service.py", "--directory", FIXTURE, "--output", report,
        "--image", images()[1], "--seconds", seconds, *flags, timeout=seconds + 360, capture=False)
    result = json.loads(report.read_text())
    if arrivals:
        return {"rates": result["rates"], "seconds": result["seconds"], "classes": {
            cls: {key: row[key] for key in ("scheduled", "valid", "valid_in_deadline",
                                            "success_fraction", "valid_total_p99_ms")}
            for cls, row in result["classes"].items()}}
    return {"clients": result["clients"], "failures": result["failures"],
            "valid_qps": round(result["validated_qps"], 2)}


def manual():
    report = RESULTS / "manual.json"
    run(sys.executable, "-B", LAB / "manual.py", "--curral-bin", LIVE / "curral",
        "--image", images()[0], "--output", report, capture=False)
    result = json.loads(report.read_text())
    return {"anonymous_status": result["anonymous_status"], "queries": len(result["queries"]),
            "drains": len(result["drains"])}


def observe():
    target = RESULTS / "observe"
    target.mkdir(exist_ok=True)
    for image in ("docker.io/prom/prometheus:v3.5.0", "docker.io/grafana/grafana:12.3.1"):
        run("podman", "pull", "--policy=missing", image, timeout=300)
    hold = os.environ.get("LAB_DASHBOARD") == "1"
    run("sh", LAB / "observe/run.sh", target, *(["--keep-open"] if hold else []),
        capture=False, timeout=None if hold else 240)
    result = json.loads((target / "result.json").read_text())
    check(result["status"] == "ok", "Monitoring checks failed")
    return {"targets": result["prometheus"]["targets"]}


def coordination():
    args = [sys.executable, "-B", LAB / "coordination/run.py", "--curral-bin", LIVE / "curral"]
    if os.environ.get("LAB_ETCD_BIN"):
        args.extend(["--etcd-bin", os.environ["LAB_ETCD_BIN"]])
    run(*args, timeout=300, capture=False)
    return {"coordinators": 2, "etcd_members": 1, "shared_admission_checked": True}


def storage():
    target = LIVE / "storage"
    target.mkdir(exist_ok=True)
    run("bash", LAB / "storage/run.sh", target, capture=False, timeout=None)
    report = json.loads((target / "result.json").read_text())
    check(report["status"] == "ok", "Storage checks failed")
    report["publication"].pop("path")
    save(RESULTS / "storage.json", report)
    return {"profile_gb": report["profile_gb"], "versions": report["versions"]}


def quorum():
    path = RESULTS / "quorum.json"
    args = [sys.executable, "-B", LAB / "coordination/quorum.py", "--curral-bin", LIVE / "curral",
            "--output", path]
    if os.environ.get("LAB_ETCD_BIN"):
        args.extend(["--etcd-bin", os.environ["LAB_ETCD_BIN"]])
    run(*args, timeout=300, capture=False)
    return json.loads(path.read_text())


def window():
    seconds = int(os.getenv("LAB_SECONDS", "8"))
    rounds = int(os.getenv("LAB_ROUNDS", "3"))
    rates = tuple(int(os.getenv(env, value)) for env, value in
                  (("LAB_INTERACTIVE_RPS", "20"), ("LAB_BATCH_RPS", "3")))
    check(1 <= seconds <= 3600 and 1 <= rounds <= 10 and min(rates) >= 1
          and sum(rates) * seconds <= 100000, "Invalid lab window, rounds or arrival rates")
    return seconds, rounds, rates


def matrix():
    seconds, rounds, rates = window()
    path = RESULTS / "matrix.json"
    path.unlink(missing_ok=True)
    print(f"Matrix report: {path}", flush=True)
    run(sys.executable, "-B", LAB / "load/matrix.py", "--curral-bin", LIVE / "curral",
        "--output", path, "--seconds", seconds, "--rounds", rounds,
        "--arrivals", *rates,
        timeout=240 + (seconds + 45) * rounds * 4, capture=False)
    return {"rounds": rounds, "seconds": seconds, "rates": rates, "report": path.name}
