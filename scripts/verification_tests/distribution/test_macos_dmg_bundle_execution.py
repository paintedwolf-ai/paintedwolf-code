"""Unit tests for transient-busy retry in `scripts/macos-build-tools/hdiutil_retry.py`."""

from __future__ import annotations

import importlib.util
import json
import os
from pathlib import Path
import plistlib
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[3]


def _load_hdiutil_retry():
    path = REPO_ROOT / "scripts" / "macos-build-tools" / "hdiutil_retry.py"
    spec = importlib.util.spec_from_file_location("macos_hdiutil_retry", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


macos_dmg_bundle = _load_hdiutil_retry()


class MacosDmgBundleTest(unittest.TestCase):
    def test_extract_create_target_paths_handles_positional_and_dash_o(self) -> None:
        self.assertEqual(
            macos_dmg_bundle.extract_create_target_paths(
                ["create", "-srcfolder", "/tmp/src", "-format", "UDRW", "/tmp/rw.1.app.dmg"]
            ),
            [Path("/tmp/rw.1.app.dmg")],
        )
        self.assertEqual(
            macos_dmg_bundle.extract_create_target_paths(
                ["create", "-srcfolder", "/tmp/src", "-o", "/tmp/out_no_ext"]
            ),
            [Path("/tmp/out_no_ext"), Path("/tmp/out_no_ext.dmg")],
        )

    def test_parse_owned_image_mounts_ignores_unrelated_same_name_volume(self) -> None:
        owned_image = "/tmp/bundle/macos/rw.101.Painted Wolf Code_1.0.3_aarch64.dmg"
        unrelated_image = "/Users/someone/Downloads/Painted Wolf Code.dmg"
        plist_payload = plistlib.dumps(
            {
                "images": [
                    {
                        "image-path": unrelated_image,
                        "system-entities": [
                            {
                                "dev-entry": "/dev/disk7",
                                "mount-point": "/Volumes/Painted Wolf Code",
                            }
                        ],
                    },
                    {
                        "image-path": owned_image,
                        "system-entities": [
                            {
                                "dev-entry": "/dev/disk9",
                                "mount-point": "/Volumes/Painted Wolf Code 1",
                            }
                        ],
                    },
                ]
            }
        )
        self.assertEqual(
            macos_dmg_bundle.parse_owned_image_mounts(plist_payload, {owned_image}),
            ["/dev/disk9"],
        )

    def test_retries_transient_resource_busy_and_preserves_unrelated_mounts_and_files(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            macos_dir = Path(tmp) / "macos"
            macos_dir.mkdir(parents=True)
            target_dmg = macos_dir / "rw.50751.Painted Wolf Code_1.0.3_aarch64.dmg"
            preexisting_rw = macos_dir / "rw.99999.unrelated.dmg"
            preexisting_rw.write_bytes(b"preexisting-unowned")
            unrelated_image = "/Users/someone/Downloads/Painted Wolf Code.dmg"

            calls: list[list[str]] = []
            sleeps: list[float] = []
            create_attempts = 0
            partial = Path()

            def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
                nonlocal create_attempts, partial
                calls.append(list(cmd))
                if cmd[1] == "create":
                    create_attempts += 1
                    image = Path(cmd[-1])
                    if create_attempts == 1:
                        partial = image
                        image.write_bytes(b"partial-rw-from-attempt-1")
                        return subprocess.CompletedProcess(
                            cmd,
                            1,
                            stdout="",
                            stderr="hdiutil: create failed - Resource busy\n",
                        )
                    self.assertFalse(partial.exists(), "partial image of attempt 1 must be gone before the retry")
                    image.write_bytes(b"complete-rw-from-attempt-2")
                    return subprocess.CompletedProcess(cmd, 0, stdout=f"created: {image}\n", stderr="")
                if cmd[1:3] == ["info", "-plist"]:
                    payload = plistlib.dumps(
                        {
                            "images": [
                                {
                                    "image-path": unrelated_image,
                                    "system-entities": [
                                        {
                                            "dev-entry": "/dev/disk7",
                                            "mount-point": "/Volumes/Painted Wolf Code",
                                        }
                                    ],
                                },
                                {
                                    "image-path": str(partial),
                                    "system-entities": [
                                        {
                                            "dev-entry": "/dev/disk9",
                                            "mount-point": "/Volumes/Painted Wolf Code 1",
                                        }
                                    ],
                                },
                            ]
                        }
                    ).decode("utf-8")
                    return subprocess.CompletedProcess(cmd, 0, stdout=payload, stderr="")
                if cmd[1] == "detach":
                    return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")
                raise AssertionError(f"unexpected command: {cmd}")

            result = macos_dmg_bundle.run_hdiutil_create_with_retry(
                ["create", "-srcfolder", tmp, "-format", "UDRW", str(target_dmg)],
                hdiutil_bin="/usr/bin/hdiutil",
                max_attempts=3,
                backoff_seconds=(1.0, 2.0),
                runner=fake_runner,
                sleeper=sleeps.append,
            )

            self.assertEqual(result.returncode, 0)
            self.assertEqual(create_attempts, 2)
            self.assertEqual(sleeps, [1.0])
            self.assertEqual(result.stdout, f"created: {target_dmg}\n")
            self.assertEqual(target_dmg.read_bytes(), b"complete-rw-from-attempt-2")
            self.assertEqual({p.name for p in macos_dir.iterdir()}, {target_dmg.name, preexisting_rw.name})
            self.assertEqual(preexisting_rw.read_bytes(), b"preexisting-unowned")
            self.assertIn(["/usr/bin/hdiutil", "detach", "/dev/disk9"], calls)
            self.assertNotIn(["/usr/bin/hdiutil", "detach", "/dev/disk7"], calls)

    def test_keeps_a_foreign_image_that_appears_at_the_destination_during_an_attempt(self) -> None:
        for second_attempt in (0, 1):
            with self.subTest(second_attempt=second_attempt), tempfile.TemporaryDirectory() as tmp:
                target_dmg = Path(tmp) / "out.dmg"
                create_attempts = 0

                def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
                    nonlocal create_attempts
                    if cmd[1:3] == ["info", "-plist"]:
                        payload = {"images": [{"image-path": str(target_dmg), "system-entities": [{"dev-entry": "/dev/disk7"}]}]}
                        return subprocess.CompletedProcess(cmd, 0, stdout=plistlib.dumps(payload).decode(), stderr="")
                    if cmd[1] != "create":
                        raise AssertionError(f"unexpected command: {cmd}")
                    create_attempts += 1
                    if create_attempts == 1 + second_attempt:
                        target_dmg.write_bytes(b"foreign")
                        if second_attempt:
                            Path(cmd[-1]).write_bytes(b"ours")
                            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")
                    if create_attempts == 1:
                        return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="hdiutil: create failed - Resource busy\n")
                    self.assertEqual(cmd[-1], str(target_dmg), "hdiutil itself refuses an image that is already there")
                    return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="hdiutil: create failed - File exists\n")

                result = macos_dmg_bundle.run_hdiutil_create_with_retry(
                    ["create", "-srcfolder", "/src", str(target_dmg)],
                    max_attempts=3,
                    backoff_seconds=(1.0,),
                    runner=fake_runner,
                    sleeper=lambda _: None,
                )
                self.assertEqual(result.returncode, 1)
                self.assertEqual(create_attempts, 2)
                self.assertIn("File exists", result.stderr)
                self.assertEqual(target_dmg.read_bytes(), b"foreign")

    def test_does_not_delete_preexisting_target_file_on_failure(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            target_dmg = Path(tmp) / "existing.dmg"
            target_dmg.write_bytes(b"preexisting-target")
            sleeps: list[float] = []

            def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
                return subprocess.CompletedProcess(
                    cmd, 1, stdout="", stderr="hdiutil: create failed - Resource busy\n"
                )

            result = macos_dmg_bundle.run_hdiutil_create_with_retry(
                ["create", "-ov", "-srcfolder", tmp, str(target_dmg)],
                hdiutil_bin="/usr/bin/hdiutil",
                max_attempts=2,
                backoff_seconds=(1.0,),
                runner=fake_runner,
                sleeper=sleeps.append,
            )
            self.assertEqual(result.returncode, 1)
            self.assertEqual(sleeps, [1.0])
            self.assertEqual(target_dmg.read_bytes(), b"preexisting-target")

    def test_non_transient_failure_returns_immediately(self) -> None:
        calls: list[list[str]] = []
        sleeps: list[float] = []

        def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
            calls.append(list(cmd))
            return subprocess.CompletedProcess(
                cmd, 2, stdout="", stderr="hdiutil: create failed - No such file or directory\n"
            )

        result = macos_dmg_bundle.run_hdiutil_create_with_retry(
            ["create", "-srcfolder", "/nonexistent", "/tmp/out.dmg"],
            max_attempts=4,
            backoff_seconds=(1.0, 2.0, 4.0),
            runner=fake_runner,
            sleeper=sleeps.append,
        )
        self.assertEqual(result.returncode, 2)
        self.assertEqual(len(calls), 1)
        self.assertEqual(sleeps, [])

    def test_hdiutil_shim_is_executable(self) -> None:
        shim = REPO_ROOT / "scripts" / "macos-build-tools" / "hdiutil"
        self.assertTrue(shim.is_file(), f"missing shim at {shim}")
        self.assertTrue(os.access(shim, os.X_OK), f"shim not executable: {shim}")

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            log = root / "python-args.json"
            fake_python = bin_dir / "python3"
            fake_python.write_text(
                f"#!{sys.executable}\n"
                "import json, os, sys\n"
                "with open(os.environ['SHIM_LOG'], 'w') as fh:\n"
                "    json.dump(sys.argv[1:], fh)\n"
                "raise SystemExit(int(os.environ['SHIM_EXIT']))\n"
            )
            fake_python.chmod(0o755)
            for code in (0, 7):
                with self.subTest(exit_code=code):
                    if log.exists():
                        log.unlink()
                    res = subprocess.run(
                        [str(shim), "create", "-volname", "Test", "out.dmg"],
                        env={
                            **os.environ,
                            "PATH": str(bin_dir) + os.pathsep + os.environ["PATH"],
                            "SHIM_LOG": str(log),
                            "SHIM_EXIT": str(code),
                        },
                        capture_output=True,
                        text=True,
                    )
                    self.assertEqual(res.returncode, code, res.stderr)
                    recorded = json.loads(log.read_text())
                    self.assertEqual(Path(recorded[0]).resolve(), (shim.parent / "hdiutil_retry.py").resolve())
                    self.assertEqual(recorded[1:], ["create", "-volname", "Test", "out.dmg"])

    def test_failed_detach_or_info_does_not_delete_partial_file_or_retry(self) -> None:
        for scenario in ("info_fails", "detach_fails"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as tmp:
                partial = Path()
                create_attempts = 0
                sleeps: list[float] = []

                def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
                    nonlocal create_attempts, partial
                    if cmd[1] == "create":
                        create_attempts += 1
                        partial = Path(cmd[-1])
                        partial.write_bytes(b"mounted-partial")
                        return subprocess.CompletedProcess(
                            cmd, 1, stdout="", stderr="hdiutil: create failed - Resource busy\n"
                        )
                    if cmd[1:3] == ["info", "-plist"]:
                        if scenario == "info_fails":
                            return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="info failed\n")
                        payload = plistlib.dumps(
                            {
                                "images": [
                                    {
                                        "image-path": str(partial),
                                        "system-entities": [{"dev-entry": "/dev/disk9"}],
                                    }
                                ]
                            }
                        ).decode("utf-8")
                        return subprocess.CompletedProcess(cmd, 0, stdout=payload, stderr="")
                    if cmd[1] == "detach":
                        return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="detach failed\n")
                    raise AssertionError(f"unexpected command: {cmd}")

                result = macos_dmg_bundle.run_hdiutil_create_with_retry(
                    ["create", "-srcfolder", tmp, str(Path(tmp) / "partial.dmg")],
                    max_attempts=3,
                    backoff_seconds=(1.0,),
                    runner=fake_runner,
                    sleeper=sleeps.append,
                )
                self.assertEqual(result.returncode, 1)
                self.assertEqual(create_attempts, 1)
                self.assertEqual(sleeps, [])
                self.assertEqual(partial.read_bytes(), b"mounted-partial")

    def test_unlink_failure_stops_retry_instead_of_retrying_with_partial_file(self) -> None:
        from unittest.mock import patch

        with tempfile.TemporaryDirectory() as tmp:
            partial = Path()
            create_attempts = 0
            sleeps: list[float] = []

            def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
                nonlocal create_attempts, partial
                if cmd[1] == "create":
                    create_attempts += 1
                    partial = Path(cmd[-1])
                    partial.write_bytes(b"partial")
                    return subprocess.CompletedProcess(
                        cmd, 1, stdout="", stderr="hdiutil: create failed - Resource busy\n"
                    )
                if cmd[1:3] == ["info", "-plist"]:
                    return subprocess.CompletedProcess(cmd, 0, stdout=plistlib.dumps({"images": []}).decode(), stderr="")
                raise AssertionError(f"unexpected command: {cmd}")

            with patch.object(macos_dmg_bundle.shutil, "rmtree", side_effect=PermissionError("locked")):
                result = macos_dmg_bundle.run_hdiutil_create_with_retry(
                    ["create", "-srcfolder", tmp, str(Path(tmp) / "stuck.dmg")],
                    max_attempts=3,
                    backoff_seconds=(1.0,),
                    runner=fake_runner,
                    sleeper=sleeps.append,
                )
            self.assertEqual(result.returncode, 1)
            self.assertEqual(create_attempts, 1)
            self.assertEqual(sleeps, [])
            self.assertTrue(partial.exists())

    def test_does_not_delete_preexisting_dangling_symlink_on_failure(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            target_dmg = Path(tmp) / "dangling.dmg"
            target_dmg.symlink_to(Path(tmp) / "missing-target.dmg")
            sleeps: list[float] = []

            def fake_runner(cmd: list[str], **_: object) -> subprocess.CompletedProcess[str]:
                if cmd[1] == "create":
                    return subprocess.CompletedProcess(
                        cmd, 1, stdout="", stderr="hdiutil: create failed - Resource busy\n"
                    )
                if cmd[1:3] == ["info", "-plist"]:
                    return subprocess.CompletedProcess(cmd, 0, stdout=plistlib.dumps({"images": []}).decode(), stderr="")
                raise AssertionError(f"unexpected command: {cmd}")

            result = macos_dmg_bundle.run_hdiutil_create_with_retry(
                ["create", "-srcfolder", tmp, str(target_dmg)],
                max_attempts=2,
                backoff_seconds=(1.0,),
                runner=fake_runner,
                sleeper=sleeps.append,
            )
            self.assertEqual(result.returncode, 1)
            self.assertTrue(target_dmg.is_symlink(), "preexisting dangling symlink was deleted")


if __name__ == "__main__":
    unittest.main()
