"""Observe four real, equally spaced bursts against one Kubernetes batch pool."""

from concurrent.futures import ThreadPoolExecutor
import json
import time

from deployment import GATEWAYS, clients, idle, validate
from drills import baseline, process_ids
from failures import memory_profile
from runtime import RESULTS, check, forward, k, save
from autoscale_policy import scrape
from mixed_gateway import SHORT_SQL, heavy_workload
from smoke import lookup

PERIOD = 72
POD = GATEWAYS[1]
CAPACITY = 'pool_capacity{class="batch"}'
ACTIVE = 'active{class="batch"}'


def evidence():
    rows = []
    for line in k("logs", POD, "-c", "operator", "--tail=500").splitlines():
        row = json.loads(line)
        if row.get("pool") == "batch" and row.get("event") in ("decision", "ready"):
            rows.append({key: row[key] for key in (
                "event", "action", "reason", "seconds", "boot_samples", "forecast_in_seconds",
                "forecast_confidence", "forecast_lead_seconds", "budget_remaining_seconds",
                "active", "queued", "capacity", "previous_capacity") if key in row})
    return rows


def pulse(client, port, observer, pool):
    # A CTE stays on this gateway. Otherwise the normal one-hop overflow
    # could hide pressure on this local class from the operator.
    sql, expected = heavy_workload(26000)
    second = f"WITH result AS ({SHORT_SQL}) SELECT n FROM result"
    capacity = scrape(observer)[CAPACITY]
    started = time.monotonic()
    first = pool.submit(lookup, client, port, "batch-a", 200, sql, expected)
    while scrape(observer)[ACTIVE] < 1:
        if first.done() or time.monotonic() - started > 5:
            first.result()
            raise RuntimeError("Batch did not remain active")
        time.sleep(.05)
    lookup(client, port, "interactive")
    queued = time.monotonic()
    status = lookup(client, port, "batch-b", (200, 503), second)
    seconds = round(time.monotonic() - queued, 3)
    first.result()
    return {"capacity_before": capacity, "interactive": 200, "batch_status": status,
            "second_batch_s": seconds, "elapsed_s": round(time.monotonic() - started, 3)}


def exercise():
    memory_profile()
    baseline()
    validate()
    idle()
    owners = process_ids()
    before = evidence()
    report = {"period_s": PERIOD, "join_rows": 26000, "rounds": [], "ok": False}
    path = RESULTS / "recurring.json"
    save(path, report)
    with forward(POD, 8443, 9090) as (port, observer), ThreadPoolExecutor(max_workers=1) as pool:
        c = clients()
        start = time.monotonic()
        for index in range(4):
            due = start + index * PERIOD
            time.sleep(max(0, due - time.monotonic()))
            check(time.monotonic() - due < 1, "Missed recurring arrival")
            row = pulse(c, port, observer, pool)
            report["rounds"].append(row)
            report["operator"] = evidence()[len(before):]
            save(path, report)
            print(f"Round {index + 1} of 4", row, flush=True)
    baseline()
    idle()
    check(process_ids() == owners, "Gateway or coordinator restarted during training")
    events = evidence()
    check(events[:len(before)] == before, "Operator log changed during calibration")
    report["operator"] = events[len(before):]
    report["forecast_starts"] = sum(row.get("action") == "grow" and row.get("reason") == "forecast"
                                    for row in report["operator"])
    report["ok"] = all(row["batch_status"] == 200 for row in report["rounds"])
    save(path, report)
    check(report["ok"], f"Batch refusals observed, see {path}")
    return report
