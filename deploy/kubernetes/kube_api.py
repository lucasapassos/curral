"""Direct in-cluster access to StatefulSet scales. RBAC scopes the allowed names."""

from contextlib import closing
from http.client import HTTPSConnection, HTTPException
from ipaddress import ip_address
import json
import os
from pathlib import Path
import re
import ssl


_LABEL = re.compile(r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?")
_MAX_RESPONSE = 64 * 1024
_TIMEOUT = 5


class KubeError(Exception):
    """Safe to log without exposing credentials or server response text."""


def _valid_name(value):
    return (isinstance(value, str) and len(value) <= 253
            and all(_LABEL.fullmatch(label) for label in value.split(".")))


def _validate_scale(replicas, version):
    if type(replicas) is not int or not 0 <= replicas <= 2**31 - 1:
        raise KubeError("Invalid scale replica count")
    if not isinstance(version, str) or not version.strip() or len(version) > 4096:
        raise KubeError("Invalid scale resource version")


class KubeAPI:
    def __init__(self, namespace, credentials=Path("/var/run/secrets/kubernetes.io/serviceaccount")):
        if not isinstance(namespace, str) or not _LABEL.fullmatch(namespace):
            raise KubeError("Invalid Kubernetes namespace")
        self.namespace = namespace
        self.credentials = Path(credentials)
        try:
            host = os.environ["KUBERNETES_SERVICE_HOST"]
            if not _valid_name(host):
                host = str(ip_address(host))
            port = int(os.environ.get("KUBERNETES_SERVICE_PORT_HTTPS")
                       or os.environ["KUBERNETES_SERVICE_PORT"])
            if not 1 <= port <= 65535:
                raise ValueError
        except (KeyError, ValueError):
            raise KubeError("Invalid Kubernetes service endpoint") from None
        self.host, self.port = host, port

    def get_scale(self, name: str) -> tuple[int, str]:
        """Return desired replicas and the opaque version for a conditional write."""
        return self._request(name, "GET")

    def set_scale(self, name: str, replicas: int, resource_version: str) -> None:
        """Attempt one replacement. Reconcile from a fresh read after any failure."""
        if not _valid_name(name):
            raise KubeError("Invalid StatefulSet name")
        _validate_scale(replicas, resource_version)
        body = json.dumps({
            "apiVersion": "autoscaling/v1",
            "kind": "Scale",
            "metadata": {"name": name, "namespace": self.namespace,
                         "resourceVersion": resource_version},
            "spec": {"replicas": replicas},
        }).encode("utf-8")
        actual, _ = self._request(name, "PUT", body)
        if actual != replicas:
            raise KubeError("Unexpected scale after replacement")

    def _request(self, name, method, body=None):
        if not _valid_name(name):
            raise KubeError("Invalid StatefulSet name")
        path = f"/apis/apps/v1/namespaces/{self.namespace}/statefulsets/{name}/scale"
        try:
            # Reopen projected files on each call to pick up rotations.
            token = (self.credentials / "token").read_text(encoding="ascii").strip()
            if not re.fullmatch(r"[A-Za-z0-9._~+/-]+=*", token):
                raise KubeError("Invalid Kubernetes service account token")
            context = ssl.create_default_context(cafile=str(self.credentials / "ca.crt"))
            headers = {"Authorization": "Bearer " + token, "Accept": "application/json"}
            if body is not None:
                headers["Content-Type"] = "application/json"
            # A direct connection ignores proxy variables and never follows redirects.
            with closing(HTTPSConnection(self.host, self.port, timeout=_TIMEOUT,
                                         context=context)) as connection:
                connection.request(method, path, body=body, headers=headers)
                with connection.getresponse() as response:
                    if response.status != 200:
                        raise KubeError(f"Kubernetes scale {method} failed (HTTP {response.status})")
                    data = response.read(_MAX_RESPONSE + 1)
                    if len(data) > _MAX_RESPONSE or response.length:
                        raise KubeError("Oversized or incomplete Kubernetes scale response")
        except (OSError, HTTPException, ValueError, OverflowError):
            raise KubeError(f"Kubernetes scale {method} request failed") from None

        try:
            scale = json.loads(data.decode("utf-8"))
            metadata = scale["metadata"]
            if (scale["apiVersion"] != "autoscaling/v1" or scale["kind"] != "Scale"
                    or metadata["name"] != name or metadata["namespace"] != self.namespace):
                raise KubeError("Unexpected Kubernetes scale identity")
            version = metadata["resourceVersion"]
            # ScaleSpec uses omitempty for zero replicas.
            replicas = 0 if scale["spec"] == {} else scale["spec"]["replicas"]
        except (ValueError, TypeError, KeyError, RecursionError):
            raise KubeError("Malformed Kubernetes scale response") from None
        _validate_scale(replicas, version)
        return replicas, version
