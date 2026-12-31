#!/usr/bin/env python3
"""Two-way SysML file synchronization for isolated PadStack SysON projects."""
from __future__ import annotations

import base64
import hashlib
import http.client
import json
import os
import secrets
import socket
import sqlite3
import struct
import time
import uuid
from pathlib import Path, PurePosixPath
from urllib.parse import quote, urlsplit

CONTROL_DB = os.environ.get("PADSTACK_DB", "/var/lib/padstack/state/control.db")
STATE_ROOT = Path(os.environ.get("SYSON_SYNC_STATE", "/var/lib/padstack/state/syson-sync"))
POLL_SECONDS = float(os.environ.get("SYSON_SYNC_POLL", "5"))
DEFAULT_TEXT = "package Project {\n}\n"


def digest(text: str) -> str:
    return hashlib.sha256(text.encode()).hexdigest()


def atomic_text(path: Path, text: str) -> None:
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    temporary = path.with_name("." + path.name + f".{os.getpid()}.tmp")
    with temporary.open("x", encoding="utf-8") as handle:
        handle.write(text)
        handle.flush()
        os.fsync(handle.fileno())
    os.replace(temporary, path)


def safe_name(name: str) -> str:
    if not name or name in {".", ".."} or "/" in name or "\\" in name or name.startswith(".") or "\0" in name:
        raise RuntimeError("unsafe SysML document name")
    return name


def safe_relative(name: str) -> str:
    pure = PurePosixPath(name)
    if pure.is_absolute() or any(part in {"", ".", ".."} or part.startswith(".") for part in pure.parts):
        raise RuntimeError("unsafe model-relative path")
    return str(pure)


class WebSocket:
    """Minimal legacy subscriptions-transport-ws client for private SysON."""
    def __init__(self, upstream: str):
        parsed = urlsplit(upstream)
        self.socket = socket.create_connection((parsed.hostname, parsed.port or 80, ), timeout=120)
        key = base64.b64encode(secrets.token_bytes(16)).decode()
        request = (f"GET /subscriptions HTTP/1.1\r\nHost: {parsed.netloc}\r\nUpgrade: websocket\r\n"
                   f"Connection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n"
                   f"Sec-WebSocket-Protocol: graphql-ws\r\nOrigin: {upstream}\r\n\r\n")
        self.socket.sendall(request.encode())
        response = b""
        while b"\r\n\r\n" not in response:
            chunk = self.socket.recv(4096)
            if not chunk:
                raise RuntimeError("WebSocket handshake failed")
            response += chunk
        if not response.startswith(b"HTTP/1.1 101"):
            raise RuntimeError("WebSocket upgrade rejected")

    def _read(self, count: int) -> bytes:
        data = b""
        while len(data) < count:
            chunk = self.socket.recv(count - len(data))
            if not chunk:
                raise RuntimeError("WebSocket disconnected")
            data += chunk
        return data

    def _frame(self, opcode: int, payload: bytes) -> None:
        mask = secrets.token_bytes(4)
        length = len(payload)
        if length < 126:
            header = bytes([0x80 | opcode, 0x80 | length])
        elif length < 65536:
            header = bytes([0x80 | opcode, 0x80 | 126]) + struct.pack("!H", length)
        else:
            header = bytes([0x80 | opcode, 0x80 | 127]) + struct.pack("!Q", length)
        masked = bytes(value ^ mask[index % 4] for index, value in enumerate(payload))
        self.socket.sendall(header + mask + masked)

    def send_json(self, value: dict) -> None:
        self._frame(1, json.dumps(value).encode())

    def receive_json(self, timeout: float | None = None) -> dict:
        if timeout is not None:
            if timeout <= 0:
                raise TimeoutError("WebSocket operation deadline exceeded")
            self.socket.settimeout(timeout)
        fragments = b""
        while True:
            first, second = self._read(2)
            opcode = first & 0x0F
            length = second & 0x7F
            if length == 126:
                length = struct.unpack("!H", self._read(2))[0]
            elif length == 127:
                length = struct.unpack("!Q", self._read(8))[0]
            if second & 0x80:
                mask = self._read(4)
            else:
                mask = None
            payload = self._read(length)
            if mask:
                payload = bytes(value ^ mask[index % 4] for index, value in enumerate(payload))
            if opcode == 9:
                self._frame(10, payload)
                continue
            if opcode == 10:
                continue
            if opcode == 8:
                raise RuntimeError("WebSocket closed by server")
            if opcode not in {0, 1, 2}:
                continue
            fragments += payload
            if first & 0x80:
                return json.loads(fragments)

    def close(self) -> None:
        try:
            self._frame(8, b"")
        except OSError:
            pass
        self.socket.close()


