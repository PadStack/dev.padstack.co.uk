#!/usr/bin/env python3
"""PadStack per-user, per-project pi-web worker broker.

Only the trusted control plane may call this service. It deliberately uses just
Python's standard library and systemd/subprocess argument arrays.
"""

from __future__ import annotations

import base64
import errno
import hashlib
import hmac
import http.client
import json
import logging
import os
import pwd
import re
import secrets
import stat
import subprocess
import tempfile
import threading
import time
import uuid
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Callable
from urllib.parse import urlsplit

LOGGER = logging.getLogger("padstack-pi-worker")
UUID_PATTERN = re.compile(
    r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-"
    r"[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\Z"
)
WORKSPACE_PATH = re.compile(r"/v1/workspaces/([^/]+)\Z")
MAX_REQUEST_BODY = 16 * 1024
COMMAND_TIMEOUT = 45
OLD_MODELS_BASE_URL = "http://127.0.0.1:8194/inference/go"
MODELS_BASE_URL = "http://127.0.0.1:8194/inference/go/openai/v1"
MAX_MODELS_FILE_SIZE = 1024 * 1024


class BrokerError(Exception):
    """An expected API error with a safe public message."""

    status = 500
    code = "internal_error"

    def __init__(self, message: str) -> None:
        super().__init__(message)
        self.message = message


class ValidationError(BrokerError):
    status = 400
    code = "invalid_request"


class NotFoundError(BrokerError):
    status = 404
    code = "not_found"


class CapacityError(BrokerError):
    status = 409
    code = "capacity_exhausted"


class OperationError(BrokerError):
    status = 503
    code = "worker_operation_failed"


def canonical_uuid(value: Any, field: str = "user_id") -> str:
    """Return a canonical UUID, rejecting non-canonical/path-like input."""

    if not isinstance(value, str) or UUID_PATTERN.fullmatch(value) is None:
        raise ValidationError(f"{field} must be a canonical UUID")
    try:
        return str(uuid.UUID(value))
    except (ValueError, AttributeError) as exc:
        raise ValidationError(f"{field} must be a canonical UUID") from exc


def account_name(user_id: str) -> str:
    # The full 128-bit UUID becomes 26 base32 characters. With the prefix this
    # is 30 characters, below Linux's traditional 32-character account limit.
    encoded = base64.b32encode(uuid.UUID(user_id).bytes).decode("ascii")
    return "piw_" + encoded.rstrip("=").lower()


def unit_name(account: str) -> str:
    return f"padstack-pi-worker@{account}.service"


@dataclass(frozen=True)
class BrokerConfig:
    bind_host: str = "192.168.4.203"
    bind_port: int = 8193
    worker_host: str = "192.168.4.203"
    worker_ports: tuple[int, ...] = (8200, 8201, 8202, 8203, 8204)
    projects_root: Path = Path("/var/lib/padstack/projects")
    workers_root: Path = Path("/var/lib/pi-workers")
    systemctl: str = "/usr/bin/systemctl"
    useradd: str = "/usr/sbin/useradd"
    nologin: str = "/usr/sbin/nologin"
    verify_http: bool = False


class RealSystem:
    """Small injectable boundary around process, account, and ownership calls."""

    def __init__(self, config: BrokerConfig) -> None:
        self.config = config

    def run(
        self, args: list[str], *, check: bool, timeout: int = COMMAND_TIMEOUT
    ) -> subprocess.CompletedProcess[str]:
        # Do not pass PADSTACK_AGENT_TOKEN or any other broker secret to children.
        child_env = {
            "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
            "LC_ALL": "C",
            "SYSTEMD_PAGER": "cat",
            "SYSTEMD_COLORS": "0",
        }
        return subprocess.run(
            args,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            check=check,
            timeout=timeout,
            shell=False,
            env=child_env,
        )

    def getpwnam(self, name: str) -> pwd.struct_passwd:
        return pwd.getpwnam(name)

    def chown(self, path: Path, uid: int, gid: int) -> None:
        try:
            os.chown(path, uid, gid, follow_symlinks=False)
        except PermissionError:
            # An unprivileged bind mount can contain an unmapped host UID that
            # the container root cannot chown. It is not writable by the worker
            # anyway; leave it untouched rather than failing the allocation.
            return


