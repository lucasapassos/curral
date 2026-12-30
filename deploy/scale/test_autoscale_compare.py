"""The comparison must distinguish successful forecasts from reactive capacity."""

import unittest
from unittest.mock import patch

from autoscale_compare import report, validate_comparison


class ComparisonTest(unittest.TestCase):
    def setUp(self):
        self.rows = [{"ready_before": n} for n in [1, 1, 1, 2, 2]]
        self.launches = [{"at_seconds": t, "reason": "demand" if i < 3 else "forecast"}
                         for i, t in enumerate((2, 16, 30, 39.2, 53, 67.1))]
        self.cost = {"boot_seconds": [1.5] * 6}
        self.omitted = {"starts": 1, "stops": 1, "first_ready_to_drain_seconds": 4}

    def verify(self):
        validate_comparison("predictive", self.rows, self.launches, self.cost, self.omitted)

    def test_predictive_precedes_the_bursts(self):
        self.verify()
        self.rows[3]["ready_before"] = 1
        with self.assertRaises(RuntimeError):
            self.verify()

    def test_growth_must_be_predictive_and_on_time(self):
        self.launches[3]["reason"] = "demand"
        with self.assertRaises(RuntimeError):
            self.verify()
        self.launches[3]["reason"] = "forecast"
        self.cost["boot_seconds"][3] = 4
        with self.assertRaises(RuntimeError):
            self.verify()

    def test_omission_requires_observed_launch_and_drain(self):
        self.omitted["stops"] = 0
        with self.assertRaises(RuntimeError):
            self.verify()

    @patch("autoscale_compare.events")
    def test_outage_during_measurement_invalidates_trial(self, events):
        events.return_value = [{"event": "metrics_unavailable", "monotonic": 15}]
        with self.assertRaisesRegex(RuntimeError, "metrics outage"):
            report("predictive", None, 0, self.rows)

    def test_reactive_and_warm_controls(self):
        validate_comparison("warm", [{"ready_before": 2}] * 5, [], {"allocated_seconds": 84}, {})
        launches = [{"at_seconds": i * 14 + 2, "reason": "demand"} for i in range(5)]
        validate_comparison("reactive", [{"ready_before": 1}] * 5, launches, {"boot_seconds": [1] * 5}, {})
