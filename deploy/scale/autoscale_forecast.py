"""Constant-space recurring demand forecast for one pool."""

import math
from collections import deque
from typing import Optional


class BurstForecast:
    """Learn start-to-start timing independently of changes in pool size."""

    def __init__(self, interval, lead):
        if not math.isfinite(interval) or interval <= 0:
            raise ValueError("interval must be finite and positive")
        if not math.isfinite(lead) or lead <= 0:
            raise ValueError("lead must be finite and positive")
        self._max_gap = 3 * interval
        self._lead = lead
        self.reset()

    def reset(self):
        self._last = None
        self._candidate = None
        self._active = False
        self._quiet = False
        self._forget_pattern()

    def _forget_pattern(self):
        self._episodes = deque(maxlen=3)
        self._anticipated = False
        self._expected = None
        self._tolerance = 0

    def _start(self, start, stressed):
        # An on-time recurrence can retain the original overload evidence
        # even if prewarming has since eliminated the queue.
        if self._expected is not None and abs(start - self._expected) > self._tolerance:
            self._forget_pattern()
        self._anticipated = self._expected is not None
        self._expected = None
        self._episodes.append((start, stressed))

    def _periods(self):
        (first, _), (second, _), (start, _) = self._episodes
        return second - first, start - second

    @property
    def pending(self) -> Optional[float]:
        return self._expected

    @property
    def confidence(self) -> float:
        """Agreement of the last two periods while a forecast is pending."""
        if self._expected is None:
            return 0.0
        previous, latest = self._periods()
        return 1.0 - abs(latest - previous) / previous

    def _finish(self):
        # Overload may first appear well into the episode.
        if len(self._episodes) < 3:
            return

        start, stressed = self._episodes[-1]
        previous, latest = self._periods()
        if max(previous, latest) > 3600 or abs(latest - previous) > .15 * previous:
            if self._anticipated:
                self._forget_pattern()
                self._episodes.append((start, stressed))
            return
        if self._anticipated or any(overload for _, overload in self._episodes):
            period = (previous + latest) / 2
            self._expected = start + period
            self._tolerance = .15 * period

    def observe(self, now: float, busy: bool, stressed: bool, *,
                lead: Optional[float] = None) -> Optional[float]:
        """Return the upcoming start in the idle window for this sample's lead."""
        if lead is None:
            lead = self._lead
        elif not math.isfinite(lead) or lead <= 0:
            raise ValueError("lead must be finite and positive")
        if not math.isfinite(now):
            self.reset()
            return None
        if self._last is not None and not 0 < now - self._last <= self._max_gap:
            self.reset()
        self._last = now

        # Confirm each edge with two samples, dating a start to the first.
        # A pending start can still be confirmed just beyond the jitter limit.
        if busy:
            self._quiet = False
            if self._active:
                if stressed:
                    start, _ = self._episodes[-1]
                    self._episodes[-1] = (start, True)
            elif self._candidate is None:
                self._candidate = (now, stressed)
            else:
                start, overload = self._candidate
                self._candidate = None
                self._active = True
                self._start(start, overload or stressed)
            return None

        self._candidate = None
        if self._active:
            if not self._quiet:
                self._quiet = True
                return None
            self._active = False
            self._finish()
        if self._expected is not None and now > self._expected + self._tolerance:
            self._forget_pattern()
        # Lead can change after training without changing the learned cadence.
        if (self._expected is not None and self._expected - lead <= now < self._expected
                and lead < min(self._periods())):
            return self._expected
        return None
