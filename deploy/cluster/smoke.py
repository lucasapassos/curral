"""Compare gateway and standalone with the bundled standard-library client.

Run against the Go integration fixture with CURRAL_CLUSTER_PYTHON=1.
For a manual run, supply both fixture URLs and set CURRAL_CLUSTER_KEY
to the delegating key whose subject "partial" reads the protected orders.
"""

import argparse
import os
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "clients" / "python"))
from curral import Client, CurralError


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def inspect(url, token):
    key = Client(url, token=token, timeout=8)
    capabilities = key.capabilities()
    require(capabilities["delegation_required"], "delegation was not required")
    require(not capabilities["docs"]["enabled"], "unexpected docs endpoint")
    client = key.with_identity("partial", kind="user")

    sql = (
        "SELECT id, private_value, $1::BIGINT AS exact, $2::INTEGER AS missing "
        "FROM orders ORDER BY id"
    )
    params = [9007199254740993, None]
    rows = list(client.iter_rows(sql, params, database="sales"))
    require(
        rows == [{"id": 1, "private_value": None, "exact": params[0], "missing": None}],
        f"unexpected protected rows {rows!r}",
    )
    databases = client.databases()
    require([entry["name"] for entry in databases] == ["sales"], "database visibility differs")
    schema = client.schema(database="sales", schema="main", table="orders")
    require(len(schema["tables"]) == 1, "filtered schema did not return one table")
    table = schema["tables"][0]
    require(table["name"] == "orders" and table["row_filtered"], "missing row filter flag")
    require(
        any(col["name"] == "private_value" and col.get("masked") for col in table["columns"]),
        "missing column mask flag",
    )

    allowed = client.dry_run("SELECT id FROM orders")
    denied = client.dry_run("SELECT id FROM vault.main.secret_records")
    require(allowed["dry_run"] and allowed["decision"] == "allow", "read dry run failed")
    require(denied["dry_run"] and denied["decision"] == "deny", "hidden read dry run succeeded")
    require(
        len(allowed["policy_sha256"]) == 64
        and allowed["policy_sha256"] == denied["policy_sha256"],
        "dry runs lack the same policy hash",
    )
    try:
        list(key.iter_rows("SELECT id FROM orders"))
    except CurralError as err:
        require(err.status == 403 and err.request_id, "unexpected missing-context error")
    else:
        raise RuntimeError("delegating key ran a query without its identity")
    return rows, databases, schema, allowed, denied


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("gateway_url")
    parser.add_argument("standalone_url")
    args = parser.parse_args()
    token = os.environ.get("CURRAL_CLUSTER_KEY")
    if not token:
        parser.error("set CURRAL_CLUSTER_KEY to the delegating fixture key")
    require(
        inspect(args.gateway_url, token) == inspect(args.standalone_url, token),
        "gateway and standalone results differ",
    )
    print("Gateway and standalone Python client checks passed.")


if __name__ == "__main__":
    main()
