#!/usr/bin/env python3
"""Crash and restore a private three-member etcd quorum under two quota coordinators."""

import argparse
from http.client import HTTPException, HTTPSConnection
import json
import os
from pathlib import Path
import secrets
import signal
import sys
from tempfile import TemporaryDirectory
import time
from typing import NamedTuple

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from coordination.run import (DIST, HOST, check, client, coordinators, dependency,
                              executable, gateway, identities, ports, start, stop, wait_for)


class Status(NamedTuple):
    cluster: int
    member: int
    leader: int
    term: int


def status(port, context):
    conn = HTTPSConnection(HOST, port, context=context, timeout=2)
    try:
        conn.request("POST", "/v3/maintenance/status", b"{}", {"Content-Type": "application/json"})
        response = conn.getresponse()
        if response.status != 200:
            raise OSError(f"etcd status returned HTTP {response.status}")
        body = json.loads(response.read(8192))
        header = body["header"]
        return Status(int(header["cluster_id"]), int(header["member_id"]),
                      int(body.get("leader", 0)), int(body.get("raftTerm", header.get("raft_term", 0))))
    finally:
        conn.close()


def consensus(samples, previous_term):
    """Return leader name and term only on agreement, or (None, term) for a lone voter."""
    leaders = {row.leader for row in samples.values()}
    terms = {row.term for row in samples.values()}
    if len(leaders) != 1 or len(terms) != 1:
        return None
    leader, term = leaders.pop(), terms.pop()
    if len(samples) == 1:
        return (None, term) if leader == 0 else None
    if term > previous_term and leader:
        for name, row in samples.items():
            if row.member == leader:
                return name, term
    return None


def crash(child):
    check(child.poll() is None, "process exited before fault injection")
    child.kill()
    check(child.wait(timeout=5) == -signal.SIGKILL, "unexpected exit during crash")


def drill(root, curral, etcd, children):
    store = identities(root)
    context = client(store, "client")
    names = ("kv1", "kv2", "kv3")
    *listeners, a, b = ports(8)
    clients = dict(zip(names, listeners[:3]))
    peers = dict(zip(names, listeners[3:]))
    cluster = ",".join(f"{n}=https://{HOST}:{peers[n]}" for n in names)
    token = secrets.token_hex(16)
    live, members = {}, {}

    def launch(command, directory):
        child = start(command, root / directory)
        children.append(child)
        return child

    def member(name, restart=False):
        endpoint = f"https://{HOST}:{clients[name]}"
        peer = f"https://{HOST}:{peers[name]}"
        data = root / (name + "-data")
        if restart:
            check((data / "member" / "wal").is_dir(), "missing original WAL")
        live[name] = launch([
            etcd, "--name", name, "--data-dir", data, "--initial-cluster", cluster,
            "--initial-cluster-token", token, "--listen-client-urls", endpoint,
            "--advertise-client-urls", endpoint, "--listen-peer-urls", peer,
            "--initial-advertise-peer-urls", peer, "--client-cert-auth",
            "--trusted-ca-file", store / "ca.pem", "--cert-file", store / "server.pem",
            "--key-file", store / "server.key", "--peer-client-cert-auth",
            "--peer-trusted-ca-file", store / "ca.pem", "--peer-cert-file", store / "server.pem",
            "--peer-key-file", store / "server.key",
        ], name + ("-restart" if restart else ""))

    def election(previous_term=0):
        deadline = time.monotonic() + 25
        last = None
        while time.monotonic() < deadline:
            for name, child in live.items():
                check(child.poll() is None, f"{name} exited during election")
            try:
                samples = {n: status(clients[n], context) for n in live}
            except (HTTPException, OSError) as error:
                last = error
            else:
                last = samples
                for name, row in samples.items():
                    identity = (row.cluster, row.member)
                    check(row.cluster and row.member and identity == members.setdefault(name, identity),
                          "invalid or changed etcd identity")
                check(len({c for c, _ in members.values()}) == 1 and
                      len(set(members.values())) == len(members), "invalid etcd membership")
                agreed = consensus(samples, previous_term)
                if agreed:
                    if len(live) > 1:
                        for name, child in live.items():
                            wait_for(child, clients[name], context, "/health")
                    return agreed
            time.sleep(0.15)
        raise RuntimeError(f"etcd election did not converge: {last}")

    for name in names:
        member(name)
    leader, term = election()
    endpoints = ",".join(f"https://{HOST}:{port}" for port in clients.values())
    gateway_context, epoch, coordinator, _ = coordinators(root, curral, endpoints, launch)
    first = coordinator("a", a, "first")
    coordinator("b", b, "second")
    rpc = gateway(gateway_context, epoch)
    spare = secrets.token_hex(32)
    group = secrets.token_hex(32)
    held = rpc(a, "acquire")
    rpc(b, "inspect", lease=held, shared=group)

    def check_capacity():
        for port in (a, b):
            rpc(port, "ready")
            rpc(port, "acquire", 429)
            rpc(port, "acquire", 429, identity=spare, shared=group)
        probe = rpc(b, "acquire", identity=spare)
        rpc(a, "release", lease=probe)

    check_capacity()
    crash(live.pop(leader))
    successor, next_term = election(term)
    check_capacity()
    crash(live.pop(successor))
    election()  # The last voter must still answer status and report no leader.
    for port in (a, b):
        rpc(port, "ready", 503)
        rpc(port, "acquire", 503, identity=spare)
    election()

    member(successor, restart=True)
    recovered, recovery_term = election(next_term)
    check_capacity()
    member(leader, restart=True)
    final, final_term = election(recovery_term - 1)
    crash(first)
    coordinator("a", a, "replacement")
    check_capacity()
    rpc(a, "release", 409, generation=secrets.token_hex(16), lease=held)
    rpc(b, "acquire", 429)
    rpc(b, "release", lease=held)
    replacement = rpc(a, "acquire", shared=group)
    rpc(b, "release", lease=replacement)
    return {
        "status": "ok", "etcd": DIST, "members": len(members), "coordinators": 2,
        "initial": {"leader": leader, "term": term},
        "reelection": {"leader": successor, "term": next_term},
        "quorum_loss": {"live_members": 1, "ready": [503, 503], "acquire": [503, 503]},
        "recovered": {"leader": recovered, "term": recovery_term},
        "restored": {"leader": final, "term": final_term},
        "epoch_preserved": True, "lease_preserved": True, "coordinator_restarted": True,
        "stale_release": 409, "reacquired": True,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--curral-bin", required=True, type=executable)
    parser.add_argument("--etcd-bin", type=Path, help="existing pinned Linux amd64 etcd v3.6.5")
    parser.add_argument("--output", type=Path, required=True, help="success report JSON path")
    parser.add_argument("--timeout", type=int, default=180, help="overall seconds including download")
    args = parser.parse_args()
    if args.timeout <= 0:
        parser.error("--timeout must be positive")

    def expired(*_):
        raise RuntimeError("quorum drill timed out")

    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    signal.signal(signal.SIGALRM, expired)
    with TemporaryDirectory(prefix="curral-quorum-") as tmp:
        root = Path(tmp).resolve()
        children = []
        signal.alarm(args.timeout)
        try:
            report = drill(root, args.curral_bin, dependency(root, args.etcd_bin), children)
        finally:
            signal.alarm(0)
            stop(children, 20)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(report, indent=2) + "\n")
    print("PASS etcd re-election, quorum loss, recovery and coordinator restart")


if __name__ == "__main__":
    main()
