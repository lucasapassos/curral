import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import MagicMock

from horizontal_load import BODY_LIMIT, Target
from isolated_limit import probe, verify_limits
from m8_queries import cases
from mixed_gateway import digest


ROWS = 4096
WINDOW, ANSWER = cases(ROWS)["window"]
SQL = f"SELECT answer AS n FROM ({WINDOW}) AS result"
RID = "a" * 27
REVISION = "b" * 64
SUCCESS = {"data": [{"n": ANSWER}], "row_count": 1}
OOM = {"error": "Out of Memory Error: failed to allocate data of size PRIVATE"}


def target_for(status, payload, rid=RID):
    target = MagicMock(spec=Target)
    response = MagicMock(status=status)
    response.getheader.return_value = rid
    response.read.return_value = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
    target.query.return_value.__enter__.return_value = (response, None)
    return target


class ProbeTest(unittest.TestCase):
    def test_one_request_and_sanitized_result(self):
        for status, payload, outcome in [(200, SUCCESS, "valid"), (400, OOM, "resource_limit")]:
            target = target_for(status, payload)
            result = probe(target, "PRIVATE", ROWS)
            target.query.assert_called_once()
            self.assertEqual(target.query.call_args.args[:2], ("PRIVATE", SQL))
            self.assertGreaterEqual(result.pop("elapsed_ms"), 0)
            self.assertEqual(result, dict(request_id=RID, status=status, outcome=outcome))

    def test_reject_bad_results_without_echoing_body(self):
        for status, payload in [
            (400, {"error": "Binder Error: PRIVATE Out of Memory Error: "}),
            (400, {"error": "IO Error: PRIVATE"}), (500, OOM), (503, OOM), (200, OOM),
            (200, dict(SUCCESS, data=[{"n": float(ANSWER)}])),
            (200, dict(SUCCESS, data=[{"n": ANSWER + 1}])),
            (200, dict(SUCCESS, row_count=True)), (200, dict(SUCCESS, error="PRIVATE")),
            (400, b'{"error":"PRIVATE","error":"Out of Memory Error: failed"}'),
            (200, b"PRIVATE"), (200, json.dumps(SUCCESS).encode() + b" " * BODY_LIMIT),
        ]:
            with self.subTest(status=status, payload_type=type(payload)):
                with self.assertRaises(RuntimeError) as failure:
                    probe(target_for(status, payload), "PRIVATE", ROWS)
                self.assertNotIn("PRIVATE", str(failure.exception))

    def test_bad_id_and_transport_failure(self):
        for rid in (None, "", "PRIVATE\n"):
            with self.assertRaises(RuntimeError):
                probe(target_for(200, SUCCESS, rid), "PRIVATE", ROWS)
        target = MagicMock(spec=Target)
        target.query.side_effect = TimeoutError("PRIVATE")
        with self.assertRaises(RuntimeError) as failure:
            probe(target, "PRIVATE", ROWS)
        self.assertNotIn("PRIVATE", str(failure.exception))
        target.query.assert_called_once()


class LimitAuditTest(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.nodes = {name: Path(tmp.name) / name for name in ("gateway", "interactive-1", "batch-1")}
        for path in self.nodes.values():
            path.mkdir()
        self.probes = [probe(target_for(200, SUCCESS), "token", ROWS),
                       probe(target_for(400, OOM, "c" * 27), "token", ROWS)]
        self.logs = {name: [] for name in self.nodes}
        for result in self.probes:
            valid = result["status"] == 200
            common = dict(user="batch-a", worker_id="batch-1", worker_instance="d" * 32,
                          request_id=result["request_id"], cluster_revision=REVISION,
                          sql_sha256=digest(SQL), workload_class="batch",
                          status=result["status"], rows=int(valid), params_count=0)
            self.logs["gateway"].append(dict(common, event="dispatch", timing_ms={"queue": 0},
                                             decision="allow" if valid else "error", decided_by="gateway"))
            query = dict(common, event="query", decision="allow", decided_by="policy")
            if not valid:
                query["error"] = "duckdb category 33"
            self.logs["batch-1"].append(query)

    def verify(self):
        for name, events in self.logs.items():
            (self.nodes[name] / "audit.jsonl").write_text(
                "".join(json.dumps(event) + "\n" for event in events), encoding="utf-8")
        return verify_limits(self.nodes, self.probes, ROWS)

    def test_both_outcomes(self):
        self.assertEqual(self.verify(), dict(valid=1, resource_limit=1, revision=REVISION))

    def test_mismatched_evidence(self):
        for node, changes in [
            ("gateway", dict(user="other", sql_sha256=digest(WINDOW), workload_class="interactive",
                             decision="allow", error="worker response incomplete", timing_ms={"queue": -1})),
            ("batch-1", dict(error="duckdb category 28", status=200, rows=1, decision="error",
                             cluster_revision="a" * 64, worker_instance="f" * 32, worker_id="interactive-1",
                             sql=SQL, params_count=1, job_id="job")),
        ]:
            original = self.logs[node][1]
            for field, value in changes.items():
                self.logs[node][1] = dict(original, **{field: value})
                with self.subTest(node=node, field=field), self.assertRaises(RuntimeError):
                    self.verify()
            self.logs[node][1] = original

    def test_missing_duplicate_extra_and_misplaced_records(self):
        batch = self.logs["batch-1"]
        record = batch.pop()
        with self.assertRaises(RuntimeError):
            self.verify()
        self.logs["interactive-1"].append(record)
        with self.assertRaises(RuntimeError):
            self.verify()
        self.logs["interactive-1"].clear()
        batch.append(record)
        for extra in (record, dict(record, request_id="e" * 27), {"event": "job"}):
            batch.append(extra)
            with self.assertRaises(RuntimeError):
                self.verify()
            batch.pop()
        self.probes.append(self.probes[0])
        with self.assertRaises(RuntimeError):
            self.verify()


if __name__ == "__main__":
    unittest.main()
