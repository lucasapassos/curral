#!/usr/bin/env python3
"""Run one dynamic gateway and scale its dedicated Linux worker pools."""

import argparse
from dataclasses import dataclass, replace
import fcntl
from http.client import HTTPException
import json
import math
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
from tempfile import NamedTemporaryFile, mkdtemp
import time

from autoscale_adaptive import AdaptivePolicy
from autoscale_calibration import Calibration
from autoscale_forecast import BurstForecast
from autoscale_policy import MAX_GENERATION, ScalingPolicy, View, read_pools, scrape
from compare_gateway import tls
from run import HOST, check_ports, executable, start
from run_pools import scoped, worker_budget


MIB = 1 << 20


def event(kind, **fields):
    line = json.dumps({"event": kind, "monotonic": time.monotonic(), **fields})
    try:
        print(line, flush=True)
    except OSError:
        # Losing the log consumer must not interrupt a drain or cleanup.
        try:
            print(line, file=sys.stderr, flush=True)
        except OSError:
            pass


class Inventory:
    def __init__(self, path, origins):
        self.path = path
        self.origins = origins
        self.generation = 0
        self.members = set()
        if path.exists():
            existing = json.loads(path.read_text())
            generation = existing["generation"]
            if (type(generation) is not int or not 1 <= generation <= MAX_GENERATION
                    or existing["workers"] != []):
                raise ValueError("restart requires the last clean, empty worker inventory")
            self.generation = generation

    def publish(self, members):
        members = set(members)
        generation = self.generation + 1
        if generation > MAX_GENERATION:
            raise RuntimeError("inventory generation exhausted")
        payload = {"generation": generation, "workers": [self.origins[worker] for worker in sorted(members)]}
        with NamedTemporaryFile(dir=self.path.parent, prefix=".workers-", mode="w", delete=False) as draft:
            temporary = Path(draft.name)
            try:
                json.dump(payload, draft)
                draft.write("\n")
                draft.flush()
                os.fsync(draft.fileno())
                draft.close()
                temporary.replace(self.path)
                self.members, self.generation = members, generation
                directory = os.open(self.path.parent, os.O_DIRECTORY | os.O_RDONLY)
                try:
                    os.fsync(directory)
                finally:
                    os.close(directory)
            finally:
                temporary.unlink(missing_ok=True)
        return generation


@dataclass
class Drain:
    generation: int
    acknowledged: bool = False
    warn_at: float = math.inf

    def confirmed(self, view, worker):
        if view.generation < self.generation:
            return False
        # The collectors can run concurrently. Observe acceptance in an
        # earlier scrape so every subsequent worker measurement is post-fence.
        confirmed = self.acknowledged and view.workers[worker] == (0, False)
        self.acknowledged = True
        return confirmed


@dataclass
class Worker:
    process: subprocess.Popen
    started_at: float
    last_ready: float
    cgroup: Path = None
    ever_published: bool = False
    drain: Drain = None
    stopping_at: float = None
    ready_once: bool = False
    cpu: tuple = None

    def pressure(self, now):
        usage = next(int(line.split()[1]) for line in (self.cgroup / "cpu.stat").read_text().splitlines()
                     if line.startswith("usage_usec "))
        previous, self.cpu = self.cpu, (now, usage)
        cpu = (usage - previous[1]) / ((now - previous[0]) * 1_000_000) if previous else 0
        memory = int((self.cgroup / "memory.current").read_text())
        return cpu >= 0.85 or memory >= 0.85 * 768 * MIB


