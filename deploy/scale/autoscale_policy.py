"""Signals and scaling policy for the dedicated local worker pools."""

from dataclasses import dataclass, field
from http.client import HTTPConnection
import math
import re

from run import HOST


CLASSES = ("interactive", "batch")
MAX_GENERATION = (1 << 53) - 1  # Prometheus samples are float64.
WORKER_ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}")
PREFIX = "curral_gateway_"
# Nine worker series with 64-character IDs can exceed 1 MiB at 1024 bindings.
MAX_SCRAPE_BYTES = 2 << 20
PRESSURE_GAUGES = ("pressure_valid", "pressure_hot", "cpu_ratio", "memory_ratio", "spill_ratio")
PRESSURE_PREFIXES = tuple("worker_" + name + "{" for name in PRESSURE_GAUGES)


@dataclass(frozen=True)
class Pool:
    workers: tuple
    minimum: int
    maximum: int
    warm: int
    slots: int

    @property
    def floor(self):
        return self.minimum + self.warm


def read_pools(config):
    if not isinstance(config, dict) or set(config) != set(CLASSES):
        raise ValueError("configure exactly interactive and batch pools")
    pools = {}
    seen = set()
    for name in CLASSES:
        pool = config[name]
        if not isinstance(pool, dict) or set(pool) != {"workers", "min", "max", "warm", "slots"}:
            raise ValueError(f"{name} requires workers, min, max, warm and slots")
        workers = pool["workers"]
        minimum, maximum, warm, slots = (pool[key] for key in ("min", "max", "warm", "slots"))
        if (not isinstance(workers, list)
                or any(not isinstance(worker, str) or not WORKER_ID.fullmatch(worker) for worker in workers)
                or "gateway" in workers or len(set(workers)) != len(workers) or seen.intersection(workers)):
            raise ValueError(f"{name} requires unique worker IDs using letters, numbers, hyphens or underscores")
        if (any(type(n) is not int for n in (minimum, maximum, warm, slots))
                or warm < 0 or not 1 <= minimum <= minimum + warm <= maximum <= len(workers)
                or not 1 <= slots <= 128):
            raise ValueError(f"invalid bounds, warm capacity or slots for {name}")
        seen.update(workers)
        pools[name] = Pool(tuple(workers), minimum, maximum, warm, slots)
    if len(seen) > 1024:
        raise ValueError("at most 1024 worker bindings are supported")
    return pools


def scrape(port):
    connection = HTTPConnection(HOST, port, timeout=2)
    try:
        connection.request("GET", "/metrics")
        response = connection.getresponse()
        body = response.read(MAX_SCRAPE_BYTES + 1)
        if response.status != 200 or len(body) > MAX_SCRAPE_BYTES:
            raise ValueError(f"invalid metrics response (HTTP {response.status})")
        samples = {}
        for line in body.decode().splitlines():
            if line.startswith((PREFIX, "process_start_time_seconds ")):
                key, *fields = line.removeprefix(PREFIX).split()
                try:
                    raw, = fields
                    value = float(raw)
                    if key in samples or not math.isfinite(value) or value < 0:
                        raise ValueError
                except ValueError:
                    if not key.startswith(PRESSURE_PREFIXES):
                        raise ValueError(f"invalid metrics sample {key}") from None
                    # Keep duplicates invalid even if a later value looks cool.
                    value = math.nan
                samples[key] = value
        return samples
    finally:
        connection.close()


def count(samples, key, default=None):
    value = samples.get(key, default)
    if type(value) not in (int, float) or not 0 <= value <= MAX_GENERATION or int(value) != value:
        raise ValueError(f"missing or invalid metric {key}")
    return int(value)


def nonnegative(value):
    return type(value) in (int, float) and 0 <= value < math.inf


def worker_pressure(samples, label):
    values = [samples.get("worker_" + name + label) for name in PRESSURE_GAUGES]
    if not all(map(nonnegative, values)):
        return None
    valid, hot, cpu, memory, spill = values
    if valid != 1 or hot not in (0, 1) or cpu > 1:
        return None
    # Match workerPressure.hot in cluster_pressure.go. Memory and spill can exceed budget.
    measured = cpu >= .90 or memory >= .85 or spill >= .75
    return measured if measured == hot else None


@dataclass(frozen=True)
class View:
    generation: int
    workers: dict
    pools: dict
    pressure: dict = field(default_factory=dict)

    @classmethod
    def from_samples(cls, samples, pools):
        generation = count(samples, "inventory_generation")
        workers, signals, pressure = {}, {}, {}
        for name, pool in pools.items():
            for worker in pool.workers:
                label = f'{{worker="{worker}"}}'
                active = count(samples, "worker_active" + label)
                ready = count(samples, "worker_ready" + label)
                if active > pool.slots or ready not in (0, 1):
                    raise ValueError(f"invalid metrics for worker {worker}")
                workers[worker] = (active, bool(ready))
                pressure[worker] = worker_pressure(samples, label) if ready else None
            label = f'{{class="{name}"}}'
            histogram = label[:-1] + ',stage="queue"}'
            sum_key = "duration_seconds_sum" + histogram
            count_key = "duration_seconds_count" + histogram
            if (sum_key in samples) != (count_key in samples):
                raise ValueError(f"incomplete queue histogram for {name}")
            seconds = samples.get(sum_key, 0)
            observations = count(samples, count_key, 0)
            if not nonnegative(seconds) or (observations == 0 and seconds != 0):
                raise ValueError(f"invalid queue histogram for {name}")
            signals[name] = PoolSample(
                count(samples, "pool_capacity" + label), count(samples, "active" + label),
                count(samples, "queued" + label),
                count(samples, f'requests_total{{class="{name}",status="503"}}', 0),
                seconds, observations,
            )
        return cls(generation, workers, signals, pressure)


@dataclass(frozen=True)
class PoolSample:
    capacity: int
    active: int
    queued: int
    refused: int
    queue_seconds: float
    queue_count: int


@dataclass
class ScalingPolicy:
    up_samples: int
    down_samples: int
    cooldown: float
    queue_target: float
    up_utilization: float
    down_utilization: float
    previous: PoolSample = None
    high: int = 0
    low: int = 0
    changed_at: float = -math.inf

    def reset(self):
        self.previous = None
        self.high = self.low = 0

    def changed(self, now):
        self.reset()
        self.changed_at = now

    def decide(self, now, pool, size, sample, pressure, *, allow_shrink=True):
        previous, self.previous = self.previous, sample
        if previous is None or now - self.changed_at < self.cooldown:
            return None
        refused = sample.refused - previous.refused
        queue_count = sample.queue_count - previous.queue_count
        queue_seconds = sample.queue_seconds - previous.queue_seconds
        if min(refused, queue_count, queue_seconds) < 0:
            self.high = self.low = 0
            return None
        queue_wait = queue_seconds / queue_count if queue_count else 0
        utilization = sample.active / sample.capacity if sample.capacity else 0
        demand = (sample.queued > 0 or refused > 0 or queue_wait >= self.queue_target
                  or utilization >= self.up_utilization or (pressure and utilization > self.down_utilization))
        quiet = (allow_shrink and not demand and not pressure and utilization <= self.down_utilization
                 and sample.active <= (size - 1) * pool.slots)
        self.high = self.high + 1 if demand else 0
        self.low = self.low + 1 if quiet else 0
        if size < pool.maximum and self.high >= self.up_samples:
            return "grow"
        if size > pool.floor and self.low >= self.down_samples:
            return "shrink"
        return None
