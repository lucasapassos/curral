from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, HTTPServer
from threading import Thread
import unittest

from curral import Client, CurralError


@contextmanager
def serve(handle):
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            handle(self)

    with HTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01})
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


class RedirectTest(unittest.TestCase):
    def test_redirect_is_refused(self):
        received = []

        def target(req):
            received.append(req.path)
            req.send_response(200)
            req.end_headers()
            req.wfile.write(b'{"tables":[]}')

        with serve(target) as other_origin:
            def redirect(req):
                received.append(req.headers)
                req.send_response(302)
                req.send_header("Location", other_origin + "/schema")
                req.send_header("X-Request-Id", "local-redirect")
                req.end_headers()

            with serve(redirect) as origin:
                client = Client(origin, token="test-token", timeout=2).with_identity("test-user")
                with self.assertRaises(CurralError) as raised:
                    client.schema()

        self.assertEqual(raised.exception.status, 302)
        self.assertEqual(raised.exception.request_id, "local-redirect")
        self.assertEqual(len(received), 1)
        self.assertEqual(received[0]["Authorization"], "Bearer test-token")
        self.assertTrue(received[0]["X-Curral-Execution-Context"])
