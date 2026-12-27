"""Disposable local cluster, dynamic inventory, and live fault scenarios."""

from contextlib import ExitStack
from dataclasses import dataclass
from http.client import IncompleteRead
import json
import os
from pathlib import Path
import signal
import socket
from tempfile import NamedTemporaryFile
from time import monotonic, sleep

from compare_gateway import snapshot, tls
from horizontal_load import Target, emit, scalar
from mixed_gateway import SHORT_SQL, digest, fixture_users, metrics, read_audit
from run import HOST, show_log, start, stop, wait_ready
from run_pools import scoped, worker_budget


ROUTING_POLICY = """package fixture
import rego.v1
pool := "interactive" if input.user == "interactive"
pool := "batch" if input.user in {"batch-a", "batch-b"}
"""
STREAM_ROWS = 100_000


def fixture(args, root):
    common = snapshot(args, root)
    users, keys = fixture_users(root)
    common[common.index("--users") + 1] = users
    pools = root / "pools.rego"
    pools.write_text(ROUTING_POLICY, encoding="utf-8")
    common.extend(("--policy", pools, "--policy-pool-query", "data.fixture.pool",
                   "--memory-limit", "128MiB", "--max-temp-size", "1GiB",
                   "--audit-log", "audit.jsonl", "--query-timeout", "30s"))
    return common, {"interactive": keys["interactive"], "batch": keys["batch-a"]}


def publish(path, generation, origins):
    with NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as pending:
        temporary = Path(pending.name)
        try:
            json.dump({"generation": generation, "workers": [
                f"{name}={origin}" for name, origin in sorted(origins.items())
            ]}, pending)
            pending.flush()
            os.replace(temporary, path)
        finally:
            temporary.unlink(missing_ok=True)


def worker_metric(values, kind, name):
    return values.get(f'curral_gateway_worker_{kind}{{worker="{name}"}}')


@dataclass
class Worker:
    node: Path
    child: object
    origin: str
    started: float
    scope: Path | None = None


