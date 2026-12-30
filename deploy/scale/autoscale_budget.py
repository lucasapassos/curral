"""Rolling worker-second budget for one pool's predictive prewarm attempts."""

from collections import deque
import math


def _finite_number(value):
    if type(value) not in (int, float):
        return None
    try:
        value = float(value)
    except OverflowError:
        return None
    return value if math.isfinite(value) else None


class PrewarmBudget:
    """Retain each approved charge for 60 seconds from the time it was granted."""

    def __init__(self, limit: int):
        if type(limit) is not int or not 0 <= limit <= 60:
            raise ValueError("prewarm budget limit must be an integer from 0 to 60")
        self._limit = limit
        self._last_now = None
        # At most 60 charges, plus one target barely past its charge's expiry
        # when clock rounding allowed a lead of 60 seconds.
        self._grants = deque()

    def _advance(self, now):
        if self._last_now is not None and now < self._last_now:
            return False
        self._last_now = now
        while self._grants:
            granted, target, _ = self._grants[0]
            if now - granted < 60 or now < target:
                break
            self._grants.popleft()
        return True

    def _remaining(self, now):
        return self._limit - sum(cost for granted, _, cost in self._grants if now - granted < 60)

    def remaining(self, now: float) -> int:
        """Return available worker-seconds, or zero for an invalid clock reading."""
        now = _finite_number(now)
        if now is None or not self._advance(now):
            return 0
        return self._remaining(now)

    def claim(self, now: float, expected: float, lead: float) -> bool:
        """Approve a future burst within reach, charging the configured lead once."""
        now = _finite_number(now)
        if now is None or not self._advance(now) or self._limit == 0:
            return False
        expected = _finite_number(expected)
        lead = _finite_number(lead)
        if expected is None or lead is None or expected <= now or lead <= 0:
            return False
        # Subtract the clock readings to check the horizon. Allow one clock
        # step for rounding, capped so huge inputs cannot stretch the horizon.
        tolerance = min(math.ulp(max(abs(now), abs(expected))), 1e-6)
        if expected - now - lead > tolerance:
            return False
        if any(target == expected for _, target, _ in self._grants):
            return True
        if lead > self._remaining(now):
            return False
        self._grants.append((now, expected, math.ceil(lead)))
        return True
