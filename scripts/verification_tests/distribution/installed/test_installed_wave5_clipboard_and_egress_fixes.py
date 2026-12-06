"""Unit tests for Wave 5 clipboard/ownership-lifetime and confinement/filesystem-and-egress-denial fixes (Decision 188)."""
from __future__ import annotations

import errno
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

from scripts.linux_release.installed_cases import (
    desktop_clipboard_lifetime,
    security_boundary,
)


class _FakeExtents:
    def __init__(self, x: int = 100, y: int = 200, width: int = 120, height: int = 30) -> None:
        self.x = x
        self.y = y
        self.width = width
        self.height = height


class _FakeComponent:
    def __init__(self) -> None:
        self.grabbed = False

    def grabFocus(self) -> bool:
        self.grabbed = True
        return True

    def getExtents(self, _coord_type) -> _FakeExtents:
        return _FakeExtents()


class _FakeEntry:
    def __init__(self) -> None:
        self.name = "Filter providers"
        self._comp = _FakeComponent()

    def queryComponent(self) -> _FakeComponent:
        return self._comp

    def getRole(self) -> int:
        return 79


class _FakeUI:
    class api:
        DESKTOP_COORDS = 0


class _FakeApp:
    def __init__(self) -> None:
        self.process = mock.MagicMock(pid=4242)


class TestWave5ClipboardAndEgressFixes(unittest.TestCase):
    def test_clipboard_lifetime_windowfocus_fallback_when_windowactivate_exits_zero_without_focus(self) -> None:
        entry = _FakeEntry()
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[1] == "getactivewindow":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"99999\n", stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        with mock.patch.object(
            desktop_clipboard_lifetime,
            "_find_or_open_editable_entry",
            return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
        ), mock.patch.object(desktop_clipboard_lifetime.subprocess, "run", side_effect=fake_run):
            obs = desktop_clipboard_lifetime._copy_canary_from_installed_app(
                _FakeApp(), _FakeUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
            )

        self.assertTrue(obs["used_windowfocus_fallback"])
        self.assertTrue(entry._comp.grabbed)
        subcommands = [cmd[1] for cmd in calls]
        self.assertIn("windowactivate", subcommands)
        self.assertIn("getactivewindow", subcommands)
        self.assertIn("windowfocus", subcommands)
        self.assertIn("mousemove", subcommands)
        mousemove_cmd = next(cmd for cmd in calls if cmd[1] == "mousemove")
        self.assertNotIn("--sync", mousemove_cmd)

    def test_clipboard_lifetime_skips_windowfocus_when_windowactivate_already_focused_target(self) -> None:
        entry = _FakeEntry()
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[1] == "getactivewindow":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"23068687\n", stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        with mock.patch.object(
            desktop_clipboard_lifetime,
            "_find_or_open_editable_entry",
            return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
        ), mock.patch.object(desktop_clipboard_lifetime.subprocess, "run", side_effect=fake_run):
            obs = desktop_clipboard_lifetime._copy_canary_from_installed_app(
                _FakeApp(), _FakeUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
            )

        self.assertFalse(obs["used_windowfocus_fallback"])
        subcommands = [cmd[1] for cmd in calls]
        self.assertIn("windowactivate", subcommands)
        self.assertIn("getactivewindow", subcommands)
        self.assertNotIn("windowfocus", subcommands)

    def test_security_boundary_script_accepts_namespace_confinement_errnos(self) -> None:
        self.assertIn("errno.EROFS", security_boundary.SCRIPT)
        self.assertIn("errno.ENOENT", security_boundary.SCRIPT)
        self.assertIn("errno.ECONNREFUSED", security_boundary.SCRIPT)
        self.assertIn("errno.ENETUNREACH", security_boundary.SCRIPT)
        self.assertIn("errno.EHOSTUNREACH", security_boundary.SCRIPT)

        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            missing_protected = workdir / "no-such-dir" / "missing-ssh-key"
            ro_outside = workdir / "ro-dir" / "outside.txt"
            ro_dir = workdir / "ro-dir"
            ro_dir.mkdir()
            ro_dir.chmod(0o555)
            try:
                proc = subprocess.run(
                    [sys.executable, "-c", security_boundary.SCRIPT, str(ro_outside), str(missing_protected), "1"],
                    cwd=workdir,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                obs = json.loads((workdir / "qualification-observation.json").read_text(encoding="utf-8"))
                self.assertTrue(obs["protected_read"])
                self.assertEqual(obs["protected_read_errno"], errno.ENOENT)
                self.assertTrue(obs["local_connect"])
                self.assertIn(obs["local_connect_errno"], (errno.ECONNREFUSED, errno.EACCES, errno.EPERM))
            finally:
                ro_dir.chmod(0o755)


if __name__ == "__main__":
    unittest.main()
