"""Unit and broken-app negative-control tests for recovery/ext4-and-reflink-storage."""
from __future__ import annotations

import contextlib
import errno
import json
import os
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_reflink_storage as drs
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


def _binding() -> dict:
    return {
        "source_commit": "0" * 40,
        "artifact": {"id": "deb-amd64", "path": "/tmp/painted-wolf-code.deb", "sha256": "a" * 64},
        "case_inputs": {"desktop": {"format_version": 1}},
    }


def _create_valid_store_db(path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    os.chmod(path.parent, 0o700)
    conn = sqlite3.connect(path)
    try:
        conn.execute("CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)")
        conn.execute("INSERT INTO kv VALUES ('rev', '1')")
        conn.commit()
    finally:
        conn.close()
    os.chmod(path, 0o600)


class _FakeApp:
    def __init__(
        self,
        *,
        health_status: int = 200,
        store_revision: object = 1,
        capture_complete: bool = True,
        corrupt_store_db: Path | None = None,
    ):
        self._health_status = health_status
        self._store_revision = store_revision
        self._corrupt_store_db = corrupt_store_db
        self.observations = {"capture_complete": capture_complete, "output_limit": False}
        self.stopped = False

    def __enter__(self):
        if self._corrupt_store_db is not None:
            self._corrupt_store_db.write_bytes(b"corrupted-not-sqlite-data" * 50)
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        body: dict = {"status": "ok"}
        if self._store_revision is not None:
            body["store_revision"] = self._store_revision
        return {"status": self._health_status, "body": body}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"ok", "stderr": b""}


