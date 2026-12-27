"""Synthetic external driver records. No cluster or network required."""

from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

if __package__:
    from . import acceptance
else:
    import acceptance


def sample(cls, count, late):
    deadline, target = acceptance.OBJECTIVES[cls]
    return dict(scheduled=count, valid=count, valid_in_deadline=0 if late else count,
                deadline_ms=deadline, min_success_fraction=target,
                meets_objective=not late, success_fraction=0 if late else 1,
                valid_per_second=count / 2, outcomes={"valid": count}, http_statuses={"200": count},
                valid_total_p95_ms=500 if late else 10, valid_total_p99_ms=500 if late else 10,
                valid_first_byte_p95_ms=5, valid_first_byte_p99_ms=5, client_send_lag_p99_ms=1)


def records(n, pairs, reps):
    common = dict(mode="external", workers_by_class={"interactive": n, "batch": n})
    highest = len(pairs)
    for rep in range(1, reps + 1):
        probes = {c: dict(first_byte_ms=1, complete_ms=2) for c in acceptance.OBJECTIVES}
        yield dict(common, event="first_queries", repetition=rep, first_query_by_class=probes)
        for i, pair in enumerate(pairs, 1):
            late = n == 1 and rep == 2 and i == 2
            if late:
                highest = 1
            classes = {c: sample(c, rate, late and c == "interactive") for c, rate in pair.items()}
            valid = sum(pair.values())
            yield dict(common, event="load_step", repetition=rep, step=i, arrival_rps=pair,
                       classes=classes, arrival_window_seconds=1, observed_seconds=2,
                       client_max_inflight_per_class=32, client_timeout_seconds=8,
                       batch_join_rows=1000, process_samples={}, valid_per_second=valid / 2,
                       gateway_hourly=2, worker_hourly=1,
                       currency_per_1000_valid=(2 + 2 * n) * 2 / 3600 * 1000 / valid)
    yield dict(common, event="capacity_summary", repetitions=reps,
               highest_joint_step_passing_every_run=highest, highest_joint_arrival_rps=pairs[highest - 1])


class AcceptanceTest(unittest.TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.meta = self.root / "plan.json"
        pairs = [dict(interactive=5, batch=1), dict(interactive=10, batch=2)]
        self.plan = dict(max_per_class=2, repetitions=2, currency="USD", steps=pairs,
                         driver_host="driver", stages=[])
        for n in (1, 2):
            nodes = {f"node{i}": f"host{i}" for i in range(n)}
            workers = {c: {f"{c}-{i}": f"node{i}" for i in range(n)} for c in pairs[0]}
            stage = dict(namespace="test", per_class=n, nodes=nodes, workers=workers,
                         load=f"load{n}", recovery=f"recovery{n}", recovery_elapsed_seconds=4)
            self.plan["stages"].append(stage)
            self.write(stage["load"], records(n, pairs, 2))
            self.write(stage["recovery"], records(n, pairs[:1], 1))

    def write(self, name, rows):
        (self.root / name).write_text("".join(json.dumps(r) + "\n" for r in rows))

    def run_cli(self, code):
        self.meta.write_text(json.dumps(self.plan))
        output, errors = StringIO(), StringIO()
        with redirect_stdout(output), redirect_stderr(errors):
            self.assertEqual(acceptance.main([str(self.meta)]), code, errors.getvalue())
        if code == 2:
            self.assertFalse(output.getvalue())
            self.assertIn("Invalid evidence", errors.getvalue())
        else:
            return json.loads(output.getvalue())

    def test_one_missed_repetition_excludes_step(self):
        first, last = self.run_cli(0)["stages"]
        self.assertEqual(first["highest_joint_step"], 1)
        missed = first["steps"][1]["runs"][1]
        self.assertFalse(missed["joint_pass"])
        self.assertEqual(missed["on_time_per_second"], 1)
        self.assertEqual(missed["valid_per_second"], 6)
        self.assertEqual(last["highest_joint_step"], 2)
        self.assertEqual(last["placement"], "independent_hosts")
        self.assertAlmostEqual(last["steps"][1]["median_currency_per_1000_valid"], 6 * 2 / 3.6 / 12)
        self.assertTrue(last["recovery"]["joint_pass"])

    def test_simulated_nodes_and_shared_driver(self):
        stage = self.plan["stages"][1]
        stage["nodes"]["node1"] = "host0"
        self.assertEqual(self.run_cli(1)["stages"][1]["placement"], "simulated_single_host")
        stage["nodes"]["node1"] = "driver"
        self.assertEqual(self.run_cli(1)["stages"][1]["placement"], "shared_hosts")

    def test_missing_stage_and_bad_placement(self):
        stage = self.plan["stages"].pop()
        self.run_cli(2)
        self.plan["stages"].append(stage)
        stage["workers"]["batch"]["batch-0"] = "unknown"
        self.run_cli(2)

    def test_missing_recovery_or_impossible_timing(self):
        self.plan["stages"][0]["recovery_elapsed_seconds"] = 1
        self.run_cli(2)
        self.plan["stages"][0]["recovery_elapsed_seconds"] = 4
        (self.root / "recovery1").unlink()
        self.run_cli(2)

    def test_inconsistent_evidence(self):
        for change in (
            lambda rows: rows.pop(),
            lambda rows: rows.append(rows[0]),
            lambda rows: rows[1].update(mode="local"),
            lambda rows: rows[1].update(worker_hourly=None),
            lambda rows: rows[1].update(currency_per_1000_valid=0),
            lambda rows: rows[1].update(valid_per_second=float("nan")),
            lambda rows: rows[1].update(batch_join_rows=2),
            lambda rows: rows[1].update(repetition=True),
            lambda rows: rows[1]["classes"]["batch"].update(scheduled=2),
            lambda rows: rows[1]["classes"]["batch"].update(valid_in_deadline=0),
            lambda rows: rows[1]["classes"]["batch"].update(deadline_ms=3001),
            lambda rows: rows[1]["classes"]["batch"].update(outcomes={}),
            lambda rows: rows[-1].update(highest_joint_step_passing_every_run=2),
        ):
            with self.subTest(change=change):
                rows = list(records(1, self.plan["steps"], 2))
                change(rows)
                self.write("load1", rows)
                self.run_cli(2)

    def test_recovery_miss_is_reported(self):
        rows = list(records(2, self.plan["steps"][:1], 1))
        rows[1]["classes"]["interactive"] = sample("interactive", 5, True)
        rows[-1].update(highest_joint_step_passing_every_run=None, highest_joint_arrival_rps=None)
        self.write("recovery2", rows)
        self.assertFalse(self.run_cli(1)["stages"][1]["recovery"]["joint_pass"])


if __name__ == "__main__":
    unittest.main()
