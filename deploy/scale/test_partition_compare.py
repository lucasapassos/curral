import unittest

from partition_compare import Audit, BASELINE_SQL, aggregate_values, expected_result, job_config
from mixed_gateway import digest


class PartitionComparisonTest(unittest.TestCase):
    def test_fixture_expectations(self):
        self.assertEqual(expected_result(1), {"rows_count": "1", "values_count": "0", "total": None})
        self.assertEqual(
            expected_result(17),
            {"rows_count": "17", "values_count": "12", "total": "18446744073709551598"},
        )
        jobs = job_config(17)["jobs"]
        self.assertEqual([(job["name"], job["cuts"], job["parallelism"]) for job in jobs],
                         [("orders", [0], 2), ("orders_empty_tail", [0, 17], 2)])

    def test_response_shapes_and_exact_values(self):
        expected = expected_result(17)
        baseline = {"data": [expected], "row_count": 1}
        job = dict(expected, job_id="job1", partitions=2)
        self.assertEqual(aggregate_values(baseline, "query1", 0, expected), expected)
        self.assertEqual(aggregate_values(job, "job1", 2, expected), expected)
        for malformed in (dict(job, job_id="wrong"), dict(job, partitions=True),
                          dict(job, total=int(job["total"])), dict(job, values_count="11")):
            with self.subTest(payload=malformed), self.assertRaises(RuntimeError):
                aggregate_values(malformed, "job1", 2, expected)
        with self.assertRaises(RuntimeError):
            aggregate_values(dict(baseline, row_count=True), "query1", 0, expected)

    def test_audit_coverage_and_queue_timing(self):
        dispatches, queries, parent = self.records()
        audit = Audit(dispatches, parent, queries)
        self.assertEqual(audit.verify_bulk("plain", 0), {"batch-1": 1})
        self.assertEqual(audit.verify_bulk("job1", 2, job_name="orders"), {"batch-1": 1, "batch-2": 1})
        self.assertEqual(audit.max_queue_ms({"job1"}, children=True), 3)
        self.assertIsNone(audit.max_queue_ms({"missing"}))
        self.assertEqual(audit.revisions, {"fixture-revision"})

    def test_audit_rejects_duplicates_missing_children_and_wrong_pool(self):
        dispatches, queries, parent = self.records()
        with self.assertRaises(RuntimeError):
            Audit(dispatches + dispatches[:1], parent, queries)
        with self.assertRaises(RuntimeError):
            Audit(dispatches[:-1], parent, queries).verify_bulk("job1", 2, job_name="orders")
        with self.assertRaises(RuntimeError):
            Audit(dispatches, parent, queries[:-1]).verify_bulk("job1", 2, job_name="orders")
        dispatches[-1]["partition"] = 1
        with self.assertRaises(RuntimeError):
            Audit(dispatches, parent, queries).verify_bulk("job1", 2, job_name="orders")
        dispatches[-1]["partition"] = 2
        dispatches[-1]["worker_id"] = queries[-1]["worker_id"] = "interactive-1"
        with self.assertRaises(RuntimeError):
            Audit(dispatches, parent, queries).verify_bulk("job1", 2, job_name="orders")

    def test_audit_rejects_missing_and_swapped_worker_job_links(self):
        for field in ("job_id", "partition", "job_name"):
            with self.subTest(missing=field), self.assertRaisesRegex(RuntimeError, "job linkage"):
                dispatches, queries, parent = self.records()
                del queries[1][field]
                Audit(dispatches, parent, queries).verify_bulk("job1", 2, job_name="orders")
        dispatches, queries, parent = self.records()
        queries[1]["partition"], queries[2]["partition"] = queries[2]["partition"], queries[1]["partition"]
        with self.assertRaisesRegex(RuntimeError, "job linkage"):
            Audit(dispatches, parent, queries).verify_bulk("job1", 2, job_name="orders")

    def test_audit_rejects_inconsistent_parent(self):
        for field, value in (("job_id", "job2"), ("job_name", "other"), ("partitions", 3),
                             ("cluster_revision", "other-revision")):
            with self.subTest(field=field), self.assertRaises(RuntimeError):
                dispatches, queries, parent = self.records()
                parent[0][field] = value
                Audit(dispatches, parent, queries).verify_bulk("job1", 2, job_name="orders")

    @staticmethod
    def records():
        shared = {"status": 200, "user": "batch-a", "workload_class": "batch",
                  "cluster_revision": "fixture-revision", "sql_sha256": digest(BASELINE_SQL)}
        queries = [
            dict(shared, request_id=rid, worker_id=worker, worker_instance=worker + "-instance", rows=1)
            for rid, worker in (("plain", "batch-1"), ("child1", "batch-1"), ("child2", "batch-2"))
        ]
        dispatches = [
            dict(queries[0], timing_ms={"queue": 0.2}),
            dict(queries[1], job_id="job1", partition=1, timing_ms={"queue": 1}),
            dict(queries[2], job_id="job1", partition=2, timing_ms={"queue": 3}),
        ]
        for partition, query in enumerate(queries[1:], 1):
            query.update(job_id="job1", job_name="orders", partition=partition)
        parent = dict(shared, request_id="job1", job_id="job1", job_name="orders", partitions=2)
        return dispatches, queries, [parent]
