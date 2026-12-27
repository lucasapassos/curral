"""Offline tests for the in-cluster scale client."""

from http.client import BadStatusLine
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

if __package__:
    from . import kube_api
else:
    import kube_api


class KubeAPITest(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.token = self.root / "token"
        self.token.write_text("secret-one\n")
        environment = patch.dict(os.environ, {
            "KUBERNETES_SERVICE_HOST": "fd00::1",
            "KUBERNETES_SERVICE_PORT": "8443",
            "HTTPS_PROXY": "https://invalid.example",
        }, clear=True)
        environment.start()
        self.addCleanup(environment.stop)
        tls = patch.object(kube_api.ssl, "create_default_context")
        self.context = tls.start()
        self.addCleanup(tls.stop)
        transport = patch.object(kube_api, "HTTPSConnection")
        self.connect = transport.start()
        self.addCleanup(transport.stop)
        self.connection = self.connect.return_value
        self.response = self.connection.getresponse.return_value.__enter__.return_value
        self.response.status = 200
        self.response.length = 0
        self.api = kube_api.KubeAPI("workers", self.root)
        self.path = "/apis/apps/v1/namespaces/workers/statefulsets/batch/scale"
        self.scale = {
            "kind": "Scale", "apiVersion": "autoscaling/v1",
            "metadata": {"name": "batch", "namespace": "workers",
                         "resourceVersion": "opaque-v1"},
            "spec": {"replicas": 2}, "status": {"replicas": 1},
        }
        self.respond()

    def respond(self):
        self.response.read.return_value = json.dumps(self.scale).encode()

    def test_conditional_replace_and_token_rotation(self):
        self.assertEqual(self.api.get_scale("batch"), (2, "opaque-v1"))
        self.context.assert_called_once_with(cafile=str(self.root / "ca.crt"))
        self.connect.assert_called_once_with("fd00::1", 8443, timeout=5,
                                             context=self.context.return_value)
        self.connection.request.assert_called_once_with(
            "GET", self.path, body=None,
            headers={"Authorization": "Bearer secret-one", "Accept": "application/json"})
        self.token.write_text("secret-two")
        self.scale["metadata"]["resourceVersion"] = "opaque-v2"
        self.scale["spec"] = {}
        self.respond()
        self.assertIsNone(self.api.set_scale("batch", 0, "opaque-v1"))
        request = self.connection.request.call_args
        self.assertEqual(request.args, ("PUT", self.path))
        self.assertEqual(request.kwargs["headers"]["Authorization"], "Bearer secret-two")
        self.assertEqual(request.kwargs["headers"]["Content-Type"], "application/json")
        self.assertEqual(json.loads(request.kwargs["body"]), {
            "apiVersion": "autoscaling/v1", "kind": "Scale",
            "metadata": {"name": "batch", "namespace": "workers",
                         "resourceVersion": "opaque-v1"},
            "spec": {"replicas": 0},
        })
        self.assertEqual(self.connection.close.call_count, 2)

    def test_http_errors_never_follow_redirects_or_retry(self):
        self.response.reason = "secret-one"
        self.response.read.return_value = b"secret-one"
        for status in (301, 307, 401, 403, 409, 429, 500):
            with self.subTest(status=status):
                self.connect.reset_mock()
                self.response.status = status
                with self.assertRaisesRegex(kube_api.KubeError, str(status)) as error:
                    self.api.set_scale("batch", 2, "opaque-v1")
                self.assertNotIn("secret", str(error.exception))
                self.connection.request.assert_called_once()
                self.response.read.assert_not_called()
                self.connection.close.assert_called_once()

    def test_request_errors_are_sanitized(self):
        for failure in (TimeoutError("secret-one"), BadStatusLine("secret-one")):
            self.connection.getresponse.side_effect = failure
            with self.assertRaises(kube_api.KubeError) as error:
                self.api.get_scale("batch")
            self.assertNotIn("secret", str(error.exception))
            self.assertTrue(error.exception.__suppress_context__)

    def test_missing_or_invalid_credentials(self):
        self.token.unlink()
        with self.assertRaises(kube_api.KubeError):
            self.api.get_scale("batch")
        for value in ("", "secret\r\nInjected: header"):
            self.token.write_text(value)
            with self.assertRaises(kube_api.KubeError):
                self.api.get_scale("batch")
        self.token.write_text("secret-one")
        self.context.side_effect = OSError("secret-one")
        with self.assertRaises(kube_api.KubeError) as error:
            self.api.get_scale("batch")
        self.assertNotIn("secret", str(error.exception))
        self.connect.assert_not_called()

    def test_invalid_inputs_do_not_connect(self):
        for value in ("", "../other", "a/b", "a?query", "a#frag", "a%20b"):
            with self.assertRaises(kube_api.KubeError):
                kube_api.KubeAPI(value, self.root)
            with self.assertRaises(kube_api.KubeError):
                self.api.get_scale(value)
        for count in (True, -1, 2**31, 1.5, "3", None):
            with self.assertRaises(kube_api.KubeError):
                self.api.set_scale("batch", count, "v1")
        for version in (None, 1, " ", ""):
            with self.assertRaises(kube_api.KubeError):
                self.api.set_scale("batch", 1, version)
        os.environ["KUBERNETES_SERVICE_HOST"] = "attacker.example/path"
        with self.assertRaises(kube_api.KubeError):
            kube_api.KubeAPI("workers", self.root)
        self.connect.assert_not_called()

    def test_bounded_and_well_formed_response(self):
        for data in (b"secret-one", b"\xff", b"[]", b"{}", b" " * 65537):
            self.response.read.return_value = data
            with self.assertRaises(kube_api.KubeError) as error:
                self.api.get_scale("batch")
            self.assertNotIn("secret", str(error.exception))
            self.response.read.assert_called_with(65537)
        self.respond()
        self.response.length = 1
        with self.assertRaises(kube_api.KubeError):
            self.api.get_scale("batch")

    def test_invalid_scale_and_mismatched_write(self):
        for field, invalid in (
            ("kind", "Status"), ("apiVersion", "apps/v1"), ("spec", None),
            ("spec", {"replicas": True}), ("spec", {"replicas": -1}),
            ("metadata", dict(self.scale["metadata"], namespace="other")),
            ("metadata", dict(self.scale["metadata"], name="other")),
            ("metadata", dict(self.scale["metadata"], resourceVersion="")),
        ):
            with self.subTest(field=field, invalid=invalid):
                with patch.dict(self.scale, {field: invalid}):
                    self.respond()
                    with self.assertRaises(kube_api.KubeError):
                        self.api.get_scale("batch")
        self.respond()
        with self.assertRaises(kube_api.KubeError):
            self.api.set_scale("batch", 3, "opaque-v1")


if __name__ == "__main__":
    unittest.main()