class Cluster:
    def __init__(self, args, assets, directory, common, classes):
        self.args = args
        self.assets = assets
        self.directory = directory
        self.common = [*common]
        self.ports = {}
        for index, (name, cls) in enumerate(classes.items(), 2):
            self.common.extend(("--pool-worker", f"{cls}={name}"))
            self.ports[name] = args.base_port + index
        self.workers = {}
        self.generation = 0
        self.inventory = directory / "inventory.json"
        self.gateway = directory / "gateway"
        self.metrics_port = args.base_port + 1
        self.target = Target(f"http://{HOST}:{args.base_port}", local=True)

    def open(self, cleanup: ExitStack):
        self.directory.mkdir(mode=0o700)
        self.set_inventory([])
        cleanup.callback(self.stop_workers)
        routing = [] if self.args.routing_mode == "off" else ["--routing-mode", self.args.routing_mode]
        started = monotonic()
        self.proxy = start([self.args.curral_bin, "gateway", *self.common, *tls(self.assets, "gateway"), *routing,
                            "--worker-file", self.inventory, "--listen", f"{HOST}:{self.args.base_port}",
                            "--metrics-listen", f"{HOST}:{self.metrics_port}"], self.gateway)
        cleanup.callback(stop, [self.proxy], 10)
        wait_ready([(self.args.base_port, "/healthz"), (self.metrics_port, "/metrics")],
                   {self.gateway: self.proxy}, lambda: False, timeout=self.args.startup_timeout)
        return (monotonic() - started) * 1000

    def stop_workers(self):
        stop([worker.child for worker in self.workers.values() if worker.child.poll() is None], 10)

    def launch(self, name):
        node = self.directory / name
        port = self.ports[name]
        command = [self.args.curral_bin, "worker", *self.common, *tls(self.assets, "worker"),
                   "--worker-id", name, "--gateway-name", "gateway.test",
                   "--max-concurrency", "1", "--listen", f"{HOST}:{port}"]
        started = monotonic()
        child = start(command if self.args.unscoped else scoped(command), node)
        self.workers[name] = Worker(node, child, f"https://localhost:{port}", started)

    def set_inventory(self, names):
        self.generation += 1
        publish(self.inventory, self.generation, {name: self.workers[name].origin for name in names})

    def wait(self, condition, description, *, deadline=None):
        deadline = monotonic() + self.args.startup_timeout if deadline is None else deadline
        while monotonic() < deadline:
            if self.proxy.poll() is not None:
                raise RuntimeError("gateway exited while observing inventory")
            values = metrics(self.metrics_port)
            if condition(values):
                return values
            sleep(0.05)
        raise RuntimeError(f"timed out observing {description} on the gateway metrics listener")

    def accepted(self, values):
        return values.get("curral_gateway_inventory_generation") == self.generation

    def registered(self, names):
        pending = set(names)
        startup = {}

        def record(values):
            if self.accepted(values):
                for name in sorted(pending.copy()):
                    worker = self.workers[name]
                    if worker.child.poll() is not None:
                        show_log(worker.node)
                        raise RuntimeError(f"worker {name} exited during registration")
                    if worker_metric(values, "ready", name) == 1:
                        startup[name] = (monotonic() - worker.started) * 1000
                        pending.remove(name)
            return not pending

        self.wait(record, f"generation {self.generation} and readiness for {', '.join(names)}")
        if not self.args.unscoped:
            for name in names:
                worker = self.workers[name]
                worker.scope = worker_budget(worker.child)
            scopes = [worker.scope for worker in self.workers.values() if worker.child.poll() is None]
            if None in scopes or len(scopes) != len(set(scopes)):
                raise RuntimeError("workers must have distinct verified CPU and memory scopes")
        return startup

    def idle(self):
        self.wait(lambda m: all(m.get(f'curral_gateway_active{{class="{cls}"}}') == 0
                                for cls in ("interactive", "batch")), "idle pools")

    def load_ready(self):
        self.wait(lambda m: self.accepted(m) and all(worker_metric(m, "ready", name) == 1
                                                    for name in self.workers), "all load workers ready")

    def kill_worker(self, name):
        child = self.workers[name].child
        # Use a Linux pidfd so only this fixture process can receive SIGKILL.
        handle = os.pidfd_open(child.pid)
        try:
            if not os.path.samefile(f"/proc/{child.pid}/exe", self.args.curral_bin):
                raise RuntimeError("scope PID does not own the Curral worker")
            killed = monotonic()
            signal.pidfd_send_signal(handle, signal.SIGKILL)
            if child.wait(timeout=5) != -signal.SIGKILL:
                raise RuntimeError("worker did not exit from SIGKILL")
            return killed
        finally:
            os.close(handle)


def good_probe(target, token, workload):
    result = scalar(target, token, workload, monotonic(), 10)
    if result.outcome != "valid":
        raise RuntimeError(f"probe failed with {result.outcome}, HTTP {result.status}")
    return result


def stream_payload(pad):
    value = pad * 512
    sql = f"SELECT '{value}' AS payload FROM scale.main.samples"
    line = json.dumps({"payload": value}, separators=(",", ":")).encode("ascii") + b"\n"
    return sql, line


def first_row(response, line):
    request_id = response.getheader("X-Request-Id")
    if response.status != 200 or not request_id or not response.chunked or response.read(len(line)) != line:
        raise RuntimeError("could not establish an intact, chunked query stream")
    return request_id


def finish_stream(response, line, rows):
    for offset in range(0, rows, 128):
        expected = line * min(128, rows - offset)
        if response.read(len(expected)) != expected:
            raise RuntimeError("drained query returned a corrupt or partial result")
    if response.read(1):
        raise RuntimeError("drained query returned extra rows")


