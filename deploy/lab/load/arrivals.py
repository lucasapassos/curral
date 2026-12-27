"""Fixed-rate checks from a short-lived client inside the lab namespace."""

from itertools import cycle
import time

import workload
from horizontal_load import Target, percentile_ms, run_step, summarize, workloads


OBJECTIVES = {"interactive": (.25, .99), "batch": (3, .95)}


class Credentials:
    """The single scheduler selects the next identity before submitting a task."""

    def __init__(self, keys):
        self.pools = {
            cls: cycle([keys[name] for label, name in workload.NUMBERED if label == kind])
            for cls, kind in (("interactive", "interactive"), ("batch", "heavy"))
        }

    def __getitem__(self, cls):
        return next(self.pools[cls])


def measure(directory, seconds, rates):
    keys = workload.fixture_keys(directory, True)
    target = Target("https://curral:8443", directory / "ca.pem")
    start = time.time()
    results, elapsed = run_step(target, Credentials(keys), workloads(workload.JOIN_ROWS),
                                rates, seconds, 32, 8)
    classes = {cls: summarize(rows, elapsed, *OBJECTIVES[cls]) for cls, rows in results.items()}
    for cls, rows in results.items():
        classes[cls]["valid_total_p50_ms"] = percentile_ms(
            [row.elapsed for row in rows if row.outcome == "valid"], .50)
    ok = all(c["meets_objective"] and not {"invalid", "scheduler_miss", "client_saturated"}.intersection(c["outcomes"])
             for c in classes.values())
    return {"profile": "arrivals", "load_start_unix": start, "seconds": seconds, "elapsed_s": elapsed, "rates": rates,
            "batch_join_rows": workload.JOIN_ROWS, "classes": classes, "ok": ok}
