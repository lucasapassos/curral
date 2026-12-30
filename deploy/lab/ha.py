"""Exercise the combined etcd release under the lab command's exclusive lock."""

from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import secrets
import shutil
from tempfile import TemporaryDirectory

from runtime import LIVE, NS, check, forward, helm, k, load_image, name, run, sha, until, verify
from deployment import CHART, GATEWAYS, clients, deploy, idle, obj, ready, releases, uninstall, validate
from drills import fingerprint
from smoke import lookup
from coordination.run import BINARY_SHA, dependency
from compare_gateway import certificates


QUOTA = ("curral-quota-0", "curral-quota-1")
KEY = "/lab/quota"


def build(root, tag, cleanup):
    binary = os.environ.get("LAB_ETCD_BIN")
    binary = dependency(root, Path(binary) if binary else None)
    check(os.getuid() != 0 and run("podman", "info", "--format", "{{.Host.Security.Rootless}}") == "true",
          "Expected rootless Podman")
    context = root / "build"
    context.mkdir()
    shutil.copyfile(binary, context / "etcd")
    check(sha(context / "etcd") == BINARY_SHA, "Unexpected LAB_ETCD_BIN digest")
    (context / "etcd").chmod(0o555)
    (context / "Containerfile").write_text(
        'FROM scratch\nCOPY etcd /etcd\nUSER 65532:65532\nENTRYPOINT ["/etcd"]\n')
    run("podman", "build", "--pull=never", "--network=none", "-t", tag, context)
    cleanup.callback(run, "podman", "image", "rm", tag)
    for node in run("kind", "get", "nodes", "--name", name()).splitlines():
        if not node.endswith("-control-plane"):
            check(re.fullmatch(re.escape(name()) + r"-worker[234]?", node), "Unexpected lab node")
            cleanup.callback(run, "podman", "exec", node, "ctr", "-n", "k8s.io", "images", "rm", tag)
    load_image(tag)


def credentials(root, host):
    certificates(root, leaves=[("server", host + ",IP:127.0.0.1", "serverAuth,clientAuth")])
    # etcd checks client SANs against the connecting address. Pod IPs change on
    # replacement, so issue a client-only identity without an address binding.
    run("openssl", "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
        "-nodes", "-subj", "/CN=curral-quota", "-keyout", "client.key", "-out", "client.csr", cwd=root)
    (root / "client.cnf").write_text("basicConstraints=critical,CA:false\nextendedKeyUsage=clientAuth\n")
    run("openssl", "x509", "-req", "-in", "client.csr", "-CA", "ca.pem", "-CAkey", "ca.key",
        "-CAcreateserial", "-days", "1", "-extfile", "client.cnf", "-out", "client.pem", cwd=root)


def store(root, store_name, tag, endpoint, cleanup):
    def remove(kind, resource):
        cleanup.callback(k, "delete", kind, resource, "--ignore-not-found", "--wait")

    def create(kind, spec):
        k("create", "-f", "-", data=json.dumps({"apiVersion": "v1", "kind": kind,
                                               "metadata": {"name": store_name}, "spec": spec}))
        remove(kind, store_name)

    for role in ("client", "server"):
        secret = store_name + "-" + role
        k("create", "secret", "generic", secret,
          *("--from-file=" + str(root / f) for f in ("ca.pem", role + ".pem", role + ".key")))
        remove("secret", secret)
    create("PersistentVolumeClaim", {"accessModes": ["ReadWriteOnce"],
                                     "resources": {"requests": {"storage": "1Gi"}}})
    labels = {"app": store_name}
    create("Service", {"selector": labels, "ports": [{"port": 2379}]})
    peer = "https://127.0.0.1:2380"
    args = ["--name", "lab", "--data-dir", "/data/member-data",
            "--listen-client-urls", "https://0.0.0.0:2379", "--advertise-client-urls", endpoint,
            "--listen-peer-urls", peer, "--initial-advertise-peer-urls", peer,
            "--initial-cluster", "lab=" + peer]
    for prefix in ("--", "--peer-"):
        args.extend([prefix + "client-cert-auth", prefix + "trusted-ca-file", "/tls/ca.pem",
                     prefix + "cert-file", "/tls/server.pem", prefix + "key-file", "/tls/server.key"])
    pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": store_name, "labels": labels},
           "spec": {
               "automountServiceAccountToken": False, "enableServiceLinks": False,
               "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "runAsGroup": 65532,
                                   "fsGroup": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
               "containers": [{
                   "name": "etcd", "image": tag, "imagePullPolicy": "Never", "args": args,
                   "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                       "capabilities": {"drop": ["ALL"]}},
                   "volumeMounts": [{"name": "tls", "mountPath": "/tls", "readOnly": True},
                                    {"name": "data", "mountPath": "/data"}],
                   "readinessProbe": {"tcpSocket": {"port": 2379}, "periodSeconds": 2}}],
               "volumes": [{"name": "tls", "secret": {"secretName": store_name + "-server",
                                                      "defaultMode": 0o440}},
                           {"name": "data", "persistentVolumeClaim": {"claimName": store_name}}]}}
    remove("pod", store_name)

    def start():
        k("create", "-f", "-", data=json.dumps(pod))
        ready(store_name)

    start()
    with forward(store_name, 2379) as (port,):
        origin = f"https://127.0.0.1:{port}"

        def healthy():
            result = run("curl", "-qsS", "--noproxy", "*", "--max-time", "5",
                         "--cacert", root / "ca.pem", "--cert", root / "client.pem",
                         "--key", root / "client.key", origin + "/health")
            return json.loads(result).get("health") in ("true", True)

        until(healthy, "etcd leader")
        epoch = run(LIVE / "curral", "quota-coordinator", "--etcd-init", "--etcd-key", KEY,
                    "--etcd-endpoints", origin, "--etcd-ca", root / "ca.pem",
                    "--etcd-cert", root / "client.pem", "--etcd-key-file", root / "client.key", timeout=15)
    check(re.fullmatch("[0-9a-f]{32}", epoch), "Invalid initialization epoch")
    return start, epoch