class Controller:
    def __init__(self, args, pools, root, directory, inventory, ports):
        self.args, self.pools, self.root, self.directory = args, pools, root, directory
        self.inventory, self.ports = inventory, ports
        self.gateway = None
        self.last_generation = 0
        self.last_error = None
        self.workers = {}
        self.retry_at = dict.fromkeys(pools, 0)
        self.failed_at = {}
        self.headroom_blocked = set()
        self.worker_pool = {worker: name for name, pool in pools.items() for worker in pool.workers}
        thresholds = (args.up_samples, args.down_samples, args.cooldown, args.queue_target,
                      args.up_utilization, args.down_utilization)
        self.forecasts = {}
        self.issued = {}
        self.calibration = {}
        if args.scaling_mode == "predictive":
            for name, pool in pools.items():
                if pool.floor == pool.maximum:
                    continue
                lead = args.forecast_lead
                if lead == "auto":
                    self.calibration[name] = Calibration(args.interval, args.forecast_budget)
                    # Observe demand during cold start. Admission is disabled
                    # until we have three successful boots for this pool.
                    lead = args.interval
                self.forecasts[name] = BurstForecast(args.interval, lead)
        if args.scaling_mode != "classic":
            self.policy = {name: AdaptivePolicy(*thresholds, history_samples=args.history_samples,
                                                interval=args.interval) for name in pools}
        else:
            self.policy = {name: ScalingPolicy(*thresholds) for name in pools}
        self.common = ["--catalog", root / "catalog.yaml", "--users", root / "users.yaml",
                       "--policy", root / "policy.rego", "--policy", root / "pools.rego",
                       "--policy-pool-query", "data.curral.pool", "--policy-limits-query", "data.curral.limits",
                       "--max-concurrency-per-user", "1", "--max-concurrency-per-actor", "1",
                       "--query-timeout", "60s", "--audit-log", "audit.jsonl", "--audit-sql", "hash"]
        if args.scaling_mode == "classic":
            self.common.extend(("--threads", "1", "--memory-limit", "128MiB", "--max-temp-size", "1GiB"))
        for name, pool in pools.items():
            for worker in pool.workers:
                self.common.extend(("--pool-worker", f"{name}={worker}"))
                if args.scaling_mode != "classic":
                    # Include inactive IDs in the shared revision so growth
                    # never changes the configured DuckDB budgets.
                    self.common.extend(("--worker-resources", f"{worker}=1:128:1024"))

    def launch_gateway(self):
        self.gateway = start([self.args.curral_bin, "gateway", *self.common, *tls(self.root, "gateway"),
                              "--worker-file", self.inventory.path, "--routing-mode", self.args.routing_mode,
                              "--queue-per-class", "16", "--queue-per-identity", "4", "--queue-timeout", "5s",
                              "--listen", f"{HOST}:{self.args.base_port}",
                              "--metrics-listen", f"{HOST}:{self.args.base_port + 1}"], self.directory / "gateway")

    def launch_worker(self, name, worker, now):
        directory = Path(mkdtemp(dir=self.directory, prefix=f"{worker}-"))
        command = [self.args.curral_bin, "worker", *self.common, *tls(self.root, worker),
                   "--worker-id", worker, "--gateway-name", "gateway.test", "--max-concurrency",
                   str(self.pools[name].slots), "--listen", f"{HOST}:{self.ports[worker]}"]
        if self.args.scaling_mode != "classic":
            command.append("--worker-telemetry")
        if name in self.calibration:
            now = time.monotonic()
        process = start(scoped(command), directory)
        self.workers[worker] = Worker(process, now, now)
        self.policy[name].changed(now)
        event("worker_started", pool=name, worker=worker, pid=process.pid, logs=str(directory))

    def view(self):
        if self.gateway.poll() is not None:
            raise RuntimeError(f"gateway exited ({self.gateway.returncode}); a drain can no longer be confirmed")
        try:
            view = View.from_samples(scrape(self.args.base_port + 1), self.pools)
            if not self.last_generation <= view.generation <= self.inventory.generation:
                raise RuntimeError("gateway inventory generation changed outside the controller")
        except (HTTPException, OSError, ValueError) as error:
            if self.last_error != str(error):
                event("metrics_unavailable", error=str(error))
            self.last_error = str(error)
            return None
        if self.gateway.poll() is not None:
            raise RuntimeError("gateway exited during metrics scrape")
        self.last_error = None
        self.last_generation = view.generation
        return view

    def drain(self, members, reason):
        for worker in members:
            self.workers[worker].drain = Drain(self.inventory.generation + 1,
                                               warn_at=time.monotonic() + self.args.drain_timeout)
        generation = self.inventory.publish(self.inventory.members - members)
        for worker in sorted(members):
            event("worker_draining", worker=worker, generation=generation, reason=reason)

    def stop_worker(self, worker, node, now):
        if node.process.poll() is None:
            node.process.terminate()
        node.stopping_at = now
        event("worker_stopping", worker=worker, pid=node.process.pid)

    def delay_retry(self, worker, now):
        self.failed_at[worker] = now
        name = self.worker_pool[worker]
        self.retry_at[name] = now + max(1, self.args.cooldown)
        if name in self.forecasts:
            self.forecasts[name].reset()

    def reconcile_workers(self, now, view, stopping):
        removals, additions = set(), set()
        for worker, node in list(self.workers.items()):
            code = node.process.poll()
            if node.stopping_at is not None:
                if code is not None:
                    del self.workers[worker]
                    event("worker_stopped", worker=worker, status=code)
                elif now - node.stopping_at >= self.args.drain_timeout:
                    raise RuntimeError(f"worker {worker} did not exit after SIGTERM")
            elif node.drain is not None:
                if view is not None and node.drain.confirmed(view, worker):
                    event("worker_drained", worker=worker, generation=view.generation)
                    self.stop_worker(worker, node, now)
                elif now >= node.drain.warn_at:
                    node.drain.warn_at = math.inf
                    event("drain_pending", worker=worker, generation=node.drain.generation)
            elif node.ever_published:
                if view is not None and view.workers[worker][1] and code is None:
                    node.last_ready = now
                    if not node.ready_once:
                        node.ready_once = True
                        self.failed_at.pop(worker, None)
                        boot = now - node.started_at
                        calibration = self.calibration.get(self.worker_pool[worker])
                        if calibration is not None and not stopping:
                            calibration.ready(boot)
                        event("worker_ready", worker=worker, boot_to_ready_seconds=round(boot, 3),
                              burst_seconds=self.args.burst_seconds, ready_within_burst=boot <= self.args.burst_seconds)
                elif code is not None or (view is not None and now - node.last_ready >= self.args.startup_timeout):
                    removals.add(worker)
                    self.delay_retry(worker, now)
            elif stopping or code is not None or now - node.started_at >= self.args.startup_timeout:
                event("worker_start_abandoned", worker=worker, status=code)
                self.delay_retry(worker, now)
                self.stop_worker(worker, node, now)
            elif view is not None and self.listener_up(worker):
                try:
                    node.cgroup = worker_budget(node.process)
                    if any(other.cgroup == node.cgroup for other in self.workers.values() if other is not node):
                        raise RuntimeError("workers share a resource scope")
                except (OSError, RuntimeError, ValueError) as error:
                    event("worker_budget_failed", worker=worker, error=str(error))
                    self.delay_retry(worker, now)
                    self.stop_worker(worker, node, now)
                    continue
                additions.add(worker)
        if removals:
            self.drain(removals, "unavailable")
        if additions:
            try:
                generation = self.inventory.publish(self.inventory.members | additions)
            finally:
                # Inventory updates membership immediately after rename, even
                # if directory fsync later fails. Only those IDs require a fence.
                for worker in additions & self.inventory.members:
                    self.workers[worker].ever_published = True
            event("workers_published", workers=sorted(additions), generation=generation)

    def listener_up(self, worker):
        try:
            with socket.create_connection((HOST, self.ports[worker]), timeout=0.2):
                return True
        except OSError:
            return False

    def headroom(self, pool):
        pending = sum(node.stopping_at is None and not node.ready_once for node in self.workers.values())
        with Path("/proc/meminfo").open() as stats:
            available = next(int(line.split()[1]) * 1024 for line in stats if line.startswith("MemAvailable:"))
        fits = (available >= (self.args.reserve_memory_mib + (pending + 1) * 768) * MIB
                and shutil.disk_usage(self.directory).free >= (self.args.reserve_disk_mib + (pending + 1) * 1024) * MIB)
        if fits:
            self.headroom_blocked.discard(pool)
        elif pool not in self.headroom_blocked:
            self.headroom_blocked.add(pool)
            event("host_headroom_insufficient", pool=pool)
        return fits

    def admit_forecast(self, name, now, expected, *, hold=False):
        calibration = self.calibration.get(name)
        if calibration is None:
            return True
        confidence = self.forecasts[name].confidence
        if calibration.last_skip == expected:
            return False
        reason = calibration.admit(now, expected, confidence)
        if reason:
            calibration.last_skip = expected
            event("forecast_skipped", pool=name, reason=reason, **calibration.evidence(now, confidence))
            return False
        if hold and self.issued.get(name) != expected:
            self.issued[name] = expected
            event("forecast_retained", pool=name, **calibration.evidence(now, confidence))
        return True

    def reconcile_pool(self, name, pool, now, view):
        policy = self.policy[name]
        if now < self.retry_at[name]:
            policy.reset()
            return
        allocated = [worker for worker in pool.workers if worker in self.workers]
        serving = [worker for worker in allocated if worker in self.inventory.members and view.workers[worker][1]]
        pending = [worker for worker in allocated if self.workers[worker].drain is None
                   and self.workers[worker].stopping_at is None and worker not in serving]
        # Prefer untried bindings, then the least recently failed. A bad
        # certificate on the first ID must not starve the rest of the pool.
        eligible = (w for w in pool.workers if w not in self.workers and view.workers[w] == (0, False))
        candidate = min(eligible, key=lambda w: self.failed_at.get(w, -math.inf), default=None)
        if len(serving) + len(pending) < pool.floor and len(allocated) < pool.maximum and candidate:
            policy.reset()
            if self.headroom(name):
                self.launch_worker(name, candidate, now)
            return
        sample = view.pools[name]
        # Count only eligible reservations. Observe across normal boot and
        # drain transitions, which reset the shorter adaptive streaks.
        sample = replace(sample, active=sum(view.workers[worker][0] for worker in serving))
        expected = None
        forecast = self.forecasts.get(name)
        if forecast is not None:
            baseline = pool.floor * pool.slots
            demand = sample.active + sample.queued
            if not serving:
                forecast.reset()
            else:
                calibration = self.calibration.get(name)
                lead = calibration.window(forecast.pending) if calibration else None
                expected = forecast.observe(now, demand >= baseline, demand > baseline or sample.queued > 0,
                                            lead=lead)
        if (pending or view.generation != self.inventory.generation
                or len(serving) * pool.slots != sample.capacity):
            policy.reset()
            return
        adaptive = isinstance(policy, AdaptivePolicy)
        allow_shrink = len(allocated) == len(serving)
        if adaptive:
            readings = [view.pressure.get(worker) for worker in serving]
            pressure = None if not readings or None in readings else any(readings)
            # Don't add capacity for pressure alone when a whole worker
            # is idle. A hot or unknown worker still blocks scale-in.
            target = next((w for w in reversed(serving) if view.workers[w][0] == 0), None)
            trigger = pressure if target is None else False
            allow_shrink = allow_shrink and pressure is False and target is not None
        else:
            try:
                readings = [self.workers[worker].pressure(now) for worker in serving]
            except (OSError, ValueError, StopIteration):
                policy.reset()
                return
            trigger = any(readings)
            target = serving[-1] if serving else None

        # Reserve at most one extra worker through the prediction window.
        # Admission demand retains priority. Never submit a second launch
        # for a forecast, including when the previous attempt failed.
        reserve = expected is not None and len(serving) <= pool.floor + 1
        if reserve and len(serving) > pool.floor:
            # A pre-existing spare must pass the same budget as a launch.
            current = time.monotonic()
            reserve = (allow_shrink and current < expected
                       and self.admit_forecast(name, current, expected, hold=True))
        action = policy.decide(now, pool, len(serving), sample, trigger,
                               allow_shrink=allow_shrink and not reserve)
        predicted = (adaptive and reserve and expected > now and self.issued.get(name) != expected
                     and len(serving) == len(allocated) == pool.floor and pressure is not None
                     and now - policy.changed_at >= policy.cooldown and action is None)
        if predicted:
            action = "grow"
        if action == "grow":
            if len(allocated) >= pool.maximum or not candidate or not self.headroom(name):
                return
            target = candidate
        elif action != "shrink" or not allow_shrink or not target or len(serving) <= pool.floor:
            return
        if adaptive:
            prediction = {}
            if predicted:
                # Host checks and other pool transitions can block. Never
                # start late based on the clock at the beginning of a tick.
                now = time.monotonic()
                if now >= expected or not self.admit_forecast(name, now, expected):
                    return
                self.issued[name] = expected
                if calibration:
                    prediction.update(calibration.evidence(now, forecast.confidence))
                prediction["forecast_in_seconds"] = round(expected - now, 3)
            event("scale_decision", pool=name, worker=target, action=action,
                  reason="forecast" if predicted else policy.reason, peak=policy.peak,
                  active=sample.active, queued=sample.queued, capacity=sample.capacity,
                  generation=view.generation, pressure="unknown" if pressure is None else "hot" if pressure else "cool",
                  **prediction)
        if action == "grow":
            if predicted:
                # Log output can block. Keep the budget charged, but never
                # start an expired forecast after an interrupted tick.
                now = time.monotonic()
                if now >= expected:
                    event("forecast_expired", pool=name, worker=target)
                    return
            self.launch_worker(name, target, now)
        else:
            self.drain({target}, "quiet")
            policy.changed(now)

    def run(self, stopping):
        self.launch_gateway()
        deadline = time.monotonic() + self.args.startup_timeout
        while not stopping():
            view = self.view()
            now = time.monotonic()
            if view is None:
                for policy in self.policy.values():
                    policy.reset()
                for forecast in self.forecasts.values():
                    forecast.reset()
                if not self.last_generation and now >= deadline:
                    raise RuntimeError("gateway metrics did not become available")
            self.reconcile_workers(now, view, stopping=False)
            if view is not None:
                for name, pool in self.pools.items():
                    self.reconcile_pool(name, pool, now, view)
            wake = time.monotonic() + self.args.interval
            while not stopping() and (remaining := wake - time.monotonic()) > 0:
                time.sleep(min(remaining, .5))

    def shutdown(self):
        if self.gateway is None:
            return
        sync_error = None
        if self.inventory.members:
            try:
                self.drain(self.inventory.members, "shutdown")
            except OSError as error:
                if self.inventory.members:
                    # Publication failed before the fence. Never signal a
                    # published process without the gateway's proof.
                    for worker, node in self.workers.items():
                        if not node.ever_published and node.stopping_at is None:
                            self.stop_worker(worker, node, time.monotonic())
                    raise
                # Rename succeeded. Complete the regular two-scrape drain
                # before reporting uncertain durability to the operator.
                sync_error = error
        deadline = time.monotonic() + self.args.drain_timeout
        while self.workers:
            now = time.monotonic()
            view = self.view() if any(node.drain is not None and node.stopping_at is None
                                      for node in self.workers.values()) else None
            self.reconcile_workers(now, view, stopping=True)
            if self.workers and now >= deadline:
                raise RuntimeError("shutdown drain timed out; preserve the state and inspect the remaining processes")
            if self.workers:
                time.sleep(min(self.args.interval, .5, max(0, deadline - time.monotonic())))
        if self.gateway.poll() is None:
            self.gateway.terminate()
        self.gateway.wait(timeout=self.args.drain_timeout)
        if sync_error is not None:
            raise sync_error


