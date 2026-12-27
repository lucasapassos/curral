"""Exercise the installed admin CLI, observing real operator convergence."""

import os

from deployment import GATEWAYS, idle, obj, validate
from drills import baseline
from runtime import LIVE, NS, check, forward, k, run, until
from autoscale_policy import scrape


def exercise():
    baseline()
    validate()
    idle()
    gateway = "curral-0-gateway"
    pool = "curral-0-batch"
    scope = ["--gateway", gateway, "--namespace", NS, "--context", os.environ["LAB_CONTEXT"]]

    def cli(action, *args):
        return run(LIVE / "curral", "cluster", action, *scope, *args, timeout=60)

    def target(replicas, apply=True):
        return cli("scale", "--class", "batch", "--replicas", replicas, *(["--apply"] if apply else []))

    def converged(size):
        with forward(GATEWAYS[0], 9090) as (port,):
            def at_target():
                sts = obj("sts", pool)
                if sts["spec"]["replicas"] != size or sts["status"].get("readyReplicas") != size:
                    return False
                observed = scrape(port)
                return (observed.get('pool_capacity{class="batch"}') == size
                        and observed.get('worker_ready{worker="curral-0-batch-1"}') == size - 1)
            until(at_target, f"operator convergence to {size}", 120)

    reads = ["status", "doctor", "diagnose", "workers", "queries", "queues", "history"]
    for command in reads:
        cli(command)
    converged(1)
    check("preview" in target("2", False), "Expected admin preview")
    check("previous_target=auto" in target("2", False), "Preview modified target")
    try:
        target("2")
        converged(2)
        cli("drain", "--class", "batch", "--apply")
        converged(1)
        k("wait", "--for=delete", "pod/curral-0-batch-1", "--timeout=90s")
    finally:
        target("auto")
    check("previous_target=auto" in target("2", False), "Override still set")
    # Simulate a broken manual override. Exclusive creation protects an
    # existing request and the CLI must explicitly opt back into automation.
    k("exec", GATEWAYS[0], "-c", "operator", "--", "python3", "-I", "-c",
      "with open('/inventory/batch.desired', 'x') as f: f.write('invalid')")
    try:
        check("previous_target=invalid" in target("auto", False), "Missing invalid target warning")
    finally:
        cleared = target("auto")
    check("previous_target=invalid" in cleared and "previous_target=auto" in target("2", False),
          "Invalid target was not cleared by explicit auto request")
    return {"reads": reads, "batch_replicas": [1, 2, 1], "automatic": True,
            "invalid_override_cleared": True, **validate()}