def quota_ready(*expected):
    def matches():
        slices = obj("endpointslice", "-l", "kubernetes.io/service-name=curral-quota")
        return {e["targetRef"]["name"] for s in slices["items"] for e in s.get("endpoints", [])
                if e["conditions"].get("ready")} == set(expected)
    until(matches, f"quota endpoints {expected}")


def drill(store_name, start):
    for pod in QUOTA:
        ready(pod)
    quota_ready(*QUOTA)
    validate()
    idle()
    # Hold the second Pod down long enough to prove admission on the survivor.
    victim = QUOTA[1]
    uid = obj("pod", victim)["metadata"]["uid"]
    k("scale", "sts/curral-quota", "--replicas=1")
    until(lambda: not k("get", "pod", victim, "--ignore-not-found", "-o", "name"), "quota scale-down")
    quota_ready(QUOTA[0])
    validate()
    k("scale", "sts/curral-quota", "--replicas=2")
    ready(victim)
    check(obj("pod", victim)["metadata"]["uid"] != uid, "Coordinator was not replaced")
    quota_ready(*QUOTA)
    validate()
    idle()
    k("delete", "pod", store_name, "--wait")
    try:
        k("wait", "--for=condition=Ready=false", *("pod/" + p for p in QUOTA), "--timeout=90s")
        quota_ready()
        for pod in GATEWAYS:
            with forward(pod, 8443) as (port,):
                lookup(clients(), port, "interactive", 503)
    finally:
        start()
    quota_ready(*QUOTA)
    validate()
    idle()


def remove_combined():
    # deployment.stop_pools assumes one coordinator and no other Pods.
    # Also handle partially installed releases where metrics never came up.
    for sets in ([p.removesuffix("-0") for p in GATEWAYS],
                 [f"curral-{i}-{pool}" for i in (0, 1) for pool in ("interactive", "batch")]):
        k("delete", "sts", *sets, "--cascade=foreground", "--wait", "--ignore-not-found")
    if "curral" in releases():
        helm("uninstall", "curral", "--wait")
    until(lambda: not k("get", "pod", "-l", "app=curral-quota", "-o", "name"), "quota removal")


def exercise():
    verify()
    check(set(releases()) == {"curral", "curral-quota"}, "Expected the default lab releases")
    values = json.loads(helm("get", "values", "curral-quota", "--all", "-o", "json"))
    check(values["quota"].get("backend", "memory") == "memory" and values["quota"]["only"],
          "Expected the memory coordinator")
    app = json.loads(helm("get", "values", "curral", "--all", "-o", "json"))
    check(app["gateway"]["replicas"] == 2 and app["workerFence"] and app["predictive"]
          and app["quota"].get("backend", "memory") == "memory", "Expected the default two gateways")
    check(not obj("ingress")["items"] and obj("service", "curral")["spec"]["type"] == "ClusterIP",
          "Close lab ingress before maintenance")
    store_name = "ha-etcd-" + secrets.token_hex(5)
    host = f"{store_name}.{NS}.svc.cluster.local"
    endpoint = "https://" + host + ":2379"
    with TemporaryDirectory(dir=LIVE) as directory, ExitStack() as images:
        root = Path(directory)
        tag = f"localhost/{store_name}:{name()}"
        build(root, tag, images)
        credentials(root, host)
        validate()
        idle()
        original = fingerprint()
        try:
            uninstall()
            with ExitStack() as resources:
                start, epoch = store(root, store_name, tag, endpoint, resources)
                resources.callback(remove_combined)
                helm("install", "curral", CHART,
                     "--set-string", f"image.tag={name()},operatorImage.tag={name()}",
                     "--set", "gateway.replicas=2,gateway.peerOverflow=true,predictive=true,workerFence=true,quota.replicas=2",
                     "--set-string", f"quota.backend=etcd,quota.etcdEndpoints={endpoint},quota.etcdKey={KEY},"
                     f"quota.etcdSecret={store_name}-client,quota.epoch={epoch}")
                drill(store_name, start)
        finally:
            remaining = set(releases())
            check(remaining <= {"curral-quota"}, "Uninstall incomplete. Keep ingress closed and inspect make lab-status")
            restored = deploy()
            check(fingerprint() == original, "Lost prior gateway audit events")
    return {"coordinators": 2, "survivor_queries": 4, "replacement_queries": 4,
            "outage_status": [503, 503], "recovered_queries": 4, "audit_prefix_preserved": True,
            "restored_memory": restored}
