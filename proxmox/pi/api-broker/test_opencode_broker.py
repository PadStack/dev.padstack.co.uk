import http.client
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


class UpstreamHandler(BaseHTTPRequestHandler):
    seen = []

    def log_message(self, *args):
        pass

    def do_GET(self):
        type(self).seen.append((self.path, self.headers.get("Authorization"), self.headers.get("Host")))
        if self.path == "/inference/go/v1/models":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            for chunk in (b'{"models":', b'[{"id":"kimi"}]}'):
                self.wfile.write(f"{len(chunk):X}\r\n".encode() + chunk + b"\r\n")
            self.wfile.write(b"0\r\n\r\n")
        else:
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()


class BrokerTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        root = Path(self.temp.name)
        self.tokens = root / "tokens.json"
        self.tokens.write_text(json.dumps({"tokens": {"user-a": "a" * 64}}))
        os.chmod(self.tokens, 0o600)
        self.key = root / "opencode.env"
        self.key.write_text("OPENCODE_API_KEY=real-upstream-secret\n")
        os.chmod(self.key, 0o600)
        UpstreamHandler.seen = []
        self.upstream = ThreadingHTTPServer(("127.0.0.1", 0), UpstreamHandler)
        threading.Thread(target=self.upstream.serve_forever, daemon=True).start()
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        env = dict(os.environ)
        env.update({
            "PADSTACK_BROKER_PORT": str(self.port),
            "PADSTACK_BROKER_TOKENS": str(self.tokens),
            "PADSTACK_OPENCODE_KEY_FILE": str(self.key),
            "PADSTACK_OPENCODE_ORIGIN": f"http://127.0.0.1:{self.upstream.server_port}",
        })
        self.proc = subprocess.Popen(
            [sys.executable, str(Path(__file__).with_name("opencode_broker.py"))],
            env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
        )
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                self.fail(self.proc.stderr.read().decode())
            try:
                status, _ = self.request("/healthz")
                if status == 200:
                    break
            except OSError:
                time.sleep(0.05)
        else:
            self.fail("broker did not start")

    def tearDown(self):
        self.proc.terminate()
        self.proc.wait(timeout=5)
        self.proc.stderr.close()
        self.upstream.shutdown()
        self.upstream.server_close()
        self.temp.cleanup()

    def request(self, path, token=None):
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        headers = {"Authorization": "Bearer " + token} if token else {}
        connection.request("GET", path, headers=headers)
        response = connection.getresponse()
        body = response.read()
        status = response.status
        connection.close()
        return status, body

    def test_auth_streaming_and_real_key_injection(self):
        self.assertEqual(self.request("/inference/go/v1/models")[0], 401)
        self.assertEqual(self.request("/inference/go/v1/models", "b" * 64)[0], 401)
        status, body = self.request("/inference/go/v1/models", "a" * 64)
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body), {"models": [{"id": "kimi"}]})
        path, authorization, host = UpstreamHandler.seen[-1]
        self.assertEqual(path, "/inference/go/v1/models")
        self.assertEqual(authorization, "Bearer real-upstream-secret")
        self.assertNotIn("a" * 64, authorization)
        self.assertEqual(host, f"127.0.0.1:{self.upstream.server_port}")

    def test_path_and_health(self):
        self.assertEqual(self.request("/healthz")[0], 200)
        self.assertEqual(self.request("/other", "a" * 64)[0], 404)


if __name__ == "__main__":
    unittest.main()
