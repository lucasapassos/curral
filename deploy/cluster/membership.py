"""Manually edit one local Curral gateway inventory. See MANUAL.md."""

import argparse
from contextlib import contextmanager
from decimal import Decimal
import fcntl
import http.client
import json
import os
from pathlib import Path
import re
import signal
import stat
import sys
import tempfile
import time

MAX_BYTES = 1 << 20
MAX_GENERATION = (1 << 53) - 1
MAX_METRICS = 8 << 20


class Error(Exception):
    """Only fixed diagnostic strings may reach the console."""


def require(ok, message):
    if not ok:
        raise Error(message)


def worker_id(value):
    require(re.fullmatch(r"[!-~]{1,253}", value) and "=" not in value, "invalid worker ID")
    return value


def entry(value):
    require(isinstance(value, str), "expected a worker string")
    name, _, raw = value.partition("=")
    worker_id(name)
    match = re.fullmatch(r"(?i:https)://([A-Za-z0-9.-]{1,253}):([0-9]+)", raw)
    require(match, "expected a direct HTTPS DNS origin with explicit port")
    host, port = match.groups()
    labels = host.split(".")
    require(all(1 <= len(s) <= 63 and not s.startswith("-") and not s.endswith("-")
                for s in labels), "invalid DNS label")
    require(not (len(labels) == 4 and all(s.isdigit() for s in labels)),
            "use a DNS name instead of an IP address")
    port = port.lstrip("0")
    require(0 < len(port) <= 5 and int(port) <= 65535, "invalid port")
    return name, f"https://{host.lower()}:{port}"


def unique_fields(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), "duplicate inventory field")
    return result


def json_object(data):
    require(len(data) <= MAX_BYTES, "inventory exceeds 1 MiB")
    try:
        obj = json.loads(data.decode("utf8"), object_pairs_hook=unique_fields)
    except (ValueError, RecursionError):
        raise Error("invalid inventory JSON") from None
    require(type(obj) is dict, "expected JSON object")
    return obj


def decode(data):
    obj = json_object(data)
    require(obj.keys() == {"generation", "workers"},
            "expected only generation and workers")
    gen, items = obj["generation"], obj["workers"]
    require(type(gen) is int and 1 <= gen <= MAX_GENERATION,
            "generation outside the exact gateway metrics range")
    require(type(items) is list and len(items) <= 1024, "expected up to 1024 workers")
    workers, origins = {}, set()
    for item in items:
        name, origin = entry(item)
        require(name not in workers and origin not in origins, "duplicate ID or origin")
        workers[name] = origin
        origins.add(origin)
    return gen, workers


@contextmanager
def locked(path):
    # A directory lock survives replacement of the inventory inode.
    fd = os.open(path.parent, os.O_DIRECTORY | os.O_RDONLY)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Error("inventory busy, retry later") from None
        yield fd
    finally:
        os.close(fd)


def read_data(path, private=False):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1
                and info.st_uid == os.geteuid(), "expected an owned, regular inventory")
        require(not private or not info.st_mode & 0o077, "drain record must be private")
        return stream.read(MAX_BYTES + 1)


def read(path):
    return decode(read_data(path))


def publish(path, directory, gen, workers, initial=False):
    data = (json.dumps({"generation": gen, "workers": [
        f"{name}={origin}" for name, origin in sorted(workers.items())
    ]}) + "\n").encode()
    decode(data)
    atomic_write(path, directory, data, initial)


def atomic_write(path, directory, data, initial=False):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
        tmp = Path(stream.name)
        try:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
            if initial:
                os.link(tmp, path)  # Exclusive creation, including dangling symlinks.
            else:
                os.replace(tmp, path)
        finally:
            tmp.unlink(missing_ok=True)
    os.fsync(directory)


GEN = "curral_gateway_inventory_generation"
READY = "curral_gateway_worker_ready"
ACTIVE = "curral_gateway_worker_active"
BOOT = "process_start_time_seconds"
NUMBER = r'[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]{1,3})?'
SAMPLE = re.compile(
    rf'({GEN}|{READY}|{ACTIVE}|{BOOT})'
    r'(?:\{worker=("(?:[^"\\]|\\["\\])*")\})?'
    rf' ({NUMBER})'
)


def save_drain(path, directory, gen, name, boot):
    record = {"generation": gen, "worker": name, BOOT: str(boot)}
    atomic_write(path, directory, (json.dumps(record) + "\n").encode())


def load_drain(path, gen, name):
    try:
        record = json_object(read_data(path, private=True))
    except (OSError, Error):
        raise Error("missing or invalid drain record, reconcile manually") from None
    raw = record.get(BOOT)
    require(record.keys() == {"generation", "worker", BOOT}
            and type(record["generation"]) is int and record["generation"] == gen
            and record["worker"] == name and isinstance(raw, str)
            and len(raw) <= 40 and re.fullmatch(NUMBER, raw)
            and 0 < Decimal(raw) <= MAX_GENERATION, "invalid or mismatched drain record")
    return Decimal(raw)


def parse_metrics(body):
    require(len(body) <= MAX_METRICS and body.endswith(b"\n"), "incomplete metrics")
    values = {GEN: {}, READY: {}, ACTIVE: {}, BOOT: {}}
    for line in body.decode("utf8").split("\n"):
        if not line.lstrip().startswith((GEN, READY, ACTIVE, BOOT)):
            continue
        match = SAMPLE.fullmatch(line)
        require(match, "invalid membership sample")
        metric, label, raw = match.groups()
        require((metric in (GEN, BOOT)) == (label is None), "unexpected metric labels")
        name = None if label is None else worker_id(json.loads(label))
        require(name not in values[metric] and len(raw) <= 32, "ambiguous sample")
        number = Decimal(raw)
        if metric == BOOT:
            require(0 < number <= MAX_GENERATION, "invalid gateway start time")
            values[metric][name] = number
            continue
        require(number == number.to_integral_value() and number <= MAX_GENERATION
                and (metric != READY or number <= 1), "invalid gauge value")
        values[metric][name] = int(number)
    gen = values[GEN].get(None)
    require(gen and values[READY] and values[READY].keys() == values[ACTIVE].keys(),
            "missing dedicated pool metrics")
    return gen, values[READY], values[ACTIVE], values[BOOT].get(None)


