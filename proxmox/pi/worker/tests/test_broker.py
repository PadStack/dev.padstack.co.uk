from __future__ import annotations

import http.client
import json
import subprocess
import sys
import tempfile
import threading
import unittest
import uuid
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import broker  # noqa: E402


class FakeSystem:
    """Fake subprocess/systemd and Linux account database."""

    def __init__(self, config: broker.BrokerConfig) -> None:
        self.config = config
        self.calls: list[list[str]] = []
        self.users: dict[str, SimpleNamespace] = {}
        self.active: set[str] = set()
        self.fail_restart_once: set[str] = set()
        self.chowns: list[tuple[Path, int, int]] = []

    def run(
        self,
        args: list[str],
        *,
        check: bool,
        timeout: int = broker.COMMAND_TIMEOUT,
    ) -> subprocess.CompletedProcess[str]:
        del timeout
        args = list(args)
        self.calls.append(args)
        if args[0] == self.config.useradd:
            name = args[-1]
            home = args[args.index("--home-dir") + 1]
            comment = args[args.index("--comment") + 1]
            number = 20000 + len(self.users)
            self.users[name] = SimpleNamespace(
                pw_name=name,
                pw_passwd="x",
                pw_uid=number,
                pw_gid=number,
                pw_gecos=comment,
                pw_dir=home,
                pw_shell=self.config.nologin,
            )
            return subprocess.CompletedProcess(args, 0, "", "")

        if args[0] != self.config.systemctl:
            raise AssertionError(f"unexpected command: {args}")
        action, unit = args[1], args[2]
        if action == "restart":
            if unit in self.fail_restart_once:
                self.fail_restart_once.remove(unit)
                self.active.discard(unit)
                if check:
                    raise subprocess.CalledProcessError(1, args, "", "injected")
                return subprocess.CompletedProcess(args, 1, "", "injected")
            self.active.add(unit)
            return subprocess.CompletedProcess(args, 0, "", "")
        if action == "stop":
            self.active.discard(unit)
            return subprocess.CompletedProcess(args, 0, "", "")
        if action == "is-active":
            if unit in self.active:
                return subprocess.CompletedProcess(args, 0, "active\n", "")
            return subprocess.CompletedProcess(args, 3, "inactive\n", "")
        raise AssertionError(f"unexpected systemctl action: {action}")

    def getpwnam(self, name: str) -> SimpleNamespace:
        if name not in self.users:
            raise KeyError(name)
        return self.users[name]

    def chown(self, path: Path, uid: int, gid: int) -> None:
        self.chowns.append((path, uid, gid))

    def action_calls(self, action: str, unit: str | None = None) -> list[list[str]]:
        return [
            call
            for call in self.calls
            if call[0] == self.config.systemctl
            and call[1] == action
            and (unit is None or call[2] == unit)
        ]


