import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import matrix
from horizontal_load import Result, workloads


class MatrixTests(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.output = Path(directory.name) / "report.json"
        self.argv = ["--output", str(self.output)]

    def test_defaults_and_limits(self):
        args = matrix.options(self.argv)
        self.assertEqual((args.base_port, args.rounds, args.arrivals), (28040, 3, (20, 3)))
        for flags in (["--seconds", "0"], ["--rounds", "-1"], ["--rounds", "11"], ["--base-port", "65531"],
                      ["--arrivals", "0", "3"], ["--arrivals", "2000", "1"]):
            with self.subTest(flags=flags), patch("sys.stderr"), self.assertRaises(SystemExit):
                matrix.options(self.argv + flags)

    def test_simultaneous_peaks(self):
        with patch.object(matrix, "monotonic", side_effect=[0, 1, 2]), patch.object(
            matrix, "process_sample", side_effect=[
                {"gateway": (1, 10), "w1": (2, 20)},
                {"gateway": (2, 15), "w1": (2, 10)},
                {"gateway": (2, 10), "w1": (4, 15)},
            ]
        ):
            report = matrix.resources([matrix.sample({}) for _ in range(3)])
        self.assertEqual(report["total"], {"cpu_seconds": 3, "peak_cpu_cores": 2, "peak_rss_bytes": 30})
        self.assertEqual(report["gateway"]["peak_rss_bytes"], 15)

    def mock_servers(self):
        self.commands = []
        self.stopped = []

        def start(command, node):
            self.commands.append(command)
            node.mkdir(parents=True)
            events = ['{"event":"startup"}']
            if node.name != "w2":
                events.append('{"event":"query"}')
            (node / "audit.jsonl").write_text("\n".join(events))
            return SimpleNamespace(name=node.name, returncode=0)

        def stop(children, grace):
            self.stopped.extend(child.name for child in children)

        def snapshot(args, root):
            self.root = root
            return ["--users", "placeholder", "--threads", "1"]

        mocks = patch.multiple(
            matrix, start=start, stop=stop, snapshot=snapshot, executable=lambda name: name,
            check_ports=lambda ports: None, certificates=lambda root: None,
            wait_private=lambda child, port: None, wait_ready=lambda *args: True,
            metrics=lambda port: {"curral_gateway_capacity": self.commands[-1].count("--worker")},
            process_sample=lambda children: {name: (1, 100) for name in children},
        )
        mocks.start()
        self.addCleanup(mocks.stop)

    def test_matrix_fixed_queries_and_accounting(self):
        self.mock_servers()

        def step(target, tokens, queries, rates, seconds, inflight, timeout):
            self.assertEqual((target.host, target.port), ("127.0.0.1", 28040))
            self.assertEqual(queries, workloads(matrix.workload.JOIN_ROWS))
            self.assertEqual(rates, {"interactive": 3, "batch": 1})
            self.assertEqual((seconds, inflight, timeout), (1, 32, 8))
            keys = [tokens["interactive"], tokens["batch"]]
            self.assertNotEqual(*keys)
            for key in keys:
                self.assertNotIn(key, (self.root / "users.yaml").read_text())
                self.assertNotIn(key, str(self.commands))
            return {"interactive": [Result("valid", .01), Result("valid", .02),
                                    Result("scheduler_miss", 1)],
                    "batch": [Result("rejected", .1, status=429)]}, 2

        with patch.object(matrix, "run_step", side_effect=step) as driver:
            status = matrix.main(self.argv + ["--seconds", "1", "--rounds", "2", "--arrivals", "3", "1"])
        self.assertFalse(self.root.exists())
        self.assertEqual(status, 1)
        self.assertEqual(driver.call_count, 8)
        self.assertNotIn("curral_", self.output.read_text())
        runs = json.loads(self.output.read_text())["runs"]
        self.assertEqual([run["workers"] for run in runs], [0, 1, 2, 4, 1, 2, 4, 0])
        self.assertEqual([command[1] for command in self.commands[:3]], ["serve", "worker", "gateway"])
        for command in self.commands:
            self.assertTrue(command[command.index("--listen") + 1].startswith("127.0.0.1:"))
        for run in runs:
            self.assertEqual(run["failures"], 2)
            self.assertEqual(run["valid_per_second"], 1)
            self.assertEqual(run["resources"]["total"]["peak_rss_bytes"], 100 * (run["workers"] + 1))
            stats = run["classes"]["interactive"]
            self.assertEqual([stats[f"valid_total_p{p}_ms"] for p in (50, 95, 99)], [10, 20, 20])
            self.assertIsNone(run["classes"]["batch"]["valid_total_p50_ms"])
        self.assertEqual(runs[2]["queries_by_executor"], {"w1": 1, "w2": 0})
        self.assertEqual(runs[2]["idle_workers"], ["w2"])

    def test_cleanup_on_failure(self):
        self.mock_servers()
        for startup, expected in ((True, ["standalone", "w1"]),
                                  (False, ["standalone", "gateway", "w1"])):
            self.stopped.clear()
            with (self.subTest(startup=startup),
                  patch.object(matrix, "wait_private", side_effect=RuntimeError("failed") if startup else None),
                  patch.object(matrix, "measure", side_effect=[{"ok": True}, RuntimeError("failed")])):
                with self.assertRaisesRegex(RuntimeError, "failed"):
                    matrix.main(self.argv)
                self.assertEqual(self.stopped, expected)
                self.assertFalse(self.root.exists())
                self.assertFalse(self.output.exists())
