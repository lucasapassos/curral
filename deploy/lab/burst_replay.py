"""Offline Kubernetes Policy replay. All times and requests are synthetic.

Each FIFO request occupies one slot for one half-second tick. Requests finish
before the next tick's arrivals. Pack lower ordinals first so a useful start
actually serves overflow. A late start serves nothing before removal, including
an unused prediction after the trace stops. Idle seconds count fully idle ready
workers above the floor, excluding provisioning and fenced drains.
"""

from collections import Counter, deque
from dataclasses import replace

from runtime import check
from autoscale_policy import Pool, PoolSample, View
from policy import Policy


NAME = "batch"
POOL = Pool(("batch-0", "batch-1", "batch-2"), minimum=1, maximum=3, warm=0, slots=4)
TICKS = 2  # per second, with one controller scrape per second
BOOT = 2
TAIL = 180  # include missed recurrences and cooldown through final scale-in


def _trace(starts, duration=2, batch=8):
    return {tick: batch for start in starts
            for tick in range(start * TICKS, (start + duration) * TICKS)}


def _replay(arrivals, predictive, budget, *, pool=POOL, prior_boots=0):
    policy = Policy(pool, predictive=predictive, budget=budget)
    for _ in range(prior_boots):
        policy.boot(BOOT)
    growth_deferred = 0
    queue = deque()
    # Each entry above the floor tracks whether this particular boot did work.
    used = [False] * pool.floor
    boot_at = drain_at = None
    reasons = Counter(forecast=0)
    forecast_ordinals = set()
    unused_forecasts = 0
    generation = 1
    peak = pool.floor
    useful = late = idle = waited = served = wait_ticks = max_wait = 0
    end = max(arrivals) + 1 + TAIL * TICKS
    for tick in range(end):
        now = tick / TICKS
        if boot_at is not None and now - boot_at == BOOT:
            used.append(False)
            policy.boot(now - boot_at)
            boot_at = None

        queue.extend([tick] * arrivals.get(tick, 0))
        active = []
        for ordinal in range(len(used)):
            count = min(pool.slots, len(queue))
            active.append(count)
            if count:
                used[ordinal] = True
            for _ in range(count):
                wait = tick - queue.popleft()
                max_wait = max(max_wait, wait)
                wait_ticks += wait
                waited += int(wait > 0)
                served += 1

        if tick % TICKS == 0:
            size = len(used)
            workers = {worker: (active[i], True) if i < size else (0, False)
                       for i, worker in enumerate(pool.workers)}
            sample = PoolSample(size * pool.slots, sum(active), len(queue), 0,
                                wait_ticks / TICKS, served)
            view = View(generation, workers, {NAME: sample}, dict.fromkeys(workers, False))
            policy.observe(now, view, NAME)
            if boot_at is not None or drain_at is not None:
                policy.unstable()
                # One scrape to accept the fence and another to confirm drain.
                if drain_at is not None and now - drain_at == 2:
                    policy.changed(now)
                    drain_at = None
            else:
                was_deferred = policy.deferred
                action, reason = policy.decide(now, view, NAME, size)
                # Match the controller's growth_deferred event once per streak.
                if action is None and policy.deferred and not was_deferred:
                    growth_deferred += 1
                if action is not None:
                    check(action in ("grow", "shrink") and reason, "Invalid replay decision")
                    reasons[reason] += 1
                    generation += 1
                    policy.changed(now)
                    if action == "grow":
                        check(size < pool.maximum, "Replay exceeded maximum")
                        peak = max(peak, size + 1)
                        if reason == "forecast":
                            forecast_ordinals.add(size)
                        boot_at = now
                    else:
                        check(size > pool.floor and not active[-1], "Unsafe replay shrink")
                        drain_at = now
                        active.pop()
                        if used.pop():
                            useful += 1
                        else:
                            late += 1
                            unused_forecasts += int(size - 1 in forecast_ordinals)
                        forecast_ordinals.discard(size - 1)
        idle += active[pool.floor:].count(0)

    check(not queue and served == sum(arrivals.values()), "Replay lost work")
    check(boot_at is None and drain_at is None and len(used) == pool.floor,
          "Replay did not settle at floor")
    check(sum(reasons.values()) == 2 * (useful + late), "Unmatched replay transitions")
    check((predictive and budget > 0) or not reasons["forecast"], "Unexpected prewarm")
    return {
        "reasons": dict(reasons), "peak_workers": peak,
        "growth_deferred": growth_deferred, "served": served,
        "useful_starts": useful, "late_starts": late,
        "unused_forecasts": unused_forecasts,
        "idle_extra_worker_seconds": idle / TICKS,
        "waited": waited, "queue_wait_seconds": wait_ticks / TICKS,
        "max_wait_seconds": max_wait / TICKS,
    }


def _deferral():
    """Isolate boot calibration with forecasting off and two ready workers."""
    pool = replace(POOL, minimum=2)
    short = _trace((10,), duration=4, batch=7)
    # Sustain utilization past the five-second horizon, then need the spare.
    sustained = _trace((10,), duration=8, batch=7)
    sustained.update(_trace((18,), duration=8, batch=10))
    result = {
        "floor": pool.floor, "slots_per_worker": pool.slots,
        "active_slots": 7, "pressure": False, "short_seconds": 4,
        "prior_boots": {"untrained": 0, "calibrated": 3},
    }
    for case, arrivals in (("short", short), ("sustained", sustained)):
        result[case] = {
            mode: _replay(arrivals, False, 0, pool=pool, prior_boots=boots)
            for mode, boots in result["prior_boots"].items()
        }
        untrained, calibrated = result[case]["untrained"], result[case]["calibrated"]
        check(untrained["growth_deferred"] == 0 and calibrated["growth_deferred"] == 1,
              "Unexpected utilization deferral count")
        if case == "short":
            check(untrained["late_starts"] == 1 and calibrated["peak_workers"] == pool.floor
                  and calibrated["idle_extra_worker_seconds"] < untrained["idle_extra_worker_seconds"],
                  "Short plateau did not avoid an idle start")
        else:
            for run in result[case].values():
                check(run["useful_starts"] == 1 and run["served"] == sum(arrivals.values())
                      and run["waited"] == 0, "Sustained demand lacked ready capacity")
    return result


def exercise():
    """Compare open-loop traces, seeding boots only in the deferral experiment."""
    cases = {}
    for name, arrivals in (
        ("regular", _trace(range(10, 550, 90))),
        ("irregular", _trace((10, 87, 205, 273, 389, 460))),
        ("sustained", _trace((10,), duration=60, batch=9)),
    ):
        cases[name] = {
            "requests": sum(arrivals.values()),
            "reactive": _replay(arrivals, False, 20),
            "predictive": _replay(arrivals, True, 20),
        }
        if name == "regular":
            for budget in (0, 4):
                control = _replay(arrivals, True, budget)
                # The observed two-second boot plus probe and scrape costs five.
                check(control == cases[name]["reactive"], "Insufficient budget altered replay")
                cases[name][f"budget_{budget}"] = control
    check(cases["regular"]["predictive"]["reasons"]["forecast"] > 0,
          "Trained replay never forecast a burst")
    return {
        "synthetic": True, "boot_seconds": BOOT, "service_seconds": 1 / TICKS,
        "floor": POOL.floor, "maximum": POOL.maximum, "slots": POOL.slots,
        "prewarm_budget_seconds": 20, "tail_seconds": TAIL, "cases": cases,
        "deferral": _deferral(),
    }
