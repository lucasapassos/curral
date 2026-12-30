"""One synthetic window query per probe, reconciled after the cluster stops."""

import json
import math
import re
from time import monotonic

from horizontal_load import BODY_LIMIT
from m8_queries import cases
from mixed_gateway import digest


def _window(rows):
    sql, expected = cases(rows)["window"]
    return f"SELECT answer AS n FROM ({sql}) AS result", expected


def _object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError("duplicate JSON key")
    return obj


def _request_id(value):
    # server.newRequestID uses 11 hex digits of time and 8 random bytes.
    return isinstance(value, str) and re.fullmatch("[0-9a-f]{27}", value)


def probe(target, token, rows):
    """Return only validated scalar or DuckDB OOM metadata, never diagnostics."""
    sql, expected = _window(rows)
    start = monotonic()
    deadline = start + 60
    try:
        with target.query(token, sql, deadline) as (response, _):
            rid = response.getheader("X-Request-Id")
            status = response.status
            body = response.read(BODY_LIMIT + 1)
            end = monotonic()
            # A bounded HTTPResponse.read can return short of Content-Length.
            remaining = getattr(response, "length", None)
            if (not _request_id(rid) or end >= deadline or len(body) > BODY_LIMIT
                    or (isinstance(remaining, int) and remaining != 0)):
                raise ValueError
            value = json.loads(body, object_pairs_hook=_object)
            if not isinstance(value, dict):
                raise ValueError
            if (status == 200 and value.keys() - {"columns"} == {"data", "row_count"}
                    and type(value["row_count"]) is int and value["row_count"] == 1
                    and value["data"] == [{"n": expected}] and type(value["data"][0]["n"]) is int):
                outcome = "valid"
            elif (status == 400 and value.keys() == {"error"} and isinstance(value["error"], str)
                  and value["error"].rstrip().startswith("Out of Memory Error: ")):
                # This category covers both allocation and temporary space limits.
                outcome = "resource_limit"
            else:
                raise ValueError
    except Exception:
        # Even transport exceptions may contain request headers or response text.
        raise RuntimeError("unexpected isolated window response or transport failure") from None
    return {"request_id": rid, "status": status, "outcome": outcome, "elapsed_ms": (end - start) * 1000}


def _records(nodes):
    if nodes.keys() != {"gateway", "interactive-1", "batch-1"}:
        raise RuntimeError("unexpected isolated limit nodes")
    dispatches, queries = {}, {}
    for name, node in nodes.items():
        with (node / "audit.jsonl").open(encoding="utf-8") as lines:
            for line in lines:
                event = json.loads(line, object_pairs_hook=_object)
                kind = event["event"]
                if ("sql" in event or kind in ("job", "partition") or event.get("truncated")
                        or event.keys() & {"job_id", "job_name", "partition", "partitions", "params", "parameters"}):
                    raise RuntimeError("unexpected SQL, job or incomplete audit")
                if kind not in ("dispatch", "query"):
                    continue
                records = dispatches if kind == "dispatch" else queries
                rid = event.get("request_id")
                if (name != ("gateway" if kind == "dispatch" else "batch-1")
                        or not _request_id(rid) or rid in records or event.get("params_count", 0) != 0):
                    raise RuntimeError("unexpected or duplicate limit audit record")
                records[rid] = event
    return dispatches, queries


def _duration(value):
    return type(value) in (int, float) and 0 <= value < math.inf


def verify_limits(nodes, probes, rows):
    """Match every client outcome to a single batch execution on one instance."""
    sql, _ = _window(rows)
    try:
        dispatches, queries = _records(nodes)
    except (OSError, ValueError, TypeError, KeyError, RecursionError):
        raise RuntimeError("missing or malformed isolated limit audit") from None
    ids = {p.get("request_id") for p in probes}
    if not ids or len(ids) != len(probes) or ids != dispatches.keys() or ids != queries.keys():
        raise RuntimeError("limit probe, dispatch and execution IDs disagree")
    first = queries[probes[0]["request_id"]]
    revision, instance = first.get("cluster_revision"), first.get("worker_instance")
    if (not re.fullmatch("[0-9a-f]{64}", revision or "")
            or not re.fullmatch("[0-9a-f]{32}", instance or "")):
        raise RuntimeError("invalid limit revision or worker instance")
    expected = dict(cluster_revision=revision, worker_instance=instance, worker_id="batch-1",
                    user="batch-a", workload_class="batch", sql_sha256=digest(sql))
    counts = {"valid": 0, "resource_limit": 0}
    for result in probes:
        rid, outcome = result["request_id"], result.get("outcome")
        valid = outcome == "valid"
        status = 200 if valid else 400
        if (outcome not in counts or result.get("status") != status
                or not _duration(result.get("elapsed_ms"))):
            raise RuntimeError("invalid limit probe result")
        dispatch, query = dispatches[rid], queries[rid]
        expected.update(status=status, rows=int(valid))
        for event in (dispatch, query):
            if (type(event.get("rows")) is not int
                    or any(event.get(key) != value for key, value in expected.items())):
                raise RuntimeError("limit execution metadata mismatch")
        timing = dispatch.get("timing_ms")
        if (not isinstance(timing, dict) or not _duration(timing.get("queue"))
                or dispatch.get("decided_by") != "gateway" or dispatch.get("error")
                or dispatch.get("decision") != ("allow" if valid else "error")):
            raise RuntimeError("unexpected limit dispatch decision")
        # Under hash audit, the pinned DuckDB driver maps OutOfMemory to 33.
        # Policy can allow a query that subsequently fails during execution.
        if (query.get("decision") != "allow" or query.get("decided_by") != "policy"
                or query.get("error", "") != ("" if valid else "duckdb category 33")):
            raise RuntimeError("unexpected limit worker decision or error category")
        counts[outcome] += 1
    return {**counts, "revision": revision}
