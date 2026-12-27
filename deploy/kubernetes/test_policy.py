"""Unit coverage for StatefulSet scaling and calibrated prewarming."""

import unittest

from autoscale_policy import Pool, PoolSample, View
from policy import Policy


NO_ACTION = (None, None)


class PolicyTests(unittest.TestCase):
    name = "batch"
    pool = Pool(("batch-0", "batch-1", "batch-2", "batch-3"), 1, 4, 1, 4)

    def view(self, size=2, *, active=None, queued=0, refused=0, pressure=False):
        if active is None:
            active = (0,) * size
        workers = {
            worker: (active[ordinal], True) if ordinal < size else (0, False)
            for ordinal, worker in enumerate(self.pool.workers)
        }
        sample = PoolSample(size * self.pool.slots, sum(active), queued, refused, 0, 0)
        return View(1, workers, {self.name: sample}, dict.fromkeys(workers, pressure))

    def decide(self, policy, now, view, size=2):
        return policy.decide(now, view, self.name, size)

    def boot(self, policy, count=3):
        for _ in range(count):
            policy.boot(1)

    def observe_bursts(self, policy, start, end, bursts=(10, 50, 90)):
        for now in range(start, end + 1):
            busy = any(at <= now < at + 3 for at in bursts)
            view = self.view(active=(4, 4), queued=1) if busy else self.view()
            policy.observe(now, view, self.name)

    def test_reactive_demand_grows_even_when_pressure_is_missing(self):
        policy = Policy(self.pool)
        for now in range(3):
            self.assertEqual(self.decide(policy, now, self.view(queued=1, pressure=None)), NO_ACTION)
        self.assertEqual(self.decide(policy, 3, self.view(queued=1, pressure=None)),
                         ("grow", "demand"))

    def test_pressure_only_growth_requires_sustained_pressure_and_no_idle_worker(self):
        policy = Policy(self.pool, predictive=False)
        for now in range(10):
            view = self.view(active=(1, 0), pressure=True)
            self.assertEqual(self.decide(policy, now, view), NO_ACTION)
        view = self.view(active=(1, 1), pressure=True)
        for now in range(10, 15):
            self.assertEqual(self.decide(policy, now, view), NO_ACTION)
        self.assertEqual(self.decide(policy, 15, view), ("grow", "pressure"))

    def test_shrink_requires_cool_ready_workers_and_idle_highest_ordinal(self):
        for obstacle in ("busy tail", "unknown pressure", "hot pressure", "missing worker", "unready tail"):
            with self.subTest(obstacle=obstacle):
                policy = Policy(self.pool, predictive=False)
                view = self.view(3, active=(0, 0, 1) if obstacle == "busy tail" else None)
                tail = self.pool.workers[2]
                if obstacle == "unknown pressure":
                    del view.pressure[tail]
                if obstacle == "hot pressure":
                    view.pressure[tail] = True
                if obstacle == "missing worker":
                    del view.workers[tail]
                if obstacle == "unready tail":
                    view.workers[tail] = (0, False)
                for now in range(40):
                    self.assertEqual(self.decide(policy, now, view, 3), NO_ACTION)

                actions = [self.decide(policy, now, self.view(3), 3) for now in range(40, 72)]
                self.assertIn(("shrink", "quiet"), actions)

    def test_pool_bounds_include_warm_floor(self):
        policy = Policy(self.pool, predictive=False)
        for now in range(40):
            self.assertEqual(self.decide(policy, now, self.view()), NO_ACTION)
        for now in range(40, 50):
            self.assertEqual(self.decide(policy, now, self.view(4, queued=1), 4), NO_ACTION)

    def test_changed_restarts_reactive_history_and_cooldown(self):
        policy = Policy(self.pool, predictive=False)
        view = self.view(queued=1)
        for now in range(3):
            self.assertEqual(self.decide(policy, now, view), NO_ACTION)
        policy.changed(2)
        for now in range(3, 19):
            self.assertEqual(self.decide(policy, now, view), NO_ACTION)
        self.assertEqual(self.decide(policy, 19, view), ("grow", "demand"))

    def test_forecast_preserves_cadence_without_decisions_during_transitions(self):
        policy = Policy(self.pool)
        self.boot(policy)
        self.observe_bursts(policy, 0, 55)
        policy.changed(56)
        self.observe_bursts(policy, 56, 125)
        self.assertEqual(self.decide(policy, 125, self.view()), NO_ACTION)
        self.observe_bursts(policy, 126, 126)
        self.assertEqual(self.decide(policy, 126, self.view()), ("grow", "forecast"))
        self.assertEqual(self.decide(policy, 127, self.view()), NO_ACTION)

    def test_forecast_requires_calibration_confidence_and_budget(self):
        cases = (
            (20, 2, (10, 50, 90), 126),
            (20, 3, (10, 50, 94), 132),
            (3, 3, (10, 50, 90), 126),
            (0, 3, (10, 50, 90), 126),
        )
        for budget, boots, bursts, now in cases:
            with self.subTest(budget=budget, boots=boots, bursts=bursts):
                policy = Policy(self.pool, budget=budget)
                self.boot(policy, boots)
                self.observe_bursts(policy, 0, now - 1, bursts)
                self.assertEqual(self.decide(policy, now, self.view()), NO_ACTION)

    def test_missing_scrapes_disarm_forecast(self):
        policy = Policy(self.pool)
        self.boot(policy)
        self.observe_bursts(policy, 0, 122)
        self.assertEqual(self.decide(policy, 126, self.view()), NO_ACTION)

    def test_reset_forgets_forecast_but_preserves_boots_and_spend(self):
        policy = Policy(self.pool, budget=4)
        self.boot(policy)
        self.observe_bursts(policy, 0, 125)
        self.assertEqual(self.decide(policy, 126, self.view()), ("grow", "forecast"))
        policy.reset()
        self.assertEqual(self.decide(policy, 127, self.view()), NO_ACTION)

        bursts = (130, 146, 162, 178)
        self.observe_bursts(policy, 128, 173, bursts)
        self.assertEqual(self.decide(policy, 174, self.view()), NO_ACTION)
        self.observe_bursts(policy, 175, 189, bursts)
        self.assertEqual(self.decide(policy, 190, self.view()), ("grow", "forecast"))

    def test_spare_is_held_only_inside_an_admitted_forecast_window(self):
        for budget, expected in ((4, NO_ACTION), (3, ("shrink", "quiet"))):
            with self.subTest(budget=budget):
                policy = Policy(self.pool, budget=budget)
                self.boot(policy)
                self.observe_bursts(policy, 0, 95)
                spare = self.view(3)
                for now in range(96, 126):
                    self.assertEqual(self.decide(policy, now, spare, 3), NO_ACTION)
                self.assertEqual(self.decide(policy, 126, spare, 3), expected)
                if budget == 4:
                    for now in range(127, 130):
                        self.assertEqual(self.decide(policy, now, spare, 3), NO_ACTION)
                    self.assertEqual(self.decide(policy, 130, spare, 3), ("shrink", "quiet"))


if __name__ == "__main__":
    unittest.main()
