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
        self.output = self.enter(redirect_stdout(io.StringIO()))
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

    def tick(self, ready=1, active=0, boot=7, gen=None, first=0, queued=0, journal=None):
        samples = {"inventory_generation": gen or self.inv.load()[0], "process_start_time_seconds": boot}
        samples.update(journal or {})
        for name, pool in self.inv.pools.items():
            size = ready if name == "batch" else 1
            samples[f'pool_capacity{{class="{name}"}}'] = size * pool.slots
            samples[f'active{{class="{name}"}}'] = 0
            samples[f'queued{{class="{name}"}}'] = queued if name == "batch" else 0
            for i, worker in enumerate(pool.workers):
                samples[f'worker_ready{{worker="{worker}"}}'] = int(i < size)
                samples[f'worker_active{{worker="{worker}"}}'] = active if name == "batch" and i == 1 else 0
                if name == "batch" and i == 0:
                    samples[f'worker_active{{worker="{worker}"}}'] = first
                    for gauge in ("pressure_valid", "pressure_hot", "cpu_ratio", "memory_ratio", "spill_ratio"):
                        samples[f'worker_{gauge}{{worker="{worker}"}}'] = int(gauge == "pressure_valid")
        self.samples.return_value = samples
        self.controller.tick()

    def decision(self, action):
        return patch.object(self.controller.policies["batch"], "decide", return_value=(action, "test"))

    def events(self, event):
        return [row for row in map(json.loads, self.output.getvalue().splitlines()) if row["event"] == event]

    def test_short_plateau_logs_once_and_never_provisions(self):
        config = bindings(parse(BASE), 0)
        config["batch"]["slots"] = 8
        self.inv = Inventory(self.inv.path, read_pools(config), "test", "cluster.local")
        self.new()
        for _ in range(3):
            self.controller.policies["batch"].boot(5)
        clock = self.enter(patch("controller.time.monotonic"))
        for now in range(8):
            clock.return_value = now
            self.tick(first=7 if 1 <= now <= 6 else 0)
        event, = self.events("growth_deferred")
        self.assertEqual((event["active"], event["capacity"]), (7, 8))
        self.assertEqual(event["forecast_lead_seconds"], 8)
        self.api.set_scale.assert_not_called()

    def test_saturated_demand_and_idle_arrival_are_visible(self):
        clock = self.enter(patch("controller.time.monotonic"))
        for _ in range(3):
            self.controller.policies["batch"].boot(7)
        for clock.return_value in range(4):
            self.tick(first=1)
        decision, = self.events("decision")
        self.assertEqual(decision["reason"], "demand")
        self.assertEqual(decision["active"], decision["capacity"])
        self.assertEqual(decision["forecast_confidence"], 0)
        self.assertEqual(decision["forecast_lead_seconds"], 10)
        self.assertEqual(decision["budget_remaining_seconds"], 0)
        self.assertEqual(decision["boot_samples"], 3)
        clock.return_value = 10
        self.tick(2)
        ready, = self.events("ready")
        self.assertEqual(ready["reason"], "demand")
        self.assertEqual((ready["active"], ready["queued"]), (0, 0))
        self.assertEqual((ready["previous_capacity"], ready["capacity"]), (1, 2))
        self.assertEqual(ready["boot_samples"], 4)

    def test_forecast_decision_reports_actual_advance_and_remaining_budget(self):
        self.controller = Operator(self.api, self.inv, 20, True)
        policy = self.controller.policies["batch"]
        for _ in range(3):
            policy.boot(1)
        clock = self.enter(patch("controller.time.monotonic"))
        for now in range(127):
            clock.return_value = now
            busy = int(now % 40 in (10, 11))
            self.tick(first=busy, queued=int(now % 40 == 10))
        decision, = self.events("decision")
        self.assertEqual(decision["reason"], "forecast")
        self.assertEqual(decision["active"], 0)
        self.assertEqual(decision["forecast_confidence"], 1)
        self.assertEqual(decision["forecast_in_seconds"], 4)
        self.assertEqual(decision["budget_remaining_seconds"], 16)

    def test_stalled_scale_then_delayed_readiness(self):
        self.inv.publish(2, {"interactive": 1, "batch": 2})
        clock = self.enter(patch("controller.time.monotonic"))
        self.api.set_scale.side_effect = KubeError()
        for clock.return_value in (0, 119, 120, 121):
            with self.assertRaises(KubeError):
                self.tick()
            self.controller.reset()
        self.api.set_scale.side_effect = self.scale
        clock.return_value = 122
        self.tick()
        for clock.return_value in (123, 242, 243, 244, 363):
            self.tick()
        provision, delayed, repeated = self.events("reconciliation_pending")
        self.assertEqual(provision["stage"], "batch_provision")
        self.assertEqual(provision["replicas"], 1)
        self.assertEqual(delayed["stage"], "batch_readiness")
        self.assertEqual(delayed["replicas"], 2)
        self.assertEqual(delayed["ready"], 1)
        for event in (provision, delayed, repeated):
            self.assertEqual((event["pool"], event["pending"], event["target"]), ("batch", 1, 2))
            self.assertTrue(event["hint"])
        self.assertEqual([e["elapsed_seconds"] for e in (provision, delayed, repeated)], [120, 120, 240])
        clock.return_value = 364
        self.tick(2)
        self.assertEqual(self.events("ready")[0]["seconds"], 364)
        self.assertFalse(self.controller.pending)

    def test_admin_steps_wait_for_readiness_idle_tail_and_drain(self):
        pools = read_pools(bindings(parse(BASE + ["--batch-max", "3"]), 0))
        self.inv = Inventory(self.inv.path, pools, "test", "cluster.local")
        self.new()
        path = self.inv.path.with_name("batch.desired")
        path.write_bytes(b"3\n")
        self.tick()
        self.tick()
        self.assertEqual(self.sizes["curral-0-batch"], 2)
        self.tick(2)
        self.assertEqual(self.sizes["curral-0-batch"], 3)
        with self.decision("shrink") as auto:
            self.tick(3)
            auto.assert_not_called()
        path.write_bytes(b"1")
        self.tick(3)
        self.assertEqual(self.sizes["curral-0-batch"], 3)
        self.tick(2)
        self.tick(2)
        self.assertEqual(self.sizes["curral-0-batch"], 2)
        self.tick(2, active=1)
        self.assertEqual(self.inv.load()[1]["batch"], 2)
        self.tick(2)
        self.tick(active=1)
        self.assertEqual(self.sizes["curral-0-batch"], 2)
        self.tick()
        self.assertEqual(self.sizes["curral-0-batch"], 1)
        self.assertEqual([e["reason"] for e in self.events("decision")], ["admin"] * 4)
        path.unlink()
        with self.decision("grow") as auto:
            self.tick()
            auto.assert_called_once()

    def test_invalid_override_and_hold_never_fall_through_to_auto(self):
        path = self.inv.path.with_name("batch.desired")
        with self.decision("grow") as auto:
            for raw in (b"", b"0", b"3", b"02", b"+2", b"2 ", b"2\n\n", b"2" * 100000):
                path.write_bytes(raw)
                self.tick()
            self.assertEqual(len(self.events("invalid_override")), 1)
            self.controller.hold = True
            path.write_bytes(b"2")
            self.tick()
            auto.assert_not_called()
            self.api.set_scale.assert_not_called()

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

    def test_journal_blocks_publication_and_removal_until_fresh_ack(self):
        with self.decision("grow"):
            self.tick()
        blocked = [{"journal_pending": 1, "journal_failed": 0},
                   {"journal_pending": 0, "journal_failed": 1}, {"journal_pending": 0}]
        clear = {"journal_pending": 0, "journal_failed": 0}
        with self.decision("shrink"):
            for state in blocked:
                self.tick(2, journal=state)
                self.assertEqual(self.inv.load()[0], 2)
            self.tick(2, journal=clear)
        self.assertEqual(self.inv.load()[0], 3)
        self.tick(journal=clear)
        for state in blocked:
            self.tick(journal=state)
        self.tick(journal=clear)
        self.assertEqual(self.sizes["curral-0-batch"], 2)
        self.tick(journal=clear)
        self.assertEqual(self.sizes["curral-0-batch"], 1)

    def test_previous_generation_preserves_observation_only_for_own_short_poll_lag(self):
        clock = self.enter(patch("controller.time.monotonic"))
        policy = self.controller.policies["batch"]
        clock.return_value = 10
        with self.decision("grow"):
            self.tick()
        self.api.set_scale.reset_mock()
        with patch.object(policy, "observe") as observe, patch.object(policy, "reset") as reset:
            clock.return_value = 11
            self.tick(gen=1)
            observe.assert_called_once()
            reset.assert_not_called()
            self.assertIsNone(self.controller.ack)
            clock.return_value = 14
            self.tick(gen=1)
            reset.assert_called_once()
            observe.assert_called_once()
            self.api.set_scale.assert_not_called()

    def test_restart_during_inventory_transition_forgets_burst_history(self):
        with self.decision("grow"):
            self.tick()
        policy = self.controller.policies["batch"]
        with patch.object(policy, "reset") as reset:
            self.tick(ready=2, boot=8)
            reset.assert_called_once()
            self.assertIsNone(self.controller.transition)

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
                      ["--flight-port", "1023"], ["--flight-port", "65536"], ["--flight-port", "8443"],
                      ["--flight-port", "9090"], ["--flight-port", "9543"],
                      ["--domain", "bad/name"], ["--hold", "--predictive"]):
            with self.assertRaises(SystemExit), redirect_stderr(io.StringIO()):
                parse(BASE + flags)

    def test_optional_gateway_endpoints(self):
        base = BASE + ["--gateways", "2", "--epoch", "a" * 32]
        for options in ([], ["--mcp"], ["--flight-port", "31337"], ["--mcp", "--flight-port", "31337"]):
            objects = list(render(parse(base + options)))
            services = {o["metadata"]["name"]: o["spec"] for o in objects if o["kind"] == "Service"}
            self.assertEqual(services["curral"]["ports"], [{"port": 8443, "targetPort": 8443}])
            for obj in objects:
                if obj["kind"] != "StatefulSet":
                    continue
                name = obj["metadata"]["name"]
                args = obj["spec"]["template"]["spec"]["containers"][0]["args"]
                service = services[name]
                gateway = name.endswith("-gateway")
                self.assertEqual("--mcp" in args, gateway and "--mcp" in options)
                if gateway and "--flight-port" in options:
                    self.assertEqual(args[args.index("--flight-listen") + 1], ":31337")
                    self.assertEqual(service["selector"], {"app": name})
                    self.assertEqual(service["clusterIP"], "None")
                    self.assertEqual(service["ports"], [
                        dict(name="https", port=8443, targetPort=8443),
                        dict(name="flight", port=31337, targetPort=31337)])
                else:
                    self.assertNotIn("--flight-listen", args)
                    self.assertEqual(len(service["ports"]), 1)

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
