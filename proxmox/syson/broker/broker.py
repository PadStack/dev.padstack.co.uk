#!/usr/bin/env python3
"""Isolated per-project SysON runtime broker for LXC 101.

The trusted control plane allocates one database, role, HTTP port and native
project per PadStack project. Stop preserves all model data; only the explicit
purge endpoint drops a project database/role.
"""
from __future__ import annotations

import hashlib
import hmac
import http.client
import json
import os
import re
import secrets
import socket
import subprocess
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

HOST = os.environ.get("SYSON_BROKER_HOST", "192.168.4.201")
PORT = int(os.environ.get("SYSON_BROKER_PORT", "8195"))
TOKEN = os.environ.get("PADSTACK_AGENT_TOKEN", "")
STATE = Path(os.environ.get("SYSON_BROKER_STATE", "/var/lib/syson/broker/state.json"))
ENV_DIR = Path(os.environ.get("SYSON_INSTANCE_ENV_DIR", "/var/lib/syson/instances"))
PSQL = "/opt/syson/runtime/bin/psql"
PG_SOCKET = "/run/syson-postgres"
PG_ADMIN_USER = "syson"
HTTP_HOST = os.environ.get("SYSON_HTTP_HOST", HOST)
PORT_RANGE = tuple(range(int(os.environ.get("SYSON_PORT_FIRST", "8100")), int(os.environ.get("SYSON_PORT_LAST", "8104")) + 1))
UUID_RE = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\Z")
LOCK = threading.RLock()


def canonical(value: str) -> str:
    if not isinstance(value, str):
        raise ValueError("invalid project")
    normalized = str(uuid.UUID(value))
    if normalized != value.lower():
        raise ValueError("invalid project")
    return normalized


def names(project_id: str) -> tuple[str, str, str]:
    suffix = project_id.replace("-", "")
    return f"syson_{suffix}", f"syson_{suffix}", f"syson-project@{project_id}.service"


def load_state() -> dict:
    if not STATE.exists():
        return {"version": 1, "projects": {}}
    data = json.loads(STATE.read_text())
    if data.get("version") != 1 or not isinstance(data.get("projects"), dict):
        raise RuntimeError("unsupported broker state")
    return data


def save_state(data: dict) -> None:
    STATE.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    temporary = STATE.with_suffix(".tmp")
    with temporary.open("w") as handle:
        json.dump(data, handle, sort_keys=True, indent=2)
        handle.write("\n")
        handle.flush()
        os.fsync(handle.fileno())
    os.chmod(temporary, 0o600)
    os.replace(temporary, STATE)


def run(args: list[str], *, data: str | None = None, timeout: int = 60, check: bool = True) -> subprocess.CompletedProcess:
    env = {"PATH": "/opt/syson/runtime/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"}
    return subprocess.run(args, input=data, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          timeout=timeout, check=check, shell=False, env=env)


def sql(database: str, statement: str, timeout: int = 60) -> str:
    result = run(["runuser", "-u", "syson-pg", "--", PSQL, "-h", PG_SOCKET, "-U", PG_ADMIN_USER,
                  "-d", database, "-v", "ON_ERROR_STOP=1", "-tAc", statement], timeout=timeout)
    return result.stdout.strip()


def ensure_database(project_id: str, password: str) -> None:
    database, role, _ = names(project_id)
    # Identifiers derive only from a canonical UUID; the password is random hex.
    sql("postgres", f"""DO $$ BEGIN
      IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '{role}') THEN
        CREATE ROLE {role} LOGIN PASSWORD '{password}' NOSUPERUSER NOCREATEDB NOCREATEROLE;
      ELSE
        ALTER ROLE {role} LOGIN PASSWORD '{password}' NOSUPERUSER NOCREATEDB NOCREATEROLE;
      END IF;
    END $$;""")
    exists = sql("postgres", f"SELECT 1 FROM pg_database WHERE datname = '{database}'")
    if not exists:
        sql("postgres", f"CREATE DATABASE {database} OWNER {role}")
    sql("postgres", f"REVOKE CONNECT ON DATABASE {database} FROM PUBLIC; GRANT CONNECT ON DATABASE {database} TO {role};")
    # PostgreSQL's absent-ACL default otherwise leaves PUBLIC connect enabled.
    # The legacy application keeps access through its existing owner role.
    sql("postgres", "REVOKE CONNECT ON DATABASE syson FROM PUBLIC; GRANT CONNECT ON DATABASE syson TO syson;")


def unit_status(unit: str) -> str:
    result = run(["systemctl", "is-active", unit], check=False)
    return result.stdout.strip().splitlines()[0] if result.stdout.strip() else ("active" if result.returncode == 0 else "inactive")


