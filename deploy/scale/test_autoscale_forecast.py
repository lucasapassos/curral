import math
import unittest

from autoscale_forecast import BurstForecast


class BurstForecastTests(unittest.TestCase):
    def setUp(self):
        self.forecast = BurstForecast(.25, 4)

    def replay(self, starts, until, *, stress=None, spikes=(), dips=(), begin=0):
        signals = {}
        for tick in range(int(begin * 4), int(until * 4)):
            now = tick / 4
            busy = any(start <= now < start + 3 for start in starts)
            busy = (busy or now in spikes) and now not in dips
            stressed = busy and (stress is None or now in stress)
            expected = self.forecast.observe(now, busy, stressed)
            if expected is not None:
                signals[now] = expected
        return signals

    def test_fixed_window_and_queue_free_recurrences(self):
        signals = self.replay([0, 14, 28, 42, 56, 70], 85, stress=[1])
        self.assertEqual(signals, {
            start - tick / 4: start
            for start in (42, 56, 70, 84) for tick in range(1, 17)
        })

    def test_overload_late_in_third_episode(self):
        signals = self.replay([0, 14, 28], 39, stress=[30])
        self.assertEqual(signals, {38: 42, 38.25: 42, 38.5: 42, 38.75: 42})

    def test_lead_override_changes_only_the_current_window(self):
        self.assertFalse(self.replay([0, 14, 28], 37))
        observe = self.forecast.observe
        self.assertEqual(observe(37, False, False, lead=5), 42)
        self.assertIsNone(observe(37.25, False, False))
        self.assertIsNone(observe(37.75, False, False, lead=None))
        self.assertEqual(observe(38, False, False), 42)
        self.assertIsNone(observe(38.25, False, False, lead=3))
        self.assertEqual(observe(38.5, False, False, lead=None), 42)

    def test_lead_must_still_fit_both_periods_after_training(self):
        for middle in (14, 15):
            with self.subTest(middle=middle):
                self.forecast.reset()
                self.assertFalse(self.replay([0, middle, 29], 35))
                observe = self.forecast.observe
                self.assertIsNone(observe(35, False, False, lead=14))
                self.assertIsNone(observe(35.25, False, False, lead=14.25))
                self.assertEqual(observe(35.5, False, False, lead=13), 43.5)

    def test_shorter_lead_can_use_pattern_learned_with_long_default(self):
        self.forecast = BurstForecast(.25, 15)
        self.assertFalse(self.replay([0, 14, 28], 38))
        self.assertEqual(self.forecast.observe(38, False, False, lead=4), 42)

    def test_confidence_tracks_pending_periods_only(self):
        self.assertEqual(self.forecast.confidence, 0.0)
        self.replay([0, 14, 29], 40)
        self.assertAlmostEqual(self.forecast.confidence, 1 - 1 / 14)
        self.replay([44], 45, begin=40)
        self.assertEqual(self.forecast.confidence, 0.0)
        self.replay([44], 50, begin=45)
        self.assertEqual(self.forecast.confidence, 1.0)
        self.replay([], 62, begin=50)
        self.assertEqual(self.forecast.confidence, 0.0)

    def test_reset_clears_confidence(self):
        self.replay([0, 14, 28], 38)
        self.assertEqual(self.forecast.confidence, 1.0)
        self.forecast.reset()
        self.assertEqual(self.forecast.confidence, 0.0)

    def test_no_training_from_saturation_alone_or_isolated_spikes(self):
        self.assertFalse(self.replay([0, 14, 28, 42], 58, stress=[9], spikes=[9]))
        self.forecast.reset()
        self.assertFalse(self.replay([], 58, spikes=[0, 14, 28, 42]))

    def test_debounce_and_suppress_as_soon_as_busy(self):
        signals = self.replay([0, 14, 28, 41], 45, dips=[1, 15, 29, 41.5],
                              spikes=[8, 39])
        self.assertEqual(signals, {tick / 4: 42 for tick in range(152, 164)
                                   if tick / 4 != 39})

    def test_jitter_averages_periods_and_late_arrival_never_grows_late(self):
        signals = self.replay([0, 14, 29, 44], 60, stress=[1])
        self.assertEqual(signals, {start - tick / 4: start
                                   for start in (43.5, 59) for tick in range(1, 17)})

    def test_miss_requires_new_overload_and_training(self):
        signals = self.replay([0, 14, 28, 56, 70, 84], 100, stress=[1])
        self.assertEqual(signals, {42 - tick / 4: 42 for tick in range(1, 17)})

    def test_irregular_training_or_early_unexpected_start(self):
        self.assertFalse(self.replay([0, 14, 31], 55))
        self.forecast.reset()
        self.assertFalse(self.replay([0, 14, 28, 36, 44], 51))

    def test_period_must_exceed_lead_and_be_at_most_one_hour(self):
        self.assertFalse(self.replay([0, 4, 8, 12], 17))
        self.forecast.reset()
        self.assertFalse(self.replay([0, 3601, 7202], 10804))

    def test_metrics_reset_and_bad_clock_disarm(self):
        for now in (38, 37.75, 39, math.inf, math.nan, None):
            with self.subTest(now=now):
                self.forecast.reset()
                self.assertEqual(self.replay([0, 14, 28], 38.25), {38: 42})
                if now is None:
                    self.forecast.reset()
                else:
                    self.assertIsNone(self.forecast.observe(now, False, False))
                self.assertFalse(self.replay([], 43, begin=39.25))

    def test_invalid_configuration(self):
        for bad in (0, -1, math.inf, math.nan):
            with self.assertRaises(ValueError):
                BurstForecast(bad, 4)
            with self.assertRaises(ValueError):
                BurstForecast(.25, bad)
            with self.assertRaises(ValueError):
                self.forecast.observe(0, False, False, lead=bad)