def interrupted_stream(response, byte_limit):
    received = 0
    try:
        while received <= byte_limit:
            data = response.read(65536)
            if not data:
                break
            received += len(data)
    except (IncompleteRead, ConnectionResetError) as error:
        if isinstance(error, IncompleteRead):
            received += len(error.partial)
        if received < byte_limit:
            return received
    raise RuntimeError("worker loss did not abort the incomplete public response")


def verify_fault_audit(dispatches, executions, failed, failed_id, drained, drained_id, survivor_ids, new_id):
    def unique(events, sql, request_id):
        matching = [event for event in events
                    if event["request_id"] == request_id or event.get("sql_sha256") == digest(sql)]
        if (len(matching) != 1 or matching[0]["request_id"] != request_id
                or matching[0].get("sql_sha256") != digest(sql) or not matching[0].get("worker_instance")
                or not matching[0].get("cluster_revision")):
            raise RuntimeError("missing, repeated or inconsistent stream dispatch")
        return matching[0]

    loss = unique(dispatches, failed, failed_id)
    drain = unique(dispatches, drained, drained_id)
    survivors = [event for event in dispatches if event["request_id"] in survivor_ids]
    if (loss.get("worker_id") != "batch-1" or loss["status"] != 503
            or drain.get("worker_id") != "batch-new" or drain["status"] != 200
            or drain["rows"] != STREAM_ROWS
            or len(survivors) != len(survivor_ids)
            or {event["request_id"] for event in survivors} != set(survivor_ids)
            or any(event.get("worker_id") != "batch-keep" or event["status"] != 200 for event in survivors)):
        raise RuntimeError("unexpected worker or outcome in fault dispatch audit")
    replacement = [event for event in dispatches if event["request_id"] == new_id]
    if (len(replacement) != 1 or replacement[0].get("worker_id") != "batch-new"
            or replacement[0].get("worker_instance") != drain["worker_instance"]
            or drain["worker_instance"] == loss["worker_instance"] or replacement[0]["status"] != 200):
        raise RuntimeError("replacement probe did not reach the new instance")
    for expected, sql, count in ((loss, failed, None), (drain, drained, 1)):
        records = [ev for ev in executions if ev["request_id"] == expected["request_id"]
                   or ev.get("sql_sha256") == digest(sql)]
        if len(records) > 1 or (count is not None and len(records) != count):
            raise RuntimeError("unexpected worker execution count for stream")
        for record in records:
            if any(record.get(field) != expected.get(field) for field in
                   ("worker_id", "worker_instance", "cluster_revision", "sql_sha256", "request_id")):
                raise RuntimeError("stream was executed by a different worker or under a different identity")
            if count is not None and (record["status"] != 200 or record["rows"] != expected["rows"]):
                raise RuntimeError("worker and gateway disagree on drained stream completion")
    return loss["cluster_revision"]