def port_open(port: int) -> bool:
    try:
        connection = socket.create_connection((HTTP_HOST, port), timeout=1)
        connection.close()
        return True
    except OSError:
        return False


def allocate_port(data: dict, project_id: str) -> int:
    used = {int(record["port"]) for record in data["projects"].values() if record.get("port") is not None}
    for port in PORT_RANGE:
        if port not in used:
            return port
    raise RuntimeError("no SysON runtime capacity is available")


def wait_http(port: int) -> None:
    deadline = time.monotonic() + 240
    while time.monotonic() < deadline:
        try:
            connection = http.client.HTTPConnection(HTTP_HOST, port, timeout=3)
            connection.request("GET", "/")
            response = connection.getresponse()
            body = response.read(256 * 1024)
            connection.close()
            if response.status == 200 and b"<title>SysON</title>" in body:
                return
        except (OSError, http.client.HTTPException):
            pass
        time.sleep(1)
    raise RuntimeError("SysON did not become ready")


def graphql(port: int, query: str, variables: dict) -> dict:
    connection = http.client.HTTPConnection(HTTP_HOST, port, timeout=120)
    body = json.dumps({"query": query, "variables": variables})
    connection.request("POST", "/api/graphql", body=body, headers={"Content-Type": "application/json"})
    response = connection.getresponse()
    raw = response.read(4 * 1024 * 1024)
    connection.close()
    if response.status != 200:
        raise RuntimeError("SysON GraphQL request failed")
    payload = json.loads(raw)
    if payload.get("errors"):
        raise RuntimeError("SysON GraphQL returned errors")
    return payload["data"]


def find_native_project(port: int) -> str | None:
    data = graphql(port, "{ viewer { projects { edges { node { id name } } } } }", {})
    projects = data["viewer"]["projects"]["edges"]
    if not projects:
        return None
    if len(projects) != 1:
        raise RuntimeError("isolated SysON database contains multiple native projects")
    return projects[0]["node"]["id"]


def create_native_project(port: int, project_id: str) -> str:
    existing = find_native_project(port)
    if existing:
        return existing
    request_id = str(uuid.uuid4())
    try:
        data = graphql(port, """
          mutation createProject($input: CreateProjectInput!) {
            createProject(input: $input) {
              __typename
              ... on CreateProjectSuccessPayload { project { id } }
              ... on ErrorPayload { messages { body level } }
            }
          }
        """, {"input": {"id": request_id, "name": "PadStack " + project_id[:8],
                             "templateId": "sysmlv2-template", "libraryIds": []}})
    except (TimeoutError, OSError, http.client.HTTPException):
        # The mutation may have committed after the HTTP client timed out during
        # startup. Never issue a duplicate create: reconcile until it appears.
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            try:
                existing = find_native_project(port)
                if existing:
                    return existing
            except (RuntimeError, OSError, http.client.HTTPException):
                pass
            time.sleep(2)
        raise RuntimeError("native SysON project creation outcome is unknown")
    payload = data["createProject"]
    if payload["__typename"] != "CreateProjectSuccessPayload":
        raise RuntimeError("could not create the native SysON project")
    return payload["project"]["id"]


def public(project_id: str, record: dict) -> dict:
    port = record.get("port")
    unit = names(project_id)[2]
    return {"project_id": project_id, "syson_project_id": record["syson_project_id"],
            "upstream": f"http://{HTTP_HOST}:{port}" if port else None,
            "status": unit_status(unit) if port else "inactive", "port": port}


def allocate(project_id: str) -> dict:
    with LOCK:
        data = load_state()
        record = data["projects"].get(project_id)
        if record is None:
            record = {"syson_project_id": None, "port": None}
            data["projects"][project_id] = record
        if record.get("port") is None:
            record["port"] = allocate_port(data, project_id)
            save_state(data)
        port = record["port"]
        database, role, unit = names(project_id)
        if record.get("syson_project_id") and unit_status(unit) == "active" and port_open(port):
            return public(project_id, record)
        ENV_DIR.mkdir(mode=0o700, parents=True, exist_ok=True)
        env_path = ENV_DIR / f"{project_id}.env"
        if env_path.exists():
            password = next((line.split("=", 1)[1] for line in env_path.read_text().splitlines()
                             if line.startswith("SPRING_DATASOURCE_PASSWORD=")), "")
        else:
            password = secrets.token_hex(32)
        if not re.fullmatch(r"[0-9a-f]{64}", password):
            raise RuntimeError("invalid or missing instance database credential")
        ensure_database(project_id, password)
        content = f"""SPRING_DATASOURCE_URL=jdbc:postgresql://127.0.0.1:5432/{database}
SPRING_DATASOURCE_USERNAME={role}
SPRING_DATASOURCE_PASSWORD={password}
SPRING_DATASOURCE_HIKARI_MAXIMUM_POOL_SIZE=10
SPRING_DATASOURCE_HIKARI_MINIMUM_IDLE=1
SERVER_ADDRESS={HTTP_HOST}
SERVER_PORT={port}
"""
        temporary = env_path.with_suffix(".tmp")
        temporary.write_text(content)
        os.chmod(temporary, 0o600)
        os.replace(temporary, env_path)
        if unit_status(unit) != "active":
            run(["systemctl", "restart", unit], timeout=30)
        wait_http(port)
        if not record.get("syson_project_id"):
            record["syson_project_id"] = create_native_project(port, project_id)
            save_state(data)
        return public(project_id, record)