class ManagerTestCase(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.projects = self.root / "projects"
        self.projects.mkdir()
        self.workers = self.root / "workers"
        self.config = broker.BrokerConfig(
            bind_host="127.0.0.1",
            bind_port=0,
            projects_root=self.projects,
            workers_root=self.workers,
            systemctl="/fake/systemctl",
            useradd="/fake/useradd",
        )
        self.system = FakeSystem(self.config)
        self.manager = broker.WorkerManager(self.config, self.system)

    def tearDown(self) -> None:
        self.temporary.cleanup()

    def project(self) -> str:
        project_id = str(uuid.uuid4())
        (self.projects / project_id).mkdir()
        return project_id

    @staticmethod
    def user() -> str:
        return str(uuid.uuid4())

    def test_allocation_capacity_uniqueness_and_persistence(self) -> None:
        users = [self.user() for _ in range(6)]
        projects = [self.project() for _ in range(6)]
        accounts = set()
        for index, port in enumerate(range(8200, 8205)):
            result = self.manager.put(users[index], projects[index])
            self.assertEqual(result["port"], port)
            self.assertEqual(result["upstream"], f"http://192.168.4.203:{port}")
            self.assertEqual(result["status"], "active")
            account = broker.account_name(users[index])
            accounts.add(account)
            self.assertIn(account, self.system.users)
            self.assertTrue((self.workers / users[index]).is_dir())
        self.assertEqual(len(accounts), 5)
        self.assertEqual(len(self.system.active), 5)

        with self.assertRaises(broker.CapacityError):
            self.manager.put(users[5], projects[5])
        self.assertNotIn(broker.account_name(users[5]), self.system.users)

        again = self.manager.put(users[2], projects[2])
        self.assertEqual(again["port"], 8202)
        self.assertEqual(len(self.system.users), 5)

        reloaded = broker.WorkerManager(self.config, self.system)
        self.assertEqual(reloaded.get(users[0])["port"], 8200)
        self.assertEqual(reloaded.health()["active_workers"], 5)

    def test_switch_restarts_only_that_user_and_preserves_home(self) -> None:
        first_user, second_user = self.user(), self.user()
        first_project, second_project, replacement = (
            self.project(),
            self.project(),
            self.project(),
        )
        first = self.manager.put(first_user, first_project)
        second = self.manager.put(second_user, second_project)
        first_unit = broker.unit_name(broker.account_name(first_user))
        second_unit = broker.unit_name(broker.account_name(second_user))
        first_restarts = len(self.system.action_calls("restart", first_unit))
        second_restarts = len(self.system.action_calls("restart", second_unit))

        marker = self.workers / first_user / "persistent-session.json"
        marker.write_text("keep me", encoding="utf-8")
        switched = self.manager.put(first_user, replacement)

        self.assertEqual(switched["project_id"], replacement)
        self.assertEqual(switched["port"], first["port"])
        self.assertEqual(marker.read_text(encoding="utf-8"), "keep me")
        self.assertEqual(
            len(self.system.action_calls("restart", first_unit)),
            first_restarts + 1,
        )
        self.assertEqual(
            len(self.system.action_calls("restart", second_unit)), second_restarts
        )
        self.assertEqual(self.manager.get(second_user)["project_id"], second_project)
        first_env = (
            self.workers / ".units" / f"{broker.account_name(first_user)}.env"
        ).read_text(encoding="utf-8")
        second_env = (
            self.workers / ".units" / f"{broker.account_name(second_user)}.env"
        ).read_text(encoding="utf-8")
        self.assertIn(f"PI_WORKER_PROJECT_ID={replacement}\n", first_env)
        self.assertIn(f"PI_WORKER_PROJECT_ID={second_project}\n", second_env)
        self.assertEqual(second["port"], 8201)

    def test_teardown_preserves_home_and_account_and_reuses_port(self) -> None:
        user_id, project_id = self.user(), self.project()
        allocated = self.manager.put(user_id, project_id)
        account = broker.account_name(user_id)
        home = self.workers / user_id
        marker = home / "history.jsonl"
        marker.write_text("persistent\n", encoding="utf-8")

        deleted = self.manager.delete(user_id)
        self.assertEqual(deleted["status"], "stopped")
        self.assertNotIn(recorded_unit(user_id), self.system.active)
        self.assertEqual(marker.read_text(encoding="utf-8"), "persistent\n")
        self.assertIn(account, self.system.users)
        self.assertFalse((self.workers / ".units" / f"{account}.env").exists())
        with self.assertRaises(broker.NotFoundError):
            self.manager.get(user_id)

        replacement = self.manager.put(self.user(), self.project())
        self.assertEqual(replacement["port"], allocated["port"])

    def test_invalid_ids_and_symlink_project_cannot_invoke_commands(self) -> None:
        user_id, project_id = self.user(), self.project()
        bad_users = [
            None,
            "",
            "../../etc/passwd",
            "/tmp/escape",
            user_id.replace("-", ""),
            f"{user_id}/../../other",
            f"{user_id}%2f..",
        ]
        for bad_user in bad_users:
            before = len(self.system.calls)
            with self.subTest(bad_user=bad_user):
                with self.assertRaises(broker.ValidationError):
                    self.manager.put(bad_user, project_id)
                self.assertEqual(len(self.system.calls), before)

        bad_projects = [
            None,
            123,
            "../../etc",
            "/etc",
            project_id.replace("-", ""),
            f"{project_id}/../{project_id}",
            f"{project_id}%00",
        ]
        for bad_project in bad_projects:
            before = len(self.system.calls)
            with self.subTest(bad_project=bad_project):
                with self.assertRaises(broker.ValidationError):
                    self.manager.put(user_id, bad_project)
                self.assertEqual(len(self.system.calls), before)

        outside = self.root / "outside"
        outside.mkdir()
        symlink_id = str(uuid.uuid4())
        (self.projects / symlink_id).symlink_to(outside, target_is_directory=True)
        before = len(self.system.calls)
        with self.assertRaises(broker.ValidationError):
            self.manager.put(user_id, symlink_id)
        self.assertEqual(len(self.system.calls), before)

    def test_failed_initial_start_rolls_back_allocation(self) -> None:
        user_id, project_id = self.user(), self.project()
        unit = recorded_unit(user_id)
        self.system.fail_restart_once.add(unit)
        with self.assertRaises(broker.OperationError):
            self.manager.put(user_id, project_id)
        self.assertEqual(self.manager.health()["active_workers"], 0)
        self.assertFalse(
            (self.workers / ".units" / f"{broker.account_name(user_id)}.env").exists()
        )
        self.assertTrue((self.workers / user_id).is_dir())

        result = self.manager.put(user_id, project_id)
        self.assertEqual(result["port"], 8200)

    def test_failed_switch_restores_previous_project(self) -> None:
        user_id = self.user()
        old_project, new_project = self.project(), self.project()
        original = self.manager.put(user_id, old_project)
        self.system.fail_restart_once.add(recorded_unit(user_id))
        with self.assertRaises(broker.OperationError):
            self.manager.put(user_id, new_project)
        current = self.manager.get(user_id)
        self.assertEqual(current["project_id"], old_project)
        self.assertEqual(current["port"], original["port"])
        self.assertEqual(current["status"], "active")
        env = (
            self.workers / ".units" / f"{broker.account_name(user_id)}.env"
        ).read_text(encoding="utf-8")
        self.assertIn(f"PI_WORKER_PROJECT_ID={old_project}\n", env)

    def test_generated_models_use_correct_opencode_go_base_url(self) -> None:
        user_id, project_id = self.user(), self.project()
        self.manager.put(user_id, project_id)
        models_path = self.workers / user_id / ".pi" / "agent" / "models.json"
        payload = json.loads(models_path.read_text(encoding="utf-8"))
        self.assertEqual(
            payload["providers"]["opencode-go"]["baseUrl"],
            "http://127.0.0.1:8194/inference/go/openai/v1",
        )
        self.assertEqual(models_path.stat().st_mode & 0o777, 0o600)

    def test_existing_broken_managed_base_url_is_migrated_preserving_custom_config(self) -> None:
        user_id, project_id = self.user(), self.project()
        agent_dir = self.workers / user_id / ".pi" / "agent"
        agent_dir.mkdir(parents=True)
        models_path = agent_dir / "models.json"
        original = {
            "providers": {
                "opencode-go": {
                    "baseUrl": broker.OLD_MODELS_BASE_URL,
                    "apiKey": "worker-token-placeholder",
                    "models": [{"id": "custom-model"}],
                },
                "custom-provider": {"baseUrl": "https://example.invalid/v1"},
            },
            "extra": {"keep": [1, 2, 3]},
        }
        models_path.write_text(json.dumps(original), encoding="utf-8")
        before_inode = models_path.stat().st_ino
        self.manager.put(user_id, project_id)

        migrated = json.loads(models_path.read_text(encoding="utf-8"))
        expected = json.loads(json.dumps(original))
        expected["providers"]["opencode-go"]["baseUrl"] = broker.MODELS_BASE_URL
        self.assertEqual(migrated, expected)
        self.assertEqual(models_path.stat().st_mode & 0o777, 0o600)
        self.assertNotEqual(models_path.stat().st_ino, before_inode)
        entry = self.system.users[broker.account_name(user_id)]
        self.assertTrue(
            any(
                path.parent == agent_dir
                and path.name.startswith(".tmp-")
                and uid == entry.pw_uid
                and gid == entry.pw_gid
                for path, uid, gid in self.system.chowns
            )
        )

        migrated_inode = models_path.stat().st_ino
        migrated_content = models_path.read_text(encoding="utf-8")
        self.manager.put(user_id, project_id)
        self.assertEqual(models_path.stat().st_ino, migrated_inode)
        self.assertEqual(models_path.read_text(encoding="utf-8"), migrated_content)

    def test_custom_new_and_invalid_models_files_are_left_untouched(self) -> None:
        unchanged_contents = [
            '{"providers":{"opencode-go":{"baseUrl":"https://example.invalid/v1"}}}',
            '{"providers":{"opencode-go":{"baseUrl":"http://127.0.0.1:8194/inference/go/openai/v1"}}}',
            '{"providers":{"opencode-go":{"baseUrl":"http://127.0.0.1:8194/inference/go/custom"}}}',
            '{"providers":{"opencode-go":{"baseUrl":123}}}',
            '{"providers":[]}',
            '{"providers":{"opencode-go":{"baseUrl":"http://127.0.0.1:8194/inference/go"}}} trailing',
            "not json at all",
        ]
        for content in unchanged_contents:
            with self.subTest(content=content):
                user_id, project_id = self.user(), self.project()
                agent_dir = self.workers / user_id / ".pi" / "agent"
                agent_dir.mkdir(parents=True)
                models_path = agent_dir / "models.json"
                models_path.write_text(content, encoding="utf-8")
                before_inode = models_path.stat().st_ino
                self.manager.put(user_id, project_id)
                self.assertEqual(models_path.read_text(encoding="utf-8"), content)
                self.assertEqual(models_path.stat().st_ino, before_inode)
                self.manager.delete(user_id)

    def test_unsafe_models_path_is_rejected_without_touching_target(self) -> None:
        user_id, project_id = self.user(), self.project()
        agent_dir = self.workers / user_id / ".pi" / "agent"
        agent_dir.mkdir(parents=True)
        models_path = agent_dir / "models.json"
        outside = self.root / "outside-models.json"
        original = '{"providers":{"opencode-go":{"baseUrl":"http://127.0.0.1:8194/inference/go"}}}'
        outside.write_text(original, encoding="utf-8")
        models_path.symlink_to(outside)
        with self.assertRaises(broker.OperationError):
            self.manager.put(user_id, project_id)
        self.assertEqual(outside.read_text(encoding="utf-8"), original)
        self.assertEqual(models_path.read_text(encoding="utf-8"), original)
        self.assertNotIn(recorded_unit(user_id), self.system.active)

        directory_user, directory_project = self.user(), self.project()
        directory_agent = self.workers / directory_user / ".pi" / "agent"
        directory_agent.mkdir(parents=True)
        (directory_agent / "models.json").mkdir()
        with self.assertRaises(broker.OperationError):
            self.manager.put(directory_user, directory_project)
        self.assertTrue((directory_agent / "models.json").is_dir())
        self.assertNotIn(recorded_unit(directory_user), self.system.active)

    def test_real_subprocess_boundary_never_uses_a_shell(self) -> None:
        system = broker.RealSystem(self.config)
        completed = subprocess.CompletedProcess(["systemctl"], 0, "", "")
        with mock.patch.object(broker.subprocess, "run", return_value=completed) as run:
            system.run(["/fake/systemctl", "is-active", "worker"], check=False)
        args, kwargs = run.call_args
        self.assertIsInstance(args[0], list)
        self.assertIs(kwargs["shell"], False)
        self.assertNotIn("PADSTACK_AGENT_TOKEN", kwargs["env"])


class HTTPTestCase(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        root = Path(self.temporary.name)
        self.projects = root / "projects"
        self.projects.mkdir()
        self.project_id = str(uuid.uuid4())
        (self.projects / self.project_id).mkdir()
        self.config = broker.BrokerConfig(
            bind_host="127.0.0.1",
            bind_port=0,
            projects_root=self.projects,
            workers_root=root / "workers",
            systemctl="/fake/systemctl",
            useradd="/fake/useradd",
        )
        self.system = FakeSystem(self.config)
        self.manager = broker.WorkerManager(self.config, self.system)
        self.token = "test-token-that-is-long-and-random-enough"
        self.server = broker.BrokerHTTPServer(
            ("127.0.0.1", 0), self.manager, self.token
        )
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.user_id = str(uuid.uuid4())

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        self.temporary.cleanup()

    def request(
        self,
        method: str,
        path: str,
        body: object | None = None,
        token: str | None = None,
        content_type: str = "application/json",
    ) -> tuple[int, dict[str, object], dict[str, str]]:
        connection = http.client.HTTPConnection(*self.server.server_address, timeout=5)
        headers: dict[str, str] = {}
        if token is not None:
            headers["Authorization"] = f"Bearer {token}"
        encoded = None
        if body is not None:
            encoded = json.dumps(body)
            headers["Content-Type"] = content_type
        connection.request(method, path, body=encoded, headers=headers)
        response = connection.getresponse()
        raw = response.read()
        response_headers = {key.lower(): value for key, value in response.getheaders()}
        connection.close()
        return response.status, json.loads(raw), response_headers

    def test_auth_validation_crud_and_encoded_path_rejection(self) -> None:
        status, health, _ = self.request("GET", "/health")
        self.assertEqual(status, 200)
        self.assertEqual(health["status"], "ok")

        for bad_token in (None, "wrong"):
            status, error, headers = self.request(
                "GET", f"/v1/workspaces/{self.user_id}", token=bad_token
            )
            self.assertEqual(status, 401)
            self.assertEqual(error["error"], "unauthorized")
            self.assertIn("bearer", headers["www-authenticate"].lower())

        workspace = f"/v1/workspaces/{self.user_id}"
        for path in (
            "/v1/workspaces/../../etc/passwd",
            f"{workspace}%2f..%2fother",
            f"/v1/workspaces/{self.user_id.replace('-', '')}",
        ):
            status, _, _ = self.request(
                "PUT", path, {"project_id": self.project_id}, self.token
            )
            self.assertIn(status, (400, 404))
        self.assertEqual(self.system.users, {})

        for payload in (
            {"project_id": "../../etc"},
            {"project_id": self.project_id, "extra": True},
            {},
        ):
            status, _, _ = self.request("PUT", workspace, payload, self.token)
            self.assertEqual(status, 400)
        status, _, _ = self.request(
            "PUT",
            workspace,
            {"project_id": self.project_id},
            self.token,
            content_type="text/plain",
        )
        self.assertEqual(status, 400)

        status, created, _ = self.request(
            "PUT", workspace, {"project_id": self.project_id}, self.token
        )
        self.assertEqual(status, 200)
        self.assertEqual(created["port"], 8200)
        status, fetched, _ = self.request(
            "GET", f"/v1/workspaces/{self.user_id.upper()}", token=self.token
        )
        self.assertEqual(status, 200)
        self.assertEqual(fetched["user_id"], self.user_id)

        status, deleted, _ = self.request("DELETE", workspace, token=self.token)
        self.assertEqual(status, 200)
        self.assertEqual(deleted["status"], "stopped")
        status, _, _ = self.request("GET", workspace, token=self.token)
        self.assertEqual(status, 404)


class UnitFileTestCase(unittest.TestCase):
    def test_worker_template_contains_the_proven_private_mount_shape(self) -> None:
        source = Path(__file__).resolve().parents[1]
        unit = (source / "padstack-pi-worker@.service").read_text(encoding="utf-8")
        launcher = (source / "start-worker.sh").read_text(encoding="utf-8")
        for required in ("User=%i", "ExecStart=/opt/padstack/pi-worker/start-worker.sh", "EnvironmentFile=/var/lib/pi-workers/.units/%i.env"):
            self.assertIn(required, unit)
        for required in (
            "--unshare-all --share-net --die-with-parent",
            "--ro-bind / /",
            "--tmpfs /var/lib/padstack/projects",
            '--bind "/var/lib/padstack/projects/${PI_WORKER_PROJECT_ID}" /workspace',
            "--tmpfs /var/lib/pi-workers",
            '--bind "/var/lib/pi-workers/${PI_WORKER_USER_UUID}" /home/pi',
            "--tmpfs /tmp",
            "--proc /proc",
            "--dev /dev",
            "--chdir /workspace",
            "--setenv HOME /home/pi",
            "--setenv PI_WEB_PI_COMMAND /opt/padstack/pi-runtime/bin/pi",
            '--host 192.168.4.203 --port "${PI_WORKER_PORT}"',
        ):
            self.assertIn(required, launcher)


def recorded_unit(user_id: str) -> str:
    return broker.unit_name(broker.account_name(user_id))


if __name__ == "__main__":
    unittest.main()
