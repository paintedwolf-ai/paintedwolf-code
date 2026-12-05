"""Unit tests for recovery/interrupted-capture-and-restore and git/thin-launch-environment installed drivers."""
from __future__ import annotations

import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop, desktop_git_recovery as drv
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "install_root": "/opt/painted-wolf-code",
    "artifact": {"id": "painted-wolf-code.deb", "installation": "deb", "sha256": "a" * 64},
}


def _read_execution(root: Path, capability: str, case: str) -> dict:
    return json.loads((root / capability / case / "execution.json").read_text(encoding="utf-8"))


def _make_valid_store_db(path: Path) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(path)
    try:
        conn.execute("CREATE TABLE projects (id TEXT PRIMARY KEY)")
        conn.commit()
    finally:
        conn.close()
    return path


class _FakeApp:
    def __init__(self, _binding, *, responder=None, engine_pid: int = 4242, streams=None):
        self.observations = {
            "capture_complete": True,
            "engine_identity": {"pid": engine_pid, "parent_pid": 1000, "start_time_ticks": 99999},
        }
        self._responder = responder or (lambda method, path, body=None: {"status": 200, "body": {}})
        self._streams = streams or {}

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def request(self, method: str, path: str, body=None):
        return self._responder(method, path, body)

    def stop(self):
        pass

    def streams(self) -> dict[str, bytes]:
        return dict(self._streams)


