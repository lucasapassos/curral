import argparse
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode
from urllib.request import ProxyHandler, build_opener
from uuid import uuid4


HERE = Path(__file__).resolve().parent
CONTEXT = "kind-curral-lab"
NAMESPACE = "curral-lab"
PODS = ("curral-0-gateway-0", "curral-1-gateway-0")
PODMAN = ("podman", "--remote=false")
PROM_IMAGE = "docker.io/prom/prometheus:v3.5.0"
GRAFANA_IMAGE = "docker.io/grafana/grafana:12.3.1"
DATASOURCE = "curral-lab-prometheus"
DASHBOARD = "curral-lab-gateways"
JOB = "curral-gateways"
ALERTS = {"CurralGatewayScrapeDown", "CurralGatewayDegraded", "CurralGatewayQueueBacklog"}
HTTP = build_opener(ProxyHandler({}))
STOP_REQUESTED = False


class ObserveError(Exception):
    pass


def require(condition, message):
    if not condition:
        raise ObserveError(message)


def wait_for(check, description, seconds=45):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        require(not STOP_REQUESTED, "Interrupted")
        result = check()
        if result:
            return result
        time.sleep(0.5)
    raise ObserveError(f"Timed out waiting for {description}")


def command(args, description, timeout=30):
    # Diagnostics from external tools can include infrastructure details.
    try:
        result = subprocess.run(args, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                timeout=timeout, check=False)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise ObserveError(f"Could not {description} ({type(exc).__name__})") from None
    require(result.returncode == 0, f"Could not {description} (exit {result.returncode})")


def api(base, path):
    try:
        with HTTP.open(base + path, timeout=3) as response:
            return json.load(response)
    except (OSError, ValueError):
        return {}


def query(base, metric):
    response = api(base, "/api/v1/query?" + urlencode({"query": f'{metric}{{job="{JOB}"}}'}))
    if response.get("status") == "success" and response["data"]["resultType"] == "vector":
        return response["data"]["result"]
    return []


def gateway_samples(base, metric):
    samples = query(base, metric)
    values = {sample["metric"].get("gateway"): float(sample["value"][1]) for sample in samples}
    if len(samples) == len(PODS) and set(values) == set(PODS) and all(map(math.isfinite, values.values())):
        return values
    return {}


def settings():
    context = os.environ.get("LAB_CONTEXT", CONTEXT)
    require(re.fullmatch(r"kind-curral-lab(?:-[0-9a-f]{8})?", context),
            f"LAB_CONTEXT must be {CONTEXT} or {CONTEXT}-<8 lowercase hex digits>")
    require(os.environ.get("LAB_NAMESPACE", NAMESPACE) == NAMESPACE,
            f"LAB_NAMESPACE must be {NAMESPACE}")
    configs = os.environ.get("KUBECONFIG", "").split(os.pathsep)
    require(all(config and Path(config).is_file() for config in configs),
            "Set KUBECONFIG to existing kubeconfig file(s) for the lab")
    for tool in ("kubectl", "podman"):
        require(shutil.which(tool), f"Install {tool} and put it on PATH")
    for image in (PROM_IMAGE, GRAFANA_IMAGE):
        command([*PODMAN, "image", "exists", image], f"find local image {image}; see the README for pulls")
    return context


def loopback_urls():
    # Hold both ports until assigned to get distinct, currently unused ports.
    with socket.socket() as prom, socket.socket() as grafana:
        for server in (prom, grafana):
            server.bind(("127.0.0.1", 0))
        return tuple(f"http://127.0.0.1:{server.getsockname()[1]}" for server in (prom, grafana))


def save_config(path, data):
    path.write_text(json.dumps(data) + "\n", encoding="utf-8")


