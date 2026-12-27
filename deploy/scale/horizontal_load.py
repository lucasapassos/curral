"""Open-loop HTTP load and result accounting for the horizontal benchmark."""

from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from dataclasses import dataclass
from heapq import merge
from http.client import HTTPConnection, HTTPSConnection, HTTPException
import json
import math
import os
import re
import socket
import ssl
import stat
from threading import BoundedSemaphore, Timer
from time import monotonic, sleep
from urllib.parse import urlsplit

from mixed_gateway import SHORT_SQL, heavy_workload


CLASSES = ("interactive", "batch")
BODY_LIMIT = 65536


def read_token(path):
    # Validate the opened object, then bound the read. Refuse symlinks and
    # files writable or readable by another account.
    flags = os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW
    with os.fdopen(os.open(path, flags), "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise ValueError("token file must be a private regular file owned by the driver account")
        token = source.read(4099).removesuffix(b"\n").removesuffix(b"\r")
    if not re.fullmatch(rb"[A-Za-z0-9._~+/=-]{1,4096}", token):
        raise ValueError("token file must contain one bearer token")
    return token.decode("ascii")


class Target:
    def __init__(self, origin, ca_file=None, *, local=False):
        try:
            parsed = urlsplit(origin)
            port = parsed.port
        except ValueError:
            raise ValueError("invalid gateway origin") from None
        if (not parsed.hostname or parsed.username is not None or parsed.password is not None
                or parsed.path not in ("", "/") or parsed.query or parsed.fragment
                or any(c.isspace() or ord(c) < 32 for c in origin) or port == 0):
            raise ValueError("expected a gateway origin without credentials, path, query or fragment")
        if parsed.scheme == "https":
            self.context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
            if ca_file is None:
                self.context.load_default_certs()
            else:
                self.context.load_verify_locations(cafile=ca_file)
        elif local and parsed.scheme == "http" and parsed.hostname == "127.0.0.1":
            self.context = None
        else:
            raise ValueError("external load requires an HTTPS gateway origin")
        self.host = parsed.hostname
        self.port = port

    @contextmanager
    def query(self, token, sql, deadline, *, output="json", receive_buffer=None):
        remaining = deadline - monotonic()
        if remaining <= 0:
            raise TimeoutError("request budget elapsed")
        if self.context:
            connection = HTTPSConnection(self.host, self.port, timeout=remaining, context=self.context)
        else:
            connection = HTTPConnection(self.host, self.port, timeout=remaining)
        timer = response = None
        try:
            connection.connect()
            sock = connection.sock
            if receive_buffer is not None:
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, receive_buffer)

            def expire():
                try:
                    sock.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass

            remaining = deadline - monotonic()
            if remaining <= 0:
                raise TimeoutError("request budget elapsed")
            # A socket inactivity timeout alone would let a trickling peer
            # hold a load slot past its wall-clock budget.
            sock.settimeout(remaining)
            timer = Timer(remaining, expire)
            timer.daemon = True
            timer.start()
            connection.request("POST", "/v1/query", json.dumps({"sql": sql, "format": output}), {
                "Content-Type": "application/json", "Authorization": "Bearer " + token,
                "Accept-Encoding": "identity", "Connection": "close",
            })
            response = connection.getresponse()
            yield response, sock
        finally:
            if timer is not None:
                timer.cancel()
                timer.join()
            if response is not None:
                response.close()
            connection.close()


@dataclass(frozen=True)
class Result:
    outcome: str
    elapsed: float
    first_byte: float | None = None
    lag: float | None = None
    status: int | None = None
    request_id: str | None = None


def unique_object(pairs):
    value = dict(pairs)
    if len(value) != len(pairs):
        raise ValueError("duplicate key in scalar response")
    return value


