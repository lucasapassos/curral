#!/usr/bin/env python3
"""Valida o JSONL de uma execução integrada de capacity.py, lido de stdin."""

import json
import re
import sys
import unittest


WORKERS = {
    "interactive-1": dict(pool="interactive", slots=1, threads=1, memory_mib=128, temp_mib=64),
    "batch-1": dict(pool="batch", slots=1, threads=1, memory_mib=256, temp_mib=128),
    "batch-2": dict(pool="batch", slots=1, threads=2, memory_mib=512, temp_mib=256),
}
WORKLOADS = {
    "window": ("batch-a", "batch", {"batch-1", "batch-2"}),
    "batch_short": ("batch-a", "batch", {"batch-1", "batch-2"}),
    "interactive_short": ("interactive", "interactive", {"interactive-1"}),
}
CLASSES = ("batch", "interactive")
ROUTING_PREFIX = "curral_gateway_routing"
REQUEST = re.compile(r'curral_gateway_requests_total\{class="(batch|interactive)",status="([0-9]{3})"\}')
OBSERVATION = re.compile(r'curral_gateway_routing_observations_total\{class="(batch|interactive)"\}')
DECISION = re.compile(
    r'curral_gateway_routing_capacity_total\{class="(batch|interactive)",'
    r'decision="(cold|blocked|unstable|same|changed|would_change)",demand="(unknown|light|medium|heavy)"\}'
)


def check_groups(groups, expected_counts):
    if groups.keys() != WORKLOADS.keys():
        raise ValueError("conjunto de cargas inesperado")
    for name, (user, pool, workers) in WORKLOADS.items():
        group = groups[name]
        counts = group["by_worker"]
        if (group["user"] != user or group["pool"] != pool or counts.keys() != workers
                or type(group["valid"]) is not int or group["valid"] != expected_counts[name]
                or any(type(count) is not int or count < 0 for count in counts.values())
                or sum(counts.values()) != group["valid"]):
            raise ValueError(f"contagem ou atribuição inválida para {name}")


def check_metrics(mode, phase, data, expected_counts):
    counts = data.get("metrics_delta")
    if not isinstance(counts, dict):
        raise ValueError(f"{mode}/{phase}: metrics_delta ausente ou inválido")
    expected = dict.fromkeys(CLASSES, 0)
    for name, count in expected_counts.items():
        expected[WORKLOADS[name][1]] += count
    successes, observations = {}, {}
    totals = dict.fromkeys(CLASSES, 0)
    overrides = 0
    for key, value in counts.items():
        if type(value) not in (int, float) or not (0 <= value < 2**53 and value == int(value)):
            raise ValueError(f"{mode}/{phase}: contador inválido para {key}")
        if request := REQUEST.fullmatch(key):
            cls, status = request.groups()
            if status == "200":
                successes[cls] = value
            elif value:
                raise ValueError(f"{mode}/{phase}/{cls}: requisições com HTTP {status}")
        elif key.startswith(ROUTING_PREFIX):
            if mode == "off":
                raise ValueError(f"{mode}/{phase}: métrica de roteamento inesperada {key}")
            if observation := OBSERVATION.fullmatch(key):
                observations[observation[1]] = value
            elif decision := DECISION.fullmatch(key):
                cls, kind, _ = decision.groups()
                if (mode, kind) in {("capacity-shadow", "changed"), ("capacity", "would_change")}:
                    raise ValueError(f"{mode}/{phase}/{cls}: decisão inesperada {kind}")
                totals[cls] += value
                if cls == "batch" and kind in {"changed", "would_change"}:
                    overrides += int(value)
            else:
                raise ValueError(f"{mode}/{phase}: métrica de roteamento inesperada {key}")
        elif key.startswith("curral_gateway_requests_total"):
            raise ValueError(f"{mode}/{phase}: métrica de requisições inesperada {key}")

    for cls, count in expected.items():
        metrics = {"HTTP 200": successes.get(cls)}
        if mode != "off":
            metrics.update(observações=observations.get(cls), decisões=totals[cls])
        for label, actual in metrics.items():
            if actual != count:
                raise ValueError(f"{mode}/{phase}/{cls}: {label}, esperado {count}, encontrado {actual}")
    return overrides


