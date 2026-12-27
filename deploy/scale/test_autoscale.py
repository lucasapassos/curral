from dataclasses import replace
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from autoscale import Controller, Drain, Inventory, Worker
from autoscale_policy import Pool, PoolSample, ScalingPolicy, View, read_pools


def pool_config():
    return {"interactive": {"workers": ["a", "b"], "min": 1, "max": 2, "warm": 0, "slots": 1},
            "batch": {"workers": ["c", "d"], "min": 1, "max": 2, "warm": 0, "slots": 1}}


class InventoryTests(unittest.TestCase):
    def test_restart_preserves_generation_and_membership_is_complete(self):
        with TemporaryDirectory() as root:
            path = Path(root) / "workers.json"
            origins = {"a": "a=https://localhost:20000", "b": "b=https://localhost:20001"}
            inventory = Inventory(path, origins)
            self.assertEqual(inventory.publish({"a", "b"}), 1)
            self.assertEqual(inventory.publish({"b"}), 2)
            self.assertEqual(json.loads(path.read_text()), {"generation": 2, "workers": [origins["b"]]})
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            with self.assertRaises(ValueError):
                Inventory(path, origins)
            inventory.publish(set())
            restarted = Inventory(path, origins)
            self.assertEqual(restarted.publish({"a"}), 4)
            with self.assertRaises(KeyError):
                restarted.publish({"unknown"})
            self.assertEqual(restarted.members, {"a"})
            self.assertEqual(restarted.generation, 4)

    def test_failed_rename_keeps_old_inventory(self):
        with TemporaryDirectory() as root:
            path = Path(root) / "workers.json"
            inventory = Inventory(path, {"a": "a=https://localhost:20000"})
            inventory.publish(set())
            with patch.object(Path, "replace", side_effect=OSError("failed rename")):
                with self.assertRaises(OSError):
                    inventory.publish({"a"})
            self.assertEqual(inventory.generation, 1)
            self.assertEqual(json.loads(path.read_text()), {"generation": 1, "workers": []})
            self.assertEqual(list(Path(root).iterdir()), [path])


class BindingAndMetricsTests(unittest.TestCase):
    def test_invalid_pool_bindings(self):
        for invalid in ({"workers": ["a", "e"]}, {"workers": ["c", "bad\"id"]},
                        {"warm": 2}, {"slots": True}, {"max": 0}):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                config = pool_config()
                config["batch"].update(invalid)
                read_pools(config)

    def test_series_required_for_absent_workers_and_counters_may_be_missing(self):
        pools = read_pools(pool_config())
        samples = {"inventory_generation": 4.0}
        for name, pool in pools.items():
            for gauge in ("pool_capacity", "active", "queued"):
                samples[f'{gauge}{{class="{name}"}}'] = 0.0
            for worker in pool.workers:
                samples[f'worker_active{{worker="{worker}"}}'] = 0.0
                samples[f'worker_ready{{worker="{worker}"}}'] = 0.0
        samples['duration_seconds_sum{class="batch",stage="queue"}'] = 0.24
        samples['duration_seconds_count{class="batch",stage="queue"}'] = 2.0
        samples['requests_total{class="batch",status="503"}'] = 1.0
        view = View.from_samples(samples, pools)
        self.assertEqual(view.workers["b"], (0, False))
        self.assertEqual(view.pools["interactive"], PoolSample(0, 0, 0, 0, 0, 0))
        self.assertEqual(view.pools["batch"], PoolSample(0, 0, 0, 1, 0.24, 2))
        del samples['worker_active{worker="b"}']
        with self.assertRaises(ValueError):
            View.from_samples(samples, pools)


class PolicyTests(unittest.TestCase):
    def setUp(self):
        self.pool = Pool(("a", "b", "c"), 1, 3, 0, 2)
        self.policy = ScalingPolicy(2, 2, 5, 0.05, 0.85, 0.40)
        self.idle = PoolSample(4, 0, 0, 0, 0, 0)

    def test_independent_sustained_queue_loss_wait_and_resource_signals(self):
        cases = [(replace(self.idle, queued=1), replace(self.idle, queued=1), False),
                 (replace(self.idle, refused=1), replace(self.idle, refused=2), False),
                 (replace(self.idle, queue_count=1, queue_seconds=.06),
                  replace(self.idle, queue_count=2, queue_seconds=.12), False),
                 (replace(self.idle, active=4), replace(self.idle, active=4), False),
                 (replace(self.idle, active=2), replace(self.idle, active=2), True)]
        for first, second, pressure in cases:
            with self.subTest(first=first, second=second, pressure=pressure):
                self.policy.reset()
                self.assertIsNone(self.policy.decide(0, self.pool, 2, self.idle, False))
                self.assertIsNone(self.policy.decide(1, self.pool, 2, first, pressure))
                self.assertEqual(self.policy.decide(2, self.pool, 2, second, pressure), "grow")
                self.assertIsNone(self.policy.decide(3, self.pool, 3, second, pressure))

    def test_warm_floor_cooldown_and_hysteresis(self):
        self.policy.changed(0)
        for now in range(5):
            self.assertIsNone(self.policy.decide(now, self.pool, 2, self.idle, False))
        self.assertIsNone(self.policy.decide(5, self.pool, 2, self.idle, False))
        warm = replace(self.pool, warm=1)
        self.assertIsNone(self.policy.decide(6, warm, 2, self.idle, False))
        self.assertEqual(self.policy.decide(7, self.pool, 2, self.idle, False), "shrink")
        self.assertIsNone(self.policy.decide(8, self.pool, 2, self.idle, True))
        self.assertIsNone(self.policy.decide(9, self.pool, 2, self.idle, False))

    def test_counter_reset_and_missing_sample_break_streak(self):
        baseline = replace(self.idle, refused=10)
        self.policy.decide(0, self.pool, 2, baseline, False)
        self.policy.decide(1, self.pool, 2, replace(baseline, refused=11), False)
        self.assertIsNone(self.policy.decide(2, self.pool, 2, self.idle, False))
        self.assertIsNone(self.policy.decide(3, self.pool, 2, replace(self.idle, queued=1), False))
        self.policy.reset()
        self.assertIsNone(self.policy.decide(4, self.pool, 2, replace(self.idle, queued=1), False))
        self.assertIsNone(self.policy.decide(5, self.pool, 2, replace(self.idle, queued=1), False))


