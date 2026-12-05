"""Unit and broken-app negative-control tests for recovery/ext4-and-reflink-storage."""
from __future__ import annotations

import errno
import json
import os
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest import mock

from scripts.linux_release.installed_cases import desktop, desktop_reflink_storage as drs
from scripts.linux_release.installed_cases.records import CaseFailed


def _binding() -> dict:
    return {
        "source_commit": "0" * 40,
        "artifact": {"id": "deb-amd64", "path": "/tmp/painted-wolf-code.deb", "sha256": "a" * 64},
        "case_inputs": {"desktop": {"format_version": 1}},
    }


def _create_valid_store_db(path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(path)
    try:
        conn.execute("CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)")
        conn.execute("INSERT INTO kv VALUES ('rev', '1')")
        conn.commit()
    finally:
        conn.close()


class _FakeApp:
    def __init__(
        self,
        *,
        health_status: int = 200,
        store_revision: int = 1,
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
        return {"status": self._health_status, "body": {"status": "ok", "store_revision": self._store_revision}}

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
                "/dev/loop0 /mnt/reflink btrfs rw 0 0\n",
                encoding="utf-8",
            )
            self.assertEqual(drs._mount_fstype(Path("/tmp"), proc_mounts=mounts), "ext4")
            self.assertEqual(drs._mount_fstype(Path("/mnt/reflink/sub"), proc_mounts=mounts), "btrfs")
            self.assertEqual(drs._mount_fstype(Path("/tmp"), proc_mounts=Path(tmp) / "missing"), "unknown")

    def test_probe_ficlone_supported_true_and_eopnotsupp(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            with mock.patch("fcntl.ioctl", return_value=0):
                self.assertTrue(drs._probe_ficlone_supported(d))
            with mock.patch("fcntl.ioctl", side_effect=OSError(errno.EOPNOTSUPP, "not supported")):
                self.assertFalse(drs._probe_ficlone_supported(d))

    def test_resolve_reflink_volume_checks_dir_and_ficlone(self) -> None:
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop(drs.REFLINK_VOLUME_ENV, None)
            self.assertIsNone(drs._resolve_reflink_volume())

        with tempfile.TemporaryDirectory() as tmp:
            vol = Path(tmp)
            with mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol / "missing")}):
                with self.assertRaises(CaseFailed):
                    drs._resolve_reflink_volume()

            with mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol)}), \
                 mock.patch.object(drs, "_mount_fstype", return_value="ext4"), \
                 mock.patch.object(drs, "_probe_ficlone_supported", return_value=False):
                with self.assertRaises(CaseFailed):
                    drs._resolve_reflink_volume()

            with mock.patch.dict(os.environ, {drs.REFLINK_VOLUME_ENV: str(vol)}), \
                 mock.patch.object(drs, "_mount_fstype", return_value="btrfs"), \
                 mock.patch.object(drs, "_probe_ficlone_supported", return_value=True):
                self.assertEqual(drs._resolve_reflink_volume(), (vol.resolve(), "btrfs"))

    def test_check_store_db_integrity_ok_missing_and_corrupt(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            good = base / "store.db"
            _create_valid_store_db(good)
            self.assertEqual(drs._check_store_db_integrity(good), "ok")

            with self.assertRaises(CaseFailed):
                drs._check_store_db_integrity(base / "absent.db")

            bad = base / "bad.db"
            bad.write_bytes(b"not sqlite")
            with self.assertRaises(CaseFailed):
                drs._check_store_db_integrity(bad)


class ReflinkStorageExecutionTests(unittest.TestCase):
    def _run(
        self,
        apps: list[_FakeApp],
        *,
        ext4_fstype: str = "ext4",
        reflink_vol: Path | None = None,
        corrupt_store_db_before: bool = False,
    ) -> tuple[dict, dict]:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            store_db = base / "home/.config/paintedwolf/store.db"
            _create_valid_store_db(store_db)
            if corrupt_store_db_before:
                store_db.write_bytes(b"corrupt")
            evidence_root = base / "evidence"
            app_iter = iter(apps)

            def fake_fstype(path: Path, *args, **kwargs) -> str:
                if reflink_vol is not None and path.resolve() == reflink_vol.resolve():
                    return "btrfs"
                return ext4_fstype

            env_patch = {drs.REFLINK_VOLUME_ENV: str(reflink_vol)} if reflink_vol is not None else {}
            with mock.patch.dict(os.environ, env_patch, clear=False), \
                 mock.patch.object(drs, "_mount_fstype", side_effect=fake_fstype), \
                 mock.patch.object(drs, "_probe_ficlone_supported", return_value=True), \
                 mock.patch.object(drs, "_store_db_path", return_value=store_db), \
                 mock.patch.object(drs, "InstalledApp", side_effect=lambda *a, **kw: next(app_iter)), \
                 mock.patch.object(drs, "interactive_window", return_value={"title": "Painted Wolf Code"}):
                if reflink_vol is None:
                    os.environ.pop(drs.REFLINK_VOLUME_ENV, None)
                result = desktop.execute(_binding(), "recovery", "ext4-and-reflink-storage", evidence_root)
            doc = json.loads((evidence_root / "recovery/ext4-and-reflink-storage/execution.json").read_text())
            return result, doc

    def test_full_pass_when_both_ext4_and_reflink_volumes_exercised(self) -> None:
        with tempfile.TemporaryDirectory() as reflink_tmp:
            apps = [
                _FakeApp(store_revision=1),
                _FakeApp(store_revision=2),
                _FakeApp(store_revision=3),
                _FakeApp(store_revision=4),
            ]
            result, doc = self._run(apps, reflink_vol=Path(reflink_tmp))
        self.assertEqual(result["status"], "passed")
        self.assertEqual(
            doc["observations"]["sub_assertions"],
            {"ext4_workspace_storage": "passed", "reflink_volume_mount": "passed"},
        )

    def test_honest_unverified_when_reflink_volume_not_provisioned(self) -> None:
        apps = [_FakeApp(store_revision=1), _FakeApp(store_revision=2)]
        result, doc = self._run(apps, reflink_vol=None)
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(doc["observations"]["sub_assertions"]["ext4_workspace_storage"], "passed")
        self.assertIn("unverified", doc["observations"]["sub_assertions"]["reflink_volume_mount"])

    def test_pre_launch_unavailable_stays_unverified_when_neither_volume_available(self) -> None:
        result, doc = self._run([], ext4_fstype="tmpfs", reflink_vol=None)
        self.assertEqual(result["status"], "unverified")
        self.assertIn("unverified", doc["observations"]["sub_assertions"]["ext4_workspace_storage"])
        self.assertIn("unverified", doc["observations"]["sub_assertions"]["reflink_volume_mount"])

    def test_negative_controls_fail_on_corrupt_db_unhealthy_incomplete_capture_and_regression(self) -> None:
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


if __name__ == "__main__":
    unittest.main()
