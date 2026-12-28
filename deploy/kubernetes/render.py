#!/usr/bin/env python3
"""Render namespaced Kubernetes resources. No access to the cluster or secrets."""

import argparse
import json
import re


GROUP = "rbac.authorization.k8s.io/v1"
SA_PATH = "/var/run/secrets/kubernetes.io/serviceaccount"
POD = {"name": "POD_NAME", "valueFrom": {"fieldRef": {"fieldPath": "metadata.name"}}}
SECURITY = {"runAsNonRoot": True, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
            "seccompProfile": {"type": "RuntimeDefault"}}


def mount(name, path, readonly=True, **kwargs):
    return dict(name=name, mountPath=path, readOnly=readonly, **kwargs)


def secret(name, source):
    return {"name": name, "secret": {"secretName": source, "defaultMode": 0o440}}


def container(name, image, args, mounts, cpu="1", memory="768Mi"):
    resources = {"cpu": cpu, "memory": memory, "ephemeral-storage": "1536Mi"}
    return dict(name=name, image=image, args=args, volumeMounts=mounts, imagePullPolicy="IfNotPresent",
                securityContext={"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                 "capabilities": {"drop": ["ALL"]}},
                resources={"requests": resources, "limits": resources})


def resource(kind, name, namespace, version="v1", **fields):
    return dict(apiVersion=version, kind=kind, metadata=dict(name=name, namespace=namespace), **fields)


def service(name, ns, port, *, headless=False, selector=None):
    spec = dict(selector=selector or {"app": name}, ports=[dict(port=port, targetPort=port)])
    if headless:
        spec.update(clusterIP="None", publishNotReadyAddresses=True)
    return resource("Service", name, ns, spec=spec)


def stateful(name, ns, containers, volumes, *, gateway=False, audit=False, **options):
    labels = {"app": name}
    if gateway:
        labels["curral-role"] = "gateway"
    pod = dict(containers=containers, volumes=volumes, securityContext=SECURITY, enableServiceLinks=False,
               automountServiceAccountToken=False, terminationGracePeriodSeconds=120, **options)
    spec = dict(serviceName=name, selector={"matchLabels": labels}, updateStrategy={"type": "OnDelete"},
                template={"metadata": {"labels": labels}, "spec": pod})
    if audit:
        spec["volumeClaimTemplates"] = [{"metadata": {"name": "audit"},
                                         "spec": {"accessModes": ["ReadWriteOnce"],
                                                  "resources": {"requests": {"storage": "1Gi"}}}}]
    # Omit spec.replicas. The operator owns it on worker sets, including
    # after repeated kubectl apply with the same manifest.
    return resource("StatefulSet", name, ns, "apps/v1", spec=spec)


def quota(args):
    ns = args.namespace
    name = "curral-quota"
    endpoint = container("quota", args.image, [
        "quota-coordinator", "--listen", ":9537", "--gateway-name", "curral-gateway",
        "--cluster-ca", "/tls/ca.pem", "--cluster-cert", "/tls/quota.pem",
        "--cluster-key", "/tls/quota.key", "--epoch-file", "/epoch/current"],
        [mount("tls", "/tls"), mount("epoch", "/epoch", False)], "100m", "128Mi")
    reader = container("epoch", args.operator_image,
                       ["-c", "import signal,sys; signal.signal(signal.SIGTERM, lambda *_: sys.exit()); signal.pause()"],
                       [mount("epoch", "/epoch")], "20m", "32Mi")
    reader["command"] = ["python3", "-IB"]
    yield service(name, ns, 9537)
    yield stateful(name, ns, [endpoint, reader], [secret("tls", name), {"name": "epoch", "emptyDir": {}}])


def bindings(args, index):
    pools = {}
    for cls, maximum, warm in (("interactive", args.interactive_max, args.interactive_warm),
                               ("batch", args.batch_max, args.batch_warm)):
        workers = [f"curral-{index}-{cls}-{i}" for i in range(maximum)]
        pools[cls] = {"workers": workers, "max": maximum, "min": 1, "warm": warm, "slots": 1}
    return pools


def access(name, ns, sets):
    yield resource("ServiceAccount", name, ns, automountServiceAccountToken=False)
    yield resource("Role", name, ns, GROUP, rules=[{
        "apiGroups": ["apps"], "resources": ["statefulsets/scale"],
        "verbs": ["get", "update"], "resourceNames": sets}])
    yield resource("RoleBinding", name, ns, GROUP,
                   roleRef={"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": name},
                   subjects=[{"kind": "ServiceAccount", "name": name, "namespace": ns}])


def shared(args):
    snapshot = ({"configMap": {"name": "curral-snapshot"}} if args.fixture else
                {"persistentVolumeClaim": {"claimName": "curral-snapshot", "readOnly": True}})
    volumes = [secret("config", "curral-config"), {"name": "snapshot", **snapshot},
               {"name": "tmp", "emptyDir": {"sizeLimit": "1200Mi"}}]
    if args.fixture:
        volumes.append({"name": "audit", "emptyDir": {}})
    return volumes, [mount("config", "/config"), mount("snapshot", "/data"), mount("tmp", "/tmp", False),
                     mount("audit", "/audit", False)]


def workers(args, name, common):
    ns = args.namespace
    volumes, mounts = shared(args)
    volumes.append(secret("tls", name))
    for ext in ("pem", "key"):
        mounts.append(mount("tls", "/worker." + ext, subPathExpr="$(POD_NAME)." + ext))
    worker = container("worker", args.image, [
        "worker", *common, "--worker-id", "$(POD_NAME)", "--gateway-name", "curral-gateway",
        "--cluster-cert", "/worker.pem", "--cluster-key", "/worker.key", "--worker-telemetry",
        "--listen", ":9443", "--max-concurrency", "1"], mounts)
    worker["env"] = [POD]
    worker["readinessProbe"] = {"tcpSocket": {"port": 9443}, "periodSeconds": 2}
    affinity = {"podAntiAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": [
        {"topologyKey": "kubernetes.io/hostname", "labelSelector": {"matchLabels": {"app": name}}}]}}
    yield service(name, ns, 9443, headless=True)
    yield stateful(name, ns, [worker], volumes, affinity=affinity, audit=not args.fixture)