def serve(args, stopping):
    pools = read_pools(json.loads(args.config.read_text()))
    root = args.release.resolve(strict=True)
    workers = [worker for pool in pools.values() for worker in pool.workers]
    if args.base_port + len(workers) + 1 > 65535:
        raise ValueError("gateway, metrics and worker listeners exceed port 65535")
    ports = dict(zip(workers, range(args.base_port + 2, args.base_port + 2 + len(workers))))
    origins = {worker: f"{worker}=https://localhost:{port}" for worker, port in ports.items()}
    for file in ["catalog.yaml", "users.yaml", "policy.rego", "pools.rego", "ca.pem",
                 *(f"{name}.{ext}" for name in ["gateway", *workers] for ext in ("key", "pem"))]:
        if not (root / file).is_file():
            raise ValueError(f"release file missing: {file}")
    state = args.state.resolve()
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    if state.stat().st_uid != os.getuid() or state.stat().st_mode & 0o077 or state.is_relative_to(root):
        raise ValueError("state must be owned by the current user, private (0700), and outside the release")
    with (state / "controller.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        marker = state / "running"
        if marker.exists():
            raise RuntimeError(f"unclean controller state: inspect remaining processes and {marker}")
        check_ports([args.base_port, args.base_port + 1, *ports.values()])
        inventory = Inventory(state / "workers.json", origins)
        inventory.publish([])
        directory = Path(mkdtemp(dir=state, prefix="run-"))
        marker.write_text(f"{directory}\n")
        controller = Controller(args, pools, root, directory, inventory, ports)
        event("controller_started", logs=str(directory), gateway_port=args.base_port, metrics_port=args.base_port + 1)
        try:
            controller.run(stopping)
        finally:
            controller.shutdown()
            marker.unlink()


def forecast_lead(value):
    if value == "auto":
        return value
    return float(value)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--release", type=Path, required=True)
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--base-port", type=int, default=19600)
    parser.add_argument("--scaling-mode", choices=("classic", "adaptive", "predictive"), default="classic")
    parser.add_argument("--forecast-lead", type=forecast_lead, help="seconds (default 4) or auto for learned lead")
    parser.add_argument("--forecast-budget", type=int, help="auto prewarm seconds per pool per rolling minute (0..60)")
    parser.add_argument("--history-samples", type=int, help="adaptive demand window in samples (default 12)")
    parser.add_argument("--routing-mode", choices=("off", "adaptive-shadow", "adaptive"), default="off",
                        help="optional gateway placement within adaptive pools")
    parser.add_argument("--interval", type=float, default=1)
    parser.add_argument("--startup-timeout", type=float, default=120)
    parser.add_argument("--drain-timeout", type=float, default=90)
    parser.add_argument("--up-samples", type=int, default=3)
    parser.add_argument("--down-samples", type=int, default=30)
    parser.add_argument("--cooldown", type=float, default=15)
    parser.add_argument("--queue-target", type=float, default=0.050, help="mean admission wait in seconds")
    parser.add_argument("--up-utilization", type=float, default=0.85)
    parser.add_argument("--down-utilization", type=float, default=0.40)
    parser.add_argument("--burst-seconds", type=float, default=5, help="representative burst duration for boot comparison")
    parser.add_argument("--reserve-memory-mib", type=int, default=256)
    parser.add_argument("--reserve-disk-mib", type=int, default=256)
    args = parser.parse_args()
    if args.scaling_mode == "classic" and (args.history_samples is not None or args.routing_mode != "off"):
        parser.error("--history-samples and adaptive routing require adaptive or predictive scaling")
    if args.forecast_lead is not None and args.scaling_mode != "predictive":
        parser.error("--forecast-lead requires --scaling-mode predictive")
    if args.forecast_lead is None:
        args.forecast_lead = 4.0
    if args.forecast_lead == "auto":
        if args.forecast_budget is None:
            args.forecast_budget = 20
        if not 0 <= args.forecast_budget <= 60:
            parser.error("--forecast-budget must be in 0..60")
    elif args.forecast_budget is not None:
        parser.error("--forecast-budget requires --forecast-lead auto")
    elif args.scaling_mode == "predictive" and not args.interval < args.forecast_lead <= 300:
        parser.error("--forecast-lead must exceed --interval and be at most 300 seconds")
    if args.history_samples is None:
        args.history_samples = 12
    if not 2 <= args.history_samples <= 3600:
        parser.error("--history-samples must be in 2..3600")
    positive = (args.interval, args.startup_timeout, args.drain_timeout, args.up_samples, args.down_samples,
                args.queue_target, args.burst_seconds)
    nonnegative = (args.cooldown, args.reserve_memory_mib, args.reserve_disk_mib)
    if (not all(math.isfinite(n) and n > 0 for n in positive)
            or not all(math.isfinite(n) and n >= 0 for n in nonnegative)
            or not 0 <= args.down_utilization < args.up_utilization <= 1):
        parser.error("invalid timing, thresholds or resource reserves")
    if not 1024 <= args.base_port <= 65533 or not os.environ.get("XDG_RUNTIME_DIR"):
        parser.error("expected a systemd user session and base port in 1024..65533")
    stopping = False

    def request_stop(_signum, _frame):
        nonlocal stopping
        stopping = True

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, request_stop)
    try:
        args.curral_bin = executable(args.curral_bin)
        serve(args, lambda: stopping)
    except (OSError, ValueError, RuntimeError, subprocess.TimeoutExpired) as error:
        event("controller_error", error=str(error))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
