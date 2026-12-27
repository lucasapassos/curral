"""Exercise operator privileges, connectivity and rejection of the wrong worker SAN."""

from base64 import b64encode
import json
import os
import socket
import subprocess
import time

from deployment import GATEWAYS, clients, endpoints, idle, obj, validate
from drills import baseline, restart
from failures import memory_profile
from runtime import FIXTURE, NS, check, forward, k, until
from smoke import lookup


def access(*, partition=False):
    memory_profile()
    baseline()
    validate()
    idle()
    for index in range(2):
        account = f"--as=system:serviceaccount:{NS}:curral-{index}-gateway"
        for verb, resource, expected in (
            ("get", "secrets", "no"),
            ("update", f"statefulsets.apps/curral-{index}-batch", "yes"),
            ("update", f"statefulsets.apps/curral-{1-index}-batch", "no"),
        ):
            flags = ["--subresource=scale"] if verb == "update" else []
            result = subprocess.run(["kubectl", "--context", os.environ["LAB_CONTEXT"], "-n", NS,
                                     "auth", "can-i", verb, resource, *flags, account],
                                    capture_output=True, text=True, timeout=20)
            check(result.stdout.strip() == expected and result.returncode == int(expected == "no"),
                  f"Unexpected authorization for {account} on {resource}")

    pool, pod = "curral-0-interactive", "curral-0-interactive-0"
    network = {"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
               "metadata": {"name": "lab-isolate"},
               "spec": {"podSelector": {"matchLabels": {"app": pool}}, "policyTypes": ["Ingress"]}}
    address = obj("pod", pod)["status"]["podIP"]

    def reachable():
        # Probe a new socket. A persistent mTLS connection can survive policy changes.
        return k("exec", GATEWAYS[0], "-c", "operator", "--", "python3", "-c",
                 "import socket,sys\ns=socket.socket()\ns.settimeout(2)\n"
                 "print(s.connect_ex((sys.argv[1],9443)))", address) == "0"

    check(reachable(), "Missing baseline worker connectivity")
    old_uid = obj("pod", GATEWAYS[0])["metadata"]["uid"]
    # Exclusive creation avoids replacing or deleting an earlier policy.
    k("create", "-f", "-", data=json.dumps(network))
    try:
        end = time.monotonic() + 25
        while time.monotonic() < end and endpoints() != {GATEWAYS[1]}:
            time.sleep(1)
        withdrawn = endpoints() == {GATEWAYS[1]}
        isolated = not reachable()
        # Confirm whether existing gateway connections still serve queries.
        # A separate TLS client connects directly to the affected gateway.
        with forward(GATEWAYS[0], 8443) as (port,):
            probe_status = lookup(clients(), port, "interactive", (200, 503))
        with forward(GATEWAYS[1], 8443) as (port,):
            lookup(clients(), port, "interactive")
        if partition:
            check(isolated, "CNI did not block a new connection to the worker")
            # Close existing transports. Do not wait for this Pod to become
            # Ready before removing the policy that denies worker access.
            k("delete", "pod", GATEWAYS[0], "--wait")
            until(lambda: k("get", "pod", GATEWAYS[0], "--ignore-not-found", "-o",
                            "jsonpath={.metadata.uid}") not in ("", old_uid), "fresh gateway")
            k("wait", "--for=jsonpath={.status.phase}=Running", "pod/" + GATEWAYS[0], "--timeout=60s")
            until(lambda: endpoints() == {GATEWAYS[1]}, "isolated endpoint removed")
            def tls_ready():
                # Running precedes the HTTPS listener. Never resend a query.
                try:
                    with forward(GATEWAYS[0], 8443) as (port,), socket.create_connection(
                            ("127.0.0.1", port), timeout=4) as conn:
                        with clients().context.wrap_socket(conn, server_hostname="localhost"):
                            return True
                except OSError:
                    return False

            until(tls_ready, "new isolated TLS listener", 45)
            with forward(GATEWAYS[0], 8443) as (port,):
                lookup(clients(), port, "interactive", 503)
            with forward(GATEWAYS[1], 8443) as (port,):
                lookup(clients(), port, "interactive")
    finally:
        k("delete", "networkpolicy", "lab-isolate", "--ignore-not-found")
    until(reachable, "network policy removal", 30)
    restored = validate()
    if partition:
        return {"new_tcp_blocked": isolated, "initial_status": probe_status,
                "initial_withdrawal": withdrawn, "fresh_gateway_status": 503,
                "healthy_gateway_status": 200, **restored}

    def keypair(source):
        data = {f"{pod}.{ext}": b64encode(source.with_suffix("." + ext).read_bytes()).decode()
                for ext in ("key", "pem")}
        k("patch", "secret", pool, "--type=merge", "--patch-file=/dev/stdin",
          data=json.dumps({"data": data}))

    try:
        # The disposable public fixture leaf is valid for localhost only.
        keypair(FIXTURE / "public")
        restart(pod)
        until(lambda: endpoints() == {GATEWAYS[1]}, "bad SAN rejection", 40)
        with forward(GATEWAYS[0], 8443) as (port,):
            lookup(clients(), port, "interactive", 503)
        with forward(GATEWAYS[1], 8443) as (port,):
            lookup(clients(), port, "interactive")
    finally:
        keypair(FIXTURE / pool / pod)
        restart(pod)
    return {"rbac_checks": 6, "incorrect_san_status": 503,
            "network_policy_isolation_observed": isolated,
            "network_policy_query_status": probe_status,
            "network_policy_endpoint_withdrawn": withdrawn, **validate()}