def stop(project_id: str) -> dict:
    with LOCK:
        data = load_state()
        record = data["projects"].get(project_id)
        if not record:
            raise LookupError("project runtime not found")
        unit = names(project_id)[2]
        run(["systemctl", "stop", unit], check=False, timeout=35)
        record["port"] = None
        save_state(data)
        return public(project_id, record)


def purge(project_id: str) -> None:
    with LOCK:
        data = load_state()
        record = data["projects"].get(project_id)
        if not record:
            return
        if record.get("port") is not None:
            run(["systemctl", "stop", names(project_id)[2]], check=False, timeout=35)
        database, role, _ = names(project_id)
        sql("postgres", f"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '{database}' AND pid <> pg_backend_pid()")
        sql("postgres", f"DROP DATABASE IF EXISTS {database}")
        sql("postgres", f"DROP ROLE IF EXISTS {role}")
        (ENV_DIR / f"{project_id}.env").unlink(missing_ok=True)
        del data["projects"][project_id]
        save_state(data)


class Handler(BaseHTTPRequestHandler):
    server_version = "PadStackSysONBroker/1.0"

    def log_message(self, fmt: str, *args: object) -> None:
        pass

    def send(self, status: int, value: dict) -> None:
        body = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def authorized(self) -> bool:
        supplied = self.headers.get("Authorization", "")
        expected = "Bearer " + TOKEN
        return bool(TOKEN) and hmac.compare_digest(hashlib.sha256(supplied.encode()).digest(), hashlib.sha256(expected.encode()).digest())

    def project_from_path(self) -> tuple[str, bool] | None:
        match = re.fullmatch(r"/v1/projects/([^/]+)(/purge)?", urlsplit(self.path).path)
        if not match:
            return None
        try:
            return canonical(match.group(1)), bool(match.group(2))
        except (ValueError, AttributeError):
            return None

    def handle_request(self) -> None:
        if self.path == "/health" and self.command == "GET":
            self.send(200, {"status": "ok", "capacity": len(PORT_RANGE)})
            return
        if not self.authorized():
            self.send(401, {"error": "unauthorized"})
            return
        parsed = self.project_from_path()
        if not parsed:
            self.send(404, {"error": "not found"})
            return
        project_id, purge_path = parsed
        try:
            if self.command in {"PUT", "POST"}:
                length = int(self.headers.get("Content-Length", "0"))
                if length < 0 or length > 16 * 1024:
                    self.send(413, {"error": "request body too large"})
                    return
                if length:
                    self.rfile.read(length)
            if purge_path and self.command == "POST":
                purge(project_id)
                self.send(200, {"status": "purged"})
                return
            if purge_path:
                self.send(404, {"error": "not found"})
                return
            if self.command == "PUT":
                self.send(200, allocate(project_id))
            elif self.command == "GET":
                data = load_state()
                record = data["projects"].get(project_id)
                if not record:
                    self.send(404, {"error": "not found"})
                else:
                    self.send(200, public(project_id, record))
            elif self.command == "DELETE":
                self.send(200, stop(project_id))
            else:
                self.send(405, {"error": "method not allowed"})
        except LookupError:
            self.send(404, {"error": "not found"})
        except Exception as error:
            detail = ""
            if isinstance(error, subprocess.CalledProcessError):
                # PostgreSQL errors can echo statements. Redact generated hex
                # credentials before retaining only the diagnostic stderr.
                detail = " " + re.sub(r"[0-9a-f]{64}", "<redacted>", error.stderr or "")
            print(f"SysON broker operation failed: {type(error).__name__}{detail}", flush=True)
            self.send(503, {"error": "runtime operation failed"})

    do_GET = handle_request
    do_PUT = handle_request
    do_DELETE = handle_request
    do_POST = handle_request


def main() -> None:
    if not TOKEN or any(char.isspace() for char in TOKEN):
        raise SystemExit("PADSTACK_AGENT_TOKEN is required")
    STATE.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    server = ThreadingHTTPServer((HOST, PORT), Handler)
    server.daemon_threads = True
    server.serve_forever()


if __name__ == "__main__":
    main()
