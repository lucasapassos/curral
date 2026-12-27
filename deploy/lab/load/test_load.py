import json
from io import BytesIO
from unittest.mock import patch
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import ssl
import subprocess
import sys
import tempfile
import threading
import unittest

import workload as load
from compare_gateway import certificates


EXPORT = b"".join(json.dumps({"id": i, "amount": i % 100}).encode() + b"\n"
                  for i in range(load.EXPORT_ROWS))
METRICS = b"""curral_gateway_capacity 2
curral_gateway_worker_pressure_valid{worker="private"} 1
curral_gateway_worker_cpu_ratio{worker="private"} 0.4
curral_gateway_worker_pressure_valid{worker="stale"} 0
curral_gateway_worker_cpu_ratio{worker="stale"} 1
curral_gateway_queued{class="batch"} 1
process_resident_memory_bytes 123
"""


class Fixture(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(METRICS)

    def do_POST(self):
        query = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        for kind, (sql, expected) in load.QUERIES.items():
            if query["sql"] == sql and self.path == "/v1/query":
                token = self.headers["Authorization"].removeprefix("Bearer secret-")
                if (kind, token) in load.NUMBERED and token != f"{kind}-0":
                    self.send_response(429)
                    self.end_headers()
                    self.wfile.write(b'{"error":"concurrency limit reached"}')
                    return
                if token not in (load.USERS[kind], f"{kind}-0"):
                    break
                self.send_response(200)
                if query["format"] == "ndjson":
                    self.send_header("Content-Type", "application/x-ndjson")
                    body = EXPORT
                else:
                    self.send_header("Content-Type", "application/json")
                    body = json.dumps({"row_count": 1, "data": [{"n": expected}]}).encode()
                self.end_headers()
                self.wfile.write(body)
                return
        self.send_error(403)


class LoadTests(unittest.TestCase):
    def test_scheduled_users_rotate_per_class(self):
        from arrivals import Credentials
        users = Credentials({user: user for _, user in load.NUMBERED})
        self.assertEqual(users["interactive"], "interactive-0")
        self.assertEqual([users["batch"] for _ in range(4)], ["heavy-0", "heavy-1", "heavy-2", "heavy-0"])
        self.assertEqual(users["interactive"], "interactive-1")

    def test_arrival_report_charges_refusals(self):
        import arrivals
        from horizontal_load import Result
        rows = {"interactive": [Result("valid", .1)] * 98 + [Result("rejected", .2)] * 2,
                "batch": [Result("valid", 2)] * 19 + [Result("timeout", 8)]}
        with patch.object(load, "fixture_keys", return_value={v: v for _, v in load.NUMBERED}), \
                patch.object(arrivals, "Target"), patch.object(arrivals, "run_step", return_value=(rows, 10)):
            report = arrivals.measure(Path("."), 10, {"interactive": 10, "batch": 2})
        self.assertFalse(report["ok"])
        self.assertTrue(report["classes"]["batch"]["meets_objective"])
        self.assertEqual(report["classes"]["interactive"]["success_fraction"], .98)

    def test_window_limit(self):
        for local in (False, True):
            argv = ["load", "--directory", ".", "--output", "report.json", "--seconds"]
            with patch.object(sys, "argv", [*argv, "3600"]):
                self.assertEqual(load.options("test", local=local).seconds, 3600)
            with patch.object(sys, "argv", [*argv, "3601"]), patch("sys.stderr"), self.assertRaises(SystemExit):
                load.options("test", local=local)

    def test_quota(self):
        for message, outcome in (("identity capacity exhausted", "identity_limit"),
                                 ("concurrency limit reached", "quota"),
                                 ("unrelated", "unexpected_429")):
            self.assertEqual(load.quota_outcome(BytesIO(json.dumps({"error": message}).encode())), outcome)
        self.assertEqual(load.quota_outcome(BytesIO(b"bad")), "unexpected_429")

    def test_shared_burst(self):
        keys = {name: name for name in load.USERS.values()}
        # Hold the first wave until all clients are in flight.
        wave = threading.Barrier(25)

        def respond(port, context, token, kind, *args, **kwargs):
            self.assertEqual(token, load.USERS[kind])
            wave.wait(timeout=5)
            if kind == "interactive":
                return 429, "identity_limit", 0
            return 503, "refused", 0

        with patch.object(load, "request", respond):
            report = load.measure(1, 0, keys, None, burst=True)
        self.assertFalse(report["ok"])
        self.assertEqual(report["identities"], 3)
        self.assertEqual(report["expected_429"], 20)
        self.assertEqual(report["failures"], 5)

    def test_partial_keys(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in load.USERS.values():
                (root / (name + ".token")).write_text(name)
            self.assertEqual(len(load.fixture_keys(root, True)), 3)
            (root / "interactive-0.token").write_text("same")
            with self.assertRaises(FileNotFoundError):
                load.fixture_keys(root, True)
            for _, name in load.NUMBERED:
                (root / (name + ".token")).write_text("same")
            with self.assertRaises(ValueError):
                load.fixture_keys(root, True)
            self.assertEqual(len(load.fixture_keys(root, False)), 3)

    def test_validation(self):
        self.assertTrue(load.validate("export", None, EXPORT))
        for body in (EXPORT[:-1], EXPORT + b"{}\n", EXPORT.replace(b'"id": 1,', b'"id": 2,', 1)):
            self.assertFalse(load.validate("export", None, body))
        for body in (b'{"data":[{"n":8}],"row_count":1}', b'{"data":[{"n":7}],"row_count":1,"error":"x"}'):
            self.assertFalse(load.validate("interactive", 7, body))

    def test_accounting(self):
        stats = load.Stats()
        self.assertIsNone(stats.report(1)["success_ms"]["p50"])
        for i in range(1, 101):
            stats.record(200, "ok", 10, i)
        stats.record(429, "refused", 0, 1)
        stats.record(200, "invalid", 0, 1)
        stats.record(None, "transport", 0, 1)
        report = stats.report(10)
        self.assertEqual(report["success_ms"], dict(p50=50000, p95=95000, p99=99000))
        self.assertEqual(report["validated_qps"], 10)
        self.assertEqual(report["failures"], 3)
        self.assertEqual(report["refused"], 1)

    def test_missing_or_stale(self):
        with self.assertRaises(ValueError):
            load.gauges("curral_gateway_capacity NaN", True)
        with self.assertRaises(ValueError):
            load.gauges("unrelated 1", True)
        point = load.gauges("curral_gateway_capacity 1", True)
        self.assertIsNone(point["max_worker_cpu_ratio"])

    def test_forward(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            certificates(root)
            for name in load.USERS.values():
                (root / (name + ".token")).write_text("secret-" + name)
            tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            tls.minimum_version = ssl.TLSVersion.TLSv1_2
            tls.load_cert_chain(root / "worker.pem", root / "worker.key")
            servers = []
            for secure in (True, False):
                server = ThreadingHTTPServer(("127.0.0.1", 0), Fixture)
                self.addCleanup(server.server_close)
                if secure:
                    server.socket.listen(64)
                    server.socket = tls.wrap_socket(server.socket, server_side=True)
                threading.Thread(target=server.serve_forever, daemon=True).start()
                self.addCleanup(server.shutdown)
                servers.append(str(server.server_port))
            output = root / "result.json"
            command = [sys.executable, "-B", Path(__file__).with_name("run.py"),
                       "--seconds", "1", "--directory", root, "--port", servers[0],
                       "--metrics", servers[1], "--output", output]
            subprocess.run(command, check=True, timeout=15)
            body = output.read_text()
            for value in ("secret-", "private", "SELECT", str(root)):
                self.assertNotIn(value, body)
            report = json.loads(body)
            self.assertEqual(report["concurrency"], 3)
            self.assertTrue(report["ok"])
            self.assertEqual(report["failures"], 0)
            self.assertEqual(report["trend"][0]["max_worker_cpu_ratio"], .4)
            self.assertGreaterEqual(len(report["trend"]), 2)
            for kind in load.USERS:
                self.assertGreater(report["workloads"][kind]["validated"], 0)
            for _, name in load.NUMBERED:
                (root / (name + ".token")).write_text("secret-" + name)
            subprocess.run([*command, "--burst"], check=True, timeout=15)
            report = json.loads(output.read_text())
            self.assertEqual(report["clients"], {"interactive": 20, "heavy": 3, "export": 2})
            self.assertEqual(report["identities"], 25)
            self.assertEqual(report["concurrency"], 25)
            self.assertEqual(report["expected_429"], 22)
            self.assertEqual(report["failures"], 0)
            for r in report["workloads"].values():
                self.assertGreaterEqual(r["validated"], 1)
                self.assertLessEqual(r["validated"], 4)
            self.assertNotIn("secret-", output.read_text())


if __name__ == "__main__":
    unittest.main()
