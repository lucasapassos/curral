"""Stage controls and bounded telemetry for the isolated adaptive comparison."""

from concurrent.futures import ThreadPoolExecutor, wait
from math import isfinite
import re
from subprocess import SubprocessError
from time import monotonic, sleep


MODES = ("capacity", "adaptive-shadow", "adaptive")
BATCH_RPS = 2
PRESSURED_WORKER = "batch-2"
METRICS_PORT = 9091
PRESSURE_SECONDS = 30
TRANSITION_TIMEOUT = 10
POLL_SECONDS = .5
MAX_STAGE_POLLS = 5
METRICS_BYTES = 256 * 1024
HOT_CPU_RATIO = .90

GAUGES = {
    name: f'curral_gateway_worker_{name}{{worker="{PRESSURED_WORKER}"}}'
    for name in ("pressure_valid", "cpu_ratio", "pressure_hot")
}
ADAPTIVE_COUNTER = re.compile(
    r'curral_gateway_routing_adaptive_total\{class="batch",'
    r'decision="(cold|blocked|unstable|same|changed|would_change)",'
    r'demand="(unknown|light|medium|heavy)",pressure="(avoided|mixed|balanced|unavailable|skipped)"\}'
)

SCRAPE = f"""from http.client import HTTPConnection
import sys

conn = HTTPConnection("127.0.0.1", {METRICS_PORT}, timeout=2)
try:
    conn.request("GET", "/metrics")
    response = conn.getresponse()
    if response.status != 200:
        sys.exit("gateway metrics request failed")
    body = response.read({METRICS_BYTES + 1})
    if len(body) > {METRICS_BYTES}:
        sys.exit("gateway metrics response exceeded its byte limit")
    sys.stdout.buffer.write(body)
finally:
    conn.close()
"""

# The containers use the host monotonic clock. Both detached processes share
# the same deadline, including when the second exec takes longer to start.
BURN_CPU = """import sys
import time

deadline = float(sys.argv[1])
while time.monotonic() < deadline:
    pass
"""


class AdaptiveError(RuntimeError):
    pass


def parse_metrics(body, mode):
    gauges, counters = {}, {}
    for line in body.splitlines():
        fields = line.split()
        if not fields:
            continue
        key = fields[0]
        if key in GAUGES.values():
            selected = gauges
        elif mode != "capacity" and ADAPTIVE_COUNTER.fullmatch(key):
            selected = counters
        else:
            continue
        try:
            if len(fields) != 2 or key in selected:
                raise ValueError
            value = float(fields[1])
            if not isfinite(value) or value < 0:
                raise ValueError
            if key in (GAUGES["pressure_valid"], GAUGES["pressure_hot"]) and value not in (0, 1):
                raise ValueError
            if key == GAUGES["cpu_ratio"] and value > 1:
                raise ValueError
            if selected is counters and not value.is_integer():
                raise ValueError
        except ValueError:
            raise AdaptiveError(f"invalid gateway metrics sample for {key}") from None
        selected[key] = value
    return gauges, counters


def pressure_matches(gauges, hot):
    ratio = gauges.get(GAUGES["cpu_ratio"])
    return (gauges.get(GAUGES["pressure_valid"]) == 1
            and gauges.get(GAUGES["pressure_hot"]) == hot
            and ratio is not None and (ratio >= HOT_CPU_RATIO) == hot)


def wait_pressure(scrape, hot, deadline, stage):
    gauges = {}
    expected = "hot" if hot else "cool"
    while (remaining := deadline - monotonic()) > 0:
        try:
            gauges, _ = scrape(min(3, remaining))
        except AdaptiveError as exc:
            raise AdaptiveError(f"{stage} could not confirm {expected} telemetry for {PRESSURED_WORKER}: {exc}") from None
        if monotonic() <= deadline and pressure_matches(gauges, hot):
            return gauges
        sleep(min(POLL_SECONDS, max(0, deadline - monotonic())))
    observed = ", ".join(f"{name}={gauges.get(key, 'missing')}" for name, key in GAUGES.items())
    raise AdaptiveError(f"{stage} requires valid {expected} telemetry for {PRESSURED_WORKER}; last sample {observed}")


def observe_load(scrape, load, mode, pressure_end=None):
    gauges, start = scrape()
    if pressure_end is not None and (monotonic() >= pressure_end or not pressure_matches(gauges, True)):
        raise AdaptiveError(f"pressure load requires valid hot CPU telemetry for {PRESSURED_WORKER} at start")
    samples = [gauges]
    with ThreadPoolExecutor(max_workers=1) as executor:
        pending = executor.submit(load)
        for _ in range(MAX_STAGE_POLLS):
            finished, _ = wait((pending,), timeout=POLL_SECONDS)
            if finished:
                break
            gauges, _ = scrape()
            samples.append(gauges)
        response = pending.result()
    gauges, end = scrape()
    if pressure_end is not None and monotonic() >= pressure_end:
        raise AdaptiveError(f"CPU pressure on {PRESSURED_WORKER} ended before the final pressure scrape")
    samples.append(gauges)
    if any(end.get(key, -1) < value for key, value in start.items()):
        raise AdaptiveError("gateway adaptive routing counter disappeared or decreased during the stage")
    report = {"worker_pressure_samples": samples}
    if mode != "capacity":
        report["routing_adaptive_delta"] = {key: end[key] - start.get(key, 0) for key in end}
    return response, report


def verify_batch_counter(trial):
    reported = trial["metrics"].get("routing_adaptive_delta")
    by_worker = trial["classes"]["batch"]["by_worker"]
    if reported is None or sum(reported.values()) != sum(by_worker.values()):
        raise AdaptiveError(f"{trial['stage']} adaptive routing counters disagree with successful batch dispatches")


def run_stages(podman, containers, mode, measure):
    def scrape(timeout=3):
        try:
            body = podman("exec", containers["gateway"], "python3", "-c", SCRAPE, timeout=timeout)
        except (OSError, SubprocessError):
            raise AdaptiveError(f"{mode} could not read bounded gateway loopback metrics") from None
        return parse_metrics(body, mode)

    def stage(name, hot, deadline, pressure_end=None):
        gate = wait_pressure(scrape, hot, deadline, f"{mode} {name}")

        def observe(load):
            response, report = observe_load(scrape, load, mode, pressure_end)
            report["entry_pressure"] = gate
            return response, report

        measure(name, observe)

    stage("baseline", False, monotonic() + TRANSITION_TIMEOUT)

    ends_at = monotonic() + PRESSURE_SECONDS
    try:
        for _ in range(2):
            podman("exec", "--detach", containers[PRESSURED_WORKER], "python3", "-c",
                   BURN_CPU, str(ends_at), timeout=5)
    except (OSError, SubprocessError):
        raise AdaptiveError(f"{mode} could not start CPU pressure on {PRESSURED_WORKER}") from None
    stage("pressure", True, monotonic() + TRANSITION_TIMEOUT, pressure_end=ends_at)

    sleep(max(0, ends_at - monotonic()))
    stage("recovery", False, ends_at + TRANSITION_TIMEOUT)
