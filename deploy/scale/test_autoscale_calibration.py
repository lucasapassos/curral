"""Auto lead, measured readiness, confidence and rolling prewarm limits."""

from contextlib import redirect_stderr
import io
import math
import unittest
from unittest.mock import patch

from autoscale import main
from autoscale_calibration import Calibration
from autoscale_compare import check_readiness


class CalibrationTest(unittest.TestCase):
    def test_cold_start_and_percentile_window(self):
        sample = Calibration(.25, 20)
        for boot in (math.nan, math.inf, -1, 0, 1, 2):
            sample.ready(boot)
        self.assertIsNone(sample.lead)
        self.assertEqual(sample.admit(14, 14.1, 1), "learning")
        for boot in range(3, 36):
            sample.ready(boot)
        self.assertEqual(len(sample.boots), 32)
        self.assertEqual(sample.lead, 36.25)

    def test_timing_change_preserves_paid_window_for_this_burst_only(self):
        sample = Calibration(.25, 20)
        for boot in [12] + [1] * 18:
            sample.ready(boot)
        self.assertIsNone(sample.admit(20, 34, 1))
        sample.ready(1)
        self.assertEqual(sample.window(34), 14.25)
        self.assertEqual(sample.window(54), 3.25)
        self.assertIsNone(sample.admit(22, 34, 1))
        self.assertEqual(sample.budget.remaining(22), 5)
        self.assertIsNone(sample.admit(51, 54, 1))
        self.assertEqual(sample.budget.remaining(51), 1)
        self.assertEqual(sample.admit(71, 74, 1), "budget")

    def test_irregularity_and_oversized_boot_suppress_prewarm(self):
        sample = Calibration(.25, 20)
        for boot in (18, 1, 1):
            sample.ready(boot)
        for score in (.929, math.nan):
            self.assertEqual(sample.admit(10, 24, score), "confidence")
        self.assertEqual(sample.admit(10, 24, .93), "budget")
        self.assertEqual(sample.budget.remaining(10), 20)

    def test_readiness_timestamp_includes_launch_delay(self):
        events = [{"event": "worker_ready", "worker": "batch-2", "monotonic": 14.1}]
        with self.assertRaisesRegex(RuntimeError, "after forecast"):
            check_readiness(events, 10, 20, [{"reason": "forecast"}], [4])

    def test_invalid_flags_never_start_controller(self):
        base = ["autoscale", "--state", ".", "--release", ".", "--config", "config.json"]
        predictive = ["--scaling-mode", "predictive"]
        for extra in (["--forecast-lead", "auto"], predictive + ["--forecast-budget", "20"],
                      predictive + ["--forecast-lead", "nan"],
                      predictive + ["--forecast-lead", "auto", "--forecast-budget", "61"],
                      predictive + ["--forecast-lead", "auto", "--forecast-budget", "-1"]):
            with patch("sys.argv", base + extra), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as err:
                main()
            self.assertEqual(err.exception.code, 2)
