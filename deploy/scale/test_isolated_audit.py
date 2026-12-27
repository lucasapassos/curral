import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from horizontal_load import Result
from isolated_audit import verify
from mixed_gateway import digest


class IsolatedAuditTests(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.logs = {"gateway": [], "interactive-1": [], "batch-1": []}
        self.requests = []

    def add_request(self, worker="interactive-1", queue=0, status=200):
        rid = str(len(self.requests) + 1)
        cls = worker.split("-")[0]
        user = "interactive" if cls == "interactive" else "batch-a"
        sql = f"SELECT {rid} AS n"
        outcome = "valid" if status == 200 else "rejected"
        self.requests.append((user, sql, Result(outcome, .1, status=status, request_id=rid)))
        dispatch = dict(event="dispatch", request_id=rid, user=user, workload_class=cls,
                        sql_sha256=digest(sql), cluster_revision="rev", status=status,
                        timing_ms={"queue": queue}, decision="allow", decided_by="gateway")
        self.logs["gateway"].append(dispatch)
        if status == 200:
            dispatch.update(worker_id=worker, worker_instance=f"{worker}-instance", rows=1)
            self.logs.setdefault(worker, []).append(dict(dispatch, event="query",
                                                         decided_by="policy", timing_ms={}))
        elif status == 429:
            dispatch.update(decision="error", decided_by="concurrency", error="identity capacity exhausted")
        else:
            dispatch.update(decision="error", error="gateway queue timeout")
        return dispatch

    def write_logs(self):
        nodes = {}
        for name, events in self.logs.items():
            node = nodes[name] = self.root / name
            node.mkdir(exist_ok=True)
            (node / "audit.jsonl").write_text(
                "".join(json.dumps(event) + "\n" for event in events), encoding="utf-8")
        return nodes

    def reconcile(self, **kwargs):
        return verify(self.write_logs(), self.requests, **kwargs)

    def test_warmups_verified_but_excluded_from_measurements(self):
        warmup = self.add_request(queue=100)
        self.add_request("batch-1", 50)
        self.add_request(queue=2)
        report = self.reconcile(warmup_ids={"1", "2"})
        self.assertEqual(report["by_worker"], {"interactive-1": 1, "batch-1": 0})
        self.assertEqual(report["max_queue_ms"], {"interactive": 2, "batch": None})
        warmup["timing_ms"]["queue"] = -1
        with self.assertRaises(RuntimeError):
            self.reconcile(warmup_ids={"1", "2"})

    def test_missing_or_rejected_warmup(self):
        self.add_request()
        self.add_request(status=503)
        for rid in ("2", "unknown"):
            with self.subTest(rid=rid), self.assertRaises(RuntimeError):
                self.reconcile(warmup_ids={"1", rid})

    def test_duplicate_keys_and_incomplete_lines(self):
        event = self.add_request()
        nodes = self.write_logs()
        line = json.dumps(event)
        for invalid in ('{"status": 500, ' + line[1:] + "\n",
                        line.replace('"queue": 0', '"queue": 99, "queue": 0') + "\n",
                        line[:-1] + "\n", line):
            (nodes["gateway"] / "audit.jsonl").write_text(invalid, encoding="utf-8")
            with self.subTest(line=invalid), self.assertRaises(RuntimeError):
                verify(nodes, self.requests)

    def test_two_batch_workers_and_unordered_dispatches(self):
        self.add_request()
        self.add_request("batch-1", 2.5)
        self.add_request("batch-2", 4)
        self.add_request("batch-1", 1)
        self.add_request("batch-2", 99, 503)
        self.logs["gateway"].reverse()
        report = self.reconcile()
        json.dumps(report, allow_nan=False)
        self.assertEqual(report, {"by_worker": {"interactive-1": 1, "batch-1": 2, "batch-2": 1},
                                  "max_queue_ms": {"interactive": 0, "batch": 4}, "revision": "rev"})

    def test_admission_only(self):
        self.add_request(status=429)
        self.add_request("batch-1", status=429)["error"] = "concurrency limit reached"
        self.add_request(status=503)["error"] = "no worker capacity"
        report = self.reconcile()
        self.assertEqual(report["by_worker"], {"interactive-1": 0, "batch-1": 0})
        self.assertEqual(report["max_queue_ms"], {"interactive": None, "batch": None})

    def test_refusal_must_be_unassigned_and_explained(self):
        dispatch = self.add_request(status=503)
        for change in (dict(error="gateway unavailable"), dict(worker_id="interactive-1"),
                       dict(worker_instance="x"), dict(decided_by="concurrency"), dict(truncated=True)):
            self.logs["gateway"] = [dict(dispatch, **change)]
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                self.reconcile()
        self.logs["gateway"] = [dispatch]
        self.logs["interactive-1"].append(dict(dispatch, event="query", worker_id="interactive-1"))
        with self.assertRaises(RuntimeError):
            self.reconcile()

    def test_client_failures_and_duplicate_ids(self):
        self.add_request()
        user, sql, valid = self.requests[0]
        for outcome, status, rid in (("invalid", 200, "1"), ("http_error", 503, "1"),
                                     ("rejected", 500, "1"), ("timeout", None, None),
                                     ("valid", 200, ""), ("valid", 200, "other")):
            self.requests = [(user, sql, Result(outcome, .1, status=status, request_id=rid))]
            with self.subTest(outcome=outcome, rid=rid), self.assertRaises(RuntimeError):
                self.reconcile()
        self.requests = [(user, sql, valid)] * 2
        with self.assertRaises(RuntimeError):
            self.reconcile()

    def test_missing_duplicate_and_extra_attempts(self):
        self.add_request()
        for name in ("gateway", "interactive-1"):
            event, = self.logs[name]
            for records in ([], [event, event], [event, dict(event, request_id="extra", status=500)]):
                self.logs[name] = records
                with self.subTest(name=name, size=len(records)), self.assertRaises(RuntimeError):
                    self.reconcile()
            self.logs[name] = [event]

    def test_corrupt_audit(self):
        self.add_request()
        for name in ("gateway", "interactive-1"):
            event, = self.logs[name]
            for field, value in (("worker_id", "batch-1"), ("worker_instance", "other"),
                                 ("cluster_revision", "other"), ("user", "batch-a"),
                                 ("sql_sha256", "wrong"), ("workload_class", "batch"),
                                 ("truncated", True), ("decided_by", "engine"),
                                 ("rows", 2), ("rows", True), ("rows", None),
                                 ("decision", "deny"), ("status", 500), ("error", "aborted"),
                                 ("job_id", "job"), ("sql", "raw"), ("params", [])):
                self.logs[name] = [dict(event, **{field: value})]
                with self.subTest(name=name, field=field), self.assertRaises(RuntimeError):
                    self.reconcile()
            self.logs[name] = [event]

    def test_wrong_node_or_pool_even_when_records_agree(self):
        dispatch = self.add_request()
        self.logs["batch-1"] = self.logs.pop("interactive-1")
        self.logs["interactive-1"] = []
        with self.assertRaises(RuntimeError):
            self.reconcile()
        dispatch["worker_id"] = self.logs["batch-1"][0]["worker_id"] = "batch-1"
        with self.assertRaises(RuntimeError):
            self.reconcile()

    def test_revision_or_instance_drift(self):
        self.add_request()
        self.add_request()
        for field in ("cluster_revision", "worker_instance"):
            for name in ("gateway", "interactive-1"):
                self.logs[name][1][field] = "new"
            with self.subTest(field=field), self.assertRaises(RuntimeError):
                self.reconcile()
            for name in ("gateway", "interactive-1"):
                self.logs[name][1][field] = self.logs[name][0][field]

    def test_invalid_queue(self):
        dispatch = self.add_request()
        for timing in (None, {}, {"queue": True}, {"queue": "1"}, {"queue": -1},
                       {"queue": float("nan")}, {"queue": float("inf")}):
            dispatch["timing_ms"] = timing
            with self.subTest(timing=timing), self.assertRaises(RuntimeError):
                self.reconcile()
