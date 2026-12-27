"""Adaptive and predictive scaling decisions for one StatefulSet pool."""

from dataclasses import replace

from autoscale_adaptive import AdaptivePolicy
from autoscale_calibration import Calibration
from autoscale_forecast import BurstForecast


class Policy:
    """Decide from stable gateway samples while learning across transitions.

    The controller handles floor recovery and waits for accepted inventory,
    readiness, and drain completion. Workers are listed in ordinal order.
    Use the same monotonic timestamp for observe() and decide() on a scrape.
    """

    def __init__(self, pool, interval=1.0, budget=20, predictive=True):
        self.pool = pool
        self._adaptive = AdaptivePolicy(
            up_samples=3, down_samples=30, cooldown=15, queue_target=.050,
            up_utilization=.85, down_utilization=.40, interval=interval,
        )
        predictive = predictive and pool.floor < pool.maximum
        self._calibration = Calibration(interval, budget) if predictive else None
        self._forecast = BurstForecast(interval, interval) if predictive else None
        self._observed_at = None
        self._expected = None
        self._issued = None

    def boot(self, seconds):
        """Record a successful provision-to-ready measurement."""
        if self._calibration is not None:
            self._calibration.ready(seconds)

    def changed(self, now):
        """Start cooldown and rebaseline the short histories after a scale."""
        self._adaptive.changed(now)

    def reset(self):
        """Disarm after an outage while keeping measured boots and charges."""
        self._adaptive.reset()
        if self._forecast is not None:
            self._forecast.reset()
        self._observed_at = None
        self._expected = None

    def observe(self, now, view, name):
        """Observe cadence on every successful scrape, including transitions."""
        if self._forecast is None or now == self._observed_at:
            return
        self._observed_at = now
        self._expected = None
        sample = view.pools.get(name)
        workers = (view.workers.get(worker) for worker in self.pool.workers)
        serving = [reading[0] for reading in workers if reading is not None and reading[1]]
        if sample is None or not serving:
            self._forecast.reset()
            return

        baseline = self.pool.floor * self.pool.slots
        demand = sum(serving) + sample.queued
        lead = self._calibration.window(self._forecast.pending)
        expected = self._forecast.observe(
            now, demand >= baseline, demand > baseline or sample.queued > 0, lead=lead,
        )
        if lead is not None:
            self._expected = expected

    def _admit(self, now):
        expected = self._expected
        calibration = self._calibration
        if calibration.last_skip == expected:
            return False
        if calibration.admit(now, expected, self._forecast.confidence) is not None:
            calibration.last_skip = expected
            return False
        return True

    def decide(self, now, view, name, size):
        """Return (grow or shrink, reason) or (None, None) for this scrape."""
        self.observe(now, view, name)
        sample = view.pools.get(name)
        workers = self.pool.workers[:size]
        readings = [view.workers.get(worker) for worker in workers]
        if (sample is None or not 0 < size <= self.pool.maximum
                or sample.capacity != size * self.pool.slots
                or any(reading is None or not reading[1] for reading in readings)):
            self._adaptive.reset()
            return None, None

        active = [reading[0] for reading in readings]
        sample = replace(sample, active=sum(active))
        pressures = [view.pressure.get(worker) for worker in workers]
        pressure = None if None in pressures else any(pressures)
        # Pressure alone warrants growth only when every worker has work.
        trigger = pressure if all(active) else False
        allow_shrink = active[-1] == 0 and pressure is False
        action = self._adaptive.decide(
            now, self.pool, size, sample, trigger, allow_shrink=allow_shrink,
        )
        if action == "grow":
            return action, self._adaptive.reason

        expected = self._expected
        if expected is not None:
            if action == "shrink" and size == self.pool.floor + 1 and self._admit(now):
                self._issued = expected
                return None, None
            if (size == self.pool.floor and pressure is not None and self._issued != expected
                    and now - self._adaptive.changed_at >= self._adaptive.cooldown
                    and self._admit(now)):
                self._issued = expected
                return "grow", "forecast"
        return action, self._adaptive.reason
