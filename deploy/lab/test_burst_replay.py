"""Deterministic, offline checks for the Kubernetes replay."""

import json
import unittest

import burst_replay as replay


class BurstReplayTests(unittest.TestCase):
    def test_utilization_deferral_counts_episodes_and_preserves_service(self):
        comparison = replay.exercise()["deferral"]
        short = comparison["short"]
        self.assertEqual(short["untrained"]["growth_deferred"], 0)
        self.assertEqual(short["untrained"]["late_starts"], 1)
        self.assertGreater(short["untrained"]["idle_extra_worker_seconds"], 0)
        # Scrapes at seconds 12 and 13 belong to a single deferred streak.
        self.assertEqual(short["calibrated"]["growth_deferred"], 1)
        self.assertEqual(short["calibrated"]["idle_extra_worker_seconds"], 0)
        for mode in ("untrained", "calibrated"):
            self.assertEqual(short[mode]["served"], 4 * 2 * 7)
            self.assertEqual(short[mode]["waited"], 0)
            sustained = comparison["sustained"][mode]
            self.assertEqual(sustained["served"], 8 * 2 * (7 + 10))
            self.assertEqual(sustained["queue_wait_seconds"], 0)
            self.assertEqual(sustained["useful_starts"], 1)
            self.assertEqual(sustained["reasons"]["demand"], 1)

    def test_fifo_and_cold_start(self):
        result = replay._replay(replay._trace((10,)), False, 20)
        # Four slots take eight half-second waves. The last wave finishes
        # exactly when the reactive worker becomes ready at second 14.
        self.assertEqual(result["waited"], 28)
        self.assertEqual(result["queue_wait_seconds"], 32)
        self.assertEqual(result["max_wait_seconds"], 2)
        self.assertEqual(result["late_starts"], 1)
        self.assertEqual(result["useful_starts"], 0)
        self.assertGreater(result["idle_extra_worker_seconds"], 0)
        self.assertEqual(result["reasons"]["quiet"], 1)

    def test_regular_training_and_controls(self):
        result = replay.exercise()
        self.assertEqual(json.loads(json.dumps(result, allow_nan=False)), replay.exercise())
        regular = result["cases"]["regular"]
        trained = regular["predictive"]
        self.assertGreater(trained["reasons"]["forecast"], trained["unused_forecasts"])
        self.assertEqual(regular["reactive"]["reasons"]["forecast"], 0)
        for control in ("budget_0", "budget_4"):
            self.assertEqual(regular[control], regular["reactive"])

    def test_irregular_and_sustained(self):
        cases = replay.exercise()["cases"]
        for mode in ("reactive", "predictive"):
            for case in ("irregular", "sustained"):
                self.assertEqual(cases[case][mode]["reasons"]["forecast"], 0)
            sustained = cases["sustained"][mode]
            self.assertEqual(sustained["peak_workers"], replay.POOL.maximum)
            self.assertEqual(sustained["useful_starts"], replay.POOL.maximum - replay.POOL.floor)
            self.assertEqual(sustained["late_starts"], 0)
            self.assertGreater(sustained["queue_wait_seconds"], 0)


if __name__ == "__main__":
    unittest.main()