class SysONClient:
    def __init__(self, upstream: str, project_id: str):
        self.upstream = upstream
        self.project_id = project_id
        self.context_id, self.explorer_description = self.bootstrap()
        self.tree_id, self.documents = self.discover_documents()

    def graphql(self, query: str, variables: dict) -> dict:
        parsed = urlsplit(self.upstream)
        connection = http.client.HTTPConnection(parsed.hostname, parsed.port or 80, timeout=90)
        connection.request("POST", "/api/graphql", json.dumps({"query": query, "variables": variables}),
                           headers={"Content-Type": "application/json"})
        response = connection.getresponse()
        raw = response.read(16 * 1024 * 1024)
        connection.close()
        if response.status != 200:
            raise RuntimeError("SysON GraphQL HTTP failure")
        payload = json.loads(raw)
        if payload.get("errors"):
            raise RuntimeError("SysON GraphQL operation failed")
        return payload["data"]

    def bootstrap(self) -> tuple[str, str]:
        data = self.graphql("""query syncBootstrap($projectId: ID!) { viewer { project(projectId: $projectId) {
          currentEditingContext { id explorerDescriptions { id label } } } } }""", {"projectId": self.project_id})
        context = data["viewer"]["project"]["currentEditingContext"]
        descriptions = context["explorerDescriptions"]
        if not descriptions:
            raise RuntimeError("no SysON explorer description")
        return context["id"], descriptions[0]["id"]

    def discover_documents(self) -> tuple[str, dict[str, dict]]:
        ws = WebSocket(self.upstream)
        try:
            ws.send_json({"type": "connection_init", "payload": {}})
            deadline = time.monotonic() + 15
            while True:
                message = ws.receive_json(deadline - time.monotonic())
                if message.get("type") == "connection_ack":
                    break
            representation = (f"explorer://?treeDescriptionId={quote(self.explorer_description, safe='')}"
                              "&expandedIds=[]&activeFilterIds=[]")
            operation_id = secrets.token_hex(8)
            query = """subscription explorerEvent($input: ExplorerEventInput!) { explorerEvent(input: $input) {
              __typename ... on TreeRefreshedEventPayload { tree { id children { id kind label {
                styledStringFragments { text } } } } } ... on ErrorPayload { messages { body } } } }"""
            ws.send_json({"id": operation_id, "type": "start", "payload": {"operationName": "explorerEvent", "query": query,
                "variables": {"input": {"id": str(uuid.uuid4()), "editingContextId": self.context_id, "representationId": representation}}}})
            deadline = time.monotonic() + 30
            while True:
                message = ws.receive_json(deadline - time.monotonic())
                payload = message.get("payload", {})
                event = payload.get("data", {}).get("explorerEvent", payload)
                if message.get("type") == "error" or event.get("__typename") == "ErrorPayload":
                    raise RuntimeError("explorer subscription failed")
                if message.get("type") == "data" and event.get("__typename") == "TreeRefreshedEventPayload":
                    tree = event["tree"]
                    documents = {}
                    for node in tree["children"]:
                        if node["kind"] == "siriusWeb://document":
                            name = "".join(fragment["text"] for fragment in node["label"]["styledStringFragments"])
                            if name.endswith(".sysml"):
                                documents[node["id"]] = {"id": node["id"], "name": safe_name(name)}
                    ws.send_json({"id": operation_id, "type": "stop"})
                    return tree["id"], documents
        finally:
            ws.close()

    def content(self, document_id: str) -> dict:
        representation = self.graphql("""mutation createTextualRepresentation($input: CreateRepresentationInput!) {
          createRepresentation(input: $input) { __typename ... on CreateRepresentationSuccessPayload {
            representation { id } } ... on ErrorPayload { messages { body } } } }""", {"input": {
                "id": str(uuid.uuid4()), "editingContextId": self.context_id, "objectId": document_id,
                "representationDescriptionId": "syson-textual-view", "representationName": self.documents[document_id]["name"]}})
        payload = representation["createRepresentation"]
        if payload["__typename"] != "CreateRepresentationSuccessPayload":
            raise RuntimeError("cannot open textual representation")
        representation_id = payload["representation"]["id"]
        data = self.graphql("""query getTextualViewContent($editingContextId: ID!, $representationId: ID!, $documentId: ID!) {
          viewer { editingContext(editingContextId: $editingContextId) { textualDocumentRevision(documentId: $documentId)
            textualViewContent(representationId: $representationId) { snapshotId revision readOnly text syntaxErrors } } } }""",
            {"editingContextId": self.context_id, "representationId": representation_id, "documentId": document_id})
        context = data["viewer"]["editingContext"]
        content = context["textualViewContent"]
        if content is None:
            raise RuntimeError("textual document content unavailable")
        content["representationId"] = representation_id
        content["revision"] = context["textualDocumentRevision"]
        return content

    def save(self, document_id: str, snapshot_id: str, text: str) -> None:
        if not snapshot_id:
            raise RuntimeError("SysON merge snapshot unavailable")
        request_id = str(uuid.uuid4())
        data = self.graphql("""mutation saveTextualDraft($input: SaveTextualDraftInput!) {
          saveTextualDraft(input: $input) { __typename ... on ErrorPayload { messages { body } } } }""",
            {"input": {"id": request_id, "editingContextId": self.context_id, "documentId": document_id,
                       "snapshotId": snapshot_id, "text": text}})
        if data["saveTextualDraft"]["__typename"] != "SuccessPayload":
            messages = data["saveTextualDraft"].get("messages", [])
            raise RuntimeError("; ".join(item.get("body", "merge rejected") for item in messages) or "merge rejected")

    def create(self, name: str, text: str) -> str:
        data = self.graphql("""mutation createDocument($input: CreateDocumentInput!) {
          createDocument(input: $input) { __typename ... on CreateDocumentSuccessPayload { document { id name } }
            ... on ErrorPayload { messages { body } } } }""", {"input": {"id": str(uuid.uuid4()),
                "editingContextId": self.context_id, "stereotypeId": "empty_sysmlv2", "name": name}})
        payload = data["createDocument"]
        if payload["__typename"] != "CreateDocumentSuccessPayload":
            raise RuntimeError("could not create SysML document")
        document_id = payload["document"]["id"]
        self.documents[document_id] = {"id": document_id, "name": payload["document"]["name"]}
        content = self.content(document_id)
        self.save(document_id, content["snapshotId"], text)
        return document_id

    def rename(self, document_id: str, name: str) -> None:
        data = self.graphql("""mutation renameDocument($input: RenameTreeItemInput!) {
          renameTreeItem(input: $input) { __typename ... on ErrorPayload { messages { body } } } }""",
            {"input": {"id": str(uuid.uuid4()), "editingContextId": self.context_id, "representationId": self.tree_id,
                       "treeItemId": document_id, "newLabel": name}})
        if data["renameTreeItem"]["__typename"] != "SuccessPayload":
            raise RuntimeError("document rename failed")
        self.documents[document_id]["name"] = name

    def delete(self, document_id: str) -> None:
        data = self.graphql("""mutation deleteDocument($input: DeleteTreeItemInput!) {
          deleteTreeItem(input: $input) { __typename ... on ErrorPayload { messages { body } } } }""",
            {"input": {"id": str(uuid.uuid4()), "editingContextId": self.context_id, "representationId": self.tree_id,
                       "treeItemId": document_id}})
        if data["deleteTreeItem"]["__typename"] != "SuccessPayload":
            raise RuntimeError("document delete failed")


