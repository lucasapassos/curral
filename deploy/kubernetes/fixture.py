#!/usr/bin/env python3
"""Prepare private one-day TLS fixtures for the two-gateway Kubernetes lab."""

import argparse
from pathlib import Path
import re
import shutil
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scale"))
from compare_gateway import certificates, snapshot
from mixed_gateway import fixture_users
from run import FIXTURE, executable


def prepare(args):
    root = args.directory.resolve()
    root.mkdir(mode=0o700)
    args.curral_bin = executable(args.curral_bin)
    ns = args.namespace
    groups = {"curral-quota": [("quota", f"curral-quota.{ns}.svc.cluster.local", "serverAuth")]}
    for i in range(2):
        for cls in ("batch", "interactive"):
            name = f"curral-{i}-{cls}"
            groups[name] = [(f"{name}-{j}", f"{name}-{j}.{name}.{ns}.svc.cluster.local", "serverAuth")
                            for j in range(2)]
    certificates(root, leaves=[("gateway", "curral-gateway", "clientAuth"), ("public", "localhost", "serverAuth"),
                               *((f"peer{i}", f"curral-{i}-gateway.{ns}.svc.cluster.local", "serverAuth") for i in range(2)),
                               *(leaf for leaves in groups.values() for leaf in leaves)])
    for name, leaves in groups.items():
        folder = root / name
        folder.mkdir()
        for key, _, _ in leaves:
            for ext in (".pem", ".key"):
                (root / (key + ext)).rename(folder / (key + ext))
    shutil.copyfile(root / "ca.pem", root / "curral-quota/ca.pem")
    for i in range(2):
        folder = root / f"curral-{i}-gateway"
        folder.mkdir()
        for ext in (".pem", ".key"):
            (root / f"peer{i}{ext}").rename(folder / ("peer" + ext))
        for key in ("gateway", "public"):
            for ext in (".pem", ".key"):
                shutil.copyfile(root / (key + ext), folder / (key + ext))
    snapshot(args, root)
    config = root / "curral-config"
    config.mkdir()
    (config / "catalog.yaml").write_text((root / "catalog.yaml").read_text().replace(str(root), "/data"))
    users, keys = fixture_users(root)
    users.rename(config / "users.yaml")
    for name, value in keys.items():
        token = root / (name + ".token")
        token.write_text(value)
        token.chmod(0o600)
    shutil.copyfile(root / "ca.pem", config / "ca.pem")
    shutil.copyfile(FIXTURE / "policy.rego", config / "policy.rego")
    (config / "pools.rego").write_text('package curral\nimport rego.v1\n'
                                      'default pool := "batch"\npool := "interactive" if input.user == "interactive"\n')


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", required=True, type=Path)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--curral-bin", default="curral")
    options = parser.parse_args()
    if not re.fullmatch("[a-z][a-z0-9-]{0,18}[a-z0-9]", options.namespace):
        parser.error("use a short DNS label for the lab namespace")
    prepare(options)
