"""Predictive policy integration with admission, membership and launch limits."""

from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from autoscale import Controller
from autoscale_calibration import Calibration
from autoscale_policy import Pool, PoolSample, View


class PredictiveControllerTest(unittest.TestCase):
    def setUp(self):
        args = SimpleNamespace(up_samples=3, down_samples=2, cooldown=1, queue_target=.05,
                               up_utilization=.85, down_utilization=.4, history_samples=2, interval=.25,
                               scaling_mode="predictive", forecast_lead=4, routing_mode="off")
        self.pool = Pool(("a", "b", "c"), 1, 3, 0, 1)
        pools = {"batch": self.pool, "interactive": Pool(("x", "y"), 1, 2, 1, 1)}
        inventory = SimpleNamespace(generation=4, members={"a"})
        c = Controller(args, pools, Path("."), Path("."), inventory, {})
        c.workers = {"a": SimpleNamespace(drain=None, stopping_at=None)}
        c.headroom = Mock(return_value=True)
        c.drain, c.launch_worker = Mock(), Mock()
        self.controller = c
        log = patch("autoscale.event")
        self.event = log.start()
        self.addCleanup(log.stop)

    def tick(self, now, *, busy=False, known=True, generation=4, spare=False):
        active = int(busy)
        workers = {"a": (active, True), "b": (0, spare), "c": (0, False)}
        sample = PoolSample(1 + spare, active, active, 0, 0, 0)
        view = View(generation, workers, {"batch": sample}, {"a": False if known else None, "b": False})
        with patch("autoscale.time.monotonic", return_value=now):
            self.controller.reconcile_pool("batch", self.pool, now, view)

    def train(self):
        c = self.controller
        c.headroom.return_value = False
        for i in range(152):
            self.tick(i / 4, busy=i % 56 < 12)
        c.headroom.return_value = True
        c.launch_worker.assert_not_called()

    def test_one_launch_per_forecast_after_all_guards(self):
        c = self.controller
        self.assertNotIn("interactive", c.forecasts)
        self.train()
        self.tick(38, known=False)
        self.tick(38.25, generation=3)
        c.headroom.return_value = False
        self.tick(38.5)
        c.headroom.return_value = True
        c.policy["batch"].changed(38.5)
        self.tick(38.75)
        self.tick(39)
        self.tick(39.25)
        c.launch_worker.assert_not_called()
        for i in range(158, 171):
            self.tick(i / 4)
        c.launch_worker.assert_called_once_with("batch", "b", 39.5)
        self.event.assert_called_once()
        self.assertEqual(self.event.call_args.kwargs["reason"], "forecast")
        self.assertEqual(self.event.call_args.kwargs["forecast_in_seconds"], 2.5)

    def test_hold_spare_during_lead_and_drain_when_burst_is_missing(self):
        c = self.controller
        self.train()
        c.workers["b"] = SimpleNamespace(drain=None, stopping_at=None)
        c.inventory.members.add("b")
        for i in range(152, 168):
            self.tick(i / 4, spare=True)
        c.drain.assert_not_called()
        c.launch_worker.assert_not_called()
        self.tick(42, spare=True)
        self.tick(42.25, spare=True)
        c.drain.assert_called_once_with({"b"}, "quiet")

    def test_no_speculation_during_drain_and_retry(self):
        c = self.controller
        self.train()
        c.workers["b"] = SimpleNamespace(drain=object(), stopping_at=None)
        self.tick(38)
        del c.workers["b"]
        c.delay_retry("b", 38)
        for i in range(153, 168):
            self.tick(i / 4)
        c.launch_worker.assert_not_called()

    def test_delayed_host_check_cannot_issue_expired_forecast(self):
        self.train()
        view = View(4, {"a": (0, True), "b": (0, False), "c": (0, False)},
                    {"batch": PoolSample(1, 0, 0, 0, 0, 0)}, {"a": False})
        with patch("autoscale.time.monotonic", return_value=42):
            self.controller.reconcile_pool("batch", self.pool, 38, view)
        self.controller.launch_worker.assert_not_called()
        self.event.assert_not_called()

    def auto(self, budget):
        calibration = Calibration(.25, budget)
        for boot in (1, 1.75, 1.5):
            calibration.ready(boot)
        self.controller.calibration["batch"] = calibration
        return calibration

    def test_budget_refusal_does_not_block_demand(self):
        self.auto(0)
        self.train()
        for i in range(152, 168):
            self.tick(i / 4)
        self.controller.launch_worker.assert_not_called()
        self.event.assert_called_once()
        self.assertEqual(self.event.call_args.kwargs["reason"], "budget")
        for i in range(168, 171):
            self.tick(i / 4, busy=True)
        self.controller.launch_worker.assert_called_once()
        self.assertEqual(self.event.call_args.kwargs["reason"], "demand")

    def test_retaining_spare_requires_budget(self):
        self.auto(0)
        self.train()
        self.controller.workers["b"] = SimpleNamespace(drain=None, stopping_at=None)
        self.controller.inventory.members.add("b")
        for i in range(152, 155):
            self.tick(i / 4, spare=True)
        self.controller.drain.assert_called_once_with({"b"}, "quiet")

    def test_blocked_logging_cannot_trigger_late_growth_or_refund(self):
        calibration = self.auto(4)
        self.train()
        with patch("autoscale.time.monotonic", side_effect=[38, 42]):
            view = View(4, {"a": (0, True), "b": (0, False), "c": (0, False)},
                        {"batch": PoolSample(1, 0, 0, 0, 0, 0)}, {"a": False})
            self.controller.reconcile_pool("batch", self.pool, 38, view)
        self.controller.launch_worker.assert_not_called()
        self.assertEqual(self.event.call_args.args[0], "forecast_expired")
        self.controller.forecasts["batch"].reset()
        self.assertEqual(calibration.budget.remaining(42), 0)

    def test_predictive_mode_still_grows_for_unexpected_demand(self):
        for i in range(4):
            self.tick(i / 4, busy=True, known=False)
        self.controller.launch_worker.assert_called_once_with("batch", "b", .75)
        self.assertEqual(self.event.call_args.kwargs["reason"], "demand")
