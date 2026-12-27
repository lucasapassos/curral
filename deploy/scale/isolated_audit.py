"""Reconcile one isolated, fixed-revision /v1/query trial after shutdown."""

import json
import math
from pathlib import Path

from horizontal_load import Result
from mixed_gateway import digest, read_audit


USERS = {"interactive": "interactive", "batch-a": "batch"}
POOLS = {"interactive-1": "interactive", "batch-1": "batch", "batch-2": "batch"}
# Only pre-assignment capacity refusals in cluster_gateway.go are expected.
REFUSALS = {
    429: ("concurrency", ("identity capacity exhausted", "concurrency limit reached")),
    503: ("gateway", ("gateway queue timeout", "no worker capacity")),
}


def _identifier(value):
    return isinstance(value, str) and bool(value.strip())


def _unique_object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise RuntimeError("duplicate JSON key in audit")
    return obj


def _validate_log(node):
    # read_audit filters by kind after decoding, when duplicate keys are already lost.
    with (node / "audit.jsonl").open(encoding="utf-8") as lines:
        for number, line in enumerate(lines, 1):
            try:
                event = json.loads(line, object_pairs_hook=_unique_object)
            except ValueError as exc:
                raise RuntimeError(f"invalid JSON in {node.name} audit line {number}") from exc
            if (not line.endswith("\n") or not isinstance(event, dict)
                    or event.get("truncated", False) is not False or not _identifier(event.get("event"))):
                raise RuntimeError(f"truncated or invalid {node.name} audit line {number}")
            if event["event"] in ("job", "partition"):
                raise RuntimeError(f"unexpected {event['event']} in {node.name} audit")


def _records(nodes):
    dispatches, queries = {}, {}
    for name, node in nodes.items():
        _validate_log(node)
        for kind, records in (("dispatch", dispatches), ("query", queries)):
            for event in read_audit(node, kind):
                rid = event.get("request_id")
                if not _identifier(rid) or rid in records:
                    raise RuntimeError(f"missing or duplicate {kind} ID in {name}")
                if (kind == "dispatch") != (name == "gateway"):
                    raise RuntimeError(f"unexpected {kind} on {name}")
                if kind == "query" and event.get("worker_id") != name:
                    raise RuntimeError(f"worker ID disagrees with node for {rid}")
                if (event.keys() & {"job_id", "partition", "partitions", "params", "parameters"}
                        or event.get("params_count", 0) != 0):
                    raise RuntimeError(f"unexpected partition or parameters for {rid}")
                records[rid] = event
    return dispatches, queries


def verify(nodes: dict[str, Path], requests: list[tuple[str, str, Result]], *,
           warmup_ids: set[str] | None = None) -> dict:
    """Verify all requests, excluding successful warmups from counts and queue maxima."""
    if not {"gateway", "interactive-1", "batch-1"} <= nodes.keys() <= {"gateway", *POOLS}:
        raise RuntimeError("unexpected isolated node set")
    dispatches, queries = _records(nodes)
    ids, successes = set(), set()
    for user, _, result in requests:
        rid = result.request_id
        if user not in USERS or not _identifier(rid) or rid in ids:
            raise RuntimeError("unexpected user or missing/duplicate client request ID")
        ids.add(rid)
        if result.status == 200 and result.outcome == "valid":
            successes.add(rid)
        elif result.status not in REFUSALS or result.outcome != "rejected":
            raise RuntimeError(f"unexpected scalar outcome for {rid}")
    if not ids or ids != dispatches.keys() or successes != queries.keys():
        raise RuntimeError("client, dispatch and query IDs disagree or trial is empty")
    if warmup_ids is None:
        warmup_ids = set()
    if not warmup_ids <= successes:
        raise RuntimeError("missing or unsuccessful warmup request")

    counts = {name: 0 for name in POOLS if name in nodes}
    maxima = dict.fromkeys(USERS.values())
    instances = {}
    revision = next(iter(dispatches.values())).get("cluster_revision")
    if not _identifier(revision):
        raise RuntimeError("missing cluster revision")
    for user, sql, result in requests:
        rid = result.request_id
        dispatch = dispatches[rid]
        cls = USERS[user]
        expected = {"user": user, "workload_class": cls, "sql_sha256": digest(sql),
                    "status": result.status, "cluster_revision": revision}
        if any(dispatch.get(k) != v for k, v in expected.items()):
            raise RuntimeError(f"dispatch disagrees with trial for {rid}")
        if rid not in successes:
            source, reasons = REFUSALS[result.status]
            if (dispatch.get("decision") != "error" or dispatch.get("decided_by") != source
                    or dispatch.get("error") not in reasons
                    or "worker_id" in dispatch or "worker_instance" in dispatch):
                raise RuntimeError(f"unexpected admission rejection for {rid}")
            continue

        query = queries[rid]
        worker = query["worker_id"]
        instance = query.get("worker_instance")
        if (POOLS[worker] != cls or not _identifier(instance)
                or instances.setdefault(worker, instance) != instance):
            raise RuntimeError(f"unexpected pool or worker instance for {rid}")
        expected.update(worker_id=worker, worker_instance=instance, decision="allow")
        if (dispatch.get("decided_by") != "gateway" or query.get("decided_by") != "policy"
                or any(type(e.get("rows")) is not int or e["rows"] != 1 for e in (dispatch, query))
                or query.get("error") or dispatch.get("error")
                or any(event.get(k) != v for event in (query, dispatch) for k, v in expected.items())):
            raise RuntimeError(f"invalid scalar execution for {rid}")
        timing = dispatch.get("timing_ms")
        queue = timing.get("queue") if isinstance(timing, dict) else None
        if type(queue) not in (int, float) or not 0 <= queue < math.inf:
            raise RuntimeError(f"invalid gateway queue time for {rid}")
        if rid in warmup_ids:
            continue
        counts[worker] += 1
        if maxima[cls] is None or queue > maxima[cls]:
            maxima[cls] = queue
    return {"by_worker": counts, "max_queue_ms": maxima, "revision": revision}