class PoolReconcileTests(unittest.TestCase):
    def setUp(self):
        self.pool = Pool(("a", "b", "c", "d"), 1, 3, 0, 1)
        self.controller = object.__new__(Controller)
        self.controller.policy = {"batch": ScalingPolicy(2, 2, 0, 0.05, 0.85, 0.40)}
        self.controller.retry_at = {"batch": 0}
        self.controller.failed_at = {}
        self.controller.forecasts = {}
        self.controller.inventory = SimpleNamespace(generation=4, members={"a"})
        self.draining = Worker(Mock(), 0, 0, drain=Drain(4, acknowledged=True))
        self.ready = Worker(Mock(), 0, 0)
        self.ready.pressure = Mock(return_value=False)
        self.controller.workers = {"a": self.ready, "b": self.draining}
        self.controller.headroom = Mock(return_value=True)
        self.controller.launch_worker = Mock()
        self.controller.drain = Mock()
        self.view = View(4, {"a": (0, True), "b": (1, False), "c": (0, False), "d": (0, False)},
                         {"batch": PoolSample(1, 1, 0, 0, 0, 0)})

    def reconcile(self, view, times=range(3)):
        for now in times:
            self.controller.reconcile_pool("batch", self.pool, now, view)

    def test_queued_work_can_start_spare_worker_during_uncertain_drain(self):
        self.reconcile(replace(self.view, pools={"batch": replace(self.view.pools["batch"], queued=1)}))
        self.controller.launch_worker.assert_called_once_with("batch", "c", 2)
        self.assertIs(self.controller.workers["b"], self.draining)
        self.assertEqual(self.controller.inventory.members, {"a"})
        self.draining.process.terminate.assert_not_called()
        self.controller.drain.assert_not_called()

    def test_draining_allocation_counts_toward_max_even_with_spare_binding(self):
        self.pool = replace(self.pool, maximum=2)
        self.reconcile(replace(self.view, pools={"batch": replace(self.view.pools["batch"], queued=1)}))
        self.controller.launch_worker.assert_not_called()
        self.controller.headroom.assert_not_called()

    def test_uncertain_reservation_alone_does_not_trigger_growth(self):
        self.reconcile(self.view)
        self.controller.launch_worker.assert_not_called()

    def test_quiet_pool_waits_for_existing_drain_to_exit_before_shrinking(self):
        worker = Worker(Mock(), 0, 0)
        worker.pressure = Mock(return_value=False)
        self.controller.workers["c"] = worker
        self.controller.inventory.members.add("c")
        view = replace(self.view, workers={**self.view.workers, "c": (0, True)},
                       pools={"batch": replace(self.view.pools["batch"], capacity=2)})
        self.reconcile(view)
        self.controller.drain.assert_not_called()
        del self.controller.workers["b"]
        view = replace(view, workers={**view.workers, "b": (0, False)},
                       pools={"batch": replace(view.pools["batch"], active=0)})
        self.reconcile(view, times=[3])
        self.controller.drain.assert_not_called()
        self.reconcile(view, times=[4])
        self.controller.drain.assert_called_once_with({"c"}, "quiet")


class DrainTests(unittest.TestCase):
    def test_worker_receives_sigterm_only_after_fence_and_confirmed_zero(self):
        controller = object.__new__(Controller)
        controller.args = SimpleNamespace(drain_timeout=30)
        process = Mock()
        process.pid = 12345
        process.poll.return_value = None
        controller.workers = {"a": Worker(process, 0, 0, ever_published=True, drain=Drain(3))}
        statuses = [View(2, {"a": (0, False)}, {}), View(3, {"a": (0, False)}, {}), None,
                    View(3, {"a": (1, False)}, {}), View(3, {"a": (0, True)}, {})]
        for now, status in enumerate(statuses):
            controller.reconcile_workers(now, status, stopping=False)
            process.terminate.assert_not_called()
        controller.reconcile_workers(5, View(4, {"a": (0, False)}, {}), stopping=False)
        process.terminate.assert_called_once()

    def test_open_drain_sample_cannot_confirm_even_when_all_gauges_are_zero(self):
        drain = Drain(4)
        zero = View(4, {"a": (0, False)}, {})
        self.assertFalse(drain.confirmed(zero, "a"))
        self.assertTrue(drain.confirmed(zero, "a"))


if __name__ == "__main__":
    unittest.main()
