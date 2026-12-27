"""One Kubernetes operator sidecar per gateway, exclusively owning two StatefulSets."""

import argparse
from http.client import HTTPException
import json
import os
import signal
from pathlib import Path
from tempfile import NamedTemporaryFile
import time

from autoscale_policy import MAX_GENERATION, View, read_pools, scrape
from kube_api import KubeAPI, KubeError
from policy import Policy


def log(event, **fields):
    print(json.dumps({"event": event, **fields}), flush=True)


class Inventory:
    """A gateway Pod's atomic inventory doubles as the sidecar's write-ahead intent."""

    def __init__(self, path, pools, namespace, domain):
        self.path, self.pools = path, pools
        self.origins = {
            worker: f"{worker}=https://{worker}.{worker.rsplit('-', 1)[0]}.{namespace}.svc.{domain}:9443"
            for pool in pools.values() for worker in pool.workers
        }

    def entries(self, counts):
        return sorted(self.origins[w] for name, pool in self.pools.items() for w in pool.workers[:counts[name]])

    def load(self):
        data = json.loads(self.path.read_text())
        generation, workers = data["generation"], data["workers"]
        counts = {name: sum(self.origins[w] in workers for w in pool.workers) for name, pool in self.pools.items()}
        if (type(generation) is not int or not 1 <= generation <= MAX_GENERATION
                or any(not pool.floor <= counts[name] <= pool.maximum for name, pool in self.pools.items())
                or workers != self.entries(counts)):
            raise ValueError("invalid inventory or ordinal gap")
        return generation, counts

    def publish(self, generation, counts):
        if not 1 <= generation <= MAX_GENERATION:
            raise ValueError("inventory generation exhausted")
        with NamedTemporaryFile(dir=self.path.parent, mode="w", delete=False) as draft:
            temp = Path(draft.name)
            try:
                json.dump({"generation": generation, "workers": self.entries(counts)}, draft)
                draft.flush()
                os.fsync(draft.fileno())
                draft.close()
                temp.replace(self.path)
            finally:
                temp.unlink(missing_ok=True)
        log("inventory", generation=generation, counts=counts)


class Operator:
    def __init__(self, api, inventory, budget, predictive, hold=False):
        self.hold = hold
        self.api, self.inventory = api, inventory
        self.pools = inventory.pools
        self.sets = {name: p.workers[0].rsplit("-", 1)[0] for name, p in self.pools.items()}
        self.policies = {name: Policy(pool, budget=budget, predictive=predictive)
                         for name, pool in self.pools.items()}
        self.ack = None
        self.boots = {}
        self.pending = {}

    def scales(self):
        scales = {name: self.api.get_scale(sts) for name, sts in self.sets.items()}
        if any(size > self.pools[name].maximum for name, (size, _) in scales.items()):
            raise ValueError("unexpected replicas above configured max")
        return scales

    def initialize(self):
        # A new Pod has a new gateway and no outstanding reservations.
        # A sidecar restart instead recovers the existing file and drain.
        if self.inventory.path.exists():
            self.inventory.load()
            return
        sizes = {name: max(self.pools[name].floor, scale[0]) for name, scale in self.scales().items()}
        self.inventory.publish(1, sizes)

    def reset(self):
        self.ack = None
        for policy in self.policies.values():
            policy.reset()

    def waiting(self, key, now):
        if now - self.pending.setdefault(key, now) >= 120:
            log("reconciliation_pending", stage=key)
            self.pending[key] = now

    def tick(self):
        generation, counts = self.inventory.load()
        scales = self.scales()
        samples = scrape(9090)
        boot = samples.get("process_start_time_seconds", 0)
        if not boot > 0:
            raise ValueError("missing gateway process identity")
        view = View.from_samples(samples, self.pools)
        now = time.monotonic()
        if view.generation != generation:
            self.waiting("generation", now)
            self.reset()
            return
        self.pending.pop("generation", None)
        confirmed = self.ack == (generation, boot)
        self.ack = generation, boot
        for name, policy in self.policies.items():
            policy.observe(now, view, name)
        for name, pool in self.pools.items():
            policy = self.policies[name]
            target, (size, version) = counts[name], scales[name]
            fence = self.inventory.path.with_name(name + ".drain")
            if size != target:
                if size > target:
                    # Wait for a *later* scrape after acceptance. Never stop
                    # an ordinal with an active or uncertain reservation.
                    if size != target + 1:
                        raise ValueError("unexpected replica drift")
                    if not fence.exists() or fence.read_text() != f"{boot}:{target}":
                        self.waiting(name + "_lost_drain_history", now)
                        continue
                    if not confirmed or view.workers[pool.workers[target]] != (0, False):
                        self.waiting(name + "_drain", now)
                        continue
                else:
                    self.boots.setdefault(name, now)
                self.api.set_scale(self.sets[name], target, version)
                policy.changed(now)
                log("scale", pool=name, replicas=target, generation=generation)
                return

            fence.unlink(missing_ok=True)
            self.pending.pop(name + "_drain", None)
            self.pending.pop(name + "_lost_drain_history", None)
            ready = all(view.workers[w][1] for w in pool.workers[:size])
            if not ready or view.pools[name].capacity != size * pool.slots:
                self.waiting(name, now)
                continue
            self.pending.pop(name, None)
            if name in self.boots:
                seconds = now - self.boots.pop(name)
                policy.boot(seconds)
                log("ready", pool=name, seconds=round(seconds, 3))
            if self.hold:
                continue
            action, reason = policy.decide(now, view, name, size)
            if action is None:
                continue
            desired = size + (1 if action == "grow" else -1)
            if not pool.floor <= desired <= pool.maximum:
                raise ValueError("decision outside pool bounds")
            counts[name] = desired
            if action == "grow":
                self.boots[name] = now
            else:
                # A stale or partial marker can never authorize deletion.
                # The file survives a sidecar restart in this gateway Pod.
                fence.write_text(f"{boot}:{desired}")
            self.inventory.publish(generation + 1, counts)
            policy.changed(now)
            self.ack = None
            log("decision", action=action, pool=name, reason=reason, replicas=desired)
            # Start provisioning immediately. After an ambiguous reply the
            # next tick reads /scale instead of repeating a relative change.
            if action == "grow":
                self.api.set_scale(self.sets[name], desired, version)
            return


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--init", action="store_true")
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    if args.check:
        samples = scrape(9090)
        if samples.get("degraded") != 0 or any(
                samples.get(f'pool_capacity{{class="{name}"}}', 0) < 1 for name in ("interactive", "batch")):
            raise SystemExit(1)
        return
    config = json.loads(os.environ["POOLS"])
    pools = read_pools(config)
    namespace = os.environ["NAMESPACE"]
    inventory = Inventory(Path("/inventory/workers.json"), pools, namespace, os.environ["CLUSTER_DOMAIN"])
    operator = Operator(KubeAPI(namespace), inventory, int(os.environ["FORECAST_BUDGET"]),
                        os.environ["PREDICTIVE"] == "true", os.environ.get("HOLD") == "true")
    if args.init:
        operator.initialize()
        return
    # The sidecar is PID 1. Finish any in-flight conditional write and
    # stop the loop on TERM, leaving the intent for reconciliation.
    stopping = False

    def stop(_number, _frame):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGTERM, stop)
    while not stopping:
        try:
            operator.tick()
        except (KubeError, OSError, HTTPException, ValueError, KeyError, TypeError) as error:
            operator.reset()
            log("reconcile_failed", error=str(error) if isinstance(error, KubeError) else type(error).__name__)
        time.sleep(1)


if __name__ == "__main__":
    main()
