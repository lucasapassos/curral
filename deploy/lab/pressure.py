"""Bounded DuckDB failures on disposable loopback workers, outside kind."""

from contextlib import ExitStack, redirect_stderr
from io import StringIO
import json
import os
from pathlib import Path
import re
import secrets
import signal
from tempfile import TemporaryDirectory
from time import monotonic
from types import SimpleNamespace

from runtime import LIVE, check

from compare_gateway import certificates
from horizontal_load import BODY_LIMIT, scalar, unique_object
from horizontal_local import Cluster
from isolated_audit import _records
from m8_local import POLICY
from m8_queries import cases, statements
from mixed_gateway import SHORT_SQL, digest, spill_httpfs_digest
from partition_compare import snapshot_fixture
from run import check_ports


# Same signed Linux amd64 DuckDB 2.0.1 artifact as the isolated scale trials.
HTTPFS_SHA = "b66f800b84197768a9cc4d65c293d824c94f37f04b3d640c970d2e79aad8f7b0"
ROWS = 4_000_000
POOLS = {"interactive-1": "interactive", "batch-1": "batch"}
# LIST retains aggregate state in memory. The window plan can spill instead.
MEMORY_SQL = "SELECT len(list(id)) AS n FROM scale.main.orders"
TEMP_SQL = cases(ROWS)["window"][0]
PROBES = (
    ("memory", "interactive-1", "interactive", MEMORY_SQL),
    ("temp_disk", "batch-1", "batch-a", TEMP_SQL),
)


class PressureError(RuntimeError):
    """Safe to show without exposing response bodies or scale diagnostics."""


def _ports():
    for _ in range(32):
        base = 32768 + secrets.randbelow(32765)
        try:
            check_ports(range(base, base + 4))
            return base
        except RuntimeError:
            continue
    raise RuntimeError("No free loopback ports for pressure drill")


def _matches(resource, error):
    if not isinstance(error, str):
        return False
    if resource == "memory":
        reasons = ("Out of Memory Error: failed to allocate data of size ",
                   "Out of Memory Error: failed to pin block of size ",
                   "Out of Memory Error: failed to reserve memory data of size ")
        return error.startswith(reasons) and " used)" in error and "max_temp_directory_size" not in error
    return (resource == "temp_disk"
            and error.startswith("Out of Memory Error: failed to offload data block of size ")
            and "This limit was set by the 'max_temp_directory_size' setting." in error)


def _probe(target, token, resource, sql):
    deadline = monotonic() + 20
    try:
        with target.query(token, sql, deadline) as (response, _):
            rid = response.getheader("X-Request-Id")
            body = response.read(BODY_LIMIT + 1)
            check(response.status == 400 and re.fullmatch("[0-9a-f]{27}", rid or "")
                  and response.length in (0, None) and len(body) <= BODY_LIMIT
                  and monotonic() < deadline, "Unexpected response")
            value = json.loads(body, object_pairs_hook=unique_object)
            check(isinstance(value, dict) and value.keys() == {"error"}
                  and _matches(resource, value["error"]), "Unexpected diagnostic")
            return rid
    except Exception:
        raise PressureError(f"Could not confirm worker {resource} limit") from None


def _verify(nodes, pairs):
    dispatches, queries = _records(nodes)
    ids = {rid for pair in pairs for rid in pair}
    check(len(ids) == 2 * len(PROBES) and ids == queries.keys() == dispatches.keys(),
          "Pressure requests and audit records disagree")
    for (_, worker, user, sql), (failure, recovery) in zip(PROBES, pairs, strict=True):
        instance = queries[failure].get("worker_instance")
        check(re.fullmatch("[0-9a-f]{32}", instance or ""), "Missing pressure worker instance")
        for rid, statement, status in ((failure, sql, 400), (recovery, SHORT_SQL, 200)):
            expected = dict(worker_id=worker, worker_instance=instance, user=user,
                            sql_sha256=digest(statement), status=status, rows=int(status == 200))
            for event in (dispatches[rid], queries[rid]):
                check(all(event.get(k) == v for k, v in expected.items()), "Pressure audit mismatch")
            check(queries[rid].get("decision") == "allow"
                  and queries[rid].get("error", "") == ("duckdb category 33" if status == 400 else ""),
                  "Unexpected pressure execution category")


def _run(root, extension):
    args = SimpleNamespace(curral_bin=LIVE / "curral", threads=1, base_port=_ports(),
                           routing_mode="off", startup_timeout=30, unscoped=False)
    certificates(root)
    _, keys, _ = snapshot_fixture(args, root, statements(ROWS), POLICY, 64)
    # Cluster supplies the pool bindings and verifies independent systemd
    # scopes (one CPU, 768 MiB, zero swap) before any pressure queries.
    common = ["--catalog", root / "catalog.yaml", "--users", root / "mixed-users.yaml",
              "--policy", root / "policy.rego", "--policy", root / "pools.rego",
              "--policy-pool-query", "data.fixture.pool", "--query-timeout", "15s",
              "--audit-log", "audit.jsonl", "--audit-sql", "hash",
              "--spill-httpfs", extension, "--spill-httpfs-sha256", HTTPFS_SHA,
              "--worker-resources", "interactive-1=1:8:16",
              "--worker-resources", "batch-1=1:64:1"]
    cluster = Cluster(args, root, root / "nodes", common, POOLS)
    pairs = []
    with ExitStack() as cleanup:
        cluster.open(cleanup)
        for name in POOLS:
            cluster.launch(name)
        cluster.set_inventory(POOLS)
        cluster.registered(POOLS)
        cluster.load_ready()
        for resource, _, user, sql in PROBES:
            failure = _probe(cluster.target, keys[user], resource, sql)
            result = scalar(cluster.target, keys[user], (SHORT_SQL, 7), monotonic(), 5)
            if result.outcome != "valid":
                raise PressureError(f"Worker recovery after {resource} pressure failed")
            pairs.append((failure, result.request_id))
    check(cluster.proxy.returncode == 0 and all(w.child.returncode == 0 for w in cluster.workers.values()),
          "Unclean pressure fixture shutdown")
    _verify({"gateway": cluster.gateway, **{k: w.node for k, w in cluster.workers.items()}}, pairs)
    return {"memory_limit_errors": 1, "temp_disk_limit_errors": 1, "recovered_queries": len(pairs)}


def exercise():
    default = Path.home() / ".duckdb/extensions/v2.0.1/linux_amd64/httpfs.duckdb_extension"
    extension = Path(os.environ.get("LAB_PRESSURE_HTTPFS", default))
    try:
        approved = spill_httpfs_digest(extension) == HTTPFS_SHA
    except (OSError, ValueError):
        approved = False
    check(approved, "Set LAB_PRESSURE_HTTPFS to the pinned local DuckDB 2.0.1 httpfs extension")
    # The scale harness starts independent process sessions. Unwind its
    # cleanup stack on termination before deleting the private fixture.
    previous = signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        # Suppress scale startup diagnostics containing private fixture paths.
        with TemporaryDirectory(prefix="curral-pressure-") as tmp, redirect_stderr(StringIO()):
            return _run(Path(tmp).resolve(), extension)
    except PressureError:
        raise
    except Exception:
        raise RuntimeError("Isolated pressure fixture or audit failed") from None
    finally:
        signal.signal(signal.SIGTERM, previous)
