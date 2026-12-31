#!/usr/bin/env python3
"""Per-user OpenCode Go credential broker for isolated Pi workers.

Workers receive a token from tokens.json and a dummy OPENCODE_API_KEY. This
loopback-only service validates that token, then injects the real upstream key.
It never logs prompts, response bodies, API keys, or worker tokens.
"""
from __future__ import annotations

import http.client
import hmac
import json
import os
import ssl
import threading
import time
from collections import defaultdict, deque
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

HOST = os.environ.get("PADSTACK_BROKER_HOST", "127.0.0.1")
PORT = int(os.environ.get("PADSTACK_BROKER_PORT", "8194"))
PREFIX = "/inference/go"
MAX_BODY = int(os.environ.get("PADSTACK_BROKER_MAX_BODY", str(25 * 1024 * 1024)))
MAX_PER_MINUTE = int(os.environ.get("PADSTACK_BROKER_PER_USER_RPM", "120"))
MAX_ACTIVE_PER_USER = int(os.environ.get("PADSTACK_BROKER_ACTIVE_PER_USER", "4"))
TOKEN_FILE = Path(os.environ.get("PADSTACK_BROKER_TOKENS", "/var/lib/pi-workers/api-tokens.json"))
KEY_FILE = Path(os.environ.get("PADSTACK_OPENCODE_KEY_FILE", "/etc/padstack/pi/opencode.env"))
UPSTREAM = urlsplit(os.environ.get("PADSTACK_OPENCODE_ORIGIN", "https://opencode.ai"))
HOP_HEADERS = {
    "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
    "te", "trailer", "transfer-encoding", "upgrade", "host", "content-length",
}


class TokenBook:
    def __init__(self, path: Path):
        self.path = path
        self._mtime_ns = -1
        self._tokens: dict[str, str] = {}
        self._lock = threading.Lock()

    def _reload(self) -> None:
        stat = self.path.stat()
        if stat.st_mtime_ns == self._mtime_ns:
            return
        if stat.st_uid != 0 or stat.st_mode & 0o077:
            raise RuntimeError("token file must be root-owned and mode 600")
        payload = json.loads(self.path.read_text())
        tokens = payload["tokens"]
        if not isinstance(tokens, dict):
            raise RuntimeError("invalid token map")
        checked: dict[str, str] = {}
        for user_id, token in tokens.items():
            if not isinstance(user_id, str) or not isinstance(token, str) or len(token) < 32:
                raise RuntimeError("invalid token entry")
            checked[user_id] = token
        with self._lock:
            self._tokens = checked
            self._mtime_ns = stat.st_mtime_ns

    def valid(self, user_id: str, candidate: str) -> bool:
        self._reload()
        with self._lock:
            expected = self._tokens.get(user_id, "")
        return bool(expected) and hmac.compare_digest(expected, candidate)

    def user_for(self, candidate: str) -> str | None:
        self._reload()
        with self._lock:
            entries = list(self._tokens.items())
        for user_id, expected in entries:
            if hmac.compare_digest(expected, candidate):
                return user_id
        return None


TOKENS = TokenBook(TOKEN_FILE)
RATE_LOCK = threading.Lock()
REQUESTS: dict[str, deque[float]] = defaultdict(deque)
ACTIVE: dict[str, int] = defaultdict(int)


def admit(user_id: str) -> bool:
    now = time.monotonic()
    with RATE_LOCK:
        requests = REQUESTS[user_id]
        while requests and requests[0] < now - 60:
            requests.popleft()
        if len(requests) >= MAX_PER_MINUTE or ACTIVE[user_id] >= MAX_ACTIVE_PER_USER:
            return False
        requests.append(now)
        ACTIVE[user_id] += 1
        return True


def release(user_id: str) -> None:
    with RATE_LOCK:
        ACTIVE[user_id] = max(0, ACTIVE[user_id] - 1)


def upstream_key() -> str:
    for line in KEY_FILE.read_text().splitlines():
        if line.startswith("OPENCODE_API_KEY="):
            value = line.split("=", 1)[1].strip()
            if value:
                return value
    raise RuntimeError("OpenCode key is not configured")


class BrokerHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "PadStackOpenCodeBroker/1.0"

    def log_message(self, fmt: str, *args: object) -> None:
        # Avoid query strings and request data; only method/status template values
        # supplied by our code are ever logged.
        if os.environ.get("PADSTACK_BROKER_LOG", "0") == "1":
            super().log_message(fmt, *args)

    def _json(self, status: int, message: str) -> None:
        body = json.dumps({"error": message}).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def _authorized_user(self) -> str | None:
        header = self.headers.get("Authorization", "")
        if not header.startswith("Bearer "):
            return None
        return TOKENS.user_for(header[7:])

    def do_GET(self) -> None: self._handle()
    def do_POST(self) -> None: self._handle()
    def do_PUT(self) -> None: self._handle()
    def do_PATCH(self) -> None: self._handle()
    def do_DELETE(self) -> None: self._handle()
    def do_HEAD(self) -> None: self._handle()

    def _handle(self) -> None:
        if self.path == "/healthz" and self.command in {"GET", "HEAD"}:
            self._json(200, "ok")
            return
        parsed = urlsplit(self.path)
        if not parsed.path.startswith(PREFIX + "/") or parsed.fragment:
            self._json(404, "not found")
            return
        try:
            user_id = self._authorized_user()
        except (OSError, ValueError, RuntimeError, json.JSONDecodeError):
            self._json(503, "credential broker unavailable")
            return
        if user_id is None:
            self._json(401, "unauthorized")
            return
        if not admit(user_id):
            self._json(429, "request limit exceeded")
            return
        try:
            self._proxy(user_id, parsed)
        except (OSError, http.client.HTTPException, RuntimeError, ssl.SSLError):
            if not self.wfile.closed:
                self._json(502, "upstream request failed")
        finally:
            release(user_id)

    def _proxy(self, user_id: str, parsed: object) -> None:
        del user_id  # Authorization is complete; no user data is sent in logs.
        if self.headers.get("Transfer-Encoding"):
            self._json(411, "content-length required")
            return
        length = int(self.headers.get("Content-Length", "0"))
        if length < 0 or length > MAX_BODY:
            self._json(413, "request body too large")
            return
        body = self.rfile.read(length) if length else None
        headers = {
            key: value for key, value in self.headers.items()
            if key.lower() not in HOP_HEADERS and key.lower() != "authorization"
        }
        headers["Authorization"] = "Bearer " + upstream_key()
        headers["Connection"] = "close"
        if UPSTREAM.scheme == "https":
            connection = http.client.HTTPSConnection(
                UPSTREAM.hostname, UPSTREAM.port or 443,
                timeout=300, context=ssl.create_default_context(),
            )
        else:
            connection = http.client.HTTPConnection(UPSTREAM.hostname, UPSTREAM.port or 80, timeout=300)
        target = parsed.path + (("?" + parsed.query) if parsed.query else "")
        connection.request(self.command, target, body=body, headers=headers)
        response = connection.getresponse()
        try:
            self.send_response(response.status, response.reason)
            for key, value in response.getheaders():
                if key.lower() not in HOP_HEADERS:
                    self.send_header(key, value)
            no_body = self.command == "HEAD" or response.status in {204, 304}
            if not no_body:
                self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            while True:
                chunk = response.read(64 * 1024)
                if not chunk:
                    break
                if not no_body:
                    self.wfile.write(f"{len(chunk):X}\r\n".encode() + chunk + b"\r\n")
            if not no_body:
                self.wfile.write(b"0\r\n\r\n")
        finally:
            response.close()
            connection.close()


def main() -> None:
    if UPSTREAM.scheme not in {"http", "https"} or not UPSTREAM.hostname:
        raise SystemExit("invalid PADSTACK_OPENCODE_ORIGIN")
    server = ThreadingHTTPServer((HOST, PORT), BrokerHandler)
    server.daemon_threads = True
    server.serve_forever()


if __name__ == "__main__":
    main()
