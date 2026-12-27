import math
import unittest
from unittest.mock import patch

from autoscale_policy import MAX_SCRAPE_BYTES, Pool, View, scrape


POOLS = {"batch": Pool(("a", "b"), 1, 2, 0, 1)}
BASE = {
    "inventory_generation": 1,
    'pool_capacity{class="batch"}': 2,
    'active{class="batch"}': 0,
    'queued{class="batch"}': 0,
    'worker_active{worker="a"}': 0,
    'worker_ready{worker="a"}': 1,
    'worker_active{worker="b"}': 0,
    'worker_ready{worker="b"}': 1,
}
SUM = 'duration_seconds_sum{class="batch",stage="queue"}'
COUNT = 'duration_seconds_count{class="batch",stage="queue"}'


def gauges(worker="a", **changes):
    values = dict(pressure_valid=1, pressure_hot=0, cpu_ratio=.899,
                  memory_ratio=.849, spill_ratio=.749)
    values.update(changes)
    return {f'worker_{name}{{worker="{worker}"}}': value for name, value in values.items()}


class PressureTests(unittest.TestCase):
    def test_legacy_view_and_missing_telemetry(self):
        self.assertEqual(View(1, {}, {}).pressure, {})
        self.assertEqual(View.from_samples(BASE, POOLS).pressure, {"a": None, "b": None})

    def test_inclusive_thresholds_and_over_budget(self):
        for change in (dict(cpu_ratio=.90), dict(cpu_ratio=1), dict(memory_ratio=.85),
                       dict(spill_ratio=.75), dict(memory_ratio=1.2), dict(spill_ratio=2)):
            with self.subTest(change=change):
                samples = {**BASE, **gauges(pressure_hot=1, **change), **gauges("b")}
                view = View.from_samples(samples, POOLS)
                self.assertIs(view.pressure["a"], True)
                self.assertIs(view.pressure["b"], False)

    def test_partial_or_invalid_gauges_are_unknown(self):
        for key in gauges():
            for bad in (None, -1, math.nan, math.inf, "0", False):
                with self.subTest(key=key, bad=bad):
                    samples = {**BASE, **gauges()}
                    if bad is None:
                        del samples[key]
                    else:
                        samples[key] = bad
                    self.assertIsNone(View.from_samples(samples, POOLS).pressure["a"])

    def test_stale_non_ready_and_inconsistent_are_unknown(self):
        for overrides in (gauges(pressure_valid=0), gauges(pressure_valid=2),
                          gauges(pressure_hot=.5), gauges(pressure_hot=1),
                          gauges(cpu_ratio=.90), gauges(memory_ratio=1.1),
                          gauges(spill_ratio=.75), gauges(cpu_ratio=1.01, pressure_hot=1),
                          {'worker_ready{worker="a"}': 0}):
            with self.subTest(overrides=overrides):
                samples = {**BASE, **gauges(), **overrides}
                self.assertIsNone(View.from_samples(samples, POOLS).pressure["a"])

    @patch("autoscale_policy.HTTPConnection")
    def test_bad_pressure_only_invalidates_affected_worker(self, connection):
        response = connection.return_value.getresponse.return_value
        response.status = 200
        data = {**BASE, **gauges(), **gauges("b")}
        key = 'worker_cpu_ratio{worker="a"}'
        for raw in ("NaN", "-1", "bad", "", "0.2\ncurral_gateway_" + key + " 0.3"):
            with self.subTest(raw=raw):
                data[key] = raw
                response.read.return_value = "".join(
                    f"curral_gateway_{k} {v}\n" for k, v in data.items()).encode()
                self.assertEqual(View.from_samples(scrape(9091), POOLS).pressure,
                                 {"a": None, "b": False})

    @patch("autoscale_policy.HTTPConnection")
    def test_scrape_bound_allows_full_inventory(self, connection):
        response = connection.return_value.getresponse.return_value
        response.status = 200
        series = dict(ready=1, active=0, pressure_valid=1, pressure_hot=1, cpu_ratio=.9,
                      memory_ratio=.8512345678912345, spill_ratio=.1234567891234567,
                      memory_headroom_bytes=123456789, spill_bytes=123456789)
        body = "".join(f'curral_gateway_worker_{name}{{worker="w{i:063d}"}} {value}\n'
                       for i in range(1024) for name, value in series.items()).encode()
        self.assertGreater(len(body), 1 << 20)
        response.read.return_value = body
        self.assertEqual(len(scrape(9091)), len(series) * 1024)
        response.read.assert_called_once_with(MAX_SCRAPE_BYTES + 1)
        response.read.return_value = b" " * (MAX_SCRAPE_BYTES + 1)
        with self.assertRaises(ValueError):
            scrape(9091)


class QueueHistogramTests(unittest.TestCase):
    def test_missing_empty_and_complete_pairs(self):
        for pair in ({}, {SUM: 0, COUNT: 0}, {SUM: 0, COUNT: 1}, {SUM: .25, COUNT: 2}):
            with self.subTest(pair=pair):
                sample = View.from_samples({**BASE, **pair}, POOLS).pools["batch"]
                self.assertEqual((sample.queue_seconds, sample.queue_count),
                                 (pair.get(SUM, 0), pair.get(COUNT, 0)))

    def test_reject_partial_and_invalid_pairs(self):
        for pair in ({SUM: 0}, {COUNT: 0}, {SUM: .1, COUNT: 0},
                     {SUM: 0, COUNT: .5}, {SUM: 0, COUNT: -1},
                     {SUM: math.nan, COUNT: 1}, {SUM: math.inf, COUNT: 1},
                     {SUM: -1, COUNT: 1}, {SUM: None, COUNT: 1}):
            with self.subTest(pair=pair), self.assertRaises(ValueError):
                View.from_samples({**BASE, **pair}, POOLS)


if __name__ == "__main__":
    unittest.main()
