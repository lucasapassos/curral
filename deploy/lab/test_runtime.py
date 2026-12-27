"""Offline safety checks for the management commands."""

import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import deployment
import exercises
import runtime


class LabSafety(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.enterContext(patch.multiple(runtime, STATE=self.root, LIVE=self.root, BIN=self.bin,
                                         KUBECONFIG=self.root / "kubeconfig"))

    def test_bad_download_cannot_replace_previous_binary(self):
        previous = self.bin / "kind"
        previous.write_text("original")
        previous.chmod(0o700)

        def incomplete(*args):
            args[-1].write_text("partial")

        with patch.object(runtime, "run", side_effect=incomplete), self.assertRaisesRegex(RuntimeError, "Checksum"):
            runtime.install("kind", "https://example.invalid", "0" * 64)
        self.assertEqual(previous.read_text(), "original")
        self.assertEqual(list(self.bin.iterdir()), [previous])

    def test_no_cluster_commands_after_config_change(self):
        for tool in ("kind", "kubectl", "helm", "cert-manager.yaml"):
            (self.bin / tool).write_text(tool)
        (self.root / "name").write_text("curral-lab-abcdef01")
        (self.root / "owner.json").write_text(json.dumps({"name": "curral-lab-abcdef01", "config": "prior"}))
        runtime.KUBECONFIG.write_text("different")
        with patch.object(runtime, "sha", side_effect=lambda path: (
                runtime.HELM_SHA if path.name == "helm" else runtime.DOWNLOADS.get(path.name, ("", "wrong"))[1]
        )), patch.object(runtime, "run") as command:
            with self.assertRaisesRegex(RuntimeError, "identity changed"):
                runtime.down()
            command.assert_not_called()
        self.assertTrue(runtime.KUBECONFIG.exists())

    def test_private_distinct_fixture_keys(self):
        directory = self.root / "curral-config"
        directory.mkdir()
        (directory / "users.yaml").write_text('{"api_keys":[]}')
        (directory / "pools.rego").write_text("package curral\n")
        deployment.burst_users(self.root)
        records = json.loads((directory / "users.yaml").read_text())["api_keys"]
        self.assertEqual(len({r["key_sha256"] for r in records}), 25)
        for record in records:
            token = (self.root / (record["name"] + ".token")).read_text().strip()
            self.assertEqual(hashlib.sha256(token.encode()).hexdigest(), record["key_sha256"])

    def test_fixed_rate_command_and_evidence(self):
        rates = {"interactive": 17, "batch": 4}
        rows = {name: dict(scheduled=rate * 10, valid=rate * 10, valid_in_deadline=rate * 10,
                           success_fraction=1, valid_total_p99_ms=15) for name, rate in rates.items()}
        (self.root / "arrivals.json").write_text(json.dumps(dict(rates=rates, seconds=10, classes=rows)))
        with patch.dict("os.environ", {"LAB_SECONDS": "10", "LAB_INTERACTIVE_RPS": "17", "LAB_BATCH_RPS": "4"}), \
                patch("exercises.RESULTS", self.root), patch("exercises.images", return_value=["", "operator"]), \
                patch("exercises.k", return_value="certificate"), patch("exercises.run") as invoke:
            result = exercises.service(arrivals=True)
        args = invoke.call_args.args
        self.assertEqual(args[args.index("--seconds") + 1], 10)
        self.assertEqual(args[-3:], ("--arrivals", "17", "4"))
        self.assertEqual(result["classes"], rows)

    def test_soak_limit(self):
        with patch.dict("os.environ", {"LAB_SECONDS": "3601"}), self.assertRaisesRegex(RuntimeError, "3600"):
            exercises.load()

    def test_partial_metrics_never_confirm_drain(self):
        from contextlib import nullcontext
        with patch("deployment.forward", return_value=nullcontext((9090,))), \
                patch("autoscale_policy.scrape", return_value={}), \
                patch("deployment.until", side_effect=lambda check, *_: self.assertFalse(check())):
            deployment.idle()