class InstalledDesktopGitRecoveryTests(unittest.TestCase):
    def test_interrupted_capture_and_restore_positive_and_negative_controls(self):
        record1 = {
            "project_id": "11111111-1111-4111-8111-111111111111",
            "root_id": "22222222-2222-4222-8222-222222222222",
        }
        record2 = {
            "project_id": "33333333-3333-4333-8333-333333333333",
            "root_id": "44444444-4444-4444-8444-444444444444",
        }

        # Positive control: SIGKILL engine, relaunch healthy, store.db integrity ok, durable project preserved.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "evidence"
            root.mkdir()
            store_db = _make_valid_store_db(Path(tmp) / "profile" / "store.db")
            killed = []

            def fake_kill(identity):
                killed.append(identity)
                return {"identity": identity, "signal": "SIGKILL", "exit_observed": True}

            with patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                    patch.object(drv, "_confirm_open_project_if_prompted", return_value=True), \
                    patch.object(drv, "project_for_owned_root", side_effect=[record1, record1]), \
                    patch.object(drv, "kill_engine", side_effect=fake_kill), \
                    patch.object(drv, "_store_db_path", return_value=store_db):
                result = desktop.execute(BINDING, "recovery", "interrupted-capture-and-restore", root)
                self.assertEqual(result["status"], "passed")
                self.assertEqual(len(killed), 1)
                obs = _read_execution(root, "recovery", "interrupted-capture-and-restore")["observations"]
                self.assertEqual(obs["store_db_integrity_check"], "ok")
                self.assertEqual(obs["before_sigkill"], record1)
                self.assertEqual(obs["after_relaunch"], record1)
                self.assertEqual(obs["sub_assertions"]["sigkill_crash_and_relaunch"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["store_db_integrity_check"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["durable_project_root_preservation"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["mid_checkpoint_capture_interrupt"]["status"], "unverified")

        # Negative control 1: corrupt store.db after SIGKILL -> failed.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "evidence"
            root.mkdir()
            corrupt_db = Path(tmp) / "profile" / "store.db"
            corrupt_db.parent.mkdir(parents=True, exist_ok=True)
            corrupt_db.write_bytes(b"not-a-valid-sqlite-database-file-at-all")
            with patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                    patch.object(drv, "_confirm_open_project_if_prompted", return_value=False), \
                    patch.object(drv, "project_for_owned_root", side_effect=[record1, record1]), \
                    patch.object(drv, "kill_engine", return_value={"signal": "SIGKILL", "exit_observed": True}), \
                    patch.object(drv, "_store_db_path", return_value=corrupt_db):
                result = desktop.execute(BINDING, "recovery", "interrupted-capture-and-restore", root)
                self.assertEqual(result["status"], "failed")
                obs = _read_execution(root, "recovery", "interrupted-capture-and-restore")["observations"]
                self.assertEqual(obs["reason"], "interrupted-restore-store-db-corrupt")

        # Negative control 2: lost or mismatched project after relaunch -> failed.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "evidence"
            root.mkdir()
            store_db = _make_valid_store_db(Path(tmp) / "profile" / "store.db")
            with patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                    patch.object(drv, "_confirm_open_project_if_prompted", return_value=False), \
                    patch.object(drv, "project_for_owned_root", side_effect=[record1, record2]), \
                    patch.object(drv, "kill_engine", return_value={"signal": "SIGKILL", "exit_observed": True}), \
                    patch.object(drv, "_store_db_path", return_value=store_db):
                result = desktop.execute(BINDING, "recovery", "interrupted-capture-and-restore", root)
                self.assertEqual(result["status"], "failed")
                obs = _read_execution(root, "recovery", "interrupted-capture-and-restore")["observations"]
                self.assertEqual(obs["reason"], "interrupted-restore-project-not-preserved")

        # Negative control 3: unhealthy relaunch (/health != 200) -> failed.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "evidence"
            root.mkdir()
            store_db = _make_valid_store_db(Path(tmp) / "profile" / "store.db")
            apps = [
                _FakeApp(BINDING),
                _FakeApp(BINDING, responder=lambda m, p, b=None: {"status": 503, "body": {}}),
            ]
            with patch.object(drv, "InstalledApp", side_effect=apps), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                    patch.object(drv, "_confirm_open_project_if_prompted", return_value=False), \
                    patch.object(drv, "project_for_owned_root", return_value=record1), \
                    patch.object(drv, "kill_engine", return_value={"signal": "SIGKILL", "exit_observed": True}), \
                    patch.object(drv, "_store_db_path", return_value=store_db):
                result = desktop.execute(BINDING, "recovery", "interrupted-capture-and-restore", root)
                self.assertEqual(result["status"], "failed")
                obs = _read_execution(root, "recovery", "interrupted-capture-and-restore")["observations"]
                self.assertEqual(obs["reason"], "interrupted-restore-relaunch-engine-unhealthy")

        # Unavailability control: desktop session unavailable -> unverified.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=CaseUnavailable("no graphical session")):
            result = desktop.execute(BINDING, "recovery", "interrupted-capture-and-restore", Path(tmp))
            self.assertEqual(result["status"], "unverified")

    def test_thin_launch_environment_positive_and_negative_controls(self):
        thin_env = drv._thin_environment()
        self.assertEqual(thin_env["PATH"], "/usr/bin:/bin")
        for key in drv.STRIPPED_ENV_KEYS:
            self.assertNotIn(key, thin_env)

        head_sha = "a" * 40
        project_record = {
            "project_id": "55555555-5555-4555-8555-555555555555",
            "root_id": "66666666-6666-4666-8666-666666666666",
        }

        def make_thin_runner(*, exec_path="/opt/painted-wolf-code/engine-root/gitengine/libexec/git-core",
                             fail_role=None, fail_arg=None):
            def _runner(_binding, role, arguments, *, cwd=None, timeout=60):
                if role == fail_role and (fail_arg is None or (arguments and arguments[0] == fail_arg)):
                    return {"exit_code": 127, "timed_out": False, "output_limit": False, "stdout": b"", "stderr": b"broken"}
                if role == "git-observer":
                    if arguments == ["--version"]:
                        return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"git version 2.49.0\n", "stderr": b""}
                    if arguments == ["--exec-path"]:
                        return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": (exec_path + "\n").encode(), "stderr": b""}
                    if arguments == ["init"]:
                        return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"Initialized empty Git repository\n", "stderr": b""}
                    if "commit" in arguments:
                        return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"[main (root-commit)] thin-env-commit\n", "stderr": b""}
                    if arguments == ["rev-parse", "--verify", "HEAD"]:
                        return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": (head_sha + "\n").encode(), "stderr": b""}
                if role == "git-lfs-observer":
                    return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"git-lfs/3.6.1\n", "stderr": b""}
                if role == "pw":
                    return {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"opened\n", "stderr": b""}
                raise AssertionError(f"unexpected thin probe call: {role} {arguments}")
            return _runner

        # Positive control: bundled git, bundled git-lfs, and installed pw operate cleanly under PATH=/usr/bin:/bin.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=make_thin_runner()), \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "_confirm_open_project_if_prompted", return_value=False), \
                patch.object(drv, "project_for_owned_root", return_value=project_record):
            root = Path(tmp)
            result = desktop.execute(BINDING, "git", "thin-launch-environment", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "git", "thin-launch-environment")["observations"]
            self.assertEqual(obs["thin_env_path"], "/usr/bin:/bin")
            self.assertEqual(obs["bundled_git_head_sha"], head_sha)
            self.assertIn("git-lfs/", obs["bundled_git_lfs_version"])
            self.assertEqual(obs["project_record"], project_record)

        # Negative control 1: git --exec-path points to host /usr/lib/git-core instead of install_root -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=make_thin_runner(exec_path="/usr/lib/git-core")):
            root = Path(tmp)
            result = desktop.execute(BINDING, "git", "thin-launch-environment", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "git", "thin-launch-environment")["observations"]
            self.assertEqual(obs["reason"], "bundled-git-exec-path-outside-install-root")

        # Negative control 2: bundled git fails under thin env -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=make_thin_runner(fail_role="git-observer", fail_arg="--version")):
            root = Path(tmp)
            result = desktop.execute(BINDING, "git", "thin-launch-environment", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "git", "thin-launch-environment")["observations"]
            self.assertEqual(obs["reason"], "bundled-git-thin-env-failed")

        # Negative control 3: bundled git-lfs fails under thin env -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=make_thin_runner(fail_role="git-lfs-observer")):
            root = Path(tmp)
            result = desktop.execute(BINDING, "git", "thin-launch-environment", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "git", "thin-launch-environment")["observations"]
            self.assertEqual(obs["reason"], "bundled-git-lfs-thin-env-failed")

        # Negative control 4: installed pw open fails under thin env -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=make_thin_runner(fail_role="pw")), \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}):
            root = Path(tmp)
            result = desktop.execute(BINDING, "git", "thin-launch-environment", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "git", "thin-launch-environment")["observations"]
            self.assertEqual(obs["reason"], "installed-pw-thin-env-launch-failed")

        # Negative control 5: unhealthy installed engine -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=make_thin_runner()), \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, responder=lambda m, p, body=None: {"status": 500, "body": {}})), \
                patch.object(drv, "interactive_window", return_value={"visible": True}):
            root = Path(tmp)
            result = desktop.execute(BINDING, "git", "thin-launch-environment", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "git", "thin-launch-environment")["observations"]
            self.assertEqual(obs["reason"], "thin-launch-engine-unhealthy")

        # Unavailability control: missing sealed git-observer in binding -> unverified.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "_run_thin_installed_binary", side_effect=CaseUnavailable("no sealed git-observer")):
            result = desktop.execute(BINDING, "git", "thin-launch-environment", Path(tmp))
            self.assertEqual(result["status"], "unverified")


if __name__ == "__main__":
    unittest.main()
