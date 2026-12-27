import json
import unittest
from unittest.mock import patch

import cluster_capacity
import deployment
import node_loss
from runtime import CommandError, run


class CapacityTests(unittest.TestCase):
    def test_selection_keeps_coordinator_and_one_shard(self):
        placements = {"curral-quota-0": "quota", "curral-0-batch-0": "shared",
                      "curral-1-batch-0": "shared", "curral-0-interactive-0": "better"}
        self.assertEqual(node_loss.choose_node(placements), ("better", {deployment.GATEWAYS[1]}))
        del placements["curral-0-interactive-0"]
        self.assertEqual(node_loss.choose_node(placements), ("shared", set()))

    def test_cpu_deltas_do_not_charge_replaced_pods_for_past_activity(self):
        report = cluster_capacity.resource_summary([
            {"first": (1000, 100), "stable": (0, 5)},
            {"next": (2000, 10), "stable": (10**9, 20)},
        ])
        self.assertEqual(report["peak_working_set_bytes"], 105)
        self.assertEqual(report["cpu_s"], 1)
        with self.assertRaises(RuntimeError):
            cluster_capacity.resource_summary([{}])

    def test_invalid_rates_block_before_maintenance(self):
        with patch.dict("os.environ", {"LAB_SECONDS": "3601"}), patch("cluster_capacity.uninstall") as remove:
            with self.assertRaises(RuntimeError):
                cluster_capacity.exercise()
            remove.assert_not_called()

    def test_worker_distribution_counts_only_successful_gateway_decisions(self):
        worker = "curral-1-batch-0"
        record = {"worker_id": worker, "decided_by": "gateway", "status": 200}
        events = [record, dict(record, decided_by="peer"), dict(record, status=503), record]
        lines = "\n".join(map(json.dumps, events))
        with patch("cluster_capacity.run", side_effect=[str(10 + len(lines)), lines]) as command:
            self.assertEqual(cluster_capacity.distribution([("node", "file", 10)]), {worker: 2})
            self.assertIn("+11", command.call_args.args)
        with patch("cluster_capacity.run", return_value="9"), self.assertRaises(RuntimeError):
            cluster_capacity.distribution([("node", "file", 10)])

    def test_capacity_dispatch_after_scale_modules_are_imported(self):
        import lab
        with patch("lab.runtime.verify"), patch.object(cluster_capacity, "exercise", return_value=42):
            self.assertEqual(lab.dispatch("capacity"), 42)

    def test_driver_status_is_available_without_printing_arguments(self):
        import sys
        with self.assertRaises(CommandError) as error:
            run(sys.executable, "-c", "raise SystemExit(2)", "private")
        self.assertEqual(error.exception.code, 2)
        self.assertNotIn("private", str(error.exception))

    def test_drain_surviving_gateway_on_partial_teardown(self):
        with patch("deployment.releases", side_effect=[{"curral": {}}, {}]), \
                patch("deployment.helm", return_value='{"gateway":{"replicas":2},"quota":{"backend":"memory"}}'), \
                patch("deployment.obj", return_value={"items": []}), \
                patch("deployment.k", side_effect=["", "pod/gateway"]), \
                patch("deployment.idle") as drain, patch("deployment.stop_pools"):
            deployment.uninstall()
        drain.assert_called_once_with([deployment.GATEWAYS[1]], bindings=8)
