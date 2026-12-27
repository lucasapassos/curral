"""Deterministic tests for predictive prewarm worker-second accounting."""

import math
import unittest

from autoscale_budget import PrewarmBudget


class PrewarmBudgetTests(unittest.TestCase):
    def test_validates_integer_limit_and_zero_disables_claims(self):
        for limit in (-1, 61, 1.0, True, None):
            with self.subTest(limit=limit), self.assertRaises(ValueError):
                PrewarmBudget(limit)

        blocked = PrewarmBudget(0)
        self.assertFalse(blocked.claim(10.0, 10.5, 1.0))
        self.assertEqual(blocked.remaining(10.0), 0)
        self.assertEqual(PrewarmBudget(60).remaining(10.0), 60)

    def test_charges_ceiling_of_lead_even_when_burst_is_imminent(self):
        budget = PrewarmBudget(4)
        self.assertTrue(budget.claim(10.0, 10.125, 2.01))
        self.assertEqual(budget.remaining(10.0), 1)
        self.assertFalse(budget.claim(10.0, 10.25, 1.01))
        self.assertTrue(budget.claim(10.0, 10.5, 1.0))
        self.assertEqual(budget.remaining(10.0), 0)

    def test_duplicate_is_covered_without_charge_or_extending_expiry(self):
        budget = PrewarmBudget(5)
        self.assertTrue(budget.claim(10.0, 15.0, 5.0))
        self.assertTrue(budget.claim(12.0, 15.0, 3.0))
        self.assertEqual(budget.remaining(12.0), 0)
        self.assertFalse(budget.claim(12.0, 14.0, 3.0))
        self.assertFalse(budget.claim(15.0, 15.0, 5.0))
        self.assertEqual(budget.remaining(math.nextafter(70.0, 0.0)), 0)
        self.assertEqual(budget.remaining(70.0), 5)

    def test_grants_expire_individually_from_grant_time(self):
        budget = PrewarmBudget(4)
        self.assertTrue(budget.claim(10.0, 12.0, 2.0))
        self.assertTrue(budget.claim(15.0, 17.0, 2.0))
        self.assertEqual(budget.remaining(69.0), 0)
        self.assertTrue(budget.claim(70.0, 71.0, 2.0))
        self.assertEqual(budget.remaining(74.0), 0)
        self.assertEqual(budget.remaining(75.0), 2)
        self.assertEqual(budget.remaining(130.0), 4)

    def test_clock_rounding_only_at_upper_edge(self):
        budget = PrewarmBudget(2)
        self.assertTrue(budget.claim(0.1, 0.4, 0.3))
        self.assertFalse(budget.claim(0.1, 0.400001, 0.3))
        self.assertFalse(budget.claim(0.1, 0.1, 0.3))
        self.assertFalse(budget.claim(0.1, math.nextafter(0.1, 0.0), 0.3))
        large_now = 1e30
        self.assertFalse(budget.claim(large_now, math.nextafter(large_now, math.inf), 1.0))

    def test_rounding_at_sixty_seconds_does_not_charge_same_target_again(self):
        budget = PrewarmBudget(60)
        target = math.nextafter(60.0, math.inf)
        self.assertTrue(budget.claim(0.0, target, 60.0))
        self.assertTrue(budget.claim(60.0, target, 1.0))
        self.assertEqual(budget.remaining(60.0), 60)

    def test_clock_failure_does_not_refund_or_reopen_quota(self):
        budget = PrewarmBudget(3)
        self.assertTrue(budget.claim(10.0, 12.0, 2.0))
        self.assertEqual(budget.remaining(11.0), 1)
        for bad in (10.5, math.nan, math.inf, -math.inf, None, True, "12", 10 ** 400):
            with self.subTest(bad=bad):
                self.assertEqual(budget.remaining(bad), 0)
                self.assertFalse(budget.claim(bad, 12.0, 2.0))
        self.assertEqual(budget.remaining(11.0), 1)
        self.assertEqual(budget.remaining(70.0), 3)
        self.assertFalse(budget.claim(69.0, 70.0, 1.0))

    def test_invalid_target_or_lead_never_charges(self):
        budget = PrewarmBudget(3)
        for bad in (math.nan, math.inf, -math.inf, None, True, "11", 10 ** 400):
            with self.subTest(bad=bad):
                self.assertFalse(budget.claim(10.0, bad, 2.0))
                self.assertFalse(budget.claim(10.0, 11.0, bad))
        for lead in (0.0, -1.0):
            self.assertFalse(budget.claim(10.0, 11.0, lead))
        self.assertEqual(budget.remaining(10.0), 3)

    def test_budgets_are_per_instance_and_reuse_expired_capacity(self):
        budget = PrewarmBudget(60)
        other_pool = PrewarmBudget(60)
        for now in (0.0, 60.0, 120.0):
            for index in range(1, 61):
                self.assertTrue(budget.claim(now, now + index / 64, 1.0))
            self.assertFalse(budget.claim(now, now + 1.0, 1.0))
            self.assertEqual(other_pool.remaining(now), 60)
