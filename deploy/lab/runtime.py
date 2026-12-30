"""Isolated rootless kind runtime for the Curral deployment rehearsal."""

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[2]
LAB = ROOT / "deploy/lab"
STATE = Path.home() / ".cache" / ("curral-lab-" + hashlib.sha256(os.fsencode(ROOT)).hexdigest()[:12])
if os.environ.get("LAB_INSTANCE"):
    if not re.fullmatch(r"[a-z0-9]{1,12}", os.environ["LAB_INSTANCE"]):
        raise ValueError("LAB_INSTANCE requires 1 to 12 lowercase letters or digits")
    STATE = STATE.with_name(STATE.name + "-" + os.environ["LAB_INSTANCE"])
LIVE = STATE / "live"
RESULTS = STATE / "results"
BIN = STATE / "bin"
FIXTURE = LIVE / "fixture"
KUBECONFIG = LIVE / "kubeconfig"
NS = "curral-lab"
sys.path.insert(0, str(ROOT / "deploy/scale"))
sys.path.insert(0, str(ROOT / "deploy/kubernetes"))

NODE = "docker.io/kindest/node@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"
CM_IMAGES = [f"quay.io/jetstack/cert-manager-{role}:v1.22.0"
             for role in ("controller", "cainjector", "webhook")]
HELM_SHA = "ea22096683b9b61005584501e36168a1eadc5b6883a89df299f5a55e4e2dd283"
DOWNLOADS = {
    "kind": ("https://kind.sigs.k8s.io/dl/v0.33.0/kind-linux-amd64",
             "aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d"),
    "kubectl": ("https://dl.k8s.io/release/v1.37.0/bin/linux/amd64/kubectl",
                "6129359f4e1f3848a5572ccb0b26cf28b8ca08cef38c95a765b2f64a2c961a2f"),
    "helm.tar.gz": ("https://get.helm.sh/helm-v3.19.4-linux-amd64.tar.gz",
                    "759c656fbd9c11e6a47784ecbeac6ad1eb16a9e76d202e51163ab78504848862"),
    "cert-manager.yaml": ("https://github.com/cert-manager/cert-manager/releases/download/v1.22.0/cert-manager.yaml",
                          "31988d40b809e2a07393c3fbcb954601bc262fb50e2c6bfb394f8acf57a348fd"),
}


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


class CommandError(RuntimeError):
    def __init__(self, args, code):
        self.code = code
        super().__init__(f"{Path(args[0]).name} {args[1]} exited with {code}")