def shard(args, index, common):
    ns, prefix = args.namespace, f"curral-{index}"
    name = prefix + "-gateway"
    pools = bindings(args, index)
    names = [prefix + "-" + cls for cls in pools]
    yield from access(name, ns, names)
    for sts in names:
        yield from workers(args, sts, common)
    volumes, mounts = shared(args)
    volumes.extend([secret("tls", name), {"name": "inventory", "emptyDir": {}},
                    {"name": "api", "projected": {"sources": [
                        {"serviceAccountToken": {"path": "token", "expirationSeconds": 3600}},
                        {"configMap": {"name": "kube-root-ca.crt", "items": [{"key": "ca.crt", "path": "ca.crt"}]}}
                    ]}}])
    endpoints = ["--mcp"] if args.mcp else []
    if args.flight_port:
        endpoints.extend(["--flight-listen", f":{args.flight_port}"])
    gateway = container("gateway", args.image, [
        "gateway", *common, "--listen", ":8443", *endpoints, "--metrics-listen", "127.0.0.1:9090",
        "--tls-cert", "/tls/public.pem", "--tls-key", "/tls/public.key",
        "--cluster-cert", "/tls/gateway.pem", "--cluster-key", "/tls/gateway.key",
        "--worker-file", "/inventory/workers.json", "--queue-per-class", "16",
        "--queue-per-identity", "4", "--queue-timeout", "5s"],
        mounts + [mount("tls", "/tls"), mount("inventory", "/inventory")], "500m", "512Mi")
    gateway["readinessProbe"] = {"httpGet": {"scheme": "HTTPS", "port": 8443, "path": "/readyz"},
                                 "periodSeconds": 2, "timeoutSeconds": 2}
    operator = container("operator", args.operator_image, [],
                         [mount("inventory", "/inventory", False), mount("api", SA_PATH)], "250m", "96Mi")
    settings = {"NAMESPACE": ns, "CLUSTER_DOMAIN": args.domain, "POOLS": json.dumps(pools),
                "PREDICTIVE": str(args.predictive).lower(), "FORECAST_BUDGET": str(args.forecast_budget)}
    settings["HOLD"] = str(args.hold).lower()
    settings["ADMIN_REQUESTS"] = "v1"
    operator["env"] = [dict(name=k, value=v) for k, v in settings.items()]
    init = dict(operator, name="initialize", args=["--init"])
    operator["readinessProbe"] = {"exec": {"command": ["python3", "-EB", "/app/controller.py", "--check"]},
                                  "periodSeconds": 5, "failureThreshold": 1, "timeoutSeconds": 4}
    affinity = {"podAntiAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": [
        {"topologyKey": "kubernetes.io/hostname", "labelSelector": {"matchLabels": {"curral-role": "gateway"}}}]}}
    endpoint = service(name, ns, 8443, headless=True)
    if args.flight_port:
        ports = endpoint["spec"]["ports"]
        ports[0]["name"] = "https"
        ports.append(dict(name="flight", port=args.flight_port, targetPort=args.flight_port))
    yield endpoint
    yield stateful(name, ns, [gateway, operator], volumes, gateway=True, serviceAccountName=name,
                   initContainers=[init], audit=not args.fixture, affinity=affinity)


