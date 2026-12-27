"""Election evidence required before each fault and recovery step."""

import unittest

from quorum import Status, consensus


class ElectionTests(unittest.TestCase):
    def test_majority_must_agree_on_new_term_and_live_leader(self):
        reports = {"a": Status(1, 11, 22, 7), "b": Status(1, 22, 22, 7)}
        self.assertEqual(consensus(reports, 6), ("b", 7))
        self.assertIsNone(consensus(reports, 7))
        for change in ({"term": 6}, {"leader": 11}, {"leader": 0}):
            with self.subTest(change=change):
                self.assertIsNone(consensus({**reports, "b": reports["b"]._replace(**change)}, 5))
        for leader in (0, 33):
            self.assertIsNone(consensus({n: s._replace(leader=leader) for n, s in reports.items()}, 6))

    def test_single_voter_must_observe_loss(self):
        self.assertIsNone(consensus({}, 0))
        self.assertIsNone(consensus({"a": Status(1, 11, 22, 7)}, 0))
        self.assertEqual(consensus({"a": Status(1, 11, 0, 7)}, 0), (None, 7))