def run(*args, data=None, timeout=180, capture=True, **kwargs):
    if data is not None:
        kwargs["stdin"] = subprocess.PIPE
    with subprocess.Popen([str(x) for x in args], text=True, stdout=subprocess.PIPE if capture else None,
                          **kwargs) as proc:
        try:
            output, _ = proc.communicate(input=data, timeout=timeout)
        except (subprocess.TimeoutExpired, KeyboardInterrupt):
            # Lab drivers own Pods or detached process groups. Let their
            # finally blocks run before releasing the instance lock.
            proc.terminate()
            try:
                proc.communicate(timeout=100 if args[0] == sys.executable else 5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.communicate()
            raise
        if proc.returncode:
            raise CommandError(args, proc.returncode)
        return (output or "").strip()


def save(path, data):
    draft = path.with_suffix(".tmp")
    draft.write_text(json.dumps(data, indent=2, allow_nan=False) + "\n")
    draft.replace(path)


def sha(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def configure():
    os.umask(0o077)
    STATE.mkdir(parents=True, exist_ok=True)
    check(not STATE.is_symlink() and STATE.stat().st_uid == os.getuid()
          and not STATE.stat().st_mode & 0o077, "Expected a private lab state directory")
    for folder in (BIN, RESULTS):
        folder.mkdir(exist_ok=True)
    os.chdir(ROOT)
    for key in list(os.environ):
        if key.startswith(("HELM_", "KUBERNETES_", "CURRAL_", "R2_")) or key in (
                "CONTAINER_HOST", "CONTAINER_CONNECTION", "DOCKER_HOST", "KUBECONFIG"):
            del os.environ[key]
    os.environ.update(KIND_EXPERIMENTAL_PROVIDER="podman", KUBECONFIG=str(KUBECONFIG),
                      LAB_NAMESPACE=NS, PATH=f"{BIN}:{os.environ['PATH']}",
                      HELM_CONFIG_HOME=str(STATE / "helm"), PYTHONDONTWRITEBYTECODE="1")


def install(name, url, digest):
    dest = BIN / name
    if dest.is_file() and sha(dest) == digest:
        return
    print(f"Fetching {name}", flush=True)
    # Failed downloads must never become executable, even after a retry.
    with tempfile.TemporaryDirectory(dir=STATE) as staging:
        temp = Path(staging) / "artifact"
        run("curl", "-qfsSL", "--proto", "=https", "--retry", "2", url, "-o", temp)
        check(sha(temp) == digest, f"Checksum mismatch for {name}")
        if name in ("kubectl", "kind"):
            temp.chmod(0o700)
        temp.replace(dest)


def tools():
    check(sys.platform == "linux" and os.uname().machine == "x86_64" and os.getuid() != 0,
          "Use an unprivileged Linux amd64 account")
    for tool in ("podman", "curl", "openssl", "tar", "systemd-run"):
        check(shutil.which(tool), f"Missing {tool}")
    check(run("podman", "info", "--format", "{{.Host.Security.Rootless}}") == "true",
          "Expected rootless Podman")
    for tool, (url, digest) in DOWNLOADS.items():
        if tool != "helm.tar.gz":
            install(tool, url, digest)
    install_helm()


def install_helm():
    """Install the same checked Helm executable for CI and the cluster."""
    install("helm.tar.gz", *DOWNLOADS["helm.tar.gz"])
    helm_bin = BIN / "helm"
    if not helm_bin.exists() or sha(helm_bin) != HELM_SHA:
        with tempfile.TemporaryDirectory(dir=STATE) as staging:
            run("tar", "xzf", BIN / "helm.tar.gz", "-C", staging, "--strip-components=1", "linux-amd64/helm")
            extracted = Path(staging) / "helm"
            check(sha(extracted) == HELM_SHA, "Unexpected Helm binary")
            extracted.chmod(0o700)
            extracted.replace(helm_bin)
    return helm_bin


def name():
    return (LIVE / "name").read_text().strip()


def verify():
    for tool in ("helm", "kubectl", "kind", "cert-manager.yaml"):
        expected = HELM_SHA if tool == "helm" else DOWNLOADS[tool][1]
        check((BIN / tool).is_file() and sha(BIN / tool) == expected,
              f"Unverified {tool}. Run make lab-tools")
    check((LIVE / "owner.json").is_file(), "No managed cluster. Run make lab-up")
    owner = json.loads((LIVE / "owner.json").read_text())
    check(re.fullmatch(r"curral-lab-[0-9a-f]{8}", name()) and owner["name"] == name() and owner["config"] == sha(KUBECONFIG),
          "Lab identity changed, refusing to access cluster")
    actual = run("podman", "inspect", "--format", "{{.Id}}", name() + "-control-plane")
    check(owner["id"] == actual, "Control plane replaced, refusing to use it")
    os.environ["LAB_CONTEXT"] = "kind-" + name()


def k(*args, **kwargs):
    return run("kubectl", "--context", os.environ["LAB_CONTEXT"], "-n", NS, *args, **kwargs)


def helm(*args, **kwargs):
    return run("helm", *args, "--kube-context", os.environ["LAB_CONTEXT"], "-n", NS, **kwargs)


def until(predicate, message, seconds=90):
    end = time.monotonic() + seconds
    while not predicate():
        check(time.monotonic() < end, f"Timed out waiting for {message}")
        time.sleep(1)


@contextmanager
def forward(pod, *ports):
    args = ["kubectl", "--context", os.environ["LAB_CONTEXT"], "-n", NS, "port-forward",
            "--address", "127.0.0.1", "pod/" + pod, *(f":{p}" for p in ports)]
    with tempfile.TemporaryFile(mode="w+") as logs, subprocess.Popen(args, stdout=logs, stderr=logs) as proc:
        try:
            def bindings():
                check(proc.poll() is None, f"Could not forward {pod}")
                lines = os.pread(logs.fileno(), 8192, 0).decode().splitlines()
                return {int(s.split()[-1]): int(s.split()[2].split(":")[-1])
                        for s in lines if s.startswith("Forwarding from ")}

            until(lambda: set(bindings()) == set(ports), f"forwarding {pod}", 20)
            bound = bindings()
            yield tuple(bound[p] for p in ports)
        finally:
            proc.terminate()


def images():
    return [f"localhost/{image}:{name()}" for image in ("curral", "curral-operator")]


def load_image(image):
    archive = LIVE / "image.tar"
    try:
        run("podman", "save", "--format", "docker-archive", "-o", archive, image)
        for node in run("kind", "get", "nodes", "--name", name()).splitlines():
            if node.endswith("-control-plane"):
                continue
            with archive.open("rb") as stream:
                run("podman", "exec", "-i", node, "ctr", "-n", "k8s.io", "images", "import", "-", stdin=stream)
    finally:
        archive.unlink(missing_ok=True)


def isolated_shards():
    # Persist the topology with the generated kind config across commands.
    return len(json.loads((LIVE / "kind.json").read_text())["nodes"]) == 5


def up():
    tools()
    option = os.environ.get("LAB_ISOLATE_SHARDS", "0")
    check(option in ("0", "1"), "LAB_ISOLATE_SHARDS expects 0 or 1")
    if not LIVE.exists():
        LIVE.mkdir()
        (LIVE / "name").write_text("curral-lab-" + secrets.token_hex(4))
        (LIVE / "snapshot").mkdir()
        (LIVE / "snapshot").chmod(0o755)
        mount = {"hostPath": str(LIVE / "snapshot"), "containerPath": "/mnt/curral", "readOnly": True}
        config = {"kind": "Cluster", "apiVersion": "kind.x-k8s.io/v1alpha4",
                  "nodes": [{"role": "control-plane"}] +
                           [{"role": "worker", "extraMounts": [mount]} for _ in range(3 + int(option))]}
        save(LIVE / "kind.json", config)
        run("systemd-run", "--scope", "--user", "-p", "Delegate=yes", "kind", "create", "cluster",
            "--config", LIVE / "kind.json", "--name", name(), "--image", NODE,
            "--kubeconfig", KUBECONFIG, "--wait", "120s", timeout=480, capture=False)
        save(LIVE / "owner.json", {"name": name(), "config": sha(KUBECONFIG),
                                   "id": run("podman", "inspect", "--format", "{{.Id}}", name() + "-control-plane")})
    verify()
    if "LAB_ISOLATE_SHARDS" in os.environ:
        check(isolated_shards() == (option == "1"), "Use a fresh lab for a different node topology")
    if not (LIVE / "curral").exists():
        for image, flags in zip(images(), (["--target", "cluster"], ["-f", "deploy/kubernetes/Dockerfile"])):
            print(f"Building and loading {image}", flush=True)
            run("podman", "build", "--jobs", "2", *flags, "-t", image, ".", timeout=1200)
            load_image(image)
        cid = run("podman", "create", images()[0])
        try:
            run("podman", "cp", f"{cid}:/usr/local/bin/curral", LIVE / "curral")
        finally:
            run("podman", "rm", cid)
    print(run(LIVE / "curral", "version"))
    k("wait", "--for=condition=Ready", "nodes", "--all", "--timeout=120s")
    print(k("get", "nodes"))


def down():
    if not LIVE.exists():
        return
    if (LIVE / "owner.json").is_file():
        verify()
        run("kind", "delete", "cluster", "--name", name(), "--kubeconfig", KUBECONFIG)
        for image in images():
            if subprocess.run(["podman", "image", "exists", image]).returncode == 0:
                run("podman", "image", "rm", image)
    else:
        check(not run("podman", "ps", "-aq", "--filter", f"label=io.x-k8s.kind.cluster={name()}"),
              "Partial cluster creation, inspect its nodes before cleanup")
    shutil.rmtree(LIVE)
