"""Deterministic cost windows for the local autoscaling demo."""

import unittest

from autoscale_cost import worker_cost


def event(kind, at, worker="batch-2", **fields):
    return {"event": kind, "monotonic": at, "worker": worker, **fields}


class WorkerCostTest(unittest.TestCase):
    def test_window_clips_both_ends_and_counts_drain_as_allocated(self):
        records = [
            event("worker_started", 0, pid=123, logs="/run/private"),
            event("worker_started", 1, worker="batch-1"),
            event("worker_ready", 3, boot_to_ready_seconds=2.9, key="secret"),
            event("worker_draining", 5),
            event("worker_drained", 6),
            event("worker_stopping", 7),
            event("worker_stopped", 8),
            event("worker_started", 9),
            event("worker_ready", 10),
            event("worker_draining", 13),
            event("worker_stopped", 14),
        ]
        self.assertEqual(worker_cost(records, 2, 12), {
            "allocated_seconds": 9.0,
            "ready_seconds": 4.0,
            "starts": 1,
            "stops": 1,
            "boot_seconds": [3.0, 1.0],
        })

    def test_warm_worker_stays_allocated_and_ready(self):
        records = [event("worker_started", 1), event("worker_ready", 2)]
        self.assertEqual(worker_cost(records, 3, 10), {
            "allocated_seconds": 7.0,
            "ready_seconds": 7.0,
            "starts": 0,
            "stops": 0,
            "boot_seconds": [],
        })

    def test_failed_boot_and_withdrawal_before_ready(self):
        records = [
            event("worker_started", 1),
            event("worker_start_abandoned", 2),
            event("worker_stopped", 3),
            event("worker_started", 4),
            event("worker_draining", 5),
            event("worker_stopped", 6),
        ]
        self.assertEqual(worker_cost(records, 1, 6), {
            "allocated_seconds": 4.0,
            "ready_seconds": 0.0,
            "starts": 2,
            "stops": 2,
            "boot_seconds": [],
        })

    def test_open_drain_is_allocated_through_end(self):
        records = [
            event("worker_started", 1),
            event("worker_ready", 2),
            event("worker_draining", 3),
        ]
        self.assertEqual(worker_cost(records, 4, 6), {
            "allocated_seconds": 2.0,
            "ready_seconds": 0.0,
            "starts": 0,
            "stops": 0,
            "boot_seconds": [],
        })

    def test_empty_window_allows_equal_timestamps_and_counts_boundary_events(self):
        records = [event(kind, 3) for kind in (
            "worker_started", "worker_ready", "worker_draining", "worker_stopped",
        )]
        self.assertEqual(worker_cost(records, 3, 3), {
            "allocated_seconds": 0.0,
            "ready_seconds": 0.0,
            "starts": 1,
            "stops": 1,
            "boot_seconds": [0.0],
        })

    def test_rounds_totals_after_summing_lifecycles(self):
        records = [
            event("worker_started", 0.0),
            event("worker_ready", 0.0001),
            event("worker_draining", 0.0005),
            event("worker_stopped", 0.0006),
            event("worker_started", 1.0),
            event("worker_ready", 1.0001),
            event("worker_draining", 1.0005),
            event("worker_stopped", 1.0006),
        ]
        self.assertEqual(worker_cost(records, 0, 2), {
            "allocated_seconds": 0.001,
            "ready_seconds": 0.001,
            "starts": 2,
            "stops": 2,
            "boot_seconds": [0.0, 0.0],
        })

    def test_other_workers_and_non_lifecycle_events_have_no_cost(self):
        records = [
            {"event": "controller_started", "monotonic": 1, "logs": "/run/private"},
            event("worker_started", 2, worker="batch-1"),
            event("scale_decision", 3, action="grow"),
        ]
        self.assertEqual(worker_cost(records, 0, 4), {
            "allocated_seconds": 0.0,
            "ready_seconds": 0.0,
            "starts": 0,
            "stops": 0,
            "boot_seconds": [],
        })

    def test_invalid_measurement_bounds(self):
        for start, end in ((2, 1), (True, 2), ("1", 2), (0, float("nan")),
                           (0, float("inf")), (-(10 ** 400), 0), (-1e308, 1e308)):
            with self.subTest(start=start, end=end), self.assertRaises(ValueError):
                worker_cost([], start, end)

    def test_invalid_records_and_event_order(self):
        for records in (
            [None],
            [{"monotonic": 1}],
            [{"event": "controller_started"}],
            [{"event": "worker_started", "monotonic": 1}],
            [event("worker_started", float("inf"))],
            [event("worker_started", True)],
            [event("worker_started", 2), event("worker_ready", 1)],
            [event("worker_started", -1e308), event("worker_ready", 1e308)],
        ):
            with self.subTest(records=records), self.assertRaises(ValueError):
                worker_cost(records, 0, 1e308)

    def test_invalid_lifecycle_transitions(self):
        for kinds in (
            ("worker_ready",),
            ("worker_draining",),
            ("worker_stopped",),
            ("worker_started", "worker_started"),
            ("worker_started", "worker_ready", "worker_ready"),
            ("worker_started", "worker_draining", "worker_draining"),
            ("worker_started", "worker_draining", "worker_ready"),
            ("worker_started", "worker_ready", "worker_stopped"),
            ("worker_started", "worker_stopped", "worker_stopped"),
        ):
            records = [event(kind, at) for at, kind in enumerate(kinds)]
            with self.subTest(kinds=kinds), self.assertRaisesRegex(ValueError, r"^unexpected worker_.* for batch-2$"):
                worker_cost(records, 0, 1)
