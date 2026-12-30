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
        self._calibration = Calibration(interval, budget if predictive else 0)
        self._interval = interval
        self._forecast = BurstForecast(interval, interval) if predictive else None
        self._observed_at = None
        self._refused = None
        self._expected = None
        self._issued = None
        self._reset_backlog()

    def boot(self, seconds):
        """Record a successful provision-to-ready measurement."""
        self._calibration.ready(seconds)

    def _reset_backlog(self):
        self._last_at = None
        self._prior_rate = None
        self._queued_since = None
        self._slow = False
        self._high_since = None
        self.deferred = False

    def unstable(self):
        """Drop short-term evidence without interrupting burst observation."""
        self._adaptive.reset()
        self._reset_backlog()

    def _backlog(self, now, sample):
        """Look ahead only on consecutive, stable, post-cooldown intervals."""
        previous = self._adaptive.previous
        if (previous is None or self._last_at is None
                or not 0 < now - self._last_at <= max(3 * self._interval, 3)
                or previous.capacity != sample.capacity
                or sample.refused < previous.refused
                or sample.queue_count < previous.queue_count
                or sample.queue_seconds < previous.queue_seconds):
            self._reset_backlog()
        if now - self._adaptive.changed_at < self._adaptive.cooldown:
            return False

        last, self._last_at = self._last_at, now
        if not sample.queued:
            self._queued_since = None
        elif self._queued_since is None:
            self._queued_since = now
        if last is None:
            return False

        completed = sample.queue_count - previous.queue_count
        wait = sample.queue_seconds - previous.queue_seconds
        slow = completed > 0 and wait >= completed * self._adaptive.queue_target
        sustained = slow and self._slow
        self._slow = slow
        rate = (sample.active + sample.queued - previous.active - previous.queued) / (now - last)
        prior, self._prior_rate = self._prior_rate, rate
        lead = self._calibration.lead
        if lead is None or sample.active * 2 < sample.capacity or rate < 0:
            return False

        # Queue age here measures continuous observed occupancy, not the
        # residence time of a particular request. Never extrapolate a single jump.
        aging = (self._queued_since is not None
                 and now - self._queued_since >= self._interval)
        if aging or sustained:
            return True
        if prior is None or min(prior, rate) <= 0:
            return False
        horizon = min(lead, self._adaptive.cooldown)
        return sample.active + sample.queued + min(prior, rate) * horizon > sample.capacity

    def changed(self, now):
        """Start cooldown and rebaseline the short histories after a scale."""
        self._adaptive.changed(now)
        self._reset_backlog()

    def reset(self):
        """Disarm after an outage while keeping measured boots and charges."""
        self.unstable()
        if self._forecast is not None:
            self._forecast.reset()
        self._observed_at = None
        self._refused = None
        self._expected = None

    def observe(self, now, view, name):
        """Observe cadence on every successful scrape, including transitions."""
        if self._forecast is None or now == self._observed_at:
            return
        continuous = (self._observed_at is not None
                      and 0 < now - self._observed_at <= 3 * self._interval)
        self._observed_at = now
        self._expected = None
        sample = view.pools.get(name)
        workers = (view.workers.get(worker) for worker in self.pool.workers)
        serving = [reading[0] for reading in workers if reading is not None and reading[1]]
        if sample is None or not serving:
            self._forecast.reset()
            self._refused = None
            return

        baseline = self.pool.floor * self.pool.slots
        demand = sum(serving) + sample.queued
        # A full floor can reject work between scrapes without a visible
        # queue. Only a fresh delta during a busy episode proves overload.
        refused = continuous and self._refused is not None and sample.refused > self._refused
        self._refused = sample.refused
        lead = self._calibration.window(self._forecast.pending)
        expected = self._forecast.observe(
            now, demand >= baseline, demand > baseline or sample.queued > 0 or refused, lead=lead,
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

    def evidence(self, now):
        confidence = self._forecast.confidence if self._forecast is not None else 0
        fields = self._calibration.evidence(now, confidence)
        if self._expected is not None:
            fields["forecast_in_seconds"] = round(self._expected - now, 3)
        return fields

    def _transient(self, now, sample, previous, pressure):
        """Give utilization alone at most one startup horizon to persist."""
        lead = self._calibration.lead
        if (lead is None or pressure or sample.active >= sample.capacity or sample.queued
                or sample.refused > previous.refused or self._slow):
            return False
        return now - self._high_since < min(lead, self._adaptive.cooldown)

    def decide(self, now, view, name, size):
        """Return (grow or shrink, reason) or (None, None) for this scrape."""
        self.observe(now, view, name)
        sample = view.pools.get(name)
        workers = self.pool.workers[:size]
        readings = [view.workers.get(worker) for worker in workers]
        if (sample is None or not 0 < size <= self.pool.maximum
                or sample.capacity != size * self.pool.slots
                or any(reading is None or not reading[1] for reading in readings)):
            self.unstable()
            return None, None

        active = [reading[0] for reading in readings]
        sample = replace(sample, active=sum(active))
        pressures = [view.pressure.get(worker) for worker in workers]
        pressure = None if None in pressures else any(pressures)
        # Pressure alone warrants growth only when every worker has work.
        trigger = pressure if all(active) else False
        allow_shrink = active[-1] == 0 and pressure is False
        previous = self._adaptive.previous
        backlog = self._backlog(now, sample)
        action = self._adaptive.decide(
            now, self.pool, size, sample, trigger, allow_shrink=allow_shrink,
        )
        # Adaptive resets high on gaps, counter resets and quiet intervals.
        # Preserve its streak during deferral so sustained demand can act
        # immediately at the deadline or when spare capacity disappears.
        if self._adaptive.high <= 1:
            self._high_since = now
        self.deferred = False
        if action == "grow":
            if (self._adaptive.reason != "demand" or backlog
                    or not self._transient(now, sample, previous, trigger)):
                return action, self._adaptive.reason
            self.deferred = True
            action = None
        if backlog and size < self.pool.maximum:
            return "grow", "backlog"

        expected = self._expected
        if expected is not None:
            if action == "shrink" and size == self.pool.floor + 1 and self._admit(now):
                self._issued = expected
                return None, None
            if (size == self.pool.floor and pressure is not None and self._issued != expected
                    and now - self._adaptive.changed_at >= self._adaptive.cooldown
                    and self._admit(now)):
                self._issued = expected
                self.deferred = False
                return "grow", "forecast"
        if self.deferred:
            return None, None
        return action, self._adaptive.reason
