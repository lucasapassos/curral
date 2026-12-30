"""Demand history and worker pressure for dedicated pool scaling."""

from collections import deque
import math

from autoscale_policy import ScalingPolicy


# The gateway drops an observation after five seconds (cluster_pressure.go).
# Repeated scrapes of one probe cannot prove sustained resource pressure.
PRESSURE_TTL = 5.0


class AdaptivePolicy(ScalingPolicy):
    def __init__(self, up_samples, down_samples, cooldown, queue_target, up_utilization,
                 down_utilization, history_samples=12, interval=1.0):
        if type(history_samples) is not int or history_samples < 1:
            raise ValueError("history_samples must be a positive integer")
        if not math.isfinite(interval) or interval <= 0:
            raise ValueError("interval must be finite and positive")
        super().__init__(up_samples, down_samples, cooldown, queue_target,
                         up_utilization, down_utilization)
        self._history = deque(maxlen=history_samples)
        self._max_gap = max(3 * interval, 3.0)
        self.reset()

    def reset(self):
        super().reset()
        self._history.clear()
        self._last = None
        self._hot_since = None
        self._hot_count = 0
        self.reason = None

    @property
    def peak(self):
        return max(self._history, default=0)

    def decide(self, now, pool, size, sample, pressure, *, allow_shrink=True):
        self.reason = None
        previous = self.previous
        if previous is not None and (
                not 0 < now - self._last <= self._max_gap
                or sample.capacity != previous.capacity
                or sample.refused < previous.refused
                or sample.queue_count < previous.queue_count
                or sample.queue_seconds < previous.queue_seconds):
            self.reset()
        self._last = now
        if self.previous is None or now - self.changed_at < self.cooldown:
            self.previous = sample
            return None

        # Only complete sampling intervals contribute to the window. The base
        # policy tracks quiet deltas (including refusals and mean queue wait).
        self._history.append(sample.active + sample.queued)
        if pressure is True and sample.active:
            if self._hot_since is None:
                self._hot_since = now
            self._hot_count += 1
        else:
            self._hot_since = None
            self._hot_count = 0

        action = super().decide(now, pool, size, sample, False,
                                allow_shrink=allow_shrink and pressure is False)
        if action == "grow":
            self.reason = "demand"
            return action

        # Keep resource and admission streaks independent. A single queue
        # spike after one hot probe must not complete a growth streak.
        if (size < pool.maximum and self._hot_count >= self.up_samples
                and now - self._hot_since >= PRESSURE_TTL):
            self.reason = "pressure"
            return "grow"

        remaining = (size - 1) * pool.slots
        if (action == "shrink" and self.low >= self._history.maxlen
                and remaining > 0 and self.peak / remaining < self.up_utilization):
            self.reason = "quiet"
            return action
        return None
