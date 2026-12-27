#!/usr/bin/env python3
"""Exercise two quota coordinators against a private, single-member etcd."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
from http.client import HTTPSConnection
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import ssl
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Barrier
import time

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scale"))
from compare_gateway import certificates, tls
from run import HOST, executable, start, stop


DIST = "etcd-v3.6.5-linux-amd64"
ARCHIVE_SHA = "66bad39ed920f6fc15fd74adcb8bfd38ba9a6412f8c7852d09eb11670e88cac3"
BINARY_SHA = "030b4b2efd1bcc9ab043080c35f7bb68551e962b23efe62e2f2713429bd9e0f2"


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def dependency(root, binary):
    if not binary:
        archive = root / "etcd.tar.gz"
        subprocess.run(["curl", "-q", "-fsS", "--max-time", "90", "-o", archive,
                        f"https://storage.googleapis.com/etcd/v3.6.5/{DIST}.tar.gz"], check=True)
        check(hashlib.sha256(archive.read_bytes()).hexdigest() == ARCHIVE_SHA, "bad etcd archive")
        subprocess.run(["tar", "-xzf", archive, f"{DIST}/etcd"], cwd=root, check=True)
        binary = root / DIST / "etcd"
    binary = binary.resolve(strict=True)
    check(hashlib.sha256(binary.read_bytes()).hexdigest() == BINARY_SHA, "unexpected etcd binary")
    return binary


def ports(count=4):
    with ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(count)]
        for sock in sockets:
            sock.bind((HOST, 0))
        return [sock.getsockname()[1] for sock in sockets]


def client(root, name):
    context = ssl.create_default_context(cafile=root / "ca.pem")
    context.load_cert_chain(root / (name + ".pem"), root / (name + ".key"))
    return context


def wait_for(child, port, context, path=None):
    deadline = time.monotonic() + 15
    while child.poll() is None and time.monotonic() < deadline:
        conn = HTTPSConnection(HOST, port, context=context, timeout=2)
        try:
            conn.connect()
            if not path:
                return
            conn.request("GET", path)
            if conn.getresponse().status == 200:
                return
        except (ConnectionRefusedError, TimeoutError):
            pass
        finally:
            conn.close()
        time.sleep(0.1)
    raise RuntimeError(f"listener {port} unavailable, exit={child.poll()}")


def encode(value):
    return json.dumps(value, separators=(",", ":")).encode()


def gateway(context, epoch):
    revision, user = secrets.token_hex(32), secrets.token_hex(32)

    def rpc(port, op, expected=200, *, lease="", identity=user, shared="", generation=epoch):
        # Field order and zero values are part of quotaDecode's canonical wire format.
        nonce = secrets.token_hex(16)
        admission = dict(user=identity if op == "acquire" else "", actor="",
                         fallback=int(op == "acquire"), key_limit=0)
        data = encode(dict(epoch=generation, revision=revision, nonce=nonce, op=op, lease=lease,
                           admission=admission, group=shared, max=int(bool(shared))))
        conn = HTTPSConnection(HOST, port, context=context, timeout=6)
        try:
            conn.request("POST", "/internal/v1/coordination", data, {"Content-Type": "application/json"})
            response = conn.getresponse()
            body = response.read(2049)
            label = f"{port} {op}"
            allowed = (200, 429) if expected is None else (expected,)
            check(response.status in allowed, f"{label}: expected {allowed}, got {response.status}")
            if response.status != 200:
                check(not body, f"{label}: unexpected error body")
                return
            check(response.getheader("Content-Type") == "application/json", f"{label}: content type")
            if op == "acquire":
                lease = json.loads(body)["lease"]
                check(re.fullmatch("[0-9a-f]{32}", lease), f"{label}: invalid lease")
            check(body == encode(dict(nonce=nonce, lease=lease)), f"{label}: invalid reply")
            return lease
        finally:
            conn.close()

    return rpc


def exercise(context, epoch, a, b, first, restart, store):
    rpc = gateway(context, epoch)
    group = secrets.token_hex(32)
    for port in (a, b):
        rpc(port, "ready")
    barrier = Barrier(2)

    def contend(port):
        barrier.wait(timeout=5)
        return rpc(port, "acquire", None)

    with ThreadPoolExecutor(max_workers=2) as pool:
        winners = [lease for lease in pool.map(contend, (a, b)) if lease]
    check(len(winners) == 1, "expected exactly one concurrent grant")
    rpc(b, "release", lease=winners[0])
    held = rpc(a, "acquire")
    rpc(b, "acquire", 429)
    rpc(b, "inspect", lease=held, shared=group)
    other = secrets.token_hex(32)
    rpc(a, "acquire", 429, identity=other, shared=group)
    first.kill()
    first.wait(timeout=5)
    rpc(b, "ready")
    rpc(b, "acquire", 429)
    restart()
    rpc(a, "ready")
    rpc(a, "acquire", 429)
    stale = secrets.token_hex(16)
    rpc(a, "ready", 409, generation=stale)
    rpc(b, "acquire", 409, generation=stale, identity=other)
    rpc(a, "release", 409, generation=stale, lease=held)
    rpc(b, "acquire", 429)
    rpc(b, "release", lease=held)
    replacement = rpc(a, "acquire", shared=group)
    rpc(b, "release", lease=replacement)
    store.kill()
    store.wait(timeout=5)
    for port in (a, b):
        rpc(port, "ready", 503)
        rpc(port, "acquire", 503)


def identities(root):
    store_dir = root / "store"
    store_dir.mkdir()
    # The scale helper prefixes each SAN list with DNS:. Include IPv4 loopback
    # explicitly for both server verification and etcd's client SAN check.
    local = f"localhost,IP:{HOST}"
    certificates(store_dir, leaves=[("server", local, "serverAuth,clientAuth"),
                                    ("client", local, "clientAuth")])
    certificates(root, leaves=[("gateway", "gateway.test", "clientAuth"),
                               ("a", local, "serverAuth"), ("b", local, "serverAuth")])
    return store_dir


def coordinators(root, curral, endpoint, launch):
    store_dir = root / "store"
    common = [curral, "quota-coordinator", "--etcd-endpoints", endpoint, "--etcd-key", "/lab/quota",
              "--etcd-ca", store_dir / "ca.pem", "--etcd-cert", store_dir / "client.pem",
              "--etcd-key-file", store_dir / "client.key"]

    def initialize():
        return subprocess.run([*common, "--etcd-init"], cwd=root, timeout=15, text=True,
                              env={"HOME": str(root), "TMPDIR": str(root), "PATH": os.defpath},
                              capture_output=True)

    result = initialize()
    check(result.returncode == 0, f"init failed: {result.stderr}")
    check(re.fullmatch("[0-9a-f]{32}\n?", result.stdout), "init must print only the epoch")
    epoch = result.stdout.strip()
    context = client(root, "gateway")

    def coordinator(name, port, directory):
        path = root / directory / "epoch"
        child = launch([*common, "--listen", f"{HOST}:{port}", "--gateway-name", "gateway.test",
                        *tls(root, name), "--epoch-file", path], directory)
        wait_for(child, port, context)
        check(path.read_text().strip() == epoch, f"{directory}: published a different epoch")
        return child

    return context, epoch, coordinator, initialize


def lab(root, curral, etcd, stack):
    store_dir = identities(root)
    client_port, peer_port, a, b = ports()
    endpoint, peer = f"https://{HOST}:{client_port}", f"https://{HOST}:{peer_port}"

    def launch(command, name):
        child = start(command, root / name)
        stack.callback(stop, [child], 6)
        return child

    store = launch([etcd, "--name", "lab", "--data-dir", "data", "--listen-client-urls", endpoint,
                    "--advertise-client-urls", endpoint, "--listen-peer-urls", peer,
                    "--initial-advertise-peer-urls", peer, "--initial-cluster", "lab=" + peer,
                    "--client-cert-auth", "--trusted-ca-file", store_dir / "ca.pem",
                    "--cert-file", store_dir / "server.pem", "--key-file", store_dir / "server.key",
                    "--peer-client-cert-auth", "--peer-trusted-ca-file", store_dir / "ca.pem",
                    "--peer-cert-file", store_dir / "server.pem", "--peer-key-file", store_dir / "server.key"],
                   "etcd-process")
    wait_for(store, client_port, client(store_dir, "client"), "/health")
    context, epoch, coordinator, initialize = coordinators(root, curral, endpoint, launch)
    first = coordinator("a", a, "first")
    coordinator("b", b, "second")
    duplicate = initialize()
    check(duplicate.returncode > 0 and not duplicate.stdout, "duplicate init must fail without an epoch")
    exercise(context, epoch, a, b, first, lambda: coordinator("a", a, "restart"), store)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", required=True, type=executable)
    parser.add_argument("--etcd-bin", type=Path, help="existing pinned Linux amd64 etcd v3.6.5")
    args = parser.parse_args()
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with TemporaryDirectory(prefix="curral-coordination-") as tmp:
        root = Path(tmp).resolve()
        try:
            with ExitStack() as stack:
                lab(root, args.curral_bin, dependency(root, args.etcd_bin), stack)
        except Exception:
            for log in root.glob("*/process.log"):
                print(log.parent.name, log.read_text()[-2000:], file=sys.stderr)
            raise
    print("PASS shared quotas, restart, epoch fencing, release, store outage and cleanup")


if __name__ == "__main__":
    main()