def render(args):
    if args.quota_only:
        yield from quota(args)
        return
    common = ["--catalog", "/config/catalog.yaml", "--users", "/config/users.yaml",
              "--policy", "/config/policy.rego", "--policy", "/config/pools.rego",
              "--policy-pool-query", "data.curral.pool", "--policy-limits-query", "data.curral.limits",
              "--cluster-ca", "/config/ca.pem", "--audit-log", "/audit/events.jsonl",
              "--audit-sql", "hash", "--query-timeout", "60s", "--max-concurrency-per-user", str(args.user_limit),
              "--max-concurrency-per-actor", str(args.user_limit)]
    if args.epoch:
        common.extend(["--quota-coordinator", f"https://curral-quota.{args.namespace}.svc.{args.domain}:9537",
                       "--quota-epoch", args.epoch])
    # A global map produces one revision for the shared quota coordinator.
    # Each gateway publishes only its own shard of this map.
    for i in range(args.gateways):
        for cls, pool in bindings(args, i).items():
            for worker in pool["workers"]:
                common.extend(["--pool-worker", f"{cls}={worker}", "--worker-resources", f"{worker}=1:128:1024"])
    yield service("curral", args.namespace, 8443, selector={"curral-role": "gateway"})
    for i in range(args.gateways):
        yield from shard(args, i, common)


def parse(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--image", required=True)
    parser.add_argument("--operator-image", required=True)
    parser.add_argument("--domain", default="cluster.local")
    parser.add_argument("--gateways", type=int, choices=(1, 2), default=1)
    parser.add_argument("--mcp", action="store_true", help="enable POST /mcp on gateway HTTPS")
    parser.add_argument("--flight-port", type=int, default=0,
                        help="experimental Flight SQL port on each private gateway Service (0 disables)")
    parser.add_argument("--quota-only", action="store_true")
    parser.add_argument("--epoch")
    parser.add_argument("--fixture", action="store_true", help="test only: ConfigMap snapshot and ephemeral audit")
    parser.add_argument("--predictive", action="store_true")
    parser.add_argument("--hold", action="store_true", help="hold stable capacity after floor recovery")
    parser.add_argument("--user-limit", type=int, default=1)
    parser.add_argument("--forecast-budget", type=int, default=20)
    for cls in ("interactive", "batch"):
        parser.add_argument("--" + cls + "-max", type=int, default=2)
        parser.add_argument("--" + cls + "-warm", type=int, default=0)
    args = parser.parse_args(argv)
    label = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
    if not all(re.fullmatch(label, v) for v in [args.namespace, *args.domain.split(".")]):
        parser.error("invalid namespace or cluster domain")
    if args.epoch is not None and not re.fullmatch("[0-9a-f]{32}", args.epoch):
        parser.error("invalid coordinator epoch")
    if args.flight_port and (not 1024 <= args.flight_port <= 65535 or args.flight_port in (8443, 9090, 9543)):
        parser.error("expected --flight-port 0 or 1024..65535 excluding HTTPS, metrics and peer ports")
    if args.gateways > 1 and not (args.epoch or args.quota_only):
        parser.error("multiple gateways require --epoch")
    if not 1 <= args.user_limit <= 128 or (args.hold and args.predictive):
        parser.error("invalid user limit or incompatible hold and predictive flags")
    if not 0 <= args.forecast_budget <= 60:
        parser.error("invalid prewarm budget")
    for cls in ("interactive", "batch"):
        if not 0 <= getattr(args, cls + "_warm") < getattr(args, cls + "_max") <= 32:
            parser.error("expected 0 <= warm < max <= 32 for " + cls)
    return args


if __name__ == "__main__":
    print(json.dumps({"apiVersion": "v1", "kind": "List", "items": list(render(parse()))}))
