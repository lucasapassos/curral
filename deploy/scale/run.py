#!/usr/bin/env python3
"""Run an isolated local Curral scale reference in the foreground."""

import argparse
from collections import deque
from http.client import HTTPConnection, HTTPException
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
from tempfile import TemporaryDirectory
from time import monotonic, sleep


HOST = "127.0.0.1"
FIXTURE = Path(__file__).resolve().parent


def executable(name):
    path = shutil.which(name)
    if path is None:
        raise RuntimeError(f"executable not found: {name}")
    return str(Path(path).absolute())


def check_ports(ports):
    for port in ports:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            try:
                listener.bind((HOST, port))
            except OSError as error:
                raise RuntimeError(f"cannot bind {HOST}:{port}: {error}") from error


def start(command, directory):
    tmp = directory / "tmp"
    tmp.mkdir(parents=True)
    # Give each child a private home and temp path and omit ambient service settings.
    env = {
        "PATH": os.environ.get("PATH", os.defpath),
        "HOME": str(directory),
        "TMPDIR": str(tmp),
    }
    with (directory / "process.log").open("w") as log:
        return subprocess.Popen(
            command, cwd=directory, env=env, start_new_session=True,
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
        )


def status_ok(port, path):
    connection = HTTPConnection(HOST, port, timeout=0.5)
    try:
        connection.request("GET", path)
        return connection.getresponse().status == 200
    except (OSError, HTTPException):
        return False
    finally:
        connection.close()


def show_log(directory):
    with (directory / "process.log").open(errors="replace") as log:
        sys.stderr.writelines(deque(log, maxlen=20))


def show_exit(directory, status):
    print(f"{directory.name} exited with status {status}", file=sys.stderr)
    show_log(directory)


def wait_ready(probes, children, stopping, timeout=30):
    deadline = monotonic() + timeout
    while not stopping():
        for directory, child in children.items():
            status = child.poll()
            if status is not None:
                show_exit(directory, status)
                raise RuntimeError("a process exited during startup")
        probes = [(port, path) for port, path in probes if not status_ok(port, path)]
        if not probes:
            return True
        if monotonic() >= deadline:
            pending = ", ".join(f"{HOST}:{port}{path}" for port, path in probes)
            for directory in children:
                print(f"{directory.name} log", file=sys.stderr)
                show_log(directory)
            raise RuntimeError(f"startup timed out waiting for {pending}")
        sleep(0.2)
    return False


def stop(children, grace):
    for child in children:
        child.terminate()
    deadline = monotonic() + grace
    for child in children:
        try:
            child.wait(timeout=max(0, deadline - monotonic()))
        except subprocess.TimeoutExpired:
            print(f"shutdown timed out for PID {child.pid}, sending SIGKILL", file=sys.stderr)
            child.kill()
            child.wait()


def start_caddy(binary, directory, base_port, workers):
    directory.mkdir()
    config = directory / "Caddyfile"
    upstreams = " ".join(f"{HOST}:{port}" for port in workers)
    config.write_text(
        f"""{{
	admin off
	auto_https off
	grace_period 10s
}}

http://{HOST}:{base_port} {{
	bind {HOST}
	reverse_proxy {upstreams} {{
		lb_policy least_conn
		health_uri /healthz
		health_interval 2s
		health_timeout 3s
		health_status 200
	}}
}}
"""
    )
    return start([binary, "run", "--config", str(config), "--adapter", "caddyfile"], directory)


def run(args, directory, stopping):
    curral = executable(args.curral_bin)
    caddy = executable(args.caddy_bin) if args.mode == "caddy" else None
    workers = range(args.base_port + 1, args.base_port + 1 + args.replicas)
    probes = [(port, "/healthz") for port in workers]
    probes += [(port + 10, "/metrics") for port in workers]
    ports = [port for port, _ in probes]
    if caddy:
        ports.append(args.base_port)
    check_ports(ports)

    children = {}
    proxy = None
    try:
        print(f"Run directory: {directory}", flush=True)
        for index, port in enumerate(workers, start=1):
            if stopping():
                return
            node = directory / f"worker-{index}"
            children[node] = start([
                curral, "serve", "--catalog", str(FIXTURE / "catalog.yaml"),
                "--users", str(FIXTURE / "users.yaml"), "--policy", str(FIXTURE / "policy.rego"),
                "--listen", f"{HOST}:{port}", "--metrics-listen", f"{HOST}:{port + 10}",
                "--temp-dir", str(node / "tmp"), "--audit-log", str(node / "audit.jsonl"),
                "--audit-sql", "hash", "--serve-skill", "off",
                "--threads", "1", "--max-concurrency", "8",
                "--shutdown-timeout", "30s", "--shutdown-drain-timeout", "5s",
            ], node)
        if not wait_ready(probes, children, stopping):
            return

        if caddy:
            proxy_dir = directory / "caddy"
            proxy = start_caddy(caddy, proxy_dir, args.base_port, workers)
            if not wait_ready([(args.base_port, "/healthz")],
                              {**children, proxy_dir: proxy}, stopping):
                return
            print(f"Caddy: http://{HOST}:{args.base_port}", flush=True)
        for index, port in enumerate(workers, start=1):
            print(f"Worker {index}: http://{HOST}:{port}  "
                  f"metrics: http://{HOST}:{port + 10}/metrics", flush=True)

        active = dict(children)
        if proxy is not None:
            active[proxy_dir] = proxy
        while not stopping():
            for node, child in list(active.items()):
                status = child.poll()
                if status is not None:
                    show_exit(node, status)
                    del active[node]
            if not children.keys() & active.keys():
                raise RuntimeError("all workers exited")
            sleep(0.5)
    finally:
        # Drain the proxy first while the workers can still finish its requests.
        if proxy is not None:
            stop([proxy], grace=12)
        stop(list(children.values()), grace=40)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mode", choices=("direct", "caddy"), default="direct")
    parser.add_argument("--replicas", type=int, choices=(1, 2, 4, 8), default=1)
    parser.add_argument("--base-port", type=int, default=18080)
    parser.add_argument("--curral-bin", default="curral")
    parser.add_argument("--caddy-bin", default="caddy")
    args = parser.parse_args()
    if not 1024 <= args.base_port <= 65517:
        parser.error("--base-port must be between 1024 and 65517")

    stop_requested = False

    def request_stop(_signum, _frame):
        nonlocal stop_requested
        stop_requested = True

    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(signum, request_stop)
    try:
        with TemporaryDirectory(prefix="curral-scale-") as temporary:
            run(args, Path(temporary).absolute(), lambda: stop_requested)
    except (OSError, RuntimeError) as error:
        print(f"scale: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
