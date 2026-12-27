from dataclasses import replace
import unittest

from autoscale_adaptive import AdaptivePolicy
from autoscale_policy import Pool, PoolSample


class AdaptivePolicyTests(unittest.TestCase):
    pool = Pool(("a", "b", "c"), 1, 3, 0, 5)
    idle = PoolSample(10, 0, 0, 0, 0, 0)

    def setUp(self):
        self.policy = AdaptivePolicy(2, 2, 0, .05, .8, .4, history_samples=3)

    def step(self, now, sample=None, pressure=False, **kwargs):
        return self.policy.decide(now, self.pool, 2, sample or self.idle, pressure, **kwargs)

    def test_missing_pressure_preserves_sustained_demand_growth(self):
        for signal in (lambda n: dict(active=8), lambda n: dict(queued=1),
                       lambda n: dict(refused=n),
                       lambda n: dict(queue_count=2 * n, queue_seconds=.12 * n)):
            with self.subTest(signal=signal(1)):
                self.policy.reset()
                self.assertIsNone(self.step(0))
                self.assertIsNone(self.step(1, replace(self.idle, **signal(1)), None))
                self.assertEqual(self.step(2, replace(self.idle, **signal(2)), None), "grow")
                self.assertEqual(self.policy.reason, "demand")

    def test_pressure_requires_active_work_and_sustained_evidence(self):
        busy = replace(self.idle, active=1)
        for now in range(4):
            self.assertIsNone(self.step(now, pressure=True))
        self.assertIsNone(self.step(4, busy, True))
        self.assertIsNone(self.step(5, busy, None))
        for now in range(6, 11):
            self.assertIsNone(self.step(now, busy, True))
        self.assertEqual(self.step(11, busy, True), "grow")
        self.assertEqual(self.policy.reason, "pressure")
        self.assertIsNone(self.step(12))
        self.assertIsNone(self.policy.reason)

    def test_repeated_scrapes_and_one_queue_spike_do_not_complete_a_streak(self):
        busy = replace(self.idle, active=1)
        for i in range(20):
            self.assertIsNone(self.step(i / 4, busy, True))
        self.assertIsNone(self.step(5, replace(busy, queued=1), False))
        self.assertIsNone(self.step(6, busy, True))

    def test_bursts_and_incomplete_quiet_windows_defer_shrink(self):
        burst = replace(self.idle, active=6, queued=2)
        for now in range(10):
            self.assertIsNone(self.step(now, burst if now % 3 == 1 else self.idle))
        self.assertEqual(self.policy.peak, 8)
        self.assertIsNone(self.step(10, pressure=None))
        self.assertEqual(self.policy.peak, 0)
        self.assertIsNone(self.step(11))
        self.assertIsNone(self.step(12))
        self.assertIsNone(self.step(13, allow_shrink=False))
        self.assertIsNone(self.step(14))
        self.assertIsNone(self.step(15))
        self.assertEqual(self.step(16), "shrink")
        self.assertEqual(self.policy.reason, "quiet")

    def test_projected_peak_at_up_threshold_blocks_removal_until_expired(self):
        self.step(0)
        self.step(1, replace(self.idle, active=4))
        self.step(2)
        self.assertIsNone(self.step(3))
        self.assertEqual(self.policy.peak, 4)
        self.assertEqual(self.step(4, replace(self.idle, active=3)), "shrink")
        self.assertEqual(self.policy.peak, 3)

    def test_down_samples_can_exceed_history_and_fast_wait_is_quiet(self):
        self.policy = AdaptivePolicy(2, 4, 0, .05, .8, .4, 2)
        for now in range(4):
            sample = replace(self.idle, queue_seconds=.08 * now, queue_count=2 * now)
            self.assertIsNone(self.step(now, sample))
        self.assertEqual(self.step(4, replace(self.idle, queue_seconds=.32, queue_count=8)), "shrink")

    def test_discontinuity_rebaselines_counters_and_discards_streak_and_peak(self):
        busy = replace(self.idle, queued=3, refused=5, queue_count=6, queue_seconds=1)
        for change in (dict(refused=4), dict(queue_seconds=.5), dict(queue_count=5),
                       dict(capacity=15), {}):
            with self.subTest(change=change):
                self.policy.reset()
                self.step(0, busy)
                self.step(1, busy)
                now = 2 if change else 4.1
                sample = replace(busy, **change)
                self.assertIsNone(self.step(now, sample))
                self.assertEqual(self.policy.peak, 0)
                self.assertIsNone(self.step(now + 1, sample))
                self.assertEqual(self.step(now + 2, sample), "grow")

    def test_gap_boundary_and_cooldown(self):
        self.policy = AdaptivePolicy(2, 2, 5, .05, .8, .4, 2, 2)
        self.step(0)
        self.step(6)
        self.assertEqual(self.step(12), "shrink")
        self.policy.changed(12)
        for now in range(13, 18):
            self.assertIsNone(self.step(now))
        self.assertEqual(self.step(18), "shrink")
        self.policy.reset()
        self.assertIsNone(self.step(19))
        self.assertIsNone(self.step(20))

    def test_warm_floor_and_maximum(self):
        fixed = replace(self.pool, warm=1, maximum=2)
        for now in range(8):
            sample = replace(self.idle, active=10 if now >= 4 else 0)
            self.assertIsNone(self.policy.decide(now, fixed, 2, sample, False))