class WorkerManager:
    """Persistent port allocations and serialized systemd lifecycle actions."""

    def __init__(
        self,
        config: BrokerConfig | None = None,
        system: Any | None = None,
    ) -> None:
        self.config = config or BrokerConfig()
        self.system = system or RealSystem(self.config)
        self._lock = threading.RLock()
        self._workers: dict[str, dict[str, Any]] = {}
        self._ensure_directory(self.config.workers_root, 0o711, parents=True)
        self.units_dir = self.config.workers_root / ".units"
        self._ensure_directory(self.units_dir, 0o700)
        self.state_path = self.config.workers_root / "broker-state.json"
        self._load_state()

    @staticmethod
    def _ensure_directory(path: Path, mode: int, parents: bool = False) -> None:
        try:
            info = path.lstat()
        except FileNotFoundError:
            path.mkdir(mode=mode, parents=parents)
            info = path.lstat()
        if stat.S_ISLNK(info.st_mode) or not stat.S_ISDIR(info.st_mode):
            raise RuntimeError(f"unsafe directory path: {path}")
        os.chmod(path, mode)

    def _load_state(self) -> None:
        try:
            info = self.state_path.lstat()
        except FileNotFoundError:
            return
        if stat.S_ISLNK(info.st_mode) or not stat.S_ISREG(info.st_mode):
            raise RuntimeError("broker state is not a regular file")
        with self.state_path.open("r", encoding="utf-8") as handle:
            data = json.load(handle)
        if not isinstance(data, dict) or data.get("version") != 1:
            raise RuntimeError("unsupported broker state")
        raw_workers = data.get("workers")
        if not isinstance(raw_workers, dict):
            raise RuntimeError("invalid broker state workers")

        loaded: dict[str, dict[str, Any]] = {}
        used_ports: set[int] = set()
        for raw_user, raw_record in raw_workers.items():
            try:
                user_id = canonical_uuid(raw_user)
            except BrokerError as exc:
                raise RuntimeError("invalid user in broker state") from exc
            if raw_user != user_id or not isinstance(raw_record, dict):
                raise RuntimeError("non-canonical user or record in broker state")
            if set(raw_record) != {"project_id", "port", "account", "unit", "access_token"}:
                raise RuntimeError("invalid worker record fields")
            try:
                project_id = canonical_uuid(raw_record["project_id"], "project_id")
            except BrokerError as exc:
                raise RuntimeError("invalid project in broker state") from exc
            port = raw_record["port"]
            account = raw_record["account"]
            unit = raw_record["unit"]
            if (
                type(port) is not int
                or port not in self.config.worker_ports
                or port in used_ports
                or account != account_name(user_id)
                or unit != unit_name(account)
                or not isinstance(raw_record["access_token"], str)
                or not re.fullmatch(r"[0-9a-f]{64}", raw_record["access_token"])
            ):
                raise RuntimeError("invalid allocation in broker state")
            loaded[user_id] = {
                "project_id": project_id,
                "port": port,
                "account": account,
                "unit": unit,
                "access_token": raw_record["access_token"],
            }
            used_ports.add(port)
        if len(loaded) > len(self.config.worker_ports):
            raise RuntimeError("too many workers in broker state")
        self._workers = loaded

    def _atomic_write(
        self,
        path: Path,
        content: str,
        owner: tuple[int, int] | None = None,
    ) -> None:
        descriptor, temporary_name = tempfile.mkstemp(
            prefix=".tmp-", dir=path.parent
        )
        temporary = Path(temporary_name)
        try:
            os.fchmod(descriptor, 0o600)
            with os.fdopen(descriptor, "w", encoding="utf-8") as handle:
                handle.write(content)
                handle.flush()
                os.fsync(handle.fileno())
            if owner is not None:
                self.system.chown(temporary, owner[0], owner[1])
            os.replace(temporary, path)
        except Exception:
            try:
                os.close(descriptor)
            except OSError:
                pass
            temporary.unlink(missing_ok=True)
            raise

    def _save_state(self) -> None:
        content = json.dumps(
            {"version": 1, "workers": self._workers},
            sort_keys=True,
            indent=2,
        ) + "\n"
        self._atomic_write(self.state_path, content)

    def _credential(self, user_id: str) -> str:
        path = self.config.workers_root / "api-tokens.json"
        try:
            payload = json.loads(path.read_text(encoding="utf-8"))
        except FileNotFoundError:
            payload = {"tokens": {}}
        if not isinstance(payload, dict) or not isinstance(payload.get("tokens"), dict):
            raise RuntimeError("invalid worker credential file")
        tokens = payload["tokens"]
        existing = tokens.get(user_id)
        if existing is not None:
            if not isinstance(existing, str) or not re.fullmatch(r"[0-9a-f]{64}", existing):
                raise RuntimeError("invalid worker credential")
            return existing
        token = secrets.token_hex(32)
        tokens[user_id] = token
        self._atomic_write(path, json.dumps(payload, sort_keys=True, indent=2) + "\n")
        return token

    def _home(self, user_id: str) -> Path:
        return self.config.workers_root / user_id

    def _env_path(self, account: str) -> Path:
        return self.units_dir / f"{account}.env"

    def _write_env(self, user_id: str, record: dict[str, Any]) -> None:
        # Every value has been generated or validated; no shell/systemd quoting
        # of untrusted text is required.
        content = (
            f"PI_WORKER_USER_UUID={user_id}\n"
            f"PI_WORKER_PROJECT_ID={record['project_id']}\n"
            f"PI_WORKER_PORT={record['port']}\n"
            f"PI_WORKER_ACCESS_TOKEN={record['access_token']}\n"
        )
        self._atomic_write(self._env_path(record["account"]), content)

    def _remove_env(self, account: str) -> None:
        try:
            self._env_path(account).unlink()
        except FileNotFoundError:
            pass

    def _require_project(self, project_id: str) -> None:
        try:
            root_info = self.config.projects_root.lstat()
            project_info = (self.config.projects_root / project_id).lstat()
        except (FileNotFoundError, NotADirectoryError) as exc:
            raise ValidationError("project_id does not name an available project") from exc
        if (
            stat.S_ISLNK(root_info.st_mode)
            or not stat.S_ISDIR(root_info.st_mode)
            or stat.S_ISLNK(project_info.st_mode)
            or not stat.S_ISDIR(project_info.st_mode)
        ):
            raise ValidationError("project_id does not name an available project")

    def _migrate_models_base_url(
        self, path: Path, uid: int, gid: int
    ) -> None:
        try:
            info = path.lstat()
        except FileNotFoundError:
            return
        if stat.S_ISLNK(info.st_mode) or not stat.S_ISREG(info.st_mode):
            raise OperationError("worker home contains an unsafe configuration path")
        try:
            descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
        except FileNotFoundError:
            return
        except OSError as exc:
            if exc.errno == errno.ELOOP:
                raise OperationError("worker home contains an unsafe configuration path") from exc
            raise OperationError("could not read worker configuration") from exc
        try:
            with os.fdopen(descriptor, "rb") as handle:
                opened = os.fstat(handle.fileno())
                if stat.S_ISLNK(opened.st_mode) or not stat.S_ISREG(opened.st_mode):
                    raise OperationError("worker home contains an unsafe configuration path")
                raw = handle.read(MAX_MODELS_FILE_SIZE + 1)
        except OperationError:
            raise
        except OSError as exc:
            raise OperationError("could not read worker configuration") from exc
        if len(raw) > MAX_MODELS_FILE_SIZE:
            return
        try:
            data = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError):
            return
        if not isinstance(data, dict):
            return
        providers = data.get("providers")
        if not isinstance(providers, dict):
            return
        provider = providers.get("opencode-go")
        if not isinstance(provider, dict):
            return
        if provider.get("baseUrl") != OLD_MODELS_BASE_URL:
            return
        provider["baseUrl"] = MODELS_BASE_URL
        content = json.dumps(data, indent=2, ensure_ascii=False) + "\n"
        try:
            self._atomic_write(path, content, (uid, gid))
        except OSError as exc:
            raise OperationError("could not migrate worker configuration") from exc

    def _ensure_account_and_home(
        self, user_id: str, account: str
    ) -> pwd.struct_passwd:
        home = self._home(user_id)
        comment = f"PadStack Pi worker {user_id}"
        try:
            entry = self.system.getpwnam(account)
        except KeyError:
            try:
                self.system.run(
                    [
                        self.config.useradd,
                        "--system",
                        "--user-group",
                        "--home-dir",
                        str(home),
                        "--no-create-home",
                        "--shell",
                        self.config.nologin,
                        "--comment",
                        comment,
                        "--",
                        account,
                    ],
                    check=True,
                )
                entry = self.system.getpwnam(account)
            except (KeyError, OSError, subprocess.SubprocessError) as exc:
                raise OperationError("could not create the worker account") from exc

        if (
            entry.pw_name != account
            or entry.pw_dir != str(home)
            or entry.pw_gecos != comment
            or entry.pw_uid == 0
        ):
            raise OperationError("the worker account failed ownership checks")
        self._ensure_directory(home, 0o700)
        self.system.chown(home, entry.pw_uid, entry.pw_gid)
        # Recreated accounts may receive a different UID. Repair the whole
        # private home tree without following worker-created symlinks.
        for current, directories, files in os.walk(home, topdown=True, followlinks=False):
            current_path = Path(current)
            directories[:] = [
                name
                for name in directories
                if not (current_path / name).is_symlink()
            ]
            for name in directories + files:
                self.system.chown(current_path / name, entry.pw_uid, entry.pw_gid)
        pi_dir = home / ".pi"
        agent_dir = pi_dir / "agent"
        for directory in (pi_dir, agent_dir):
            self._ensure_directory(directory, 0o700, parents=True)
            self.system.chown(directory, entry.pw_uid, entry.pw_gid)
        defaults = {
            agent_dir / "settings.json": '{\n  "defaultProvider": "opencode-go",\n  "defaultModel": "kimi-k3.1-pro"\n}\n',
            agent_dir / "models.json": '{\n  "providers": {\n    "opencode-go": {\n      "baseUrl": "http://127.0.0.1:8194/inference/go/openai/v1"\n    }\n  }\n}\n',
        }
        for path, content in defaults.items():
            try:
                descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
            except FileExistsError:
                if path.is_symlink() or not path.is_file():
                    raise OperationError("worker home contains an unsafe configuration path")
                continue
            with os.fdopen(descriptor, "w", encoding="utf-8") as handle:
                handle.write(content)
            os.chmod(path, 0o600)
            self.system.chown(path, entry.pw_uid, entry.pw_gid)
        self._migrate_models_base_url(
            agent_dir / "models.json", entry.pw_uid, entry.pw_gid
        )
        return entry

    def _restart(self, record: dict[str, Any]) -> None:
        self.system.run(
            [self.config.systemctl, "restart", record["unit"]], check=True
        )

    def _wait_http(self, record: dict[str, Any]) -> None:
        if not self.config.verify_http:
            return
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            connection = None
            try:
                connection = http.client.HTTPConnection(
                    self.config.worker_host, record["port"], timeout=2
                )
                connection.request(
                    "GET",
                    "/api/folders",
                    headers={"X-PadStack-Worker-Token": record["access_token"]},
                )
                response = connection.getresponse()
                response.read(256 * 1024)
                if response.status == 200:
                    return
            except (OSError, http.client.HTTPException):
                pass
            finally:
                if connection is not None:
                    connection.close()
            time.sleep(0.25)
        raise OperationError("worker did not become ready")

    def _stop(self, record: dict[str, Any]) -> None:
        self.system.run([self.config.systemctl, "stop", record["unit"]], check=True)

    def _status(self, record: dict[str, Any]) -> str:
        try:
            result = self.system.run(
                [self.config.systemctl, "is-active", record["unit"]],
                check=False,
            )
        except (OSError, subprocess.SubprocessError) as exc:
            raise OperationError("could not query worker status") from exc
        output = result.stdout.strip().splitlines()
        if output:
            return output[0]
        return "active" if result.returncode == 0 else "inactive"

    def _public(
        self, user_id: str, record: dict[str, Any], status: str
    ) -> dict[str, Any]:
        return {
            "user_id": user_id,
            "project_id": record["project_id"],
            "port": record["port"],
            "upstream": f"http://{self.config.worker_host}:{record['port']}",
            "status": status,
            "access_token": record["access_token"],
        }

    def _restore_record(
        self, user_id: str, previous: dict[str, Any] | None
    ) -> None:
        if previous is None:
            self._workers.pop(user_id, None)
        else:
            self._workers[user_id] = previous

    def _rollback_failed_restart(
        self,
        user_id: str,
        attempted: dict[str, Any],
        previous: dict[str, Any] | None,
    ) -> None:
        # A failed restart can still have spawned a process. Stop only the
        # attempted instance before restoring the prior persistent allocation.
        try:
            self._stop(attempted)
        except (OSError, subprocess.SubprocessError):
            LOGGER.exception("rollback could not stop %s", attempted["unit"])
        self._restore_record(user_id, previous)
        try:
            self._save_state()
            if previous is None:
                self._remove_env(attempted["account"])
            else:
                self._write_env(user_id, previous)
        except OSError:
            LOGGER.exception("rollback could not restore state for %s", user_id)
        if previous is not None:
            try:
                self._restart(previous)
            except (OSError, subprocess.SubprocessError):
                LOGGER.exception("rollback could not restart %s", previous["unit"])

    def health(self) -> dict[str, Any]:
        with self._lock:
            return {
                "status": "ok",
                "active_workers": len(self._workers),
                "capacity": len(self.config.worker_ports),
            }

    def put(self, raw_user_id: Any, raw_project_id: Any) -> dict[str, Any]:
        user_id = canonical_uuid(raw_user_id)
        project_id = canonical_uuid(raw_project_id, "project_id")
        with self._lock:
            self._require_project(project_id)
            previous = self._workers.get(user_id)
            if previous is None and len(self._workers) >= len(
                self.config.worker_ports
            ):
                raise CapacityError("all five Pi worker ports are allocated")

            account = account_name(user_id)
            self._ensure_account_and_home(user_id, account)
            port = (
                previous["port"]
                if previous is not None
                else next(
                    candidate
                    for candidate in self.config.worker_ports
                    if candidate
                    not in {item["port"] for item in self._workers.values()}
                )
            )
            record = {
                "project_id": project_id,
                "port": port,
                "account": account,
                "unit": unit_name(account),
                "access_token": self._credential(user_id),
            }
            try:
                self._write_env(user_id, record)
                self._workers[user_id] = record
                self._save_state()
            except Exception:
                self._restore_record(user_id, previous)
                try:
                    self._save_state()
                    if previous is None:
                        self._remove_env(account)
                    else:
                        self._write_env(user_id, previous)
                except OSError:
                    LOGGER.exception("could not roll back configuration write")
                raise

            try:
                self._restart(record)
                self._wait_http(record)
            except (OSError, subprocess.SubprocessError, OperationError) as exc:
                self._rollback_failed_restart(user_id, record, previous)
                raise OperationError("could not start or make the worker ready") from exc
            return self._public(user_id, record, self._status(record))

    def get(self, raw_user_id: Any) -> dict[str, Any]:
        user_id = canonical_uuid(raw_user_id)
        with self._lock:
            record = self._workers.get(user_id)
            if record is None:
                raise NotFoundError("workspace not found")
            return self._public(user_id, record, self._status(record))

    def delete(self, raw_user_id: Any) -> dict[str, Any]:
        user_id = canonical_uuid(raw_user_id)
        with self._lock:
            record = self._workers.get(user_id)
            if record is None:
                raise NotFoundError("workspace not found")
            try:
                self._stop(record)
            except (OSError, subprocess.SubprocessError) as exc:
                raise OperationError("could not stop the worker") from exc

            del self._workers[user_id]
            try:
                self._save_state()
            except Exception:
                self._workers[user_id] = record
                raise
            # Neither the Linux account nor its persistent home is removed.
            self._remove_env(record["account"])
            return self._public(user_id, record, "stopped")


