"""Integration boundaries between adaptive policy, membership and worker startup."""

from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from autoscale import Controller, Inventory, Worker, event
from autoscale_policy import Pool, PoolSample, View


class AdaptiveControllerTest(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        options = SimpleNamespace(up_samples=2, down_samples=2, cooldown=0, queue_target=.05,
                                  up_utilization=.85, down_utilization=.4, history_samples=3, interval=1,
                                  scaling_mode="adaptive", routing_mode="adaptive-shadow",
                                  base_port=17000, curral_bin="curral")
        self.pool = Pool(("a", "b", "c"), 1, 3, 0, 4)
        pools = {"batch": self.pool, "interactive": Pool(("x",), 1, 1, 0, 1)}
        inventory = SimpleNamespace(generation=4, members={"a", "b", "x"}, path=root / "workers.json")
        self.controller = Controller(options, pools, root, root, inventory, {"a": 17002})
        for worker in inventory.members:
            self.controller.workers[worker] = SimpleNamespace(drain=None, stopping_at=None)
        self.controller.headroom = Mock(return_value=True)
        self.controller.drain = Mock()
        events = patch("autoscale.event")
        self.log = events.start()
        self.addCleanup(events.stop)

    def observe(self, times, pressure, *, active=(0, 0), queued=0, generation=4):
        workers = {"a": (active[0], True), "b": (active[1], True), "c": (0, False), "x": (1, True)}
        sample = PoolSample(8, sum(active), queued, 0, 0, 0)
        view = View(generation, workers, {"batch": sample}, dict(pressure, x=True))
        for now in times:
            self.controller.reconcile_pool("batch", self.pool, now, view)

    def test_idle_hot_and_incomplete_workers_block_shrink_without_triggering_growth(self):
        self.controller.launch_worker = Mock()
        self.observe(range(5), {"a": False, "b": True}, active=(1, 0))
        self.observe(range(5, 10), {"a": False})
        self.controller.drain.assert_not_called()
        self.controller.launch_worker.assert_not_called()
        self.observe([10, 11], {"a": False}, queued=1)
        self.controller.launch_worker.assert_called_once_with("batch", "c", 11)
        self.assertEqual(self.log.call_args.kwargs["pressure"], "unknown")

    def test_telemetry_growth_checks_headroom_and_generation(self):
        self.controller.launch_worker = Mock()
        pressure = {"a": True, "b": False}
        self.observe(range(5), pressure, active=(1, 0), generation=3)
        self.controller.headroom.assert_not_called()
        self.observe(range(5, 13), pressure, active=(1, 0))
        self.controller.headroom.assert_not_called()
        self.controller.headroom.return_value = False
        self.observe(range(13, 19), pressure, active=(1, 1))
        self.controller.launch_worker.assert_not_called()
        self.log.assert_not_called()
        self.controller.headroom.return_value = True
        self.observe([19], pressure, active=(1, 1))
        self.controller.launch_worker.assert_called_once_with("batch", "c", 19)
        self.assertEqual(self.log.call_args.kwargs["reason"], "pressure")
        self.assertEqual(self.log.call_args.kwargs["peak"], 2)

    def test_shrink_skips_busy_last_member_and_unrelated_pool_pressure(self):
        self.observe(range(4), {"a": False, "b": False}, active=(0, 1))
        self.controller.drain.assert_called_once_with({"a"}, "quiet")
        self.assertEqual(self.log.call_args.kwargs["worker"], "a")

    def test_failed_binding_yields_to_another_spare_for_floor(self):
        self.controller.launch_worker = Mock()
        self.controller.workers.clear()
        self.controller.inventory.members.clear()
        self.controller.delay_retry("a", 0)
        view = View(4, dict.fromkeys("abc", (0, False)), {})
        self.controller.reconcile_pool("batch", self.pool, 1, view)
        self.controller.launch_worker.assert_called_once_with("batch", "b", 1)

    @patch("autoscale.worker_budget", return_value=Path("/example"))
    def test_publication_failure_distinguishes_rename_from_directory_sync(self, _budget):
        c = self.controller
        c.args.startup_timeout = c.args.drain_timeout = 30
        c.listener_up = Mock(return_value=True)
        c.inventory = Inventory(c.inventory.path, {"a": "a=https://localhost:17002"})
        node = Worker(Mock(), 0, 0)
        node.process.poll.return_value = None
        c.workers = {"a": node}
        view = View(0, {"a": (0, False)}, {})
        with patch.object(Path, "replace", side_effect=OSError("rename")), self.assertRaises(OSError):
            c.reconcile_workers(1, view, stopping=False)
        self.assertFalse(node.ever_published)
        with patch("autoscale.os.fsync", side_effect=[None, OSError("directory")]), self.assertRaises(OSError):
            c.reconcile_workers(2, view, stopping=False)
        self.assertTrue(node.ever_published)
        self.assertEqual(c.inventory.members, {"a"})
        node.process.terminate.assert_not_called()

    @patch("autoscale.time.sleep")
    def test_long_interval_does_not_delay_shutdown_fence(self, sleep):
        c = self.controller
        del c.drain  # Exercise the real inventory publication and fence.
        sleep.side_effect = [None, None]
        c.args.interval = 60
        c.args.drain_timeout = 90
        c.gateway = Mock()
        c.gateway.poll.return_value = None
        c.inventory = Inventory(c.inventory.path, {"a": "a=https://localhost:17002"})
        c.inventory.publish({"a"})
        node = Worker(Mock(), 0, 0, ever_published=True)
        node.process.poll.side_effect = lambda: 0 if node.process.terminate.called else None
        c.workers = {"a": node}
        c.view = Mock(side_effect=[View(2, {"a": (0, False)}, {})] * 2)
        with patch("autoscale.os.fsync", side_effect=[None, OSError("directory")]), self.assertRaises(OSError):
            c.shutdown()
        self.assertEqual(c.view.call_count, 2)
        node.process.terminate.assert_called_once()
        c.gateway.terminate.assert_called_once()
        self.assertTrue(all(call.args[0] <= .5 for call in sleep.call_args_list))

    def test_complete_map_and_separate_worker_and_gateway_flags(self):
        with patch("autoscale.start") as start, patch("autoscale.scoped", side_effect=lambda cmd: cmd):
            self.controller.launch_gateway()
            gateway = start.call_args.args[0]
            self.controller.launch_worker("batch", "a", 0)
            worker = start.call_args.args[0]
        self.assertNotIn("--worker-telemetry", gateway)
        self.assertIn("--worker-telemetry", worker)
        self.assertNotIn("--routing-mode", worker)
        self.assertIn("adaptive-shadow", gateway)
        for cmd in (worker, gateway):
            for flag in ("--memory-limit", "--threads", "--max-temp-size"):
                self.assertNotIn(flag, cmd)
            profiles = [cmd[i + 1] for i, arg in enumerate(cmd) if arg == "--worker-resources"]
            self.assertCountEqual(profiles, [f"{w}=1:128:1024" for w in "abcx"])


class EventTests(unittest.TestCase):
    @patch("builtins.print", side_effect=BrokenPipeError)
    def test_logging_failure_does_not_abort_cleanup(self, output):
        event("worker_draining", worker="a")
        self.assertEqual(output.call_count, 2)
