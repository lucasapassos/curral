"""Rehearse a snapshot revision change and rollback using the local Iceberg publication."""

from base64 import b64encode
import hashlib
import json
from pathlib import Path
import time

from deployment import GATEWAYS, clients, deploy, uninstall, validate
from drills import fingerprint
from runtime import FIXTURE, LIVE, check, forward, k, run
from smoke import lookup


def replace_config(catalog, policy):
    patch = {"data": {name: b64encode(body.encode()).decode() for name, body in
                      (("catalog.yaml", catalog), ("policy.rego", policy))}}
    k("patch", "secret", "curral-config", "--type=merge", "--patch-file=/dev/stdin",
      data=json.dumps(patch))


def rehearse():
    result_path = LIVE / "storage/result.json"
    check(result_path.is_file(), "Run make lab-storage first")
    report = json.loads(result_path.read_text())
    check(report.get("status") == "ok", "Storage did not pass")
    publication = report["publication"]
    source = Path(publication["path"])
    check(source.parent == result_path.parent and not source.is_symlink()
          and source.name == f"sales-{publication['sha256']}.duckdb", "Unexpected snapshot path")
    stats = report["iceberg"]["snapshots"][-1]["queries"]
    directory = FIXTURE / "curral-config"
    catalog = (directory / "catalog.yaml").read_text()
    policy = (directory / "policy.rego").read_text()
    expanded = catalog.replace("default: scale", """  - name: sales
    path: "/data/sales.duckdb"
    options: { READ_ONLY: true }
default: scale""")
    allow_sales = policy.replace('input.tables == ["scale.main.samples"]',
                                 'input.tables in {["scale.main.samples"], ["sales.main.orders"]}')
    check(expanded != catalog and allow_sales != policy, "Unexpected base fixture")
    validate()
    original = fingerprint()
    staged = LIVE / "sales.draft"
    snapshot = LIVE / "snapshot/sales.duckdb"
    run("cp", "--reflink=auto", source, staged, timeout=1800)
    with staged.open("rb") as stream:
        check(hashlib.file_digest(stream, "sha256").hexdigest() == publication["sha256"],
              "Materialized snapshot digest mismatch")
    staged.chmod(0o444)
    started = time.monotonic()
    uninstall()
    staged.replace(snapshot)
    replace_config(expanded, allow_sales)
    deploy()
    ready_seconds = time.monotonic() - started
    try:
        for pod in GATEWAYS:
            with forward(pod, 8443) as (port,):
                lookup(clients(), port, "interactive", sql="SELECT count(*) AS n FROM sales.main.orders",
                       expected=stats["rows"])
                lookup(clients(), port, "batch-b",
                       sql="SELECT CAST(sum(amount_cents) AS BIGINT) AS n FROM sales.main.orders",
                       expected=stats["amount_cents"])
    finally:
        # Return to the original policy and snapshot under another fresh epoch.
        rollback = time.monotonic()
        uninstall()
        replace_config(catalog, policy)
        snapshot.unlink()
        deploy()
    check(fingerprint() == original, "Audit history missing after snapshot change")
    return {"rows": stats["rows"], "verified_sales_queries": 4, "bytes": publication["bytes"],
            "upgrade_s": round(ready_seconds, 3), "rollback_s": round(time.monotonic() - rollback, 3),
            "audit_prefix_preserved": True}