class Lab:
    def __init__(self, work):
        self.work = work
        self.forwards = {}
        self.containers = []

    def check_forwards(self):
        for pod, process in self.forwards.items():
            code = process.poll()
            require(code is None, f"Port-forward for {pod} exited ({code}); check lab context, pod and RBAC")

    def forward(self, context, pod):
        require(not STOP_REQUESTED, "Interrupted")
        args = ["kubectl", "--context", context, "--namespace", NAMESPACE, "port-forward",
                "--address", "127.0.0.1", "--pod-running-timeout=15s", f"pod/{pod}", ":9090"]
        with tempfile.TemporaryFile() as log:
            self.forwards[pod] = subprocess.Popen(args, stdout=log, stderr=log, start_new_session=True)

            def local_port():
                self.check_forwards()
                match = re.search(rb"^Forwarding from 127\.0\.0\.1:(\d+) -> 9090\s*$",
                                  os.pread(log.fileno(), 4096, 0), re.MULTILINE)
                return int(match[1]) if match else None

            return wait_for(local_port, f"port-forward for {pod}", 25)

    def container(self, name, image, options, args=()):
        require(not STOP_REQUESTED, "Interrupted")
        name = f"curral-lab-{name}-{uuid4().hex}"
        self.containers.append(name)
        command([*PODMAN, "run", "--detach", "--pull=never", "--network=host", "--http-proxy=false",
                 "--name", name, *options, image, *args], f"start {image}")

    def prometheus(self, url, scrape_urls):
        config = self.work / "prometheus"
        config.mkdir()
        shutil.copyfile(HERE / "alerts.yml", config / "alerts.yml")
        save_config(config / "prometheus.yml", {
            "global": {"scrape_interval": "5s", "scrape_timeout": "3s", "evaluation_interval": "5s"},
            "rule_files": ["/observe/alerts.yml"],
            "scrape_configs": [{"job_name": JOB, "follow_redirects": False, "static_configs": [
                {"targets": [address], "labels": {"gateway": pod, "instance": pod}}
                for pod, address in scrape_urls.items()
            ]}],
        })
        self.container("prometheus", PROM_IMAGE, ["--volume", f"{config}:/observe:ro,Z"], [
            f"--web.listen-address={url.removeprefix('http://')}",
            "--config.file=/observe/prometheus.yml", "--storage.tsdb.path=/prometheus",
            "--storage.tsdb.retention.time=2h",
        ])

    def grafana(self, url, prom_url):
        config = self.work / "grafana"
        for folder in ("datasources", "dashboards", "files"):
            (config / folder).mkdir(parents=True)
        save_config(config / "datasources" / "prometheus.yaml", {"apiVersion": 1, "datasources": [{
            "uid": DATASOURCE, "name": "Curral Lab Prometheus", "type": "prometheus", "access": "proxy",
            "url": prom_url, "isDefault": True, "editable": False, "jsonData": {"timeInterval": "5s"},
        }]})
        save_config(config / "dashboards" / "curral.yaml", {"apiVersion": 1, "providers": [{
            "name": "Curral Lab", "type": "file", "allowUiUpdates": False,
            "options": {"path": "/observe-grafana/files"},
        }]})
        shutil.copyfile(HERE / "dashboard.json", config / "files" / "dashboard.json")
        env = {
            "GF_SERVER_HTTP_ADDR": "127.0.0.1", "GF_SERVER_HTTP_PORT": url.rsplit(":", 1)[1],
            "GF_SERVER_ROOT_URL": url, "GF_PATHS_PROVISIONING": "/observe-grafana",
            "GF_AUTH_ANONYMOUS_ENABLED": "true", "GF_AUTH_ANONYMOUS_ORG_ROLE": "Viewer",
            "GF_AUTH_BASIC_ENABLED": "false", "GF_AUTH_DISABLE_LOGIN_FORM": "true",
            "GF_SECURITY_DISABLE_INITIAL_ADMIN_CREATION": "true", "GF_USERS_ALLOW_SIGN_UP": "false",
            "GF_ANALYTICS_REPORTING_ENABLED": "false", "GF_ANALYTICS_CHECK_FOR_UPDATES": "false",
            "GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES": "false", "GF_PLUGINS_PREINSTALL_DISABLED": "true",
        }
        options = ["--volume", f"{config}:/observe-grafana:ro,Z"]
        for key, value in env.items():
            options.extend(("--env", f"{key}={value}"))
        self.container("grafana", GRAFANA_IMAGE, options)

    def cleanup(self):
        errors = []
        for pod, process in self.forwards.items():
            try:
                process.terminate()
                try:
                    process.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=3)
            except (OSError, subprocess.TimeoutExpired):
                errors.append(f"Could not stop port-forward for {pod}")
        for name in reversed(self.containers):
            try:
                command([*PODMAN, "rm", "--force", "--volumes", "--ignore", name], f"remove {name}", 15)
            except ObserveError as exc:
                errors.append(str(exc))
        return errors


def verify_prometheus(lab, url, scrape_urls):
    def targets():
        lab.check_forwards()
        response = api(url, "/api/v1/targets?state=active")
        active = response.get("data", {}).get("activeTargets", [])
        found = {t["labels"].get("gateway"): t["scrapeUrl"] for t in active
                 if t["health"] == "up" and t["labels"].get("job") == JOB}
        expected = {pod: f"http://{address}/metrics" for pod, address in scrape_urls.items()}
        if len(active) == len(PODS) and found == expected:
            return {pod: "up" for pod in found}
        return {}

    def rules():
        response = api(url, "/api/v1/rules?type=alert")
        groups = response.get("data", {}).get("groups", [])
        found = {r["name"]: r["state"] for group in groups for r in group["rules"] if r["health"] == "ok"}
        return found if set(found) == ALERTS else {}

    return {
        "version": wait_for(lambda: api(url, "/api/v1/status/buildinfo").get("data", {}).get("version"),
                            "Prometheus build info"),
        "targets": wait_for(targets, "both Prometheus scrape targets to be up"),
        "samples": {metric: wait_for(lambda: gateway_samples(url, metric), f"{metric} on both gateways")
                    for metric in ("curral_gateway_capacity", "curral_gateway_ready_workers")},
        "alerts": wait_for(rules, "all three Prometheus alert rules to be healthy"),
    }


