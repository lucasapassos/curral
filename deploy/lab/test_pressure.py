"""Offline checks for the disposable pressure drill."""

import json
from pathlib import Path
import unittest
from unittest.mock import MagicMock, patch

import pressure


MEMORY = "Out of Memory Error: failed to allocate data of size 2.0 MiB (7.0 MiB/8.0 MiB used)"
DISK = ("Out of Memory Error: failed to offload data block of size 256.0 KiB (1.0 MiB/1.0 MiB used).\n"
        "This limit was set by the 'max_temp_directory_size' setting.")
IDS = [letter * 27 for letter in "abcd"]


def target(status, body, remaining=0):
    client = MagicMock()
    response = MagicMock(status=status, length=remaining)
    client.query.return_value.__enter__.return_value = (response, None)
    response.getheader.return_value = IDS[0]
    response.read.return_value = body if isinstance(body, bytes) else json.dumps(body).encode()
    return client


class PressureTest(unittest.TestCase):
    def test_distinguishes_allocation_from_temp_quota(self):
        for resource, expected, wrong in (("memory", MEMORY, DISK), ("temp_disk", DISK, MEMORY)):
            client = target(400, {"error": expected})
            self.assertEqual(pressure._probe(client, "token", resource, "sql"), IDS[0])
            client.query.assert_called_once()
            for error in (wrong, "Out of Memory Error: unknown", "IO Error: disk full",
                          "Binder Error: " + expected, DISK.splitlines()[0], None):
                with self.subTest(resource=resource, error=error), self.assertRaises(RuntimeError):
                    pressure._probe(target(400, {"error": error}), "token", resource, "sql")

    def test_no_false_success_or_leaked_diagnostics(self):
        valid = {"error": MEMORY}
        transport = MagicMock()
        transport.query.side_effect = TimeoutError("PRIVATE")
        for client in (transport, target(200, valid), target(500, valid), target(400, valid, 1),
                       target(400, dict(valid, detail="PRIVATE")), target(400, b"PRIVATE"),
                       target(400, b'{"error":"PRIVATE",' + json.dumps(valid).encode()[1:]),
                       target(400, json.dumps(valid).encode() + b" " * pressure.BODY_LIMIT)):
            with self.assertRaises(RuntimeError) as failure:
                pressure._probe(client, "PRIVATE", "memory", "PRIVATE")
            self.assertNotIn("PRIVATE", str(failure.exception))

    def test_requires_same_worker_and_audited_oom(self):
        pairs = [IDS[:2], IDS[2:]]
        queries = {}
        for (_, worker, user, sql), (failure, recovery) in zip(pressure.PROBES, pairs):
            common = dict(worker_id=worker, user=user, worker_instance=failure[0] * 32, decision="allow")
            queries[failure] = dict(common, sql_sha256=pressure.digest(sql), status=400, rows=0,
                                    error="duckdb category 33")
            queries[recovery] = dict(common, sql_sha256=pressure.digest(pressure.SHORT_SQL), status=200, rows=1)
        dispatches = {rid: row.copy() for rid, row in queries.items()}
        with patch.object(pressure, "_records", return_value=(dispatches, queries)):
            pressure._verify({}, pairs)
            for rid, field, value in ((IDS[0], "error", "duckdb category 28"),
                                      (IDS[1], "worker_instance", "e" * 32),
                                      (IDS[2], "sql_sha256", "wrong"), (IDS[3], "rows", 0)):
                with patch.dict(queries[rid], {field: value}), self.assertRaises(RuntimeError):
                    pressure._verify({}, pairs)
            del dispatches[IDS[2]]
            with self.assertRaises(RuntimeError):
                pressure._verify({}, pairs)

    def test_rejects_unpinned_artifact_before_startup(self):
        with patch.object(pressure, "spill_httpfs_digest", return_value="0" * 64), \
                patch.object(pressure, "_run") as run, self.assertRaises(RuntimeError):
            pressure.exercise()
        run.assert_not_called()

    def test_bounded_fixture_and_recovery(self):
        cluster_type = self.enterContext(patch.object(pressure, "Cluster"))
        cluster = cluster_type.return_value
        cluster.proxy.returncode = 0
        cluster.workers = {name: MagicMock() for name in pressure.POOLS}
        for worker in cluster.workers.values():
            worker.child.returncode = 0
        keys = {"interactive": "PRIVATE1", "batch-a": "PRIVATE2"}
        self.enterContext(patch.object(pressure, "snapshot_fixture", return_value=([], keys, None)))
        self.enterContext(patch.object(pressure, "certificates"))
        self.enterContext(patch.object(pressure, "_ports", return_value=41000))
        self.enterContext(patch.object(pressure, "_verify"))
        self.enterContext(patch.object(pressure, "_probe", side_effect=[IDS[0], IDS[2], IDS[0]]))
        scalar = self.enterContext(patch.object(pressure, "scalar"))
        scalar.side_effect = [MagicMock(outcome="valid", request_id=IDS[1]),
                              MagicMock(outcome="valid", request_id=IDS[3]), MagicMock(outcome="invalid")]
        root = Path("/private")
        self.assertEqual(pressure._run(root, root / "httpfs.duckdb_extension"),
                         {"memory_limit_errors": 1, "temp_disk_limit_errors": 1, "recovered_queries": 2})
        args, assets, directory, flags, pools = cluster_type.call_args.args
        self.assertEqual(args.curral_bin, pressure.LIVE / "curral")
        self.assertFalse(args.unscoped)
        self.assertEqual((assets, directory, pools), (root, root / "nodes", pressure.POOLS))
        self.assertIn("interactive-1=1:8:16", flags)
        self.assertIn("batch-1=1:64:1", flags)
        self.assertEqual([call.args[1:3] for call in scalar.call_args_list],
                         [(key, (pressure.SHORT_SQL, 7)) for key in keys.values()])
        with self.assertRaisesRegex(RuntimeError, "recovery"):
            pressure._run(root, root / "httpfs.duckdb_extension")


if __name__ == "__main__":
    unittest.main()
