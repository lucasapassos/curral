"""Unit tests for the loopback routing experiment without Curral processes."""

import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from mixed_gateway import digest
from routing import DECISIONS, STABLE_ROUNDS, Request, routing_delta, summarize, validate_routing, verify_audits, workload


class WorkloadTest(unittest.TestCase):
    def test_identical_measured_sql_and_parameters_across_histories(self):
        cold = workload(training=4, samples=2, history="cold")
        trained = workload(training=4, samples=2, history="trained")
        self.assertEqual(list(cold), ["primer", "first", "skew", "novel", "stable"])
        for phase, probes in cold.items():
            self.assertEqual(probes, trained[phase])
        narrow, = trained["first"]
        broad = trained["skew"][0]
        control = trained["primer"][0]
        self.assertEqual(trained["training"], [narrow, control] * 3 + [narrow])
        self.assertEqual(trained["skew"], [broad, narrow] * 2)
        self.assertEqual(narrow.sql, broad.sql)
        self.assertLess(narrow.parameter, broad.parameter)
        self.assertEqual(narrow.expected, sum(a * b % 97 for a in range(8) for b in range(64)))
        self.assertNotIn(trained["novel"][0].sql, {narrow.sql, control.sql})
        stable = trained["stable"]
        self.assertEqual(len(stable), STABLE_ROUNDS)
        self.assertEqual(set(stable), {stable[0]})
        self.assertNotIn(stable[0].sql, {narrow.sql, control.sql, trained["novel"][0].sql})

    def test_latency_throughput_and_distribution(self):
        narrow, = workload(3, 2, "cold")["first"]
        requests = [Request("interactive", narrow, "one", 1), Request("interactive", narrow, "two", 4),
                    Request("batch", narrow, "three", 12)]
        result = summarize(requests, 0.5, {"one": "interactive-1", "two": "interactive-1", "three": "batch-2"})
        self.assertEqual(result["interactive"]["workers"], {"interactive-1": 2, "interactive-2": 0})
        self.assertEqual(result["interactive"]["valid_per_second"], 4)
        self.assertEqual(result["interactive"]["latency_ms"], {"p95": 4, "p99": 4})
        self.assertEqual(result["batch"]["by_cost"], {"narrow": {"p95": 12, "p99": 12}})


class RoutingMetricsTest(unittest.TestCase):
    @staticmethod
    def snapshot(decision, value, cost="insufficient"):
        return {name: value for cls in ("interactive", "batch") for name in (
            f'curral_gateway_routing_total{{class="{cls}",decision="{decision}"}}',
            f'curral_gateway_routing_observations_total{{class="{cls}"}}',
            f'curral_gateway_routing_cost_shadow_total{{class="{cls}",decision="{cost}"}}',
        )}

    def test_deltas_and_phase_expectations(self):
        before = self.snapshot("cold", 5)
        after = before | self.snapshot("would_change", 6)
        # A new label appears with a value of one rather than six.
        for name in after:
            if 'decision="would_change"' in name:
                after[name] = 1
        delta = routing_delta(before, after)
        self.assertEqual(set(delta["batch"]["decisions"]), set(DECISIONS))
        self.assertEqual(delta["batch"]["decisions"]["cold"], 0)
        self.assertEqual(delta["batch"]["decisions"]["would_change"], 1)
        self.assertEqual(delta["batch"]["cost_shadow"]["insufficient"], 1)
        validate_routing("shadow", "trained", "first", delta, 1)

        for mode, history, phase, decision in (
            ("shadow", "trained", "first", "would_change"),
            ("affinity", "trained", "first", "changed"),
            ("affinity", "cold", "first", "cold"),
            ("shadow", "trained", "novel", "cold"),
        ):
            validate_routing(mode, history, phase, routing_delta({}, self.snapshot(decision, 1)), 1)
        validate_routing("off", "cold", "primer", routing_delta({}, {}), 2)
        with self.assertRaisesRegex(RuntimeError, "reported changed"):
            validate_routing("shadow", "trained", "first", routing_delta({}, self.snapshot("changed", 1)), 1)

    def test_rejects_extra_labels_fractional_counters_and_resets(self):
        extra = 'curral_gateway_routing_total{class="batch",decision="cold",sql="fixture"}'
        with self.assertRaisesRegex(RuntimeError, "invalid routing counter"):
            routing_delta({}, {extra: 1.0})
        with self.assertRaisesRegex(RuntimeError, "invalid routing counter"):
            routing_delta({}, self.snapshot("cold", 1.5))
        with self.assertRaisesRegex(RuntimeError, "counter reset"):
            routing_delta(self.snapshot("cold", 2), self.snapshot("cold", 1))

    def test_cost_decisions_match_enabled_dispatches(self):
        complete = self.snapshot("same", STABLE_ROUNDS, cost="keep")
        for mode in ("shadow", "affinity"):
            validate_routing(mode, "trained", "stable", routing_delta({}, complete), STABLE_ROUNDS)
        missing_cost = {name: value for name, value in complete.items() if "cost_shadow" not in name}
        with self.assertRaisesRegex(RuntimeError, "unexpected routing counts"):
            validate_routing("shadow", "trained", "stable", routing_delta({}, missing_cost), STABLE_ROUNDS)
        insufficient = self.snapshot("same", STABLE_ROUNDS)
        with self.assertRaisesRegex(RuntimeError, "never compared worker costs"):
            validate_routing("affinity", "cold", "stable", routing_delta({}, insufficient), STABLE_ROUNDS)


class AuditTest(unittest.TestCase):
    def test_verify_audit_and_reject_invalid_records(self):
        probe, = workload(3, 2, "cold")["first"]
        request = Request("interactive", probe, "test-request", 1)
        record = {"request_id": request.request_id, "user": "interactive", "workload_class": "interactive",
                  "sql_sha256": digest(probe.sql), "status": 200, "worker_id": "interactive-1",
                  "worker_instance": "instance", "cluster_revision": "revision", "rows": 1}
        with TemporaryDirectory() as directory:
            root = Path(directory)
            gateway, worker = root / "gateway", root / "worker"
            gateway.mkdir()
            worker.mkdir()
            event = record | {"event": "query"}
            (gateway / "audit.jsonl").write_text(json.dumps(record | {"event": "dispatch"}) + "\n")
            log = worker / "audit.jsonl"
            log.write_text(json.dumps(event) + "\n")
            self.assertEqual(verify_audits(gateway, {"interactive-1": worker}, [request]),
                             ({request.request_id: "interactive-1"}, "revision"))
            for records, name, error in (
                ([event, event], "interactive-1", "duplicate"),
                ([event | {"sql": probe.sql}], "interactive-1", "unexpected SQL"),
                ([event | {"params": [8]}], "interactive-1", "unsafe audit"),
                ([event | {"sql_sha256": "mismatch"}], "interactive-1", "audit disagree"),
                ([event | {"worker_id": "batch-1"}], "batch-1", "outside the fixture pool"),
            ):
                with self.subTest(error=error):
                    log.write_text("".join(json.dumps(item) + "\n" for item in records))
                    with self.assertRaisesRegex(RuntimeError, error):
                        verify_audits(gateway, {name: worker}, [request])


if __name__ == "__main__":
    unittest.main()
