"""Compare complete Helm manifests against the reference renderer offline."""

import json
import os
from pathlib import Path
import subprocess
import sys
import unittest

import yaml


CHART = Path(__file__).resolve().parent
RENDER = CHART.parents[1] / "deploy/kubernetes/render.py"
HELM = os.environ.get("HELM", "helm")
NS = "curral-check"
EPOCH = "0123456789abcdef" * 2


ETCD = dict(backend="etcd", replicas=2, epoch=EPOCH, etcdKey="/curral/check",
            etcdEndpoints="https://one.test:2379,https://two.test:2379", etcdSecret="quota-etcd")
CERTS = dict(enabled=True, internalIssuer="private", publicIssuer="public", publicDNSName="sql.test")


def render(values):
    return subprocess.run([HELM, "template", "arbitrary-name", CHART, "-n", NS, "-f", "-"],
                          input=json.dumps(values).encode(), capture_output=True)


def ordered(resources):
    return sorted(resources, key=lambda r: (r["kind"], r["metadata"]["name"]))


class Chart(unittest.TestCase):
    def test_parity(self):
        cases = [
            ({}, []),
            ({"gateway": {"mcp": True}}, ["--mcp"]),
            ({"gateway": {"flightPort": 31337}}, ["--flight-port", "31337"]),
            ({"gateway": {"replicas": 2, "flightPort": 32000, "mcp": True}, "quota": {"epoch": EPOCH}},
             ["--gateways", "2", "--epoch", EPOCH, "--flight-port", "32000", "--mcp"]),
            ({"workers": {"interactive": {"min": 1, "max": 4, "autoscaling": {"min": 2, "max": 3}},
                          "batch": {"min": 2, "autoscaling": {"enabled": False, "max": 8}}}},
             ["--interactive-warm", "1", "--interactive-max", "3", "--batch-warm", "1", "--batch-max", "2"]),
            ({"quota": {"only": True}}, ["--quota-only"]),
            ({"fixture": True, "hold": True, "workers": {"batch": {"min": 2}}},
             ["--fixture", "--hold", "--batch-warm", "1"]),
            ({"gateway": {"replicas": 2}, "quota": {"epoch": EPOCH},
              "domain": "custom.test", "predictive": True, "forecastBudget": 60,
              "userLimit": 128, "workers": {"interactive": {"min": 2, "max": 3}, "batch": {"max": 1}}},
             ["--gateways", "2", "--epoch", EPOCH, "--domain", "custom.test", "--predictive",
              "--forecast-budget", "60", "--user-limit", "128", "--interactive-max", "3",
              "--interactive-warm", "1", "--batch-max", "1"]),
            ({"gateway": {"replicas": 2}, "quota": {"epoch": EPOCH}, "fixture": True,
              "workers": {"interactive": {"max": 32}, "batch": {"max": 32}}},
             ["--gateways", "2", "--epoch", EPOCH, "--fixture", "--interactive-max", "32", "--batch-max", "32"]),
        ]
        for values, flags in cases:
            with self.subTest(flags=flags):
                expected = subprocess.check_output([
                    sys.executable, RENDER, "--namespace", NS, "--image", "localhost/curral:lab",
                    "--operator-image", "localhost/curral-operator:lab", *flags])
                actual = render(values)
                actual.check_returncode()
                self.assertEqual(ordered(json.loads(expected)["items"]), ordered(yaml.safe_load_all(actual.stdout)))

    def test_profile(self):
        resources = {"requests": {"cpu": "750m", "memory": "1Gi", "ephemeral-storage": "3Gi"},
                     "limits": {"cpu": "2", "memory": "2Gi", "ephemeral-storage": "4Gi"}}
        result = render(dict(
            config=dict(existingSecret="analytics", serviceFiles=True, policyData=["roles.yaml", "rules.json"]),
            queryTimeout="2m", snapshot=dict(claimName="archive"), audit=dict(size="8Gi"),
            quota=ETCD, certManager=CERTS,
            gateway=dict(replicas=2, queue=dict(perClass=12, perIdentity=2, timeout="750ms"),
                         resources=dict(requests=dict(cpu="250m"))),
            workers=dict(batch=dict(resources=resources, concurrency=3, tmpSize="2500Mi",
                                    engine=dict(threads=2, memoryMiB=512, tempMiB=2048),
                                    autoscaling=dict(enabled=False, min=1, max=5)))))
        result.check_returncode()
        docs = list(yaml.safe_load_all(result.stdout))
        sets = {r["metadata"]["name"]: r["spec"] for r in docs if r["kind"] == "StatefulSet"}
        certs = {r["metadata"]["name"] for r in docs if r["kind"] == "Certificate"}
        quota = sets.pop("curral-quota")["template"]["spec"]
        tls = next(v["projected"] for v in quota["volumes"] if v["name"] == "tls")
        self.assertEqual(tls["sources"][0]["secret"]["name"], "analytics")
        expected = [f"curral-{i}-{suffix}" for i in range(2)
                    for suffix in ("interactive-0=1:128:1024", "interactive-1=1:128:1024", "batch-0=2:512:2048")]
        self.assertEqual(len(sets), 6)
        for name, spec in sets.items():
            self.assertNotIn("replicas", spec)
            self.assertEqual(spec["volumeClaimTemplates"][0]["spec"]["resources"]["requests"]["storage"], "8Gi")
            pod = spec["template"]["spec"]
            volumes = {v["name"]: v for v in pod["volumes"]}
            self.assertEqual(volumes["config"]["secret"]["secretName"], "analytics")
            self.assertEqual(volumes["snapshot"]["persistentVolumeClaim"], dict(claimName="archive", readOnly=True))
            main = pod["containers"][0]
            args = main["args"]
            mode = "gateway" if name.endswith("-gateway") else "worker"
            self.assertEqual(args[args.index("--config") + 1], f"/config/{mode}.yaml")
            self.assertEqual(args[args.index("--query-timeout") + 1], "2m")
            self.assertEqual([args[j+1] for j, arg in enumerate(args) if arg == "--policy"],
                             ["/config/" + f for f in ("policy.rego", "pools.rego", "roles.yaml", "rules.json")])
            self.assertEqual([args[j+1] for j, arg in enumerate(args) if arg == "--worker-resources"], expected)
            if name.endswith("-gateway"):
                self.assertEqual(main["resources"]["requests"]["cpu"], "250m")
                self.assertEqual(main["resources"]["limits"]["cpu"], "500m")
                for flag, value in [("--queue-per-class", "12"), ("--queue-per-identity", "2"),
                                    ("--queue-timeout", "750ms")]:
                    self.assertEqual(args[args.index(flag) + 1], value)
                for operator in (pod["initContainers"][0], pod["containers"][1]):
                    pools = json.loads(next(e["value"] for e in operator["env"] if e["name"] == "POOLS"))
                    self.assertEqual(pools["batch"], dict(workers=[name.removesuffix("gateway") + "batch-0"],
                                                        min=1, max=1, warm=0, slots=3))
            elif name.endswith("-batch"):
                self.assertEqual(main["resources"], resources)
                self.assertEqual(volumes["tmp"]["emptyDir"]["sizeLimit"], "2500Mi")
                self.assertEqual(args[args.index("--max-concurrency") + 1], "3")
                sources = volumes["tls"]["projected"]["sources"]
                self.assertEqual([s["secret"]["name"] for s in sources], [name + "-0"])
                self.assertIn(name + "-0", certs)
                self.assertNotIn(name + "-1", certs)
            else:
                self.assertEqual(args[args.index("--max-concurrency") + 1], "1")
                self.assertEqual(main["resources"]["requests"]["memory"], "768Mi")

    def test_queue_disabled(self):
        result = render(dict(gateway=dict(queue=dict(perClass=0, perIdentity=0, timeout="0s"))))
        result.check_returncode()
        gateway = next(r for r in yaml.safe_load_all(result.stdout)
                       if r["kind"] == "StatefulSet" and r["metadata"]["name"].endswith("-gateway"))
        args = gateway["spec"]["template"]["spec"]["containers"][0]["args"]
        self.assertEqual(args[-6:], ["--queue-per-class", "0", "--queue-per-identity", "0", "--queue-timeout", "0s"])

    def test_shard_isolation(self):
        baseline = render(dict(gateway=dict(replicas=2), quota=ETCD))
        isolated = render(dict(gateway=dict(replicas=2, isolateShards=True), quota=ETCD))
        baseline.check_returncode()
        isolated.check_returncode()
        expected = ordered(yaml.safe_load_all(baseline.stdout))
        sets = {r["metadata"]["name"]: r["spec"]["template"] for r in expected if r["kind"] == "StatefulSet"}
        # Only the six execution Pod templates may differ from the default.
        for i in range(2):
            for role in ("gateway", "interactive", "batch"):
                pod = sets[f"curral-{i}-{role}"]
                pod["metadata"]["labels"]["curral-shard"] = str(i)
                anti = pod["spec"]["affinity"]["podAntiAffinity"]
                anti["requiredDuringSchedulingIgnoredDuringExecution"].append({
                    "topologyKey": "kubernetes.io/hostname",
                    "labelSelector": {"matchLabels": {"curral-shard": str(1 - i)}},
                })
        self.assertEqual(expected, ordered(yaml.safe_load_all(isolated.stdout)))

    def test_gateway_journal(self):
        result = render(dict(gateway=dict(replicas=2, journal=True), quota=ETCD))
        result.check_returncode()
        pods = [r["spec"]["template"]["spec"] for r in yaml.safe_load_all(result.stdout)
                if r["kind"] == "StatefulSet"]
        self.assertEqual(len(pods), 7)
        for pod in pods:
            for c in pod["containers"]:
                args = c.get("args", [])
                if c["name"] == "gateway":
                    self.assertEqual(args[args.index("--gateway-journal") + 1], "/audit/gateway-journal")
                else:
                    self.assertNotIn("--gateway-journal", args)

    def test_combined(self):
        result = render(dict(gateway=dict(replicas=2), quota=ETCD, workerFence=True))
        result.check_returncode()
        self.assertNotIn(b"--etcd-init", result.stdout)
        resources = list(yaml.safe_load_all(result.stdout))
        sets = {r["metadata"]["name"]: r["spec"] for r in resources if r["kind"] == "StatefulSet"}
        self.assertEqual(len(sets), 7)
        quota = sets.pop("curral-quota")
        self.assertEqual(quota["replicas"], 2)
        pod = quota["template"]["spec"]
        self.assertIn("podAntiAffinity", pod["affinity"])
        coordinator, = pod["containers"]
        args = coordinator["args"]
        for flag, value in {"--etcd-endpoints": ETCD["etcdEndpoints"], "--etcd-key": ETCD["etcdKey"],
                            "--etcd-ca": "/etcd/ca.pem", "--etcd-cert": "/etcd/client.pem",
                            "--etcd-key-file": "/etcd/client.key", "--epoch-file": "/epoch/current"}.items():
            self.assertEqual(args[args.index(flag) + 1], value)
        self.assertNotIn("--worker-fence-file", args)
        secret = next(v["secret"] for v in pod["volumes"] if v["name"] == "etcd")
        self.assertEqual(secret["secretName"], ETCD["etcdSecret"])
        self.assertEqual({i["key"] for i in secret["items"]}, {"ca.pem", "client.pem", "client.key"})
        self.assertIn(dict(name="etcd", mountPath="/etcd", readOnly=True), coordinator["volumeMounts"])
        for spec in sets.values():
            self.assertNotIn("replicas", spec)
            self.assertNotIn(ETCD["etcdSecret"], str(spec))
            main = spec["template"]["spec"]["containers"][0]
            args = main["args"]
            self.assertEqual(args[args.index("--quota-epoch") + 1], EPOCH)
            self.assertEqual(args[args.index("--quota-coordinator") + 1],
                             f"https://curral-quota.{NS}.svc.cluster.local:9537")
            if main["name"] == "worker":
                self.assertEqual(args[args.index("--worker-fence-file") + 1], "/audit/worker.fence")
                self.assertEqual(spec["volumeClaimTemplates"][0]["metadata"]["name"], "audit")
            else:
                self.assertNotIn("--worker-fence-file", args)

    def test_peer_and_store_credentials(self):
        result = render(dict(quota=dict(ETCD, etcdAuthToken=True),
                             gateway=dict(replicas=2, peerOverflow=True, flightPort=31337),
                             config=dict(serviceFiles=True), certManager=CERTS))
        result.check_returncode()
        docs = list(yaml.safe_load_all(result.stdout))
        sets = {r["metadata"]["name"]: r["spec"]["template"]["spec"] for r in docs if r["kind"] == "StatefulSet"}
        quota = sets["curral-quota"]["containers"][0]
        self.assertIn("/etcd/token", quota["args"])
        self.assertEqual(quota["readinessProbe"]["httpGet"], {"port": 9538, "path": "/readyz"})
        for i in range(2):
            name = f"curral-{i}-gateway"
            args = sets[name]["containers"][0]["args"]
            self.assertIn(f"https://curral-{1-i}-gateway.{NS}.svc.cluster.local:9543", args)
            self.assertEqual(args[args.index("--config") + 1], "/config/gateway.yaml")
            self.assertEqual(args[args.index("--flight-listen") + 1], ":31337")
            service = next(d for d in docs if d["kind"] == "Service" and d["metadata"]["name"] == name)
            self.assertEqual({p["name"]: p["port"] for p in service["spec"]["ports"]},
                             {"https": 8443, "peer": 9543, "flight": 31337})
            self.assertNotIn("/etcd/token", args)
            cert = next(d for d in docs if d["kind"] == "Certificate" and d["metadata"]["name"] == name + "-peer")
            self.assertEqual(cert["spec"]["dnsNames"], [f"{name}.{NS}.svc.cluster.local"])
        public = next(d for d in docs if d["kind"] == "Service" and d["metadata"]["name"] == "curral")
        self.assertEqual([p["port"] for p in public["spec"]["ports"]], [8443])
        self.assertNotEqual(render({"gateway": {"peerOverflow": True}}).returncode, 0)
        self.assertNotEqual(render({"quota": {"etcdAuthToken": True}}).returncode, 0)

    def test_separate_etcd(self):
        result = render(dict(quota=dict(ETCD, only=True, epoch="")))
        result.check_returncode()
        self.assertEqual(sorted((r["kind"], r["metadata"]["name"]) for r in yaml.safe_load_all(result.stdout)),
                         [("Service", "curral-quota"), ("StatefulSet", "curral-quota")])
        self.assertNotIn(b"--etcd-init", result.stdout)

    def test_certificates(self):
        result = render(dict(quota=ETCD, gateway=dict(replicas=2), domain="custom.test", certManager=CERTS))
        result.check_returncode()
        docs = list(yaml.safe_load_all(result.stdout))
        certs = {r["metadata"]["name"]: r["spec"] for r in docs if r["kind"] == "Certificate"}
        self.assertEqual(len(certs), 13)
        projected = set()
        for r in docs:
            if r["kind"] != "StatefulSet":
                continue
            volumes = r["spec"]["template"]["spec"]["volumes"]
            tls = next(v["projected"] for v in volumes if v["name"] == "tls")
            self.assertEqual(tls["defaultMode"], 288)
            projected.update(src["secret"]["name"] for src in tls["sources"])
        self.assertEqual(projected, set(certs) | {"curral-config"})
        for name, cert in certs.items():
            self.assertEqual(cert["secretName"], name)
            self.assertEqual(cert["issuerRef"]["name"], "public" if name.endswith("-public") else "private")
            self.assertIn("client auth" if name.endswith("-client") else "server auth", cert["usages"])
        self.assertEqual(certs["curral-1-gateway-client"]["dnsNames"], ["curral-gateway"])
        self.assertEqual(certs["curral-0-gateway-public"]["dnsNames"], ["sql.test"])
        self.assertEqual(certs["curral-quota-server"]["dnsNames"], [f"curral-quota.{NS}.svc.custom.test"])
        self.assertEqual(certs["curral-1-batch-1"]["dnsNames"],
                         [f"curral-1-batch-1.curral-1-batch.{NS}.svc.custom.test"])

    def test_invalid_options(self):
        for key, value in [("epoch", ""), ("etcdEndpoints", ""), ("etcdEndpoints", "http://one.test"),
                           ("etcdEndpoints", "https://user@host"), ("etcdEndpoints", "https://host/path"),
                           ("etcdEndpoints", "https://host:65536"), ("etcdEndpoints", "https://host,"),
                           ("etcdEndpoints", ",".join(["https://host"] * 9)), ("etcdKey", "/" + "a" * 512),
                           ("etcdKey", "relative"), ("etcdKey", ""), ("etcdSecret", "bad/name"),
                           ("etcdSecret", ""), ("backend", "memory"), ("replicas", 3)]:
            with self.subTest(key=key, value=value):
                self.assertNotEqual(render(dict(quota={**ETCD, key: value})).returncode, 0)
        for values in [dict(workerFence=True, fixture=True), dict(workerFence="true"),
                       dict(gateway=dict(journal=True)), dict(gateway=dict(journal="true"), quota=ETCD),
                       dict(gateway=dict(journal=True), quota=ETCD, fixture=True),
                       dict(gateway=dict(journal=True), quota=dict(ETCD, only=True)),
                       dict(gateway=dict(isolateShards=True)),
                       dict(gateway=dict(replicas=2, isolateShards=True), quota=dict(only=True)),
                       dict(gateway=dict(replicas=2, isolateShards="true"), quota=ETCD),
                       dict(quota=dict(replicas=2)), dict(certManager=dict(enabled=True)),
                       dict(certManager=dict(CERTS, publicIssuer="private")),
                       dict(certManager=dict(CERTS, publicDNSName="*.test"))]:
            with self.subTest(values=values):
                self.assertNotEqual(render(values).returncode, 0)

    def test_rejections(self):
        for value in ["gateway.replicas=2", "gateway.replicas=3", "quota.epoch=bad",
                      "gateway.flightPort=1023", "gateway.flightPort=65536", "gateway.flightPort=8443",
                      "gateway.flightPort=9090", "gateway.flightPort=9543", "gateway.flightPort=true", "gateway.mcp=yes",
                      "workers.batch.min=3", "workers.batch.max=33", "workers.interactive.min=0",
                      "workers.batch.autoscaling.min=3", "workers.batch.autoscaling.max=0",
                      "workers.batch.autoscaling.enabled=yes", "workers.interactive.engine.threads=0",
                      "workers.batch.engine.memoryMiB=-1", "workers.batch.engine.tempMiB=0",
                      "workers.batch.concurrency=129", "gateway.resources.requests.cpu=bad",
                      "workers.batch.resources.limits.memory=-2Gi", "gateway.queue.perClass=3",
                      "gateway.queue.perIdentity=0", "gateway.queue.timeout=0s", "queryTimeout=0s",
                      "config.existingSecret=bad/name", "config.policyData[0]=../roles.yaml",
                      "snapshot.claimName=", "audit.size=0Gi",
                      "hold=true,predictive=true", "userLimit=129", "forecastBudget=-1",
                      "image.tag=", "fixture=yes", "domain=bad..domain", "unknown=true"]:
            with self.subTest(value=value):
                result = subprocess.run([HELM, "template", "check", CHART, "--set", value],
                                        capture_output=True)
                self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    subprocess.run([HELM, "lint", "--strict", CHART], check=True)
    unittest.main()
