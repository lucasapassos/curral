"""Local CA issuance, forced reissuance and a managed public TLS rollout."""

from base64 import b64decode
import json
import secrets
import socket
import ssl
import time

from deployment import GATEWAYS, apply, clients, idle, obj, validate
from drills import cycle_gateways
from runtime import (BIN, CM_IMAGES, FIXTURE, LIVE, NS, check, forward, k, load_image,
                     run, until)


def manager():
    if not (LIVE / "cert-images").exists():
        for image in CM_IMAGES:
            run("podman", "pull", "--policy=missing", image)
            load_image(image)
        (LIVE / "cert-images").touch()
    run("kubectl", "apply", "--server-side", "-f", BIN / "cert-manager.yaml")
    run("kubectl", "-n", "cert-manager", "wait", "--for=condition=Available", "deploy", "--all",
        "--timeout=120s")


def issue(kind, name, spec):
    resource = {"apiVersion": "cert-manager.io/v1", "kind": kind, "metadata": {"name": name},
                "spec": spec}
    # The webhook may need a few seconds to publish its CA after startup.
    for attempt in range(6):
        try:
            apply(resource)
            break
        except RuntimeError:
            if attempt == 5:
                raise
            time.sleep(2)
    k("wait", "--for=condition=Ready", f"{kind.lower()}/{name}", "--timeout=90s")


def leaf():
    return obj("secret", "lab-ingress")["data"]


def service_queries():
    # Use the Service DNS and verify its SAN. Never put a token in kubectl arguments.
    probe = """
from http.client import HTTPSConnection
import json, ssl, sys
ca, token = json.load(sys.stdin)
ctx = ssl.create_default_context(cadata=ca)
for _ in range(6):
    client = HTTPSConnection("curral", 8443, context=ctx, timeout=6)
    client.request("POST", "/v1/query", json.dumps({"sql": "SELECT amount AS n FROM scale.main.samples WHERE id=7", "format": "json"}),
                   {"Authorization": "Bearer " + token, "Content-Type": "application/json"})
    r = client.getresponse()
    if r.status != 200 or json.loads(r.read()).get("data") != [{"n": 7}]:
        raise SystemExit("Service check failed")
    client.close()
"""
    k("exec", "-i", GATEWAYS[0], "-c", "operator", "--", "python3", "-IB", "-c", probe,
      data=json.dumps([(FIXTURE / "ca.pem").read_text(), clients().keys["interactive"]]))


def rotate():
    manager()
    issue("Issuer", "bootstrap", {"selfSigned": {}})
    issue("Certificate", "lab-root", {"isCA": True, "commonName": "Curral lab",
          "secretName": "lab-root", "issuerRef": {"name": "bootstrap"}})
    issue("Issuer", "lab", {"ca": {"secretName": "lab-root"}})
    config = {"secretName": "lab-ingress", "issuerRef": {"name": "lab"},
              "privateKey": {"rotationPolicy": "Always"}, "duration": "24h",
              "dnsNames": ["localhost", "curral", f"curral.{NS}.svc.cluster.local"]}
    if not k("get", "certificate", "lab-ingress", "--ignore-not-found", "-o", "name"):
        issue("Certificate", "lab-ingress", config)
    old = leaf()
    config["dnsNames"].append("rotate-" + secrets.token_hex(4) + ".invalid")
    issue("Certificate", "lab-ingress", config)
    until(lambda: leaf()["tls.crt"] != old["tls.crt"], "new certificate")
    new = leaf()
    check(new["tls.key"] != old["tls.key"], "Private key did not rotate")
    idle()
    # The fixture client trusts the mTLS CA and the new frontend CA.
    (FIXTURE / "ca.pem").write_bytes((FIXTURE / "curral-config/ca.pem").read_bytes()
                                    + b64decode(new["ca.crt"]))
    for i in (0, 1):
        patch = {"data": {"public.pem": new["tls.crt"], "public.key": new["tls.key"]}}
        k("patch", "secret", f"curral-{i}-gateway", "--type=merge", "--patch-file=/dev/stdin",
          data=json.dumps(patch))
    cycle_gateways()
    expected = ssl.PEM_cert_to_DER_cert(b64decode(new["tls.crt"]).decode())
    for pod in GATEWAYS:
        with forward(pod, 8443) as (port,), socket.create_connection(("127.0.0.1", port), 8) as raw:
            with clients().context.wrap_socket(raw, server_hostname="localhost") as conn:
                check(conn.getpeercert(binary_form=True) == expected, "Stale leaf certificate")
    service_queries()
    return {"new_key": True, "gateways_serving_new_leaf": 2, "service_queries": 6, **validate()}
