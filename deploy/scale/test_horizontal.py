import io
from contextlib import contextmanager
from http.client import IncompleteRead
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock
from time import monotonic

from horizontal_load import Result, Target, arrivals, cost_per_thousand, read_token, scalar, summarize
from horizontal_local import STREAM_ROWS, finish_stream, interrupted_stream, publish, verify_fault_audit
from mixed_gateway import digest


class LoadTests(unittest.TestCase):
    def test_half_open_arrival_windows(self):
        self.assertEqual(list(arrivals("batch", 2, 1)), [(0, "batch"), (.5, "batch")])
        self.assertEqual(list(arrivals("interactive", 4, .3)), [(0, "interactive"), (.25, "interactive")])

    def test_scheduled_failures_and_late_correct_results(self):
        results = [Result("valid", .02, .01, .003, 200), Result("valid", .2, .1, .009, 200),
                   Result("client_saturated", .001), Result("scheduler_miss", .2),
                   Result("rejected", .02, status=503), Result("timeout", 1)]
        stats = summarize(results, 2, .1, .2)
        self.assertEqual(stats["scheduled"], 6)
        self.assertEqual(stats["valid_per_second"], 1)
        self.assertEqual(stats["valid_in_deadline"], 1)
        self.assertAlmostEqual(stats["success_fraction"], 1 / 6)
        self.assertFalse(stats["meets_objective"])
        self.assertEqual(stats["valid_total_p99_ms"], 200)
        self.assertEqual(stats["http_statuses"], {200: 2, 503: 1})
        self.assertIsNone(summarize([], 2, 1, 1)["valid_total_p95_ms"])

    def test_cost_uses_total_worker_count_and_valid_completions(self):
        self.assertEqual(cost_per_thousand(360, 100, 4, 2, .5), 4)
        self.assertIsNone(cost_per_thousand(360, 100, 4, None, .5))
        self.assertIsNone(cost_per_thousand(360, 0, 4, 2, .5))

    def test_token_file_rejects_public_mode_symlink_and_multiple_lines(self):
        with TemporaryDirectory() as directory:
            token = Path(directory) / "token"
            other = Path(directory) / "link"
            token.write_bytes(b"test_token\n")
            token.chmod(0o600)
            self.assertEqual(read_token(token), "test_token")
            other.symlink_to(token)
            with self.assertRaises(OSError):
                read_token(other)
            token.chmod(0o644)
            with self.assertRaises(ValueError):
                read_token(token)
            token.chmod(0o600)
            token.write_bytes(b"test_token\nanother\n")
            with self.assertRaises(ValueError):
                read_token(token)

    def test_external_origin_requires_https_without_credentials_or_query(self):
        for origin in ("http://127.0.0.1:9000", "https://token@example.test",
                       "https://example.test/path", "https://example.test/?token=secret"):
            with self.subTest(origin=origin), self.assertRaises(ValueError):
                Target(origin)
        Target("http://127.0.0.1:9000", local=True)

    def test_scalar_validity_and_admission_refusal(self):
        @contextmanager
        def query(body, status, headers, *args):
            response = io.BytesIO(body)
            response.status = status
            response.length = headers.get("remaining")
            response.getheader = headers.get
            yield response, None

        good = b'{"data":[{"n":7}],"row_count":1}'
        for body, status, headers, outcome in (
            (good, 200, {"X-Request-Id": "id"}, "valid"),
            (good[:-1], 200, {"X-Request-Id": "id"}, "invalid"),
            (good, 200, {"X-Request-Id": "id", "remaining": 1}, "invalid"),
            (good.replace(b'"n":7', b'"n":8,"n":7'), 200, {"X-Request-Id": "id"}, "invalid"),
            (good, 200, {}, "invalid"),
            (good.replace(b"7", b"7.0"), 200, {"X-Request-Id": "id"}, "invalid"),
            (b"", 503, {"Retry-After": "1"}, "rejected"),
            (b"", 503, {}, "http_error"),
        ):
            with self.subTest(outcome=outcome, body=body):
                target = Mock()
                target.query.side_effect = lambda *args: query(body, status, headers, *args)
                self.assertEqual(scalar(target, "key", ("SELECT 7", 7), monotonic(), 1).outcome, outcome)


class FaultTests(unittest.TestCase):
    def test_replacement_inventory_is_complete_and_can_be_empty(self):
        with TemporaryDirectory() as directory:
            path = Path(directory) / "workers.json"
            publish(path, 1, {"batch-1": "https://localhost:9022"})
            self.assertEqual(json.loads(path.read_text()), {"generation": 1, "workers": [
                "batch-1=https://localhost:9022",
            ]})
            publish(path, 2, {})
            self.assertEqual(json.loads(path.read_text()), {"generation": 2, "workers": []})
            self.assertEqual(list(path.parent.iterdir()), [path])

    def test_loss_requires_abort_and_drain_requires_exact_body(self):
        response = Mock()
        response.read.side_effect = [b"partial", IncompleteRead(b"remainder")]
        self.assertEqual(interrupted_stream(response, 100), 16)
        with self.assertRaises(RuntimeError):
            interrupted_stream(io.BytesIO(b"partial"), 100)
        finish_stream(io.BytesIO(b"abc\n" * 129), b"abc\n", 129)
        with self.assertRaises(RuntimeError):
            finish_stream(io.BytesIO(b"abc\n" * 128), b"abc\n", 129)
        with self.assertRaises(RuntimeError):
            finish_stream(io.BytesIO(b"abc\n" * 130), b"abc\n", 129)

    def test_audit_rejects_retry_even_under_a_new_request_id(self):
        def dispatch(request_id, worker, sql, status=200, rows=1):
            return {"request_id": request_id, "worker_id": worker, "worker_instance": worker + "-instance",
                    "sql_sha256": digest(sql), "status": status, "rows": rows, "cluster_revision": "revision"}

        lost = dispatch("lost", "batch-1", "lost sql", 503)
        drained = dispatch("drained", "batch-new", "drain sql", rows=STREAM_ROWS)
        events = [lost, drained, dispatch("survivor", "batch-keep", "short"),
                  dispatch("post-fence", "batch-keep", "short"), dispatch("new", "batch-new", "short")]
        args = ("lost sql", "lost", "drain sql", "drained", ("survivor", "post-fence"), "new")
        self.assertEqual(verify_fault_audit(events, [drained], *args), "revision")
        replay = dispatch("replay", "batch-keep", "lost sql")
        with self.assertRaises(RuntimeError):
            verify_fault_audit(events + [replay], [drained], *args)
        with self.assertRaises(RuntimeError):
            verify_fault_audit(events, [drained, replay], *args)
