"""Summarize the extra batch worker's cost from controller event timestamps."""

import math


LIFECYCLE_EVENTS = ("worker_started", "worker_ready", "worker_draining", "worker_stopped")


def _timestamp(value, label):
    if type(value) not in (int, float):
        raise ValueError(f"{label} must be a finite number")
    try:
        seconds = float(value)
    except OverflowError:
        raise ValueError(f"{label} must be a finite number") from None
    if not math.isfinite(seconds):
        raise ValueError(f"{label} must be a finite number")
    return seconds


def worker_cost(events, start, end):
    """Measure batch-2 in the inclusive monotonic window from start to end.

    Open allocation and readiness intervals extend to the window end. Boot
    samples use the full start-to-ready duration for each readiness event in
    the window, including a boot that began before the window.
    """
    start = _timestamp(start, "measurement start")
    end = _timestamp(end, "measurement end")
    window_seconds = end - start
    if not math.isfinite(window_seconds) or window_seconds < 0:
        raise ValueError("measurement window must have a finite, nonnegative duration")

    def overlap(opened, closed):
        return max(0.0, min(end, closed) - max(start, opened))

    allocated = ready = 0.0
    starts = stops = 0
    boot_seconds = []
    started_at = ready_at = None
    draining = False
    previous = -math.inf

    for record in events:
        if not isinstance(record, dict) or not isinstance(record.get("event"), str):
            raise ValueError("invalid controller event")
        at = _timestamp(record.get("monotonic"), "event monotonic timestamp")
        if at < previous:
            raise ValueError("controller events must be in monotonic order")
        previous = at

        kind = record["event"]
        if kind not in LIFECYCLE_EVENTS:
            continue
        worker = record.get("worker")
        if not isinstance(worker, str) or not worker:
            raise ValueError("lifecycle event requires a worker ID")
        if worker != "batch-2":
            continue

        in_window = start <= at <= end
        if kind == "worker_started" and started_at is None:
            started_at = at
            starts += in_window
        elif kind == "worker_ready" and started_at is not None and ready_at is None and not draining:
            ready_at = at
            if in_window:
                boot = at - started_at
                if not math.isfinite(boot):
                    raise ValueError("batch-2 boot duration must be finite")
                boot_seconds.append(round(boot, 3))
        elif kind == "worker_draining" and started_at is not None and not draining:
            # A published worker can be withdrawn before it first becomes ready.
            if ready_at is not None:
                ready += overlap(ready_at, at)
            ready_at = None
            draining = True
        elif kind == "worker_stopped" and started_at is not None and ready_at is None:
            # An unpublished worker can stop during boot without a drain.
            allocated += overlap(started_at, at)
            started_at = None
            draining = False
            stops += in_window
        else:
            raise ValueError(f"unexpected {kind} for batch-2")

    if started_at is not None:
        allocated += overlap(started_at, end)
    if ready_at is not None:
        ready += overlap(ready_at, end)

    allocated_seconds = round(allocated, 3)
    ready_seconds = round(ready, 3)
    if not 0 <= ready_seconds <= allocated_seconds <= round(window_seconds, 3):
        raise ValueError("batch-2 duration totals are outside the measurement bounds")

    return {
        "allocated_seconds": allocated_seconds,
        "ready_seconds": ready_seconds,
        "starts": starts,
        "stops": stops,
        "boot_seconds": boot_seconds,
    }
