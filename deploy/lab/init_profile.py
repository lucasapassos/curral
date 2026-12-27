"""Install the generated Kubernetes profile in a fresh, owned lab."""

import base64
import json
import shutil
import ssl
from urllib.request import Request, urlopen

import deployment
from runtime import FIXTURE, LIVE, check, forward, helm, k, name, run


def exercise():
    deployment.seed()
    profile = LIVE / "profile"
    snapshot = LIVE / "snapshot/sales.duckdb"
    check(not deployment.releases() and not profile.exists() and not snapshot.exists(),
          "Use a new LAB_INSTANCE for the profile drill")
    binary = LIVE / "curral"
    run(binary, "init", "--profile", "kubernetes", "--dir", profile)
    config = profile / "config"
    shutil.copyfile(FIXTURE / "ca.pem", config / "ca.pem")
    # Build the two-row snapshot offline with the exact DuckDB build in the Pods.
    source = LIVE / "orders.yaml"
    source.write_text(json.dumps({
        "databases": [{"name": "sales", "path": str(snapshot)}],
        "init_sql": ["CREATE TABLE sales.main.orders (id INTEGER, amount INTEGER)",
                     "INSERT INTO sales.main.orders VALUES (1,25),(2,40)"],
    }))
    run(binary, "check", "--catalog", source, "--users", config / "users.yaml",
        "--policy", config / "policy.rego")
    snapshot.chmod(0o444)
    k("create", "secret", "generic", "curral-profile", "--from-file=" + str(config))
    helm("install", "curral", deployment.CHART, "-f", profile / "values.yaml",
         "--set-string", f"image.tag={name()},operatorImage.tag={name()},config.existingSecret=curral-profile")
    pod = deployment.GATEWAYS[0]
    for component in ("curral-0-batch-0", "curral-0-interactive-0", pod):
        deployment.ready(component)
        args = deployment.obj("pod", component)["spec"]["containers"][0]["args"]
        role = "gateway" if component == pod else "worker"
        check(args[args.index("--config") + 1] == f"/config/{role}.yaml", "Missing service settings")
    context = ssl.create_default_context(cafile=str(config / "ca.pem"))
    password = (profile / ".credentials/reader.password").read_text().strip()
    token = base64.b64encode(f"reader:{password}".encode()).decode()
    with forward(pod, 8443) as (port,):
        query = Request(f"https://localhost:{port}/v1/query",
                        b'{"sql":"SELECT * FROM orders ORDER BY id"}',
                        {"Content-Type": "application/json", "Authorization": f"Basic {token}"})
        with urlopen(query, context=context, timeout=10) as reply:
            rows = json.load(reply)["data"]
    check(rows == [{"id": 1, "amount": 25}, {"id": 2, "amount": 40}], "Unexpected profile query result")
    return {"profile": "kubernetes", "ready_gateways": sorted(deployment.endpoints()),
            "service_files": ["gateway.yaml", "worker.yaml"], "rows": len(rows)}
