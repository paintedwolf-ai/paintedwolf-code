"""Unit and negative-control tests for recovery/low-and-full-disk installed driver."""
from __future__ import annotations

import errno
import json
import os
from pathlib import Path
import signal
import sqlite3
import subprocess
import tempfile
import unittest
from unittest import mock

from scripts.linux_release.installed_cases import desktop, desktop_low_disk
from scripts.linux_release.installed_cases.records import CaseUnavailable


def _binding() -> dict:
    return {
        "source_commit": "0" * 40,
        "artifact": {"id": "deb-amd64", "path": "/tmp/painted-wolf-code.deb", "sha256": "a" * 64},
        "case_inputs": {"desktop": {"format_version": 1}},
    }


def _create_sqlite_db(path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(path)
    try:
        conn.execute("CREATE TABLE sessions (id TEXT PRIMARY KEY, state TEXT)")
        conn.execute("INSERT INTO sessions VALUES ('s1', 'idle')")
        conn.commit()
    finally:
        conn.close()


class _FakeApp:
    def __init__(self, *, health_status=200, store_revision=1, enter_error=None,
                 returncode=0, stderr=b"", create_db=False, corrupt_db=False,
                 capture_complete=True, output_limit=False):
        self._health_status = health_status
        self._store_revision = store_revision
        self._enter_error = enter_error
        self._create_db = create_db
        self._corrupt_db = corrupt_db
        self._exit_code = returncode
        self._capture_complete = capture_complete
        self.observations = {
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self._streams = {"stderr": stderr}
        self.stopped = False

    def stop(self):
        from scripts.linux_release.installed_cases.app import InstalledApp
        self.stopped = True
        self.process = mock.MagicMock()
        self.process.poll.return_value = self._exit_code
        reader = mock.MagicMock()
        reader.is_alive.return_value = not self._capture_complete
        self._readers = [reader]
        self._overflow = mock.MagicMock()
        self._overflow.is_set.return_value = self.observations.get("output_limit", False)
        self.api = None
        with mock.patch("scripts.linux_release.installed_cases.app.stop_stack"):
            InstalledApp.stop(self)

    def __enter__(self):
        home = Path(os.environ["HOME"])
        db_path = home / ".local/share/painted-wolf-code/state.db"
        if self._create_db:
            _create_sqlite_db(db_path)
        if self._corrupt_db and db_path.exists():
            db_path.write_bytes(b"corrupted-not-sqlite-header-data" * 100)
        if self._enter_error is not None:
            raise self._enter_error
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health_status, "body": {"status": "ok", "store_revision": self._store_revision}}

    def streams(self) -> dict[str, bytes]:
        return dict(self._streams)


class LowDiskHelperTests(unittest.TestCase):
    def test_detect_fatal_signal(self) -> None:
        self.assertIsNone(desktop_low_disk._detect_fatal_signal(None))
        self.assertIsNone(desktop_low_disk._detect_fatal_signal(0))
        self.assertIsNone(desktop_low_disk._detect_fatal_signal(1))
        self.assertEqual(desktop_low_disk._detect_fatal_signal(-signal.SIGSEGV.value), signal.SIGSEGV.value)
        self.assertEqual(desktop_low_disk._detect_fatal_signal(-signal.SIGABRT.value), signal.SIGABRT.value)
        self.assertEqual(desktop_low_disk._detect_fatal_signal(128 + signal.SIGABRT.value), signal.SIGABRT.value)

    def test_observe_enospc_error(self) -> None:
        obs = desktop_low_disk._observe_enospc_error(
            {"stderr": b"ERROR: sqlite_full: database or disk is full (ENOSPC)"}, None
        )
        self.assertTrue(obs["fail_closed_error_observed"])
        self.assertIn("enospc", obs["matched_error_tokens"])
        self.assertIn("sqlite_full", obs["matched_error_tokens"])

        obs_clean = desktop_low_disk._observe_enospc_error({"stderr": b"ok"}, None)
        self.assertFalse(obs_clean["fail_closed_error_observed"])

    def test_mount_and_unmount_helpers(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            mount_pt = Path(tmp)
            with mock.patch("os.geteuid", return_value=1000), \
                 mock.patch("os.getuid", return_value=1000), \
                 mock.patch("os.getgid", return_value=1000), \
                 mock.patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, "", "")):
                used_sudo, cmd = desktop_low_disk._mount_bounded_tmpfs(mount_pt, 16)
                self.assertTrue(used_sudo)
                self.assertEqual(cmd[0], "/usr/bin/sudo")
                umount_res = desktop_low_disk._unmount_bounded_tmpfs(mount_pt, used_sudo=True)
                self.assertEqual(umount_res["returncode"], 0)

            with mock.patch("os.geteuid", return_value=0), \
                 mock.patch("subprocess.run", return_value=subprocess.CompletedProcess([], 1, "", "perm denied")):
                with self.assertRaises(CaseUnavailable):
                    desktop_low_disk._mount_bounded_tmpfs(mount_pt)

            with mock.patch("os.geteuid", return_value=0), \
                 mock.patch("subprocess.run", side_effect=OSError("no mount")):
                with self.assertRaises(CaseUnavailable):
                    desktop_low_disk._mount_bounded_tmpfs(mount_pt)
                umount_err = desktop_low_disk._unmount_bounded_tmpfs(mount_pt, used_sudo=False)
                self.assertEqual(umount_err["returncode"], -1)

    def test_sqlite_discovery_and_integrity_checks(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            good = root / "app/state.db"
            magic_only = root / "app/data_store"
            bad = root / "app/broken.sqlite"
            _create_sqlite_db(good)
            _create_sqlite_db(magic_only)
            bad.parent.mkdir(parents=True, exist_ok=True)
            bad.write_bytes(b"not a valid sqlite file")

            found = desktop_low_disk._find_sqlite_databases(root)
            self.assertEqual(found, sorted([good, magic_only, bad]))

            checks = {Path(c["path"]).name: c for c in desktop_low_disk._check_sqlite_integrity(found)}
            self.assertTrue(checks["state.db"]["ok"])
            self.assertTrue(checks["data_store"]["ok"])
            self.assertFalse(checks["broken.sqlite"]["ok"])
            self.assertIn("error", checks["broken.sqlite"])

    def test_fill_to_enospc_handles_kernel_enospc(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            mount_pt = Path(tmp)
            calls = {"n": 0, "closed": False}

            class _FakeHandle:
                def write(self, data):
                    calls["n"] += 1
                    if calls["n"] > 1:
                        raise OSError(errno.ENOSPC, "No space left on device")
                    return len(data)

                def close(self):
                    calls["closed"] = True
                    raise OSError(errno.ENOSPC, "No space left on device")

            with mock.patch.object(Path, "open", return_value=_FakeHandle()) as mock_open, \
                 mock.patch.object(desktop_low_disk, "_free_bytes", return_value=4096):
                info = desktop_low_disk._fill_to_enospc(mount_pt)
            mock_open.assert_called_once_with("wb", buffering=0)
            self.assertTrue(calls["closed"])
            self.assertTrue(info["enospc_hit"])
            self.assertEqual(info["free_bytes_after_fill"], 4096)


class LowDiskDriverExecutionTests(unittest.TestCase):
    def _run_with_apps(self, apps: list[_FakeApp], *, mount_ok=True, free_after_fill=4096) -> tuple[dict, dict]:
        with tempfile.TemporaryDirectory() as tmp:
            evidence_root = Path(tmp) / "evidence"
            app_iter = iter(apps)

            def _fake_mount(mount_pt: Path, size_mb: int = 32):
                if not mount_ok:
                    raise CaseUnavailable("bounded-tmpfs-home-mount-unavailable: sudo required")
                return False, ["/bin/mount", "-t", "tmpfs", str(mount_pt)]

            def _fake_fill(mount_pt: Path):
                ballast = mount_pt / desktop_low_disk.BALLAST_FILENAME
                ballast.write_bytes(b"x" * 16)
                return {
                    "ballast_path": str(ballast),
                    "ballast_bytes_written": 16,
                    "enospc_hit": True,
                    "free_bytes_after_fill": free_after_fill,
                }

            with mock.patch.object(desktop_low_disk, "_mount_bounded_tmpfs", side_effect=_fake_mount), \
                 mock.patch.object(desktop_low_disk, "_unmount_bounded_tmpfs", return_value={"returncode": 0}), \
                 mock.patch.object(desktop_low_disk, "_fill_to_enospc", side_effect=_fake_fill), \
                 mock.patch.object(desktop_low_disk, "InstalledApp", side_effect=lambda *a, **kw: next(app_iter)), \
                 mock.patch.object(desktop_low_disk, "interactive_window", return_value={"title": "Painted Wolf Code"}):
                result = desktop.execute(_binding(), "recovery", "low-and-full-disk", evidence_root)
                doc = json.loads((evidence_root / "recovery/low-and-full-disk/execution.json").read_text())
            return result, doc

    def test_passes_with_fail_closed_enospc_and_zero_db_corruption(self) -> None:
        apps = [
            _FakeApp(health_status=200, store_revision=1, create_db=True),
            _FakeApp(
                enter_error=ValueError("engine failed to start: no space left on device"),
                returncode=1,
                stderr=b"fatal: write failed: No space left on device (ENOSPC)",
            ),
            _FakeApp(health_status=200, store_revision=2),
        ]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "passed")
        self.assertTrue(doc["observations"]["pressure_error_observation"]["fail_closed_error_observed"])
        self.assertIsNone(doc["observations"]["pressure_fatal_signal"])
        self.assertTrue(all(d["ok"] for d in doc["observations"]["post_enospc_databases"]))

    def test_unverified_when_bounded_tmpfs_unavailable(self) -> None:
        result, doc = self._run_with_apps([], mount_ok=False)
        self.assertEqual(result["status"], "unverified")
        self.assertIn("bounded-tmpfs-home-mount-unavailable", doc["observations"]["reason"])

    def test_negative_control_fails_on_sigsegv_under_enospc(self) -> None:
        apps = [
            _FakeApp(health_status=200, store_revision=1, create_db=True),
            _FakeApp(
                enter_error=ValueError("app terminated unexpectedly"),
                returncode=-signal.SIGSEGV.value,
                stderr=b"Segmentation fault",
            ),
        ]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(doc["observations"]["pressure_fatal_signal"], signal.SIGSEGV.value)
        self.assertIn("fatal-signal", doc["observations"]["reason"])

    def test_negative_control_fails_on_corrupted_sqlite_after_enospc(self) -> None:
        apps = [
            _FakeApp(health_status=200, store_revision=1, create_db=True),
            _FakeApp(
                enter_error=ValueError("no space left on device"),
                returncode=1,
                stderr=b"ENOSPC",
                corrupt_db=True,
            ),
        ]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "failed")
        self.assertIn("sqlite-database-corrupted-after-enospc", doc["observations"]["reason"])

    def test_negative_control_fails_when_no_app_database_created(self) -> None:
        apps = [_FakeApp(health_status=200, store_revision=1, create_db=False)]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(doc["observations"]["reason"], "no-app-database-observed-on-bounded-home")

    def test_negative_control_fails_when_recovery_revision_regresses(self) -> None:
        apps = [
            _FakeApp(health_status=200, store_revision=5, create_db=True),
            _FakeApp(enter_error=ValueError("ENOSPC"), returncode=1, stderr=b"ENOSPC"),
            _FakeApp(health_status=200, store_revision=2),
        ]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "failed")
        self.assertIn("store-revision-regressed", doc["observations"]["reason"])

    def test_phase2_case_unavailable_returns_unverified(self) -> None:
        apps = [
            _FakeApp(health_status=200, store_revision=1, create_db=True),
            _FakeApp(enter_error=CaseUnavailable("graphical-session-lost")),
        ]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(doc["observations"]["reason"], "graphical-session-lost")

    def test_negative_control_fails_on_incomplete_capture(self) -> None:
        apps = [_FakeApp(health_status=200, store_revision=1, create_db=True, capture_complete=False)]
        result, doc = self._run_with_apps(apps)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(doc["observations"]["reason"], "baseline-launch-capture-incomplete")

        apps_rec = [
            _FakeApp(health_status=200, store_revision=1, create_db=True),
            _FakeApp(enter_error=ValueError("ENOSPC"), returncode=1, stderr=b"ENOSPC"),
            _FakeApp(health_status=200, store_revision=2, output_limit=True),
        ]
        result_rec, doc_rec = self._run_with_apps(apps_rec)
        self.assertEqual(result_rec["status"], "failed")
        self.assertEqual(doc_rec["observations"]["reason"], "recovery-launch-capture-incomplete")


if __name__ == "__main__":
    unittest.main()