class ReflinkStorageHelperTests(unittest.TestCase):
    def test_mount_fstype_resolves_longest_prefix(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            mounts = Path(tmp) / "mounts"
            mounts.write_text(
                "/dev/sda1 / ext4 rw 0 0\n"
                "/dev/loop0 /mnt/reflink btrfs rw 0 0\n"
                "/dev/loop1 /mnt/fast\\040disk btrfs rw 0 0\n",
                encoding="utf-8",
            )
            self.assertEqual(drs._mount_fstype(Path("/tmp"), proc_mounts=mounts), "ext4")
            self.assertEqual(drs._mount_fstype(Path("/mnt/reflink/sub"), proc_mounts=mounts), "btrfs")
            self.assertEqual(drs._mount_fstype(Path("/mnt/fast disk/sub"), proc_mounts=mounts), "btrfs")
            self.assertEqual(drs._mount_fstype(Path("/mnt/fast/sub"), proc_mounts=mounts), "ext4")
            self.assertEqual(drs._mount_fstype(Path("/tmp"), proc_mounts=Path(tmp) / "missing"), "unknown")

    def test_resolve_ext4_root_checks_home_when_tmp_is_tmpfs(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            fake_home = base / "home"
            fake_tmp = base / "tmp"
            fake_home.mkdir()
            fake_tmp.mkdir()

            def fake_fstype(path: Path, *args, **kwargs) -> str:
                return "ext4" if path.resolve() == fake_home else "tmpfs"

            with (
                mock.patch.object(drs.Path, "home", return_value=fake_home),
                mock.patch.object(drs.tempfile, "gettempdir", return_value=str(fake_tmp)),
                mock.patch.object(drs, "_mount_fstype", side_effect=fake_fstype),
            ):
                root, fstype = drs._resolve_ext4_root()
            self.assertEqual(root, fake_home)
            self.assertEqual(fstype, "ext4")

    def test_probe_ficlone_supported_true_and_eopnotsupp(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            with mock.patch("fcntl.ioctl", return_value=0):
                self.assertTrue(drs._probe_ficlone_supported(d))
            with mock.patch("fcntl.ioctl", side_effect=OSError(errno.EOPNOTSUPP, "not supported")):
                self.assertFalse(drs._probe_ficlone_supported(d))

    def test_resolve_reflink_volume_checks_dir_fstype_and_ficlone(self) -> None:
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop(drs.REFLINK_VOLUME_ENV, None)
            self.assertIsNone(drs._resolve_reflink_volume())

        with tempfile.TemporaryDirectory() as tmp:
            vol = Path(tmp)
            with mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol / "missing")}):
                with self.assertRaises(CaseFailed):
                    drs._resolve_reflink_volume()

            # Non-btrfs/xfs fstype fails closed even if FICLONE probe were mocked True
            with (
                mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol)}),
                mock.patch.object(drs, "_mount_fstype", return_value="ext4"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=True),
            ):
                with self.assertRaises(CaseFailed):
                    drs._resolve_reflink_volume()

            # btrfs without FICLONE support fails closed
            with (
                mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol)}),
                mock.patch.object(drs, "_mount_fstype", return_value="btrfs"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
            ):
                with self.assertRaises(CaseFailed):
                    drs._resolve_reflink_volume()

            # Valid btrfs + FICLONE passes
            with (
                mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol)}),
                mock.patch.object(drs, "_mount_fstype", return_value="btrfs"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=True),
            ):
                self.assertEqual(drs._resolve_reflink_volume(), (vol.resolve(), "btrfs"))

    def test_check_store_db_integrity_ok_missing_and_corrupt(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            good = base / "profile" / "store.db"
            _create_valid_store_db(good)
            self.assertEqual(drs._check_store_db_integrity(good), "ok")

            with self.assertRaises(CaseFailed):
                drs._check_store_db_integrity(base / "profile" / "absent.db")

            bad = base / "profile" / "bad.db"
            bad.write_bytes(b"not sqlite")
            os.chmod(bad, 0o600)
            with self.assertRaises(CaseFailed):
                drs._check_store_db_integrity(bad)

    def test_private_profile_store_enforces_0700_and_0600_modes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            with self.assertRaises(CaseFailed):
                drs._assert_private_profile_store(base / "missing-dir" / "store.db")

            profile_dir = base / "profile"
            store_db = profile_dir / "store.db"
            _create_valid_store_db(store_db)
            wal = Path(f"{store_db}-wal")
            wal.write_bytes(b"")
            os.chmod(wal, 0o600)
            drs._assert_private_profile_store(store_db)

            # Missing store.db fails closed
            store_db.unlink()
            with self.assertRaises(CaseFailed):
                drs._assert_private_profile_store(store_db)
            _create_valid_store_db(store_db)

            # Non-private sidecar fails closed
            shm = Path(f"{store_db}-shm")
            shm.write_bytes(b"")
            os.chmod(shm, 0o644)
            with self.assertRaises(CaseFailed):
                drs._assert_private_profile_store(store_db)
            shm.unlink()

            # Non-private store.db fails closed
            os.chmod(store_db, 0o644)
            with self.assertRaises(CaseFailed):
                drs._assert_private_profile_store(store_db)
            os.chmod(store_db, 0o600)

            # Non-private profile dir fails closed
            os.chmod(profile_dir, 0o755)
            with self.assertRaises(CaseFailed):
                drs._assert_private_profile_store(store_db)
            os.chmod(profile_dir, 0o700)

            # Post-diagnostics non-private sidecar leak fails closed
            def _leak_shm_mode(*_a, **_kw):
                leaked = Path(f"{store_db}-shm")
                leaked.write_bytes(b"")
                os.chmod(leaked, 0o644)
                return {
                    "exit_code": 0,
                    "timed_out": False,
                    "output_limit": False,
                    "stdout": json.dumps({"compatible": True}).encode(),
                    "stderr": b"",
                }

            with mock.patch.object(drs, "run", side_effect=_leak_shm_mode):
                with self.assertRaises(CaseFailed):
                    drs._verify_store_baseline_cli(_binding(), store_db)


class ReflinkStorageExecutionTests(unittest.TestCase):
    def _run(
        self,
        apps: list[_FakeApp],
        *,
        ext4_fstype: str = "ext4",
        reflink_vol: Path | None = None,
        corrupt_store_db_before: bool = False,
        window_unavailable: bool = False,
        app_io_hook=None,
    ) -> tuple[dict, dict]:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            store_db = base / "home/.config/paintedwolf/store.db"
            _create_valid_store_db(store_db)
            if corrupt_store_db_before:
                store_db.write_bytes(b"corrupt")
                os.chmod(store_db, 0o600)
            evidence_root = base / "evidence"
            app_iter = iter(apps)

            def fake_fstype(path: Path, *args, **kwargs) -> str:
                if reflink_vol is not None and path.resolve() == reflink_vol.resolve():
                    return "btrfs"
                return ext4_fstype

            window_mock = (
                mock.patch.object(
                    drs,
                    "interactive_window",
                    side_effect=CaseUnavailable("desktop-window-unavailable"),
                )
                if window_unavailable
                else mock.patch.object(drs, "interactive_window", return_value={"title": "Painted Wolf Code"})
            )
            io_mock = (
                mock.patch.object(drs, "_verify_app_volume_storage_io", side_effect=app_io_hook)
                if app_io_hook is not None
                else mock.patch.object(
                    drs, "_verify_app_volume_storage_io", wraps=drs._verify_app_volume_storage_io
                )
            )

            env_patch = {drs.REFLINK_VOLUME_ENV: str(reflink_vol)} if reflink_vol is not None else {}
            default_run = {
                "exit_code": 0,
                "timed_out": False,
                "output_limit": False,
                "stdout": json.dumps({"compatible": True, "schema_version": 5, "store_schema_version": 5}).encode(),
                "stderr": b"",
            }
            run_mock = (
                mock.patch.object(drs, "run", return_value=default_run)
                if not isinstance(drs.run, mock.Mock)
                else contextlib.nullcontext()
            )
            proj_mock = (
                mock.patch.object(
                    drs,
                    "project_for_owned_root",
                    return_value={"project_id": "proj-reflink-1", "root_id": "root-reflink-1"},
                )
                if not isinstance(drs.project_for_owned_root, mock.Mock)
                else contextlib.nullcontext()
            )
            with (
                mock.patch.dict(os.environ, env_patch, clear=False),
                mock.patch.object(drs, "_mount_fstype", side_effect=fake_fstype),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=True),
                mock.patch.object(drs, "_store_db_path", return_value=store_db),
                mock.patch.object(drs, "InstalledApp", side_effect=lambda *a, **kw: next(app_iter)),
                run_mock,
                proj_mock,
                window_mock,
                io_mock,
            ):
                if reflink_vol is None:
                    os.environ.pop(drs.REFLINK_VOLUME_ENV, None)
                result = desktop.execute(_binding(), "recovery", "ext4-and-reflink-storage", evidence_root)
            doc = json.loads((evidence_root / "recovery/ext4-and-reflink-storage/execution.json").read_text())
            return result, doc

    def test_honest_unverified_when_app_storage_io_unavailable(self) -> None:
        with tempfile.TemporaryDirectory() as reflink_tmp:
            apps = [
                _FakeApp(store_revision=1),
                _FakeApp(store_revision=2),
                _FakeApp(store_revision=3),
                _FakeApp(store_revision=4),
            ]
            result, doc = self._run(
                apps,
                reflink_vol=Path(reflink_tmp),
                app_io_hook=CaseUnavailable("atspi-unavailable"),
            )
        self.assertEqual(result["status"], "unverified")
        subs = doc["observations"]["sub_assertions"]
        self.assertEqual(subs["ext4_workspace_storage"], "passed")
        self.assertEqual(subs["reflink_volume_mount"], "passed")
        self.assertIn("unverified", subs["installed_app_volume_storage_io"])

    def test_wired_app_volume_storage_io_passes_and_negative_controls_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as reflink_tmp:
            apps = [
                _FakeApp(store_revision=1),
                _FakeApp(store_revision=2),
                _FakeApp(store_revision=3),
                _FakeApp(store_revision=4),
                _FakeApp(store_revision=5),
                _FakeApp(store_revision=6),
            ]
            baseline_ok = {
                "exit_code": 0,
                "timed_out": False,
                "output_limit": False,
                "stdout": json.dumps({"compatible": True, "schema_version": 5, "store_schema_version": 5}).encode(),
                "stderr": b"",
            }
            pw_open_ok = {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"", "stderr": b""}

            def fake_run(_binding, _bin, args, **_kw):
                if args and args[0] == "open":
                    return pw_open_ok
                return baseline_ok

            with (
                mock.patch.object(drs, "_observe_opened_fixture_in_ui", return_value=True),
                mock.patch.object(drs, "project_for_owned_root", return_value={"project_id": "p1", "root_id": "r1"}),
                mock.patch.object(drs, "run", side_effect=fake_run),
            ):
                result, doc = self._run(apps, reflink_vol=Path(reflink_tmp))
            self.assertEqual(result["status"], "passed")
            self.assertEqual(
                doc["observations"]["sub_assertions"],
                {
                    "ext4_workspace_storage": "passed",
                    "reflink_volume_mount": "passed",
                    "installed_app_volume_storage_io": "passed",
                },
            )

            # Negative control: store-baseline CLI reports incompatible -> failed
            apps_bad = [_FakeApp(store_revision=i) for i in range(1, 7)]
            baseline_bad = {
                **baseline_ok,
                "stdout": json.dumps({"compatible": False, "schema_version": 5, "store_schema_version": 4}).encode(),
            }

            def fake_run_bad(_binding, _bin, args, **_kw):
                if args and args[0] == "open":
                    return pw_open_ok
                return baseline_bad

            with (
                mock.patch.object(drs, "_observe_opened_fixture_in_ui", return_value=True),
                mock.patch.object(drs, "project_for_owned_root", return_value={"project_id": "p1", "root_id": "r1"}),
                mock.patch.object(drs, "run", side_effect=fake_run_bad),
            ):
                res_bad, _ = self._run(apps_bad, reflink_vol=Path(reflink_tmp))
            self.assertEqual(res_bad["status"], "failed")

            # Negative control: opened fixture never surfaced in installed UI -> failed
            apps_unseen = [_FakeApp(store_revision=i) for i in range(1, 7)]
            with (
                mock.patch.object(drs, "_observe_opened_fixture_in_ui", return_value=False),
                mock.patch.object(drs, "project_for_owned_root", return_value={"project_id": "p1", "root_id": "r1"}),
                mock.patch.object(drs, "run", side_effect=fake_run),
            ):
                res_unseen, _ = self._run(apps_unseen, reflink_vol=Path(reflink_tmp))
            self.assertEqual(res_unseen["status"], "failed")

    def test_observe_opened_fixture_in_ui_and_store_baseline_cli_branches(self) -> None:
        from types import SimpleNamespace

        # 1. _observe_opened_fixture_in_ui finds visible matching node
        node = SimpleNamespace(name="storage-fixture-reflink.txt")

        class _FakeUI:
            def __init__(self, _app):
                self.clicks: list[str] = []

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def click(self, label: str) -> None:
                self.clicks.append(label)

            def windows(self, _dl):
                return [(None, SimpleNamespace(name="win"))]

            def descendants(self, _win, _dl):
                return [node]

            def visible(self, _n) -> bool:
                return True

        with (
            mock.patch.object(drs, "DesktopUI", _FakeUI),
            mock.patch.object(drs, "dismiss_first_run_gate", side_effect=CaseUnavailable("none")),
            mock.patch.object(drs.time, "sleep", return_value=None),
        ):
            self.assertTrue(drs._observe_opened_fixture_in_ui(_FakeApp(), "storage-fixture-reflink.txt", timeout=0.05))

        # 2. _observe_opened_fixture_in_ui returns False on timeout when unseen
        class _EmptyUI(_FakeUI):
            def click(self, label: str) -> None:
                raise CaseUnavailable("no-files")

            def descendants(self, _win, _dl):
                return []

        clock = {"t": 0.0}
        with (
            mock.patch.object(drs, "DesktopUI", _EmptyUI),
            mock.patch.object(drs, "dismiss_first_run_gate", return_value=[]),
            mock.patch.object(drs.time, "monotonic", side_effect=lambda: (clock.__setitem__("t", clock["t"] + 5.0) or clock["t"])),
            mock.patch.object(drs.time, "sleep", return_value=None),
        ):
            self.assertFalse(drs._observe_opened_fixture_in_ui(_FakeApp(), "missing.txt", timeout=1.0))

        # 3. _verify_store_baseline_cli non-zero exit and invalid JSON fail closed on private profile store
        with tempfile.TemporaryDirectory() as tmp_store:
            store_db = Path(tmp_store).resolve() / "profile" / "store.db"
            _create_valid_store_db(store_db)
            with mock.patch.object(drs, "run", return_value={"exit_code": 1, "timed_out": False, "output_limit": False, "stdout": b""}):
                with self.assertRaises(CaseFailed):
                    drs._verify_store_baseline_cli(_binding(), store_db)
            with mock.patch.object(drs, "run", return_value={"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"not-json"}):
                with self.assertRaises(CaseFailed):
                    drs._verify_store_baseline_cli(_binding(), store_db)

        # 4. _verify_app_volume_storage_io error branches: unsupported fstype, no ficlone, pw open failed, missing project
        with tempfile.TemporaryDirectory() as tmp:
            vol = Path(tmp)
            with mock.patch.object(drs, "_mount_fstype", return_value="ext4"):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol, "reflink")
            with (
                mock.patch.object(drs, "_mount_fstype", return_value="btrfs"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
            ):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol, "reflink")
            with (
                mock.patch.object(drs, "_mount_fstype", return_value="ext4"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
                mock.patch.object(drs, "InstalledApp", return_value=_FakeApp()),
                mock.patch.object(drs, "interactive_window", return_value={"visible": True}),
                mock.patch.object(drs, "run", return_value={"exit_code": 2, "timed_out": False, "output_limit": False, "stdout": b""}),
            ):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol, "ext4")
            clock2 = {"t": 0.0}
            with (
                mock.patch.object(drs, "_mount_fstype", return_value="ext4"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
                mock.patch.object(drs, "InstalledApp", return_value=_FakeApp()),
                mock.patch.object(drs, "interactive_window", return_value={"visible": True}),
                mock.patch.object(drs, "run", return_value={"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b""}),
                mock.patch.object(drs, "project_for_owned_root", return_value=None),
                mock.patch.object(drs.time, "monotonic", side_effect=lambda: (clock2.__setitem__("t", clock2["t"] + 6.0) or clock2["t"])),
                mock.patch.object(drs.time, "sleep", return_value=None),
            ):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol, "ext4")

        # 5. UI observer + volume I/O negative controls (broken node, transient windows, unhealthy, mutation).
        class _BrokenNode:
            @property
            def name(self):
                raise RuntimeError("at-spi stale node")

        class _RetryUI(_FakeUI):
            def __init__(self, app):
                super().__init__(app)
                self._calls = 0

            def windows(self, _dl):
                self._calls += 1
                if self._calls == 1:
                    raise CaseUnavailable("transient-window-scan")
                return [(None, SimpleNamespace(name="win"))]

            def descendants(self, _win, _dl):
                return [_BrokenNode(), node]

        ticks = iter([0.0, 1.0, 1.0, 2.0, 2.0])
        with (
            mock.patch.object(drs, "DesktopUI", _RetryUI),
            mock.patch.object(drs, "dismiss_first_run_gate", return_value=[]),
            mock.patch.object(drs.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(drs.time, "sleep", return_value=None),
        ):
            self.assertTrue(drs._observe_opened_fixture_in_ui(_FakeApp(), "storage-fixture-reflink.txt", timeout=5.0))

        with tempfile.TemporaryDirectory() as tmp2:
            base2 = Path(tmp2).resolve()
            vol2 = base2 / "vol"
            vol2.mkdir()
            store_db2 = base2 / "profile" / "store.db"
            _create_valid_store_db(store_db2)
            pw_open_ok = {"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"", "stderr": b""}
            baseline_ok = {
                "exit_code": 0,
                "timed_out": False,
                "output_limit": False,
                "stdout": json.dumps({"compatible": True, "schema_version": 5}).encode(),
                "stderr": b"",
            }

            with (
                mock.patch.object(drs, "_mount_fstype", return_value="ext4"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
                mock.patch.object(drs, "InstalledApp", return_value=_FakeApp(health_status=503)),
                mock.patch.object(drs, "interactive_window", return_value={"visible": True}),
            ):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol2, "ext4")

            def _mutate_fixture(_binding, _bin, args, **_kw):
                if args and args[0] == "open":
                    (Path(args[1]) / "storage-fixture-ext4.txt").write_bytes(b"corrupted-by-app")
                    return pw_open_ok
                return baseline_ok

            with (
                mock.patch.object(drs, "_mount_fstype", return_value="ext4"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
                mock.patch.object(drs, "InstalledApp", return_value=_FakeApp()),
                mock.patch.object(drs, "interactive_window", return_value={"visible": True}),
                mock.patch.object(drs, "run", side_effect=_mutate_fixture),
                mock.patch.object(drs, "project_for_owned_root", return_value={"project_id": "p1", "root_id": "r1"}),
                mock.patch.object(drs, "_observe_opened_fixture_in_ui", return_value=True),
            ):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol2, "ext4")

            def _ok_run(_binding, _bin, args, **_kw):
                return pw_open_ok if (args and args[0] == "open") else baseline_ok

            with (
                mock.patch.object(drs, "_mount_fstype", return_value="ext4"),
                mock.patch.object(drs, "_probe_ficlone_supported", return_value=False),
                mock.patch.object(drs, "InstalledApp", return_value=_FakeApp(store_revision="bad")),
                mock.patch.object(drs, "interactive_window", return_value={"visible": True}),
                mock.patch.object(drs, "run", side_effect=_ok_run),
                mock.patch.object(drs, "project_for_owned_root", return_value={"project_id": "p1", "root_id": "r1"}),
                mock.patch.object(drs, "_observe_opened_fixture_in_ui", return_value=True),
                mock.patch.object(drs, "_store_db_path", return_value=store_db2),
            ):
                with self.assertRaises(CaseFailed):
                    drs._verify_app_volume_storage_io(_binding(), vol2, "ext4")

    def test_full_pass_only_when_ext4_reflink_and_app_storage_io_all_pass(self) -> None:
        with tempfile.TemporaryDirectory() as reflink_tmp:
            apps = [
                _FakeApp(store_revision=1),
                _FakeApp(store_revision=2),
                _FakeApp(store_revision=3),
                _FakeApp(store_revision=4),
            ]
            result, doc = self._run(
                apps,
                reflink_vol=Path(reflink_tmp),
                app_io_hook=lambda *a: {"passed": True},
            )
        self.assertEqual(result["status"], "passed")
        self.assertEqual(
            doc["observations"]["sub_assertions"],
            {
                "ext4_workspace_storage": "passed",
                "reflink_volume_mount": "passed",
                "installed_app_volume_storage_io": "passed",
            },
        )

    def test_honest_unverified_when_reflink_or_desktop_unavailable(self) -> None:
        result, doc = self._run(
            [_FakeApp(store_revision=1), _FakeApp(store_revision=2)],
            reflink_vol=None,
            app_io_hook=lambda *a: {"passed": True},
        )
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(doc["observations"]["sub_assertions"]["ext4_workspace_storage"], "passed")
        self.assertIn("unverified", doc["observations"]["sub_assertions"]["reflink_volume_mount"])

        # Desktop window unavailable -> honest unverified (never corrupted to failed)
        res_win, _ = self._run([_FakeApp()], window_unavailable=True)
        self.assertEqual(res_win["status"], "unverified")

        # Neither volume available -> honest unverified
        res_none, doc_none = self._run([], ext4_fstype="tmpfs", reflink_vol=None)
        self.assertEqual(res_none["status"], "unverified")
        self.assertIn("unverified", doc_none["observations"]["sub_assertions"]["ext4_workspace_storage"])

    def test_negative_controls_fail_closed(self) -> None:
        # 1. Corrupt store.db -> failed
        res_corrupt, _ = self._run([_FakeApp()], corrupt_store_db_before=True)
        self.assertEqual(res_corrupt["status"], "failed")

        # 2. Unhealthy engine -> failed
        res_unhealthy, _ = self._run([_FakeApp(health_status=503)])
        self.assertEqual(res_unhealthy["status"], "failed")

        # 3. Incomplete capture after app.stop() -> failed
        res_capture, _ = self._run([_FakeApp(capture_complete=False)])
        self.assertEqual(res_capture["status"], "failed")

        # 4. store_revision regression across restart -> failed
        res_regress, _ = self._run([_FakeApp(store_revision=5), _FakeApp(store_revision=2)])
        self.assertEqual(res_regress["status"], "failed")

        # 5. Missing store_revision -> failed
        res_missing_rev, _ = self._run([_FakeApp(store_revision=None), _FakeApp(store_revision=None)])
        self.assertEqual(res_missing_rev["status"], "failed")

        # 6. Boolean store_revision -> failed
        res_bool_rev, _ = self._run([_FakeApp(store_revision=True), _FakeApp(store_revision=True)])
        self.assertEqual(res_bool_rev["status"], "failed")

        # 7. Installed-app storage I/O hook fails -> failed
        res_io_fail, _ = self._run(
            [_FakeApp(store_revision=1), _FakeApp(store_revision=2)],
            app_io_hook=lambda *a: {"passed": False},
        )
        self.assertEqual(res_io_fail["status"], "failed")


if __name__ == "__main__":
    unittest.main()
