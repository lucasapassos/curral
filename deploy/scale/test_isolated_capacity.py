"""Check that topology changes never turn a gateway preference into a worker flag."""

from types import SimpleNamespace
import unittest

from capacity import MODES, RESOURCES
from isolated import capacity_assignments, command, profiles


class IsolatedCapacityTest(unittest.TestCase):
    def test_cluster_agreement(self):
        self.assertEqual(len(profiles("capacity")), len(MODES))
        expected = {f"{name}={r['threads']}:{r['memory_mib']}:{r['temp_mib']}"
                    for name, r in RESOURCES.items()}
        for mode in MODES:
            args = SimpleNamespace(phase="capacity", routing_mode=mode, threads=1, spill_httpfs=None)
            for node in (*RESOURCES, "gateway"):
                with self.subTest(mode=mode, node=node):
                    cmd = command(args, node, RESOURCES)
                    values = [cmd[i+1] for i, flag in enumerate(cmd) if flag == "--worker-resources"]
                    self.assertCountEqual(values, expected)
                    for flag in ("--threads", "--memory-limit", "--max-temp-size"):
                        self.assertNotIn(flag, cmd)
                    if node == "gateway":
                        self.assertEqual(cmd[cmd.index("--routing-mode")+1], mode)
                        self.assertEqual(cmd[cmd.index("--metrics-listen")+1], "127.0.0.1:9091")
                    else:
                        self.assertNotIn("--routing-mode", cmd)
                        self.assertNotIn("--metrics-listen", cmd)
                        self.assertEqual(cmd[cmd.index("--max-concurrency")+1], "1")

    def test_concentrated_grants_and_missing_warmup(self):
        warm = [{"request_id": name, "worker_id": name, "status": 200} for name in RESOURCES]
        actual = {"request_id": "measured", "worker_id": "batch-2", "status": 200}
        trial = {"classes": {"batch": {"valid": 1}}, "batch_ids": ["measured"]}
        with self.assertRaises(RuntimeError):
            capacity_assignments([trial], [*warm[:-1], actual], set(RESOURCES))
        capacity_assignments([trial], [*warm, actual], set(RESOURCES))
        self.assertEqual(trial["classes"]["batch"]["by_worker"], {"batch-2": 1})
        empty = {"classes": {"batch": {"valid": 0}}, "batch_ids": []}
        with self.assertRaises(RuntimeError):
            capacity_assignments([empty], warm, set(RESOURCES))

    def test_uniform_profiles_preserved(self):
        for topology, memory, temp in profiles("mixed"):
            args = SimpleNamespace(phase="mixed", threads=2 if topology=="vertical" else 1,
                                   memory_mib=memory, temp_mib=temp, spill_httpfs=None)
            cmd = command(args, "batch-1", ["interactive-1", "batch-1"])
            self.assertNotIn("--worker-resources", cmd)
            self.assertEqual(cmd[cmd.index("--threads")+1], str(args.threads))
            self.assertEqual(cmd[cmd.index("--memory-limit")+1], f"{memory}MiB")
            self.assertEqual(cmd[cmd.index("--max-temp-size")+1], f"{temp}MiB")
