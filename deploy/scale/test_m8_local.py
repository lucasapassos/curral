"""Negative checks for the audit evidence required by the M8 benchmark."""

from types import SimpleNamespace
import unittest

from m8_local import verify_audit


class LocalAuditTest(unittest.TestCase):
    def setUp(self):
        self.event = {"status": 200, "timing_ms": {"queue": 0}}
        self.audit = SimpleNamespace(
            jobs={}, revisions={"rev"}, verified={"q"},
            dispatches={"q": self.event}, queries={"q": {"status": 200}},
        )

    def test_queue_evidence(self):
        verify_audit(self.audit, True)
        for value in (None, True, "0", -1, float("nan"), float("inf")):
            with self.subTest(value=value), self.assertRaises(RuntimeError):
                self.event["timing_ms"]["queue"] = value
                verify_audit(self.audit, True)
        del self.event["timing_ms"]
        with self.assertRaises(RuntimeError):
            verify_audit(self.audit, True)

    def test_unmatched_execution(self):
        self.audit.queries["extra"] = {"status": 503}
        with self.assertRaises(RuntimeError):
            verify_audit(self.audit, True)
        self.audit.queries["extra"]["status"] = 200
        with self.assertRaises(RuntimeError):
            verify_audit(self.audit, False)

    def test_unexpected_job_or_revision(self):
        self.event["job_id"] = "job"
        with self.assertRaises(RuntimeError):
            verify_audit(self.audit, True)
        del self.event["job_id"]
        self.audit.revisions.add("other")
        with self.assertRaises(RuntimeError):
            verify_audit(self.audit, True)
