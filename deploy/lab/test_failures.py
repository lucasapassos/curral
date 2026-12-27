"""Offline checks for failure evidence and coordinated recovery."""

from contextlib import nullcontext
from http.client import IncompleteRead
import unittest
from unittest.mock import Mock, patch

import failures


class FailureEvidence(unittest.TestCase):
    def test_only_truncated_stream_counts_as_interruption(self):
        response = Mock()
        response.read.side_effect = [b"row\n", IncompleteRead(b"row\npart")]
        self.assertEqual(failures.interrupted(response), 3)
        response.read.side_effect = [b"row\n", b""]
        with self.assertRaisesRegex(RuntimeError, "clean HTTP"):
            failures.interrupted(response)
        response.read.side_effect = TimeoutError()
        with self.assertRaises(TimeoutError):
            failures.interrupted(response)
        timeouts = []
        self.assertEqual(failures.interrupted(response, client_timeouts=timeouts), 1)
        self.assertEqual(timeouts, [True])
        response.read.side_effect = [b""]
        with self.assertRaisesRegex(RuntimeError, "clean HTTP"):
            failures.interrupted(response, client_timeouts=timeouts)

    def test_exact_local_reservation(self):
        metrics = {"uncertain_pending": 0, 'worker_active{worker="curral-1-batch-1"}': 1}
        self.assertEqual(failures.active(metrics, 1), "curral-1-batch-1")
        with self.assertRaises(RuntimeError):
            failures.active(metrics, 0)
        metrics["uncertain_pending"] = 1
        with self.assertRaises(RuntimeError):
            failures.active(metrics, 1)
        metrics.update({"uncertain_pending": 0, 'worker_active{worker="curral-1-batch-0"}': 1})
        with self.assertRaises(RuntimeError):
            failures.active(metrics, 1)

    def test_replacement_alone_never_authorizes_reset(self):
        tracked = {"curral-0-batch-0": ("old", "node", {"a" * 64})}
        current = {"items": [{"metadata": {"name": "curral-0-batch-0", "uid": "new"}}]}
        with (patch.object(failures, "obj", return_value=current),
              patch.object(failures.drills, "reinstall") as reset):
            for output in ("", "bad", "a" * 64):
                with patch.object(failures, "run", return_value=output), self.assertRaises(RuntimeError):
                    failures.cleanup(tracked)
            reset.assert_not_called()

    def test_only_retained_quota_requires_coordinated_reinstall(self):
        for status in (200, 429):
            with (self.subTest(status=status),
                  patch.multiple(failures, verify=Mock(), memory_profile=Mock(), validate=Mock(),
                                 idle=Mock(), clients=Mock(), lookup=Mock(),
                                 forward=Mock(side_effect=lambda *args: nullcontext((1234,))),
                                 fault=Mock(side_effect=[{}, {"post_fault_status": [status]}])),
                  patch.object(failures.drills, "baseline"),
                  patch.object(failures.drills, "fingerprint", return_value={}),
                  patch.object(failures.drills, "reinstall") as reset):
                result = failures.exercise()
                self.assertEqual(result["quota_retained"], status == 429)
                self.assertEqual(reset.call_count, int(status == 429))