class ProjectSync:
    def __init__(self, project_id: str, native_id: str, upstream: str, project_root: Path):
        self.project_id = project_id
        self.native_id = native_id
        self.upstream = upstream
        self.project_root = project_root
        self.model_root = project_root / "Model"
        self.state_root = STATE_ROOT / project_id
        self.state_path = self.state_root / "state.json"
        self.status_path = self.state_root / "status.json"
        self.resolution_path = self.state_root / "resolution.json"
        self.state = self.load_state()

    def load_state(self) -> dict:
        if self.state_path.exists():
            return json.loads(self.state_path.read_text())
        return {"documents": {}}

    def save_state(self) -> None:
        self.state_root.mkdir(mode=0o700, parents=True, exist_ok=True)
        atomic_text(self.state_path, json.dumps(self.state, sort_keys=True, indent=2) + "\n")

    def status(self, state: str, message: str = "", conflict: dict | None = None) -> None:
        self.state_root.mkdir(mode=0o700, parents=True, exist_ok=True)
        payload = {"state": state, "project_id": self.project_id, "updated_at": int(time.time())}
        if message:
            payload["message"] = message[:1000]
        if conflict:
            payload["conflict"] = conflict
        atomic_text(self.status_path, json.dumps(payload, sort_keys=True, indent=2) + "\n")

    def local_files(self) -> dict[str, Path]:
        if not self.model_root.exists():
            self.model_root.mkdir(mode=0o700)
        files = {}
        for path in self.model_root.rglob("*.sysml"):
            if path.is_symlink() or not path.is_file():
                continue
            relative = safe_relative(path.relative_to(self.model_root).as_posix())
            files[relative] = path
        return files

    def conflict(self, document_id: str, path: str, message: str, local: str, remote: str, base: str) -> None:
        conflict_dir = self.state_root / "conflicts" / (document_id or "unmapped")
        conflict_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
        atomic_text(conflict_dir / "local.sysml", local)
        atomic_text(conflict_dir / "remote.sysml", remote)
        atomic_text(conflict_dir / "base.sysml", base)
        self.save_state()
        self.status("conflict", message, {"document_id": document_id, "path": path, "message": message[:1000]})

    def resolution(self) -> str | None:
        if not self.resolution_path.exists():
            return None
        action = json.loads(self.resolution_path.read_text()).get("action")
        self.resolution_path.unlink()
        return action

    def save_and_reconcile(self, client: SysONClient, document_id: str, path: Path, text: str) -> None:
        content = client.content(document_id)
        client.save(document_id, content["snapshotId"], text)
        canonical = client.content(document_id)
        if path.read_text() != text:
            raise RuntimeError("local file changed while the SysML save was running")
        if canonical["text"] != text:
            atomic_text(path, canonical["text"])
        relative = safe_relative(path.relative_to(self.model_root).as_posix())
        self.state["documents"][document_id] = {
            "path": relative, "remote_name": client.documents[document_id]["name"],
            "representation_id": canonical["representationId"], "base_text": canonical["text"],
            "base_revision": canonical["revision"], "local_hash": digest(canonical["text"]),
        }

    def run(self) -> None:
        files = self.local_files()
        if not files and not self.state["documents"]:
            atomic_text(self.model_root / "main.sysml", DEFAULT_TEXT)
            files = self.local_files()
        client = SysONClient(self.upstream, self.native_id)
        if not files and not client.documents:
            atomic_text(self.model_root / "main.sysml", DEFAULT_TEXT)
            files = self.local_files()
        action = self.resolution()
        if action == "keep_syson":
            document_id = json.loads(self.status_path.read_text())["conflict"]["document_id"]
            content = client.content(document_id)
            status = json.loads(self.status_path.read_text())
            path = self.model_root / safe_relative(status["conflict"]["path"])
            atomic_text(path, content["text"])
            self.save_and_reconcile(client, document_id, path, content["text"])
            self.save_state()
            self.status("synced")
            return

        mapped = self.state["documents"]
        # Handle remote deletions before local creation/rename reconciliation.
        for document_id, record in list(mapped.items()):
            relative = safe_relative(record["path"])
            path = self.model_root / relative
            if document_id not in client.documents:
                if path.exists() and digest(path.read_text()) != digest(record["base_text"]):
                    self.conflict(document_id, relative, "remote deleted while local changed", path.read_text(), "", record["base_text"])
                    return
                path.unlink(missing_ok=True)
                del mapped[document_id]
        for document_id, remote in list(client.documents.items()):
            relative = safe_relative(mapped.get(document_id, {}).get("path", remote["name"]))
            path = self.model_root / relative
            content = client.content(document_id)
            record = mapped.get(document_id)
            if record is None:
                if path.exists():
                    self.conflict(document_id, relative, "unmapped local and remote documents share a name", path.read_text(), content["text"], "")
                    return
                atomic_text(path, content["text"])
                mapped[document_id] = {"path": relative, "remote_name": remote["name"],
                    "representation_id": content["representationId"], "base_text": content["text"],
                    "base_revision": content["revision"], "local_hash": digest(content["text"])}
                continue
            base = record.get("base_text", "")
            local_text = path.read_text() if path.exists() else None
            local_changed = local_text is None or digest(local_text) != record.get("local_hash")
            remote_changed = content["text"] != base or remote["name"] != record.get("remote_name")
            conflict_document = None
            if action and self.status_path.exists():
                conflict_document = json.loads(self.status_path.read_text()).get("conflict", {}).get("document_id")
            if action == "keep_file" and local_text is not None and document_id == conflict_document:
                try:
                    self.save_and_reconcile(client, document_id, path, local_text)
                    self.save_state()
                    self.status("synced")
                except RuntimeError as error:
                    self.conflict(document_id, relative, str(error), local_text, content["text"], base)
                    return
                continue
            if local_text is None:
                if remote_changed:
                    self.conflict(document_id, relative, "local deleted while remote changed", "", content["text"], base)
                    return
                client.delete(document_id)
                del mapped[document_id]
                continue
            if local_changed and remote_changed:
                self.conflict(document_id, relative, "local and SysON models changed together", local_text, content["text"], base)
                return
            if local_changed:
                if content["readOnly"]:
                    self.conflict(document_id, relative, "SysON document is read-only", local_text, content["text"], base)
                    return
                try:
                    self.save_and_reconcile(client, document_id, path, local_text)
                except RuntimeError as error:
                    self.conflict(document_id, relative, str(error), local_text, content["text"], base)
                    return
            elif remote_changed:
                target = path.parent / safe_relative(remote["name"])
                if target != path and target.exists():
                    self.conflict(document_id, relative, "remote rename collides with a local file", local_text, content["text"], base)
                    return
                atomic_text(target, content["text"])
                if target != path:
                    path.unlink()
                mapped[document_id] = {"path": safe_relative(target.relative_to(self.model_root).as_posix()), "remote_name": remote["name"],
                    "representation_id": content["representationId"], "base_text": content["text"],
                    "base_revision": content["revision"], "local_hash": digest(content["text"])}
        # New local documents are created only after all existing documents reconcile.
        mapped_paths = {record["path"] for record in mapped.values()}
        remote_names = {remote["name"] for remote in client.documents.values()}
        for relative, path in self.local_files().items():
            if relative in mapped_paths:
                continue
            remote_name = path.name
            if remote_name in remote_names:
                self.conflict("", relative, "local and remote documents share an unmapped name", path.read_text(), "", "")
                return
            imported_text = path.read_text()
            document_id = client.create(remote_name, imported_text)
            content = client.content(document_id)
            # Preserve the user's local formatting. The semantic merge base is
            # SysON's canonical text, but change detection compares against the
            # exact bytes that were present when this mapping was created.
            mapped[document_id] = {"path": relative, "remote_name": remote_name,
                "representation_id": content["representationId"], "base_text": content["text"],
                "base_revision": content["revision"], "local_hash": digest(imported_text)}
        self.save_state()
        self.status("synced")


def projects() -> list[tuple[str, str, str, Path]]:
    connection = sqlite3.connect(f"file:{CONTROL_DB}?mode=ro", uri=True)
    try:
        rows = connection.execute("""SELECT p.id, r.syson_project_id, r.syson_upstream FROM projects p
          JOIN project_runtimes r ON r.project_id = p.id WHERE p.status = 'active'""").fetchall()
    finally:
        connection.close()
    root = Path(os.environ.get("PADSTACK_PROJECT_ROOT", "/var/lib/padstack/projects"))
    return [(project_id, native_id, upstream, root / project_id) for project_id, native_id, upstream in rows]


def main() -> None:
    STATE_ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    while True:
        for project_id, native_id, upstream, root in projects():
            sync = ProjectSync(project_id, native_id, upstream, root)
            try:
                sync.run()
            except Exception as error:
                # Do not expose SQL, model content, or credentials in logs/status.
                try:
                    sync.status("error", f"{type(error).__name__}: synchronization failed")
                except Exception:
                    pass
                print(f"model sync failed project={project_id} type={type(error).__name__}", flush=True)
        time.sleep(POLL_SECONDS)


if __name__ == "__main__":
    main()