def verify_grafana(url, prom_url):
    health = wait_for(lambda: api(url, "/api/health").get("version"), "Grafana API")

    def dashboard():
        payload = api(url, f"/api/dashboards/uid/{DASHBOARD}")
        model = payload.get("dashboard", {})
        panels = model.get("panels", [])
        if (model.get("uid") == DASHBOARD and payload.get("meta", {}).get("provisioned") and panels
                and all(p.get("datasource", {}).get("uid") == DATASOURCE for p in panels)):
            return {"uid": DASHBOARD, "panels": len(panels), "provisioned": True}
        return {}

    def datasource():
        data = api(url, f"/api/datasources/uid/{DATASOURCE}")
        return data.get("uid") == DATASOURCE and data.get("type") == "prometheus" and data.get("url") == prom_url

    wait_for(datasource, "Grafana Prometheus data source")
    return {"version": health, "dashboard": wait_for(dashboard, "provisioned Grafana dashboard"),
            "datasource_uid": DATASOURCE,
            "proxied_samples": wait_for(lambda: gateway_samples(url + f"/api/datasources/proxy/uid/{DATASOURCE}",
                                                                "curral_gateway_capacity"),
                                        "gateway capacity samples through Grafana")}


def write_result(output, result):
    with tempfile.NamedTemporaryFile(dir=output, prefix=".observe-result-", mode="w", encoding="utf-8",
                                     delete=False) as handle:
        temp = Path(handle.name)
        try:
            json.dump(result, handle, indent=2, allow_nan=False)
            handle.write("\n")
            handle.close()
            temp.replace(output / "result.json")
        finally:
            temp.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description="Verify local monitoring of the two Curral lab gateways")
    parser.add_argument("output_dir", type=Path, help="existing private directory for result.json")
    parser.add_argument("--keep-open", action="store_true", help="serve the dashboard until Ctrl-C")
    args = parser.parse_args()
    output = args.output_dir.resolve()
    if not output.is_dir() or output.stat().st_uid != os.getuid() or output.stat().st_mode & 0o077:
        parser.error("output_dir must be an existing private directory owned by you (e.g. mode 0700)")

    # Config files need to be readable inside the containers. Their parent stays private.
    os.umask(0o022)
    def stop(_signum, _frame):
        global STOP_REQUESTED
        STOP_REQUESTED = True

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, stop)

    result = {"status": "error", "namespace": NAMESPACE,
              "images": {"prometheus": PROM_IMAGE, "grafana": GRAFANA_IMAGE}}
    stage = "preflight"
    with tempfile.TemporaryDirectory(prefix="curral-observe-", dir="/tmp") as work:
        lab = Lab(Path(work))
        try:
            context = settings()
            result["context"] = context
            stage = "port-forward"
            scrape_urls = {pod: f"127.0.0.1:{lab.forward(context, pod)}" for pod in PODS}
            prom_url, grafana_url = loopback_urls()
            stage = "start monitoring containers"
            lab.prometheus(prom_url, scrape_urls)
            lab.grafana(grafana_url, prom_url)
            stage = "verify Prometheus"
            result["prometheus"] = verify_prometheus(lab, prom_url, scrape_urls)
            stage = "verify Grafana"
            result["grafana"] = verify_grafana(grafana_url, prom_url)
            lab.check_forwards()
            result["status"] = "ok"
            if args.keep_open and not STOP_REQUESTED:
                stage = "interactive session"
                result["cleanup"] = "pending"
                write_result(output, result)
                print(f"Grafana: {grafana_url}/d/{DASHBOARD}  Prometheus: {prom_url}", flush=True)
                while not STOP_REQUESTED:
                    lab.check_forwards()
                    time.sleep(0.5)
        except ObserveError as exc:
            result.update(status="error", stage=stage, error=str(exc))
        except (OSError, ValueError, KeyError, TypeError) as exc:
            result.update(status="error", stage=stage, error=type(exc).__name__)
        finally:
            errors = lab.cleanup()
            result["cleanup"] = "error" if errors else "ok"
            if errors:
                result.update(status="error", cleanup_errors=errors)
            write_result(output, result)
    if result["status"] != "ok":
        print(f"Observe failed during {result.get('stage', 'cleanup')}: "
              f"{result.get('error', '; '.join(result.get('cleanup_errors', [])))}", file=sys.stderr)
        return 1
    print(f"Monitoring verified. Result: {output / 'result.json'}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