def faults(args, root, common, keys):
    classes = {"interactive-1": "interactive", "batch-1": "batch",
               "batch-new": "batch", "batch-keep": "batch"}
    cluster = Cluster(args, root, root / "faults", common, classes)
    failed_sql, failed_line = stream_payload("f")
    drain_sql, drain_line = stream_payload("d")
    batch = keys["batch"]
    short = (SHORT_SQL, 7)
    rows = STREAM_ROWS
    with ExitStack() as cleanup:
        cluster.open(cleanup)
        for name in ("interactive-1", "batch-1"):
            cluster.launch(name)
        cluster.set_inventory(["interactive-1", "batch-1"])
        cluster.registered(["interactive-1", "batch-1"])

        cluster.launch("batch-keep")
        stream_deadline = monotonic() + 25
        with cluster.target.query(batch, failed_sql, stream_deadline, output="ndjson",
                                  receive_buffer=16384) as (response, sock):
            failed_id = first_row(response, failed_line)
            cluster.set_inventory(["interactive-1", "batch-1", "batch-keep"])
            cluster.registered(["batch-keep"])
            cluster.wait(lambda m: worker_metric(m, "active", "batch-1") == 1
                         and worker_metric(m, "ready", "batch-keep") == 1
                         and worker_metric(m, "active", "batch-keep") == 0,
                         "active stream and eligible alternate before SIGKILL", deadline=stream_deadline)
            killed = cluster.kill_worker("batch-1")
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 1 << 20)
            failed_bytes = len(failed_line) + interrupted_stream(response, len(failed_line) * (rows - 1))
            if monotonic() >= stream_deadline:
                raise RuntimeError("stream failure reached the client deadline")
        failure_ms = (monotonic() - killed) * 1000
        cluster.wait(lambda m: worker_metric(m, "ready", "batch-1") == 0
                     and worker_metric(m, "active", "batch-1") == 1, "unconfirmed failed reservation")
        survivor = good_probe(cluster.target, batch, short)
        survivor_ms = (monotonic() - killed) * 1000
        good_probe(cluster.target, keys["interactive"], short)

        cluster.launch("batch-new")
        cluster.set_inventory(["interactive-1", "batch-new"])
        startup = cluster.registered(["batch-new"])
        replacement = good_probe(cluster.target, batch, short)
        recovered_ms = (monotonic() - killed) * 1000
        cluster.wait(lambda m: worker_metric(m, "active", "batch-1") == 1
                     and worker_metric(m, "active", "batch-new") == 0, "old reservation and idle replacement")

        stream_deadline = monotonic() + 25
        with cluster.target.query(batch, drain_sql, stream_deadline, output="ndjson",
                                  receive_buffer=65536) as (response, sock):
            drained_id = first_row(response, drain_line)
            cluster.wait(lambda m: worker_metric(m, "active", "batch-new") == 1,
                         "drain target active before scaling up", deadline=stream_deadline)
            cluster.set_inventory(["interactive-1", "batch-new", "batch-keep"])
            cluster.registered(["batch-keep"])
            remove_at = monotonic()
            cluster.set_inventory(["interactive-1", "batch-keep"])
            cluster.wait(lambda m: cluster.accepted(m)
                         and worker_metric(m, "ready", "batch-new") == 0
                         and worker_metric(m, "active", "batch-new") == 1
                         and worker_metric(m, "ready", "batch-keep") == 1,
                         "removed worker ineligible with active transfer", deadline=stream_deadline)
            fenced_ms = (monotonic() - remove_at) * 1000
            recovery = good_probe(cluster.target, batch, short)
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 1 << 20)
            finish_stream(response, drain_line, rows - 1)
        cluster.wait(lambda m: worker_metric(m, "active", "batch-new") == 0
                     and worker_metric(m, "active", "batch-1") == 1, "drained worker at zero active")
        drained_ms = (monotonic() - remove_at) * 1000
        child = cluster.workers["batch-new"].child
        stop([child], 10)
        if child.returncode != 0:
            raise RuntimeError("drained worker did not shut down cleanly")

    revision = verify_fault_audit(list(read_audit(cluster.gateway, "dispatch")), [
        event for worker in cluster.workers.values()
        for event in read_audit(worker.node, "query")
    ], failed_sql, failed_id, drain_sql, drained_id,
       (survivor.request_id, recovery.request_id), replacement.request_id)
    emit({
        "event": "faults", "cluster_revision": revision, "interrupted_bytes": failed_bytes,
        "sigkill_to_stream_failure_ms": failure_ms, "sigkill_to_valid_replacement_query_ms": recovered_ms,
        "sigkill_to_valid_survivor_query_ms": survivor_ms,
        "replacement_start_to_ready_ms": startup["batch-new"],
        "replacement_first_query_ms": replacement.elapsed * 1000,
        "uncertain_failed_active_after_drain": 1, "replayed_failed_stream": False,
        "drain_inventory_to_fence_ms": fenced_ms, "drain_inventory_to_zero_active_ms": drained_ms,
        "drained_rows": rows, "post_fence_new_query_ms": recovery.elapsed * 1000,
    })