def scrape(port, timeout):
    # No proxies, redirects, credentials or remote addresses. Bound even slow reads.
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    signal.setitimer(signal.ITIMER_REAL, timeout)
    try:
        conn.request("GET", "/metrics", headers={"Cache-Control": "no-store"})
        with conn.getresponse() as response:
            require(response.status == 200, "metrics unavailable")
            body = response.read(MAX_METRICS + 1)
            require(response.length in (0, None), "truncated metrics response")
            return parse_metrics(body)
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        conn.close()


def observe(port, deadline, gen, workers, name=None, action="status", expected_boot=None):
    acknowledged = False
    required = set(workers)
    if name is not None:
        required.add(name)
    reason = "gateway has not acknowledged inventory"
    while time.monotonic() < deadline:
        try:
            current, ready, active, boot = scrape(port, max(.001, min(3, deadline - time.monotonic())))
        except (OSError, http.client.HTTPException, ValueError, Error):
            acknowledged = False
            reason = "missing or invalid gateway metrics"
        else:
            if action == "remove":
                require(boot is not None and boot == expected_boot,
                        "gateway start time missing or changed, reconcile manually")
            require(current <= gen, "gateway ahead of inventory, reconcile manually")
            require(required <= ready.keys(), "missing predeclared worker metrics")
            if current == gen and time.monotonic() < deadline:
                if action == "status" or (action == "add" and ready[name]):
                    return ready, active, boot
                if action == "remove" and acknowledged and ready[name] == active[name] == 0:
                    return ready, active, boot
                acknowledged = True
                reason = "worker readiness or drain unconfirmed"
            else:
                acknowledged = False
                reason = "gateway has not acknowledged inventory"
        time.sleep(max(0, min(1, deadline - time.monotonic())))
    raise Error("timed out, " + reason)


def run(args):
    path = args.worker_file
    drain = path.parent / (path.name + ".drain.json")
    with locked(path) as directory:
        if args.command == "init":
            publish(path, directory, 1, {}, initial=True)
            print("Initialized empty generation 1")
            return
        gen, workers = read(path)
        deadline = time.monotonic() + args.timeout
        if args.command == "status":
            ready, active, _ = observe(args.port, deadline, gen, workers)
            print(f"Accepted generation {gen}")
            for name in sorted(ready):
                print(f"{json.dumps(name)} desired={int(name in workers)} "
                      f"ready={ready[name]} active={active[name]}")
            return
        if args.command == "add":
            name, origin = entry(args.worker)
            require(name not in workers and origin not in workers.values(),
                    "existing ID or origin, check status")
            workers[name] = origin
        else:
            name = worker_id(args.worker)
            if args.resume is None:
                require(name in workers, "unknown worker, check status")
                del workers[name]
            else:
                require(args.resume == gen and name not in workers,
                        "resume requires the removal generation and an absent worker")
                boot = load_drain(drain, gen, name)
        if args.resume is None:
            require(gen < MAX_GENERATION, "generation exhausted")
            ready, active, boot = observe(args.port, deadline, gen, workers, name)
            if args.command == "add":
                require(ready[name] == active[name] == 0, "worker still ready or active")
            gen += 1
            if args.command == "remove":
                require(boot is not None, "missing gateway start time")
                # Persist the original process identity before the gateway can
                # observe withdrawal, even if interrupted immediately afterwards.
                save_drain(drain, directory, gen, name, boot)
            publish(path, directory, gen, workers)
            print(f"Published generation {gen}", flush=True)
        observe(args.port, deadline, gen, workers, name, args.command, boot)
        require(read(path) == (gen, workers), "inventory changed during observation")
        print("Drain confirmed" if args.command == "remove" else "Worker ready")


class Parser(argparse.ArgumentParser):
    def error(self, message):
        super().error("invalid arguments, see --help")


def alarm(*_):
    raise TimeoutError()


def main(argv=None):
    parser = Parser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--worker-file", required=True, type=Path)
    parser.add_argument("--port", type=int, default=9090, help="gateway metrics on 127.0.0.1")
    parser.add_argument("--timeout", type=int, default=60, help="seconds")
    parser.set_defaults(resume=None)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("init", help="create an empty inventory exclusively")
    commands.add_parser("status", help="show accepted inventory and pool metrics")
    commands.add_parser("add").add_argument("worker", metavar="ID=https://HOST:PORT")
    remove = commands.add_parser("remove", allow_abbrev=False)
    remove.add_argument("worker", metavar="ID")
    remove.add_argument("--resume", type=int, metavar="GENERATION")
    args = parser.parse_args(argv)
    if not (1 <= args.port <= 65535 and 1 <= args.timeout <= 86400):
        parser.error("out of bounds")
    previous = signal.signal(signal.SIGALRM, alarm)
    try:
        run(args)
        return 0
    except (Error, OSError, KeyboardInterrupt) as exc:
        print(str(exc) if isinstance(exc, Error) else "operation interrupted or file error",
              file=sys.stderr)
        print("Check inventory and status before retrying. Keep workers running.", file=sys.stderr)
        return 1
    finally:
        signal.signal(signal.SIGALRM, previous)


if __name__ == "__main__":
    sys.exit(main())
