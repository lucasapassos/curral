"""Local, per-pool prewarm timing and admission."""

from collections import deque
import math

from autoscale_budget import PrewarmBudget


# The gateway's pool membership probe runs every two seconds. Its phase
# relative to a future launch can differ from all the recorded boots.
PROBE_SECONDS = 2
MIN_CONFIDENCE = .93


class Calibration:
    def __init__(self, interval, budget):
        self.interval = interval
        self.budget = PrewarmBudget(budget)
        self.boots = deque(maxlen=32)
        self.last_skip = None
        self.granted = None
        self.granted_lead = None

    def ready(self, seconds):
        if math.isfinite(seconds) and seconds > 0:
            self.boots.append(seconds)

    @property
    def lead(self):
        if len(self.boots) < 3:
            return None
        p95 = sorted(self.boots)[math.ceil(.95 * len(self.boots)) - 1]
        return p95 + PROBE_SECONDS + self.interval

    def window(self, pending):
        # A fast boot can lower p95. Protect the already reserved window
        # through its original target even when that very boot changes p95.
        if pending is not None and pending == self.granted:
            return self.granted_lead
        return self.lead

    def admit(self, now, expected, confidence):
        """Return the rejection reason, or None for a covered forecast."""
        if not MIN_CONFIDENCE <= confidence <= 1:
            return "confidence"
        lead = self.window(expected)
        if lead is None:
            return "learning"
        if not self.budget.claim(now, expected, lead):
            return "budget"
        self.granted = expected
        self.granted_lead = lead
        return None

    def evidence(self, now, confidence):
        return {"forecast_confidence": round(confidence, 4),
                "forecast_lead_seconds": round(self.lead, 3) if self.lead is not None else None,
                "boot_samples": len(self.boots), "budget_remaining_seconds": self.budget.remaining(now)}
