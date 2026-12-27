"""Exercise adaptive phase setup, dispatch accounting, and pressure gates without Podman."""

from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from capacity import RESOURCES, WARMUPS
from isolated import capacity_assignments, command, measure, profiles
import isolated_adaptive as adaptive


COUNTER = ('curral_gateway_routing_adaptive_total{class="batch",decision="changed",'
           'demand="heavy",pressure="avoided"}')


def pressure(ratio, hot, valid=1):
    return {adaptive.GAUGES["pressure_valid"]: valid,
            adaptive.GAUGES["cpu_ratio"]: ratio,
            adaptive.GAUGES["pressure_hot"]: hot}


class IsolatedAdaptiveTest(unittest.TestCase):
    def test_adaptive_profiles_share_capacity_resources_and_enable_worker_telemetry(self):
        self.assertEqual(profiles("adaptive"), profiles("capacity"))
        self.assertEqual(adaptive.MODES, ("capacity", "adaptive-shadow", "adaptive"))
        for mode in adaptive.MODES:
            for node in (*RESOURCES, "gateway"):
                args = SimpleNamespace(phase="adaptive", routing_mode=mode, threads=1, spill_httpfs=None)
                with self.subTest(mode=mode, node=node):
                    cmd = command(args, node, RESOURCES)
                    original = command(SimpleNamespace(**{**vars(args), "phase": "capacity"}), node, RESOURCES)
                    self.assertEqual(cmd.count("--worker-telemetry"), int(node != "gateway"))
                    self.assertEqual([value for value in cmd if value != "--worker-telemetry"], original)

    def test_metrics_allowlist(self):
        hot = pressure(.95, 1)
        body = "\n".join([
            *(f"{key} {value}" for key, value in hot.items()),
            f"{COUNTER} 3",
            f'{COUNTER.replace("avoided", "unexpected-label")} 5',
            f'{COUNTER.replace("batch", "interactive")} 9',
            'curral_gateway_worker_cpu_ratio{worker="unexpected-worker"} 0.5',
        ])
        self.assertEqual(adaptive.parse_metrics(body, "capacity"), (hot, {}))
        self.assertEqual(adaptive.parse_metrics(body, "adaptive"), (hot, {COUNTER: 3}))
        self.assertEqual(adaptive.parse_metrics(body, "adaptive-shadow"), (hot, {COUNTER: 3}))
        for value in ("NaN", "-1", "1.5"):
            with self.subTest(value=value), self.assertRaises(adaptive.AdaptiveError):
                adaptive.parse_metrics(f"{COUNTER} {value}", "adaptive")

    def test_transition_requires_valid_cpu_ratio_and_hot_flag(self):
        invalid = pressure(.98, 1, valid=0)
        memory_hot = pressure(.30, 1)
        hot = pressure(.90, 1)
        cool = pressure(.20, 0)
        still_cpu_hot = pressure(.90, 0)
        with patch.object(adaptive, "monotonic", return_value=1), patch.object(adaptive, "sleep"):
            scrape = Mock(side_effect=[(invalid, {}), (memory_hot, {}), (hot, {})])
            self.assertEqual(adaptive.wait_pressure(scrape, True, 2, "pressure"), hot)
            scrape = Mock(side_effect=[(still_cpu_hot, {}), (cool, {})])
            self.assertEqual(adaptive.wait_pressure(scrape, False, 2, "recovery"), cool)
        with patch.object(adaptive, "monotonic", side_effect=[0, 1, 2, 2]), patch.object(adaptive, "sleep"):
            with self.assertRaisesRegex(adaptive.AdaptiveError, "hot telemetry for batch-2.*cpu_ratio=missing"):
                adaptive.wait_pressure(Mock(return_value=({}, {})), True, 1, "pressure")

    def test_stages_use_only_two_detached_burners_on_batch_2(self):
        cool = pressure(.05, 0)
        hot = pressure(.96, 1)

        def body(values):
            return "\n".join(f"{key} {value}" for key, value in values.items())

        podman = Mock(side_effect=[body(cool), "", "", body(hot), body(cool)])
        runner = Mock()
        with patch.object(adaptive, "monotonic", return_value=100), patch.object(adaptive, "sleep"):
            adaptive.run_stages(podman, {"gateway": "gateway-container", "batch-2": "batch-container"},
                                "adaptive", runner)
        self.assertEqual([call.args[0] for call in runner.call_args_list], ["baseline", "pressure", "recovery"])
        calls = [call.args for call in podman.call_args_list]
        detached = ("exec", "--detach", "batch-container", "python3", "-c", adaptive.BURN_CPU,
                    str(100 + adaptive.PRESSURE_SECONDS))
        scrape = ("exec", "gateway-container", "python3", "-c", adaptive.SCRAPE)
        self.assertEqual(calls, [scrape, detached, detached, scrape, scrape])

    def test_stage_observes_only_bounded_metrics_and_subtracts_counters(self):
        hot = pressure(.96, 1)
        readings = [(hot, {COUNTER: 4}), (hot, {COUNTER: 5}), (hot, {COUNTER: 7})]
        scrape = Mock(side_effect=readings)
        with patch.object(adaptive, "wait", side_effect=[(set(), set()), ({object()}, set())]):
            response, metrics = adaptive.observe_load(scrape, lambda: "load", "adaptive")
        self.assertEqual(response, "load")
        self.assertEqual(metrics, {"worker_pressure_samples": [hot] * 3, "routing_adaptive_delta": {COUNTER: 3}})
        missing = Mock(side_effect=[(hot, {COUNTER: 7}), (hot, {})])
        with patch.object(adaptive, "wait", return_value=({object()}, set())):
            with self.assertRaisesRegex(adaptive.AdaptiveError, "disappeared or decreased"):
                adaptive.observe_load(missing, lambda: "load", "adaptive")

    def test_pressure_load_checks_start_and_final_scrape(self):
        cold_cpu = Mock(return_value=(pressure(.50, 1), {}))
        load = Mock()
        with patch.object(adaptive, "monotonic", return_value=1):
            with self.assertRaisesRegex(adaptive.AdaptiveError, "hot CPU telemetry"):
                adaptive.observe_load(cold_cpu, load, "capacity", pressure_end=3)
        load.assert_not_called()
        hot_cpu = Mock(return_value=(pressure(.95, 1), {}))
        with (patch.object(adaptive, "monotonic", side_effect=[1, 3]),
              patch.object(adaptive, "wait", return_value=({object()}, set()))):
            with self.assertRaisesRegex(adaptive.AdaptiveError, "ended before the final pressure scrape"):
                adaptive.observe_load(hot_cpu, load, "capacity", pressure_end=3)

    def test_measure_uses_capacity_warmups_and_fixed_batch_rate(self):
        args = SimpleNamespace(phase="adaptive", routing_mode="adaptive", rows=4096, seconds=3,
                               batch_count=2, interactive_rps=1, batch_rps=7)
        calls = []

        def generate(driver, params, mode, rates=None):
            counts = params["workers"] if rates is None else {cls: rate * params["seconds"] for cls, rate in rates.items()}
            calls.append((mode, counts))
            return {"elapsed": 3, "samples": {
                cls: [{"outcome": "valid", "elapsed": .01, "status": 200, "request_id": f"{len(calls)}:{cls}:{index}"}
                      for index in range(count)] for cls, count in counts.items()
            }}

        def run_stages(_podman, _containers, _mode, record):
            for stage in ("baseline", "pressure", "recovery"):
                record(stage, lambda load: (load(), {"worker_pressure_samples": []}))

        with (patch("isolated.generate", side_effect=generate),
              patch("isolated.sample", return_value={"oom": 0, "oom_kill": 0}),
              patch("isolated.delta", return_value={"cpu_usage_usec": 1}),
              patch.object(adaptive, "run_stages", side_effect=run_stages)):
            _, trials, _, warm = measure(args, {"driver": "container"}, {"driver": (1, 384)},
                                         {"interactive": "secret", "batch-a": "secret"})
        self.assertEqual(calls, [("warmup", {"interactive": WARMUPS, "batch": WARMUPS})]
                         + [("adaptive", {"interactive": 3, "batch": 6})] * 3)
        self.assertEqual(len(warm), 2 * WARMUPS)
        self.assertEqual([trial["stage"] for trial in trials], ["baseline", "pressure", "recovery"])
        self.assertTrue(all(trial["resources"] == {"driver": {"cpu_usage_usec": 1}} for trial in trials))

    def test_reconciles_actual_dispatches_and_counter_delta_without_exporting_ids(self):
        warm = [{"request_id": worker, "worker_id": worker, "status": 200} for worker in RESOURCES]
        measured = [{"request_id": "batch-private", "worker_id": "batch-1", "status": 200},
                    {"request_id": "interactive-private", "worker_id": "interactive-1", "status": 200}]
        trial = {"stage": "pressure", "classes": {"batch": {"valid": 1}, "interactive": {"valid": 1}},
                 "batch_ids": ["batch-private"], "interactive_ids": ["interactive-private"],
                 "metrics": {"routing_adaptive_delta": {COUNTER: 1}}}
        capacity_assignments([trial], warm + measured, set(RESOURCES), adaptive=True)
        self.assertEqual(trial["classes"]["batch"]["by_worker"], {"batch-1": 1, "batch-2": 0})
        self.assertEqual(trial["classes"]["interactive"]["by_worker"], {"interactive-1": 1})
        self.assertNotIn("-private", repr(trial))
        adaptive.verify_batch_counter(trial)
        for delta in ({}, {COUNTER: 2}):
            trial["metrics"]["routing_adaptive_delta"] = delta
            with self.assertRaisesRegex(adaptive.AdaptiveError, "pressure.*successful batch dispatches"):
                adaptive.verify_batch_counter(trial)


if __name__ == "__main__":
    unittest.main()