def verify_report(records):
    fixture, *trials = records
    if (fixture["event"] != "fixture" or fixture["workers"] != WORKERS
            or not re.fullmatch(r"[a-f0-9]{64}", fixture["snapshot_sha256"])
            or [trial["mode"] for trial in trials] != ["off", "capacity-shadow", "capacity"]):
        raise ValueError("fixture ou modos inesperados")
    warmups, repetitions = fixture["warmups_per_workload"], fixture["repetitions"]
    if warmups < 3 or repetitions < 3:
        raise ValueError("amostras de aquecimento ou repetições insuficientes")
    arrivals = fixture["interactive_requests_per_second"] * fixture["interactive_seconds_per_repetition"]
    if arrivals <= 0:
        raise ValueError("carga interativa ausente")
    revision = trials[0]["cluster_revision"]
    if not isinstance(revision, str) or not revision.strip():
        raise ValueError("revisão do cluster ausente ou inválida")
    warmup_counts = dict.fromkeys(WORKLOADS, warmups)
    measured_counts = {
        "window": repetitions, "batch_short": repetitions, "interactive_short": repetitions * arrivals,
    }
    overrides = {}
    for trial in trials:
        mode = trial["mode"]
        if trial["event"] != "trial" or trial["correct"] is not True:
            raise ValueError(f"execução sem auditoria válida em {mode}")
        if trial["cluster_revision"] != revision:
            raise ValueError(f"{mode}: revisão do cluster diverge de off")
        warmup = trial["warmup"]
        measured = trial["measured"]
        check_groups(warmup["workloads"], warmup_counts)
        check_groups(measured["workloads"], measured_counts)
        overrides[mode] = {
            "warmup": check_metrics(mode, "warmup", warmup, warmup_counts),
            "measured": check_metrics(mode, "measured", measured, measured_counts),
        }
        reps = measured["repetitions"]
        if [rep["rep"] for rep in reps] != list(range(1, repetitions + 1)):
            raise ValueError(f"repetições inválidas em {trial['mode']}")
        for rep in reps:
            check_groups(rep["workloads"], {"window": 1, "batch_short": 1, "interactive_short": arrivals})
        for name, group in measured["workloads"].items():
            for worker, count in group["by_worker"].items():
                if count != sum(rep["workloads"][name]["by_worker"][worker] for rep in reps):
                    raise ValueError(f"atribuições agregadas divergentes em {trial['mode']} e {name}")

    applied = overrides["capacity"]["measured"]
    return {
        "event": "verification",
        "cluster_revision": revision,
        "placement": "demonstrated_override" if applied else "inconclusive_placement",
        "summary": (
            f"Roteamento por capacidade alterou {applied} atribuições batch na medição."
            if applied else "Nenhuma alteração de atribuição batch na medição. Evidência de posicionamento inconclusiva."
        ),
        "batch_changed": overrides["capacity"],
        "batch_would_change": overrides["capacity-shadow"],
    }