class BrokerHTTPServer(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(
        self,
        server_address: tuple[str, int],
        manager: WorkerManager,
        token: str,
    ) -> None:
        if not token or any(character.isspace() for character in token):
            raise ValueError("PADSTACK_AGENT_TOKEN must be non-empty and contain no whitespace")
        self.manager = manager
        # Fixed-size digests avoid even token-length-dependent comparison timing.
        self.token_digest = hashlib.sha256(token.encode("utf-8")).digest()
        super().__init__(server_address, BrokerRequestHandler)


class BrokerRequestHandler(BaseHTTPRequestHandler):
    server_version = "PadStackPiWorkerBroker"
    sys_version = ""
    protocol_version = "HTTP/1.1"

    @property
    def broker(self) -> BrokerHTTPServer:
        return self.server  # type: ignore[return-value]

    def log_message(self, message: str, *args: Any) -> None:
        LOGGER.info("%s %s", self.client_address[0], message % args)

    def _send_json(self, status: int, payload: dict[str, Any]) -> None:
        body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True
        if self.command != "HEAD":
            self.wfile.write(body)

    def _send_broker_error(self, error: BrokerError) -> None:
        self._send_json(
            error.status, {"error": error.code, "message": error.message}
        )

    def _dispatch(self, callback: Callable[[], None]) -> None:
        try:
            callback()
        except BrokerError as exc:
            self._send_broker_error(exc)
        except (BrokenPipeError, ConnectionResetError):
            pass
        except Exception:
            LOGGER.exception("unhandled request failure")
            self._send_json(
                500,
                {
                    "error": "internal_error",
                    "message": "internal broker error",
                },
            )

    def _path(self) -> str:
        try:
            return urlsplit(self.path).path
        except ValueError as exc:
            raise ValidationError("invalid request path") from exc

    def _require_auth(self) -> None:
        headers = self.headers.get_all("Authorization", failobj=[])
        candidate = ""
        valid_shape = len(headers) == 1
        if valid_shape:
            scheme, separator, credentials = headers[0].partition(" ")
            valid_shape = (
                bool(separator)
                and scheme.lower() == "bearer"
                and bool(credentials)
                and not any(character.isspace() for character in credentials)
            )
            candidate = credentials
        supplied_digest = hashlib.sha256(candidate.encode("utf-8")).digest()
        valid_secret = hmac.compare_digest(
            supplied_digest, self.broker.token_digest
        )
        if not valid_shape or not valid_secret:
            self.send_response(401)
            self.send_header("WWW-Authenticate", 'Bearer realm="padstack-pi-worker"')
            body = b'{"error":"unauthorized","message":"bearer authentication required"}'
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.send_header("Connection", "close")
            self.end_headers()
            self.close_connection = True
            self.wfile.write(body)
            raise _ResponseComplete()

    def _request_project(self) -> str:
        if self.headers.get("Transfer-Encoding") is not None:
            raise ValidationError("transfer encoding is not supported")
        content_types = self.headers.get_all("Content-Type", failobj=[])
        if len(content_types) != 1:
            raise ValidationError("Content-Type must be application/json")
        media_type = content_types[0].split(";", 1)[0].strip().lower()
        if media_type != "application/json":
            raise ValidationError("Content-Type must be application/json")
        lengths = self.headers.get_all("Content-Length", failobj=[])
        if len(lengths) != 1:
            raise ValidationError("exactly one Content-Length is required")
        try:
            length = int(lengths[0], 10)
        except ValueError as exc:
            raise ValidationError("invalid Content-Length") from exc
        if length <= 0 or length > MAX_REQUEST_BODY:
            raise ValidationError("request body is empty or too large")
        raw = self.rfile.read(length)
        if len(raw) != length:
            raise ValidationError("incomplete request body")
        try:
            payload = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise ValidationError("request body must be valid UTF-8 JSON") from exc
        if not isinstance(payload, dict) or set(payload) != {"project_id"}:
            raise ValidationError("request body must contain only project_id")
        return payload["project_id"]

    @staticmethod
    def _workspace_user(path: str) -> str:
        match = WORKSPACE_PATH.fullmatch(path)
        if match is None:
            raise NotFoundError("endpoint not found")
        return match.group(1)

    def do_GET(self) -> None:
        def action() -> None:
            path = self._path()
            if path == "/health":
                self._send_json(200, self.broker.manager.health())
                return
            try:
                self._require_auth()
            except _ResponseComplete:
                return
            user_id = self._workspace_user(path)
            self._send_json(200, self.broker.manager.get(user_id))

        self._dispatch(action)

    def do_PUT(self) -> None:
        def action() -> None:
            path = self._path()
            try:
                self._require_auth()
            except _ResponseComplete:
                return
            raw_user_id = self._workspace_user(path)
            project_id = self._request_project()
            self._send_json(200, self.broker.manager.put(raw_user_id, project_id))

        self._dispatch(action)

    def do_DELETE(self) -> None:
        def action() -> None:
            path = self._path()
            try:
                self._require_auth()
            except _ResponseComplete:
                return
            raw_user_id = self._workspace_user(path)
            self._send_json(200, self.broker.manager.delete(raw_user_id))

        self._dispatch(action)

    def do_POST(self) -> None:
        self._dispatch(self._method_not_allowed)

    def do_PATCH(self) -> None:
        self._dispatch(self._method_not_allowed)

    def _method_not_allowed(self) -> None:
        error = BrokerError("method not allowed")
        error.status = 405
        error.code = "method_not_allowed"
        raise error


class _ResponseComplete(Exception):
    """Internal control flow after an authentication response was sent."""


def main() -> None:
    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s %(levelname)s %(name)s: %(message)s",
    )
    token = os.environ.get("PADSTACK_AGENT_TOKEN", "")
    try:
        config = BrokerConfig(verify_http=True)
        manager = WorkerManager(config)
        server = BrokerHTTPServer(
            (config.bind_host, config.bind_port), manager, token
        )
    except (OSError, RuntimeError, ValueError, json.JSONDecodeError) as exc:
        raise SystemExit(f"broker startup failed: {exc}") from exc
    LOGGER.info("listening on %s:%d", *server.server_address)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
