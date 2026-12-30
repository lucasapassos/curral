"""Load generator inside a separate network namespace. Read credentials only on stdin."""

from dataclasses import asdict
from http.client import HTTPSConnection, HTTPException
import json
import sys
from time import monotonic, sleep

from horizontal_load import CLASSES, Target, run_step, scalar
from m8_queries import cases
from mixed_gateway import SHORT_SQL


def queries(rows):
    sql, expected = cases(rows)["window"]
    return {"interactive": (SHORT_SQL, 7), "batch": (f"SELECT answer AS n FROM ({sql}) AS result", expected)}


def ready(target):
    deadline = monotonic() + 30
    while monotonic() < deadline:
        conn = HTTPSConnection(target.host, target.port, context=target.context, timeout=2)
        try:
            conn.request("GET", "/readyz")
            if conn.getresponse().status == 200:
                return
        except (HTTPException, OSError):
            pass
        finally:
            conn.close()
        sleep(.2)
    raise RuntimeError("isolated gateway did not become ready")


def run(params):
    target = Target("https://gateway:8443", "/bench/ca.pem")
    tokens, rows = params["tokens"], params["rows"]
    tasks = queries(rows)
    if params["mode"] == "limits":
        from isolated_limit import probe
        ready(target)
        return probe(target, tokens["batch"], rows)
    if params["mode"] == "warmup":
        ready(target)
        samples = {cls: [scalar(target, tokens[cls], tasks[cls], monotonic(), 10)
                         for _ in range(params["workers"][cls])] for cls in CLASSES}
        if any(r.outcome != "valid" for group in samples.values() for r in group):
            raise RuntimeError("isolated warmup failed")
        elapsed = None
    else:
        samples, elapsed = run_step(target, tokens, tasks, params["rates"], params["seconds"], 16, 10)
    return {"elapsed": elapsed, "samples": {cls: [asdict(r) for r in results]
                                            for cls, results in samples.items()}}


if __name__ == "__main__":
    print(json.dumps(run(json.load(sys.stdin)), allow_nan=False))