class CapacityReportTest(unittest.TestCase):
    batch_ok = 'curral_gateway_requests_total{class="batch",status="200"}'
    interactive_ok = 'curral_gateway_requests_total{class="interactive",status="200"}'
    batch_obs = 'curral_gateway_routing_observations_total{class="batch"}'
    interactive_obs = 'curral_gateway_routing_observations_total{class="interactive"}'
    batch_same = 'curral_gateway_routing_capacity_total{class="batch",decision="same",demand="light"}'
    interactive_same = 'curral_gateway_routing_capacity_total{class="interactive",decision="same",demand="light"}'
    changed = 'curral_gateway_routing_capacity_total{class="batch",decision="changed",demand="light"}'
    would_change = 'curral_gateway_routing_capacity_total{class="batch",decision="would_change",demand="light"}'

    def records(self):
        def groups(batch, interactive):
            return {
                "window": dict(user="batch-a", pool="batch", valid=batch,
                               by_worker={"batch-1": batch, "batch-2": 0}),
                "batch_short": dict(user="batch-a", pool="batch", valid=batch,
                                    by_worker={"batch-1": batch, "batch-2": 0}),
                "interactive_short": dict(user="interactive", pool="interactive", valid=interactive,
                                          by_worker={"interactive-1": interactive}),
            }

        def phase(mode, batch, interactive):
            metrics = {self.batch_ok: 2 * batch, self.interactive_ok: interactive}
            if mode != "off":
                metrics.update({
                    self.batch_obs: 2 * batch,
                    self.interactive_obs: interactive,
                    self.batch_same: 2 * batch,
                    self.interactive_same: interactive,
                })
            return {"workloads": groups(batch, interactive), "metrics_delta": metrics}

        fixture = dict(
            event="fixture", workers=WORKERS, snapshot_sha256="a" * 64,
            warmups_per_workload=4, repetitions=3, interactive_requests_per_second=3,
            interactive_seconds_per_repetition=1,
        )
        trials = []
        for mode in ("off", "capacity-shadow", "capacity"):
            measured = phase(mode, 3, 9)
            measured["repetitions"] = [{"rep": rep, "workloads": groups(1, 3)} for rep in (1, 2, 3)]
            trials.append(dict(event="trial", mode=mode, cluster_revision="rev", correct=True,
                               warmup=phase(mode, 4, 4), measured=measured))
        return [fixture, *trials]

    def test_placement_summary_uses_measured_batch_overrides(self):
        records = self.records()
        shadow = records[2]["measured"]["metrics_delta"]
        shadow[self.batch_same] -= 1
        shadow[self.would_change] = 1
        warmup = records[3]["warmup"]["metrics_delta"]
        warmup[self.batch_same] -= 1
        warmup[self.changed] = 1
        result = verify_report(records)
        self.assertEqual(result["placement"], "inconclusive_placement")
        self.assertEqual(result["batch_changed"], {"warmup": 1, "measured": 0})
        self.assertEqual(result["batch_would_change"], {"warmup": 0, "measured": 1})

        measured = records[3]["measured"]["metrics_delta"]
        measured[self.batch_same] -= 2
        measured[self.changed] = 2
        result = verify_report(records)
        self.assertEqual(result["placement"], "demonstrated_override")
        self.assertEqual(result["batch_changed"], {"warmup": 1, "measured": 2})

    def test_rejects_revised_cluster(self):
        records = self.records()
        records[2]["cluster_revision"] = "different"
        with self.assertRaisesRegex(ValueError, "capacity-shadow: revisão"):
            verify_report(records)

    def test_rejects_missing_phase_metrics(self):
        records = self.records()
        del records[1]["measured"]["metrics_delta"]
        with self.assertRaisesRegex(ValueError, "off/measured: metrics_delta"):
            verify_report(records)

    def test_requires_each_class_counter_in_both_phases(self):
        counters = {
            self.batch_ok: "batch: HTTP 200", self.interactive_ok: "interactive: HTTP 200",
            self.batch_obs: "batch: observações", self.interactive_obs: "interactive: observações",
            self.batch_same: "batch: decisões", self.interactive_same: "interactive: decisões",
        }
        for phase in ("warmup", "measured"):
            for key, message in counters.items():
                with self.subTest(phase=phase, key=key):
                    records = self.records()
                    del records[3][phase]["metrics_delta"][key]
                    with self.assertRaisesRegex(ValueError, message):
                        verify_report(records)

    def test_rejects_failed_requests_and_invalid_counter_values(self):
        failures = 'curral_gateway_requests_total{class="interactive",status="503"}'
        records = self.records()
        records[1]["warmup"]["metrics_delta"][failures] = 1
        with self.assertRaisesRegex(ValueError, "HTTP 503"):
            verify_report(records)
        for value in (-1, 0.5, True, float("nan"), float("inf")):
            with self.subTest(value=value):
                records = self.records()
                records[3]["measured"]["metrics_delta"][self.batch_obs] = value
                with self.assertRaisesRegex(ValueError, "contador inválido"):
                    verify_report(records)

    def test_rejects_wrong_success_observation_and_decision_totals(self):
        for key in (self.batch_ok, self.batch_obs, self.batch_same):
            with self.subTest(key=key):
                records = self.records()
                metrics = records[2]["measured"]["metrics_delta"]
                metrics[key] += 1
                with self.assertRaisesRegex(ValueError, "esperado 6, encontrado 7"):
                    verify_report(records)

    def test_rejects_routing_metrics_in_off_and_forbidden_decisions(self):
        cases = (
            (1, self.batch_obs, "métrica de roteamento inesperada"),
            (2, self.changed, "decisão inesperada changed"),
            (3, self.would_change, "decisão inesperada would_change"),
        )
        for phase in ("warmup", "measured"):
            for index, key, message in cases:
                with self.subTest(phase=phase, index=index, key=key):
                    records = self.records()
                    metrics = records[index][phase]["metrics_delta"]
                    if index != 1:
                        metrics[self.batch_same] -= 1
                    metrics[key] = 1
                    with self.assertRaisesRegex(ValueError, message):
                        verify_report(records)


if __name__ == "__main__":
    try:
        print(json.dumps(verify_report([json.loads(line) for line in sys.stdin]), ensure_ascii=False))
    except (KeyError, TypeError, ValueError) as exc:
        raise SystemExit(f"JSONL inválido: {exc}") from exc
