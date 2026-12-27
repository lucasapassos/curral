"""Controller failure boundaries and the rendered Pod security contract."""

from contextlib import redirect_stdout, redirect_stderr
import io
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch

from autoscale_policy import read_pools
from controller import Inventory, Operator
from kube_api import KubeError
from render import bindings, parse, render


BASE = ["--namespace", "test", "--image", "curral:v1", "--operator-image", "operator:v1"]


class Reconcile(unittest.TestCase):
    def setUp(self):
        root = TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.enter(redirect_stdout(io.StringIO()))
        self.api = Mock()
        self.sizes = {"curral-0-batch": 1, "curral-0-interactive": 1}
        self.api.get_scale.side_effect = lambda name: (self.sizes[name], "version")
        self.api.set_scale.side_effect = self.scale
        pools = read_pools(bindings(parse(BASE), 0))
        self.inv = Inventory(Path(root.name) / "workers.json", pools, "test", "cluster.local")
        self.new()
        self.samples = self.enter(patch("controller.scrape"))

    def enter(self, context):
        value = context.__enter__()
        self.addCleanup(context.__exit__, None, None, None)
        return value

    def new(self):
        self.controller = Operator(self.api, self.inv, 20, False)
        self.controller.initialize()

    def scale(self, name, size, version):
        self.assertEqual(version, "version")
        self.sizes[name] = size

    def tick(self, ready=1, active=0, boot=7, gen=None):
        samples = {"inventory_generation": gen or self.inv.load()[0], "process_start_time_seconds": boot}
        for name, pool in self.inv.pools.items():
            size = ready if name == "batch" else 1
            samples[f'pool_capacity{{class="{name}"}}'] = size
            samples[f'active{{class="{name}"}}'] = 0
            samples[f'queued{{class="{name}"}}'] = 0
            for i, worker in enumerate(pool.workers):
                samples[f'worker_ready{{worker="{worker}"}}'] = int(i < size)
                samples[f'worker_active{{worker="{worker}"}}'] = active if name == "batch" and i == 1 else 0
        self.samples.return_value = samples
        self.controller.tick()

    def decision(self, action):
        return patch.object(self.controller.policies["batch"], "decide", return_value=(action, "test"))

    def withdraw(self):
        with self.decision("grow"):
            self.tick()
        with self.decision("shrink"):
            self.tick(2)
        self.assertEqual(self.inv.load()[0], 3)
        self.assertEqual(self.sizes["curral-0-batch"], 2)

    def test_drain_after_restart_needs_fresh_generation_and_two_scrapes(self):
        self.withdraw()
        self.new()
        self.tick(gen=2)
        self.tick()
        self.tick(active=1)
        self.tick(2)
        self.assertEqual(self.sizes["curral-0-batch"], 2)
        self.tick()
        self.assertEqual(self.sizes["curral-0-batch"], 1)

    def test_gateway_restart_and_missing_boot_block_deletion(self):
        self.withdraw()
        self.tick()
        self.tick(boot=8)
        self.tick(boot=8)
        with self.assertRaises(ValueError):
            self.tick(boot=0)
        self.assertEqual(self.sizes["curral-0-batch"], 2)

    def test_external_growth_is_never_a_drain_authorization(self):
        self.sizes["curral-0-batch"] = 2
        self.tick()
        self.tick()
        self.api.set_scale.assert_not_called()

    def test_lost_scale_reply_is_idempotent_across_sidecar_restart(self):
        def lost(*args):
            self.scale(*args)
            raise KubeError()
        self.api.set_scale.side_effect = lost
        with self.decision("grow"), self.assertRaises(KubeError):
            self.tick()
        self.new()
        self.tick()
        self.tick(2)
        self.api.set_scale.assert_called_once()
        self.assertEqual(self.inv.load()[1]["batch"], 2)

    def test_rejected_scale_retries_same_absolute_target(self):
        self.api.set_scale.side_effect = KubeError()
        with self.decision("grow"), self.assertRaises(KubeError):
            self.tick()
        self.api.set_scale.side_effect = self.scale
        self.new()
        self.tick()
        self.assertEqual(self.sizes["curral-0-batch"], 2)

    def test_reject_unknown_origin(self):
        data = json.loads(self.inv.path.read_text())
        data["workers"][0] = "unknown=https://elsewhere:9443"
        self.inv.path.write_text(json.dumps(data))
        with self.assertRaises(ValueError):
            self.new()


class Manifest(unittest.TestCase):
    def test_reject_unsafe_options(self):
        for flags in (["--gateways", "2"], ["--batch-max", "33"], ["--interactive-warm", "2"],
                      ["--domain", "bad/name"], ["--hold", "--predictive"]):
            with self.assertRaises(SystemExit), redirect_stderr(io.StringIO()):
                parse(BASE + flags)

    def test_shared_revision_disjoint_inventory_and_scoped_credentials(self):
        args = parse(BASE + ["--gateways", "2", "--epoch", "a" * 32])
        objects = list(render(args))
        sets = {o["metadata"]["name"]: o["spec"] for o in objects if o["kind"] == "StatefulSet"}
        roles = {o["metadata"]["name"]: o["rules"] for o in objects if o["kind"] == "Role"}
        self.assertEqual(len(sets), 6)
        maps = set()
        owned = set()
        for name, sts in sets.items():
            self.assertNotIn("replicas", sts)
            pod = sts["template"]["spec"]
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertEqual(sts["updateStrategy"]["type"], "OnDelete")
            main = pod["containers"][0]
            self.assertNotIn("api", [v["name"] for v in main["volumeMounts"]])
            flags = main["args"]
            maps.add(tuple(flags[i+1] for i, flag in enumerate(flags) if flag == "--pool-worker"))
            if name in roles:
                rule, = roles[name]
                self.assertEqual(rule["resources"], ["statefulsets/scale"])
                self.assertTrue(owned.isdisjoint(rule["resourceNames"]))
                owned.update(rule["resourceNames"])
                self.assertIn("readinessProbe", pod["containers"][1])
        self.assertEqual(owned, sets.keys() - roles.keys())
        self.assertEqual(len(maps), 1)
        self.assertEqual(len(maps.pop()), 8)
