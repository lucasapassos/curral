"""Exercise fresh profiles on loopback with ephemeral credentials and data."""

import argparse
import base64
from contextlib import contextmanager
import json
from pathlib import Path
import shutil
import socket
import ssl
import subprocess
import tempfile
import time
from urllib.error import URLError
from urllib.request import Request, urlopen

import duckdb
import jsonschema
import yaml


ROOT = Path(__file__).resolve().parents[1]


def validate(path, schema):
    spec = json.loads((ROOT / "schemas" / f"{schema}.schema.json").read_text())
    jsonschema.Draft202012Validator.check_schema(spec)
    jsonschema.Draft202012Validator(spec).validate(yaml.safe_load(path.read_text()))


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def certificates(work, gateway, worker):
    def openssl(*args):
        subprocess.run(["openssl", *args], cwd=work, check=True, stderr=subprocess.PIPE)

    openssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
            "-nodes", "-days", "1", "-subj", "/CN=test CA", "-keyout", "ca.key",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign",
            "-addext", "subjectKeyIdentifier=hash", "-out", "ca.pem")
    for node in (gateway, worker):
        (node / "tls").mkdir()
        shutil.copy(work / "ca.pem", node / "tls")
    for name, dns, node in (("gateway", "gateway.test", gateway),
                            ("public", "localhost", gateway), ("a", "localhost", worker)):
        openssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
                "-nodes", "-subj", f"/CN={dns}", "-keyout", node / "tls" / f"{name}.key",
                "-out", "req.pem")
        usage = "clientAuth" if name == "gateway" else "serverAuth"
        (work / "ext").write_text(
            f"subjectAltName=DNS:{dns}\nbasicConstraints=critical,CA:FALSE\nextendedKeyUsage={usage}\n"
            "keyUsage=critical,digitalSignature\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\n"
        )
        openssl("x509", "-req", "-in", "req.pem", "-CA", "ca.pem", "-CAkey", "ca.key",
                "-CAcreateserial", "-days", "1", "-extfile", "ext", "-out", node / "tls" / f"{name}.pem")
    return ssl.create_default_context(cafile=str(work / "ca.pem"))


@contextmanager
def running(binary, mode, node, address):
    args = ["--config", node / "curral.yaml", "--listen", f"127.0.0.1:{address}"]
    subprocess.run([binary, "doctor", *args], check=True)
    with subprocess.Popen([binary, mode, *args], stdout=subprocess.DEVNULL) as proc:
        try:
            yield proc
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    raise


def exercise(proc, node, address, context=None, username="reader"):
    url = f"{'https' if context else 'http'}://localhost:{address}"
    password = (node / ".credentials/reader.password").read_text().strip()
    token = base64.b64encode(f"{username}:{password}".encode()).decode()
    headers = {"Authorization": f"Basic {token}", "Content-Type": "application/json"}
    for _ in range(150):
        if proc.poll() is not None:
            raise RuntimeError("service exited before readiness")
        try:
            with urlopen(url + ("/readyz" if context else "/healthz"), timeout=2, context=context):
                break
        except URLError as exc:
            if isinstance(exc.reason, ssl.SSLCertVerificationError):
                raise
            time.sleep(0.1)
    else:
        raise RuntimeError("service was not ready within the deadline")
    payload = {"sql": "SELECT * FROM orders ORDER BY id"}
    path = "/v1/query"
    if username == "chat":
        path = "/mcp"
        payload = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                   "params": {"name": "curral_query", "arguments": payload}}
    query = Request(url + path, json.dumps(payload).encode(), headers)
    with urlopen(query, context=context, timeout=5) as response:
        result = json.load(response)
    if path == "/mcp":
        if result["result"].get("isError"):
            raise RuntimeError("gateway MCP query failed")
        result = json.loads(result["result"]["content"][0]["text"])
    if result["data"] != [{"id": 1, "amount": 25}, {"id": 2, "amount": 40}]:
        raise RuntimeError("wrong SQL result")
    if context is None:
        with urlopen(Request(url + "/v1/docs", headers=headers), timeout=5) as response:
            json.load(response)


def main(binary, work):
    standalone, gateway, worker, kube = (work / p for p in ("standalone", "gateway", "worker", "kubernetes"))
    for node in (standalone, gateway, worker, kube):
        subprocess.run([binary, "init", "--dir", node, "--profile", node.name], check=True)
        if node != kube:
            validate(node / "curral.yaml", "curral")
        base = node / "config" if node == kube else node
        validate(base / "catalog.yaml", "catalog")
        if node != worker:
            validate(base / "users.yaml", "users")
    for mode in ("worker", "gateway"):
        validate(kube / "config" / f"{mode}.yaml", "curral")
    for addon in ("agent", "documents"):
        validate(standalone / "addons" / f"{addon}.yaml", addon)
    standalone_yaml = standalone / "curral.yaml"
    settings = yaml.safe_load(standalone_yaml.read_text())
    settings["addons"]["documents"]["enabled"] = True
    standalone_yaml.write_text(yaml.safe_dump(settings))
    address = port()
    with running(binary, "serve", standalone, address) as proc:
        exercise(proc, standalone, address)
    # Isolated, short-lived test identities on loopback. Exercise all four
    # classes with the single generated credential before tearing down.
    users_path = gateway / "users.yaml"
    users = yaml.safe_load(users_path.read_text())
    cases = {"reader": "dashboard", "loader": "etl", "chat": "agent", "guest": "default"}
    for name in ("loader", "chat", "guest"):
        users["users"].append(dict(users["users"][0], name=name))
    users_path.write_text(yaml.safe_dump(users))
    shutil.copy(users_path, worker)
    path = gateway / "curral.yaml"
    settings = yaml.safe_load(path.read_text())
    settings["gateway"]["mcp"] = True
    workloads = settings["gateway"]["workloads"]
    workloads["etl"] = dict(slots=1, principals=["basic:loader"])
    workloads["agents"] = dict(slots=1, principals=["basic:chat"])
    path.write_text(yaml.safe_dump(settings))
    validate(path, "curral")
    path = worker / "curral.yaml"
    settings = yaml.safe_load(path.read_text())
    settings["limits"]["maxConcurrency"] = 4
    path.write_text(yaml.safe_dump(settings))
    snapshot = work / "sales.duckdb"
    with duckdb.connect(str(snapshot)) as db:
        db.execute("CREATE TABLE orders AS SELECT * FROM (VALUES (1,25),(2,40)) t(id,amount)")
    snapshot.chmod(0o400)
    for node in (gateway, worker):
        path = node / "catalog.yaml"
        path.write_text(path.read_text().replace("/srv/snapshots/sales.duckdb", str(snapshot)))
    context = certificates(work, gateway, worker)
    worker_port = port()
    inventory = gateway / "cluster/workers.json"
    inventory.write_text(inventory.read_text().replace(":9441", f":{worker_port}"))
    validate(inventory, "workers")
    with running(binary, "worker", worker, worker_port):
        address = port()
        with running(binary, "gateway", gateway, address) as proc:
            for name in cases:
                exercise(proc, gateway, address, context, name)
    events = (gateway / "gateway.jsonl").read_text().splitlines()
    observed = [json.loads(event).get("workload_class") for event in events]
    if [c for c in observed if c] != list(cases.values()):
        raise RuntimeError(f"unexpected workload admissions in audit: {observed}")
    print("OK: generated profiles, schemas, semantic documents, authenticated SQL, MCP, mTLS and workload audit")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    with tempfile.TemporaryDirectory(prefix="curral-init-") as tmp:
        main(parser.parse_args().binary.resolve(), Path(tmp))