def scalar(target, token, workload, due, timeout):
    sql, expected = workload
    sent = monotonic()
    deadline = due + timeout
    status = request_id = first_at = None
    try:
        with target.query(token, sql, deadline) as (response, _):
            status = response.status
            request_id = response.getheader("X-Request-Id")
            if status != 200:
                outcome = ("rejected" if status in (429, 503) and response.getheader("Retry-After") == "1"
                           else "http_error")
            else:
                first = response.read(1)
                first_at = monotonic()
                body = first + response.read(BODY_LIMIT)
                outcome = "invalid"
                # Bounded HTTPResponse.read can return a short but valid JSON prefix.
                if len(body) <= BODY_LIMIT and request_id and getattr(response, "length", None) in (0, None):
                    value = json.loads(body, object_pairs_hook=unique_object)
                    if (isinstance(value, dict) and type(value.get("row_count")) is int
                            and value["row_count"] == 1 and not value.get("error")
                            and value.get("data") == [{"n": expected}]
                            and type(value["data"][0]["n"]) is int):
                        outcome = "valid"
    except (OSError, HTTPException):
        outcome = "timeout" if monotonic() >= deadline else "transport_error"
    except (ValueError, RecursionError):
        outcome = "invalid"
    return Result(outcome, monotonic() - due, None if first_at is None else first_at - due,
                  sent - due, status, request_id)


def workloads(batch_rows):
    return {"interactive": (SHORT_SQL, 7), "batch": heavy_workload(batch_rows)}


def arrivals(cls, rate, duration):
    for index in range(math.ceil(rate * duration)):
        offset = index / rate
        if offset < duration:
            yield offset, cls


def run_step(target, tokens, queries, rates, duration, inflight, timeout):
    results = {cls: [] for cls in CLASSES}
    limits = {cls: BoundedSemaphore(inflight) for cls in CLASSES}
    futures = {cls: [] for cls in CLASSES}
    with ThreadPoolExecutor(max_workers=inflight * len(CLASSES)) as executor:
        start = monotonic()
        for offset, cls in merge(*(arrivals(cls, rates[cls], duration) for cls in CLASSES)):
            due = start + offset
            sleep(max(0, due - monotonic()))
            if monotonic() >= start + duration or monotonic() >= due + timeout:
                results[cls].append(Result("scheduler_miss", monotonic() - due))
            elif not limits[cls].acquire(blocking=False):
                results[cls].append(Result("client_saturated", monotonic() - due))
            else:
                future = executor.submit(scalar, target, tokens[cls], queries[cls], due, timeout)
                future.add_done_callback(lambda _, limit=limits[cls]: limit.release())
                futures[cls].append(future)
        sleep(max(0, start + duration - monotonic()))
        for cls in CLASSES:
            results[cls].extend(future.result() for future in futures[cls])
    return results, monotonic() - start


def percentile_ms(times, percentile):
    if not times:
        return None
    ordered = sorted(times)
    return 1000 * ordered[math.ceil(len(ordered) * percentile) - 1]


def summarize(results, elapsed, deadline, objective):
    valid = [result for result in results if result.outcome == "valid"]
    in_time = sum(result.elapsed <= deadline for result in valid)
    timings = [result.elapsed for result in valid]
    first = [result.first_byte for result in valid if result.first_byte is not None]
    lag = [result.lag for result in results if result.lag is not None]
    fraction = in_time / len(results) if results else None
    return {
        "scheduled": len(results), "valid": len(valid), "valid_in_deadline": in_time,
        "deadline_ms": deadline * 1000, "min_success_fraction": objective,
        "success_fraction": fraction, "meets_objective": fraction is not None and fraction >= objective,
        "valid_per_second": len(valid) / elapsed,
        "outcomes": dict(Counter(result.outcome for result in results)),
        "http_statuses": dict(Counter(result.status for result in results if result.status is not None)),
        "valid_total_p95_ms": percentile_ms(timings, .95), "valid_total_p99_ms": percentile_ms(timings, .99),
        "valid_first_byte_p95_ms": percentile_ms(first, .95),
        "valid_first_byte_p99_ms": percentile_ms(first, .99),
        "client_send_lag_p99_ms": percentile_ms(lag, .99),
    }


def cost_per_thousand(elapsed, valid, workers, gateway_hourly, worker_hourly):
    if not valid or gateway_hourly is None or worker_hourly is None:
        return None
    return (gateway_hourly + workers * worker_hourly) * (elapsed / 3600) * (1000 / valid)


def emit(report):
    print(json.dumps(report, allow_nan=False), flush=True)
