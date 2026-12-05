"""Unit tests and negative controls for desktop_ops installation/launcher-arguments driver."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop, desktop_ops as ops

SOURCE = "a" * 40
IDENTITY = {"pid": 5151, "parent_pid": 1000, "start_time_ticks": 123}


class _FakeApp:
    def __init__(self, binding, *, arguments=None, capture_complete=True, output_limit=False, health_status=200):
        self.binding = binding
        self.arguments = arguments or []
        self.observations = {
            "launch_identity": IDENTITY,
            "session": {"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self._health_status = health_status
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health_status}

    def stop(self):
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"launcher-stdout": b"ok\n"}


def _completed(returncode: int = 1, stderr: bytes = b"") -> subprocess.CompletedProcess:
    return subprocess.CompletedProcess(args=["pw-launch"], returncode=returncode, stdout=b"", stderr=stderr)


class DesktopOpsLauncherArgumentsTests(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name)
        self.launcher = self.root / "pw-launch"
        self.launcher.write_bytes(b"#!/bin/sh\nexit 1\n")
        self.launcher.chmod(0o755)
        self.env = {
            "HOME": str(self.root),
            "PATH": "/usr/bin:/bin",
            "DISPLAY": ":99",
            "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus",
        }
        self.file_id = {"sha256": "c" * 64, "size": 17}

    def _binding(self) -> dict:
        return {
            "source_commit": SOURCE,
            "artifact": {"id": "native-deb-amd64.deb", "installation": "deb", "sha256": "b" * 64},
            "launcher": {"path": str(self.launcher), **self.file_id},
            "case_inputs": {"desktop": {"format_version": 1}},
        }

    def _read_execution(self, capability: str, case: str, root: Path | None = None) -> dict:
        return json.loads(((root or self.root) / capability / case / "execution.json").read_text())

    def test_unimplemented_ops_cases_remain_unverified_and_arbitrary_inputs_refused(self):
        bad = {**self._binding(), "case_inputs": {"desktop": {"command": "id"}}}
        with self.assertRaises(ValueError):
            desktop.execute(bad, "installation", "launcher-arguments", self.root)

        for cap, case in (
            ("git", "ssh-and-https"),
            ("external-files", "small-screen-folder-picker"),
            ("recovery", "low-and-full-disk"),
            ("networking", "pac-wpad-refusal"),
        ):
            res = desktop.execute(self._binding(), cap, case, self.root)
            self.assertEqual(res["status"], "unverified")
            self.assertEqual(
                self._read_execution(cap, case)["observations"]["reason"],
                "native-desktop-interaction-driver-required",
            )

    def test_launcher_arguments_passes_when_malformed_rejected_and_normal_launch_succeeds(self):
        with patch.object(ops, "require_owned_guest"), \
                patch.object(ops, "file_identity", return_value={**self.file_id, "header": b"ELF"}), \
                patch.object(ops, "graphical_session", return_value={"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"}), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops.subprocess, "run", return_value=_completed(returncode=1)) as run_mock, \
                patch.object(ops, "InstalledApp", side_effect=lambda b, **kw: _FakeApp(b, **kw)), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            res = desktop.execute(self._binding(), "installation", "launcher-arguments", self.root)

        self.assertEqual(res["status"], "passed")
        run_mock.assert_called_once()
        cmd = run_mock.call_args.args[0]
        self.assertEqual(cmd[0], str(self.launcher))
        self.assertEqual(cmd[1], "--apply-update")
        obs = self._read_execution("installation", "launcher-arguments")["observations"]
        self.assertTrue(obs["malformed_apply_update_rejected"])
        self.assertEqual(obs["malformed_apply_update_exit_code"], 1)

        # Also accept live pw-launch guardian telemetry reporting desktop exit(1) (wait_status=256)
        pw_stderr = (
            b'{"version":1,"cause":"desktop_pidfd_ready","observation":'
            b'{"cause":"desktop_pidfd_ready","exit":{"code":1,"status":1,"wait_status":256}}}\n'
        )
        subroot = self.root / "pw-launch-telemetry"
        subroot.mkdir()
        with patch.object(ops, "require_owned_guest"), \
                patch.object(ops, "file_identity", return_value={**self.file_id, "header": b"ELF"}), \
                patch.object(ops, "graphical_session", return_value={"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"}), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops.subprocess, "run", return_value=_completed(returncode=1, stderr=pw_stderr)), \
                patch.object(ops, "InstalledApp", side_effect=lambda b, **kw: _FakeApp(b, **kw)), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            res_pw = desktop.execute(self._binding(), "installation", "launcher-arguments", subroot)
        self.assertEqual(res_pw["status"], "passed")

    def test_negative_control_broken_launcher_accepting_malformed_args_fails(self):
        with patch.object(ops, "require_owned_guest"), \
                patch.object(ops, "file_identity", return_value={**self.file_id, "header": b"ELF"}), \
                patch.object(ops, "graphical_session", return_value={"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"}), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops.subprocess, "run", return_value=_completed(returncode=0)):
            res = desktop.execute(self._binding(), "installation", "launcher-arguments", self.root)

        self.assertEqual(res["status"], "failed")
        self.assertIn(
            "exit code 0",
            self._read_execution("installation", "launcher-arguments")["observations"]["reason"],
        )

    def test_negative_control_broken_launcher_hanging_on_malformed_args_fails(self):
        with patch.object(ops, "require_owned_guest"), \
                patch.object(ops, "file_identity", return_value={**self.file_id, "header": b"ELF"}), \
                patch.object(ops, "graphical_session", return_value={"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"}), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops.subprocess, "run", side_effect=subprocess.TimeoutExpired(cmd=["pw-launch"], timeout=15)):
            res = desktop.execute(self._binding(), "installation", "launcher-arguments", self.root)

        self.assertEqual(res["status"], "failed")
        self.assertIn(
            "hung",
            self._read_execution("installation", "launcher-arguments")["observations"]["reason"],
        )

    def test_negative_control_unrelated_crash_or_bootstrap_refusal_fails(self):
        for label, proc in (
            ("sigsegv", _completed(returncode=-11, stderr=b"Segmentation fault\n")),
            ("missing-lib", _completed(returncode=127, stderr=b"error while loading shared libraries: libfoo.so\n")),
            ("pw-launch-refusal", _completed(returncode=1, stderr=b"Painted Wolf Code: protected launch refused: bad state\n")),
        ):
            subroot = self.root / label
            subroot.mkdir()
            with patch.object(ops, "require_owned_guest"), \
                    patch.object(ops, "file_identity", return_value={**self.file_id, "header": b"ELF"}), \
                    patch.object(ops, "graphical_session", return_value={"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"}), \
                    patch.object(ops, "session_environment", return_value=self.env), \
                    patch.object(ops.subprocess, "run", return_value=proc):
                res = desktop.execute(self._binding(), "installation", "launcher-arguments", subroot)
            self.assertEqual(res["status"], "failed", label)
            self.assertIn(
                "unexpected exit/output",
                self._read_execution("installation", "launcher-arguments", subroot)["observations"]["reason"],
                label,
            )

    def test_missing_launcher_binding_fails_closed_to_unverified(self):
        binding = self._binding()
        binding.pop("launcher")
        with patch.object(ops, "require_owned_guest"):
            res = desktop.execute(binding, "installation", "launcher-arguments", self.root)

        self.assertEqual(res["status"], "unverified")
        self.assertEqual(
            self._read_execution("installation", "launcher-arguments")["observations"]["reason"],
            "installed-launcher-binding-unavailable",
        )


if __name__ == "__main__":
    unittest.main()
