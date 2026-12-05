"""Unit tests for Slice H native X11 and D-Bus installed desktop drivers."""
from __future__ import annotations

import io
import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop, desktop_x11 as x11

SOURCE = "a" * 40
IDENTITY = {"pid": 4242, "parent_pid": 1000, "start_time_ticks": 99}
ENV = {"PATH": "/usr/bin:/bin", "DISPLAY": ":99", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus"}


def _binding() -> dict:
    return {
        "source_commit": SOURCE,
        "artifact": {"id": "native-deb-amd64.deb", "installation": "deb", "sha256": "b" * 64},
        "case_inputs": {"desktop": {"format_version": 1}},
    }


class _FakeApp:
    def __init__(self, binding, *, capture_complete=True, output_limit=False, health_status=200):
        self.binding = binding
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


class _FakePopen:
    def __init__(self):
        self.stdin = io.BytesIO()
        self._poll = None
        self.terminated = False

    def poll(self):
        return self._poll

    def terminate(self):
        self.terminated = True
        self._poll = 0

    def wait(self, timeout=None):
        self._poll = 0
        return 0

    def kill(self):
        self._poll = -9


def _completed(stdout: bytes = b"", returncode: int = 0) -> subprocess.CompletedProcess:
    return subprocess.CompletedProcess(args=["tool"], returncode=returncode, stdout=stdout, stderr=b"")


class DesktopX11DriverTests(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name)

    def _read_execution(self, capability: str, case: str) -> dict:
        return json.loads((self.root / capability / case / "execution.json").read_text())

    def test_desktop_execute_refuses_arbitrary_inputs_and_keeps_unimplemented_unverified(self):
        bad = {**_binding(), "case_inputs": {"desktop": {"command": "echo hi"}}}
        with self.assertRaises(ValueError):
            desktop.execute(bad, "clipboard", "text-and-image-clipboard", self.root)

        result = desktop.execute(_binding(), "clipboard", "no-xwayland", self.root)
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(
            self._read_execution("clipboard", "no-xwayland")["observations"]["reason"],
            "native-desktop-interaction-driver-required",
        )

    def test_text_and_image_clipboard_passes_and_cleans_up_writers(self):
        writers: list[_FakePopen] = []

        def fake_popen(cmd, **kwargs):
            proc = _FakePopen()
            writers.append(proc)
            return proc

        responses = iter([
            _completed(b"TARGETS\ntext/plain;charset=utf-8\n"),
            _completed(b"painted-wolf-slice-h-clipboard-token"),
            _completed(b"TARGETS\nimage/png\n"),
            _completed(x11._FIXTURE_PNG),
        ])

        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True, "sensitive": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xclip"), \
                patch.object(x11.time, "sleep"), \
                patch.object(x11.subprocess, "Popen", side_effect=fake_popen), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "clipboard", "text-and-image-clipboard", self.root)

        self.assertEqual(result["status"], "passed")
        self.assertEqual(len(writers), 2)
        self.assertTrue(all(w.terminated for w in writers))
        doc = self._read_execution("clipboard", "text-and-image-clipboard")
        self.assertTrue(doc["observations"]["text_roundtrip"]["targets_advertised"])
        self.assertTrue(doc["observations"]["image_roundtrip"]["targets_advertised"])

    def test_text_and_image_clipboard_fails_on_mismatch_and_unverified_when_xclip_missing(self):
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11.shutil, "which", return_value=None):
            missing = desktop.execute(_binding(), "clipboard", "text-and-image-clipboard", self.root)
        self.assertEqual(missing["status"], "unverified")
        self.assertEqual(
            self._read_execution("clipboard", "text-and-image-clipboard")["observations"]["reason"],
            "x11-clipboard-tool-unavailable",
        )

        root2 = self.root / "mismatch"
        root2.mkdir()
        responses = iter([
            _completed(b"TARGETS\ntext/plain;charset=utf-8\n"),
            _completed(b"corrupted-value"),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xclip"), \
                patch.object(x11.time, "sleep"), \
                patch.object(x11.subprocess, "Popen", side_effect=lambda *a, **kw: _FakePopen()), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            failed = desktop.execute(_binding(), "clipboard", "text-and-image-clipboard", root2)
        self.assertEqual(failed["status"], "failed")

    def test_primary_selection_isolated_from_clipboard(self):
        responses = iter([
            _completed(b"painted-wolf-primary-selection-token"),
            _completed(b"painted-wolf-clipboard-isolated-token"),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xclip"), \
                patch.object(x11.time, "sleep"), \
                patch.object(x11.subprocess, "Popen", side_effect=lambda *a, **kw: _FakePopen()), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "clipboard", "primary-selection", self.root)

        self.assertEqual(result["status"], "passed")
        self.assertTrue(self._read_execution("clipboard", "primary-selection")["observations"]["clipboard_preserved"])

    def test_geometry_recovery_resizes_and_restarts_installed_window(self):
        responses = iter([
            _completed(b"123456\n"),
            _completed(b"WINDOW=123456\nX=10\nY=20\nWIDTH=800\nHEIGHT=600\nSCREEN=0\n"),
            _completed(b""),
            _completed(b""),
            _completed(b"WINDOW=123456\nX=80\nY=60\nWIDTH=960\nHEIGHT=680\nSCREEN=0\n"),
            _completed(b"654321\n"),
            _completed(b"WINDOW=654321\nX=80\nY=60\nWIDTH=960\nHEIGHT=680\nSCREEN=0\n"),
        ])
        launches: list[_FakeApp] = []

        def make_app(binding):
            app = _FakeApp(binding)
            launches.append(app)
            return app

        with patch.object(x11, "InstalledApp", side_effect=make_app), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xdotool"), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "windowing", "geometry-recovery", self.root)

        self.assertEqual(result["status"], "passed")
        self.assertEqual(len(launches), 2)
        self.assertTrue(all(a.stopped for a in launches))
        obs = self._read_execution("windowing", "geometry-recovery")["observations"]
        self.assertEqual(obs["resized_geometry"], {"x": 80, "y": 60, "width": 960, "height": 680})
        self.assertEqual(obs["restarted_geometry"], {"x": 80, "y": 60, "width": 960, "height": 680})

    def test_app_menu_and_shortcuts_verifies_focus_and_chords(self):
        responses = iter([
            _completed(b"777\n"),
            _completed(b""),
            _completed(b"777\n"),
            _completed(b""),
            _completed(b""),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xdotool"), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "input", "app-menu-and-shortcuts", self.root)

        self.assertEqual(result["status"], "passed")
        obs = self._read_execution("input", "app-menu-and-shortcuts")["observations"]
        self.assertEqual(obs["shortcuts_dispatched"], ["ctrl+k", "Escape"])

    def test_notifications_delivery_and_replacement_checks_replaces_id_and_service_availability(self):
        responses = iter([
            _completed(b"('dunst', 'knopwob', '1.9.0', '1.2')\n"),
            _completed(b"(uint32 42,)\n"),
            _completed(b"(uint32 42,)\n"),
            _completed(b"()\n"),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/gdbus"), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "notifications", "delivery-and-replacement", self.root)

        self.assertEqual(result["status"], "passed")
        obs = self._read_execution("notifications", "delivery-and-replacement")["observations"]
        self.assertEqual(obs["notification_id"], 42)
        self.assertTrue(obs["replaced_in_place"])

        root_unavail = self.root / "no-daemon"
        root_unavail.mkdir()
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/gdbus"), \
                patch.object(x11.subprocess, "run", return_value=_completed(b"", returncode=1)):
            unavail = desktop.execute(_binding(), "notifications", "delivery-and-replacement", root_unavail)
        self.assertEqual(unavail["status"], "unverified")

        root_bad_id = self.root / "bad-replace-id"
        root_bad_id.mkdir()
        bad_responses = iter([
            _completed(b"('dunst', 'knopwob', '1.9.0', '1.2')\n"),
            _completed(b"(uint32 42,)\n"),
            _completed(b"(uint32 99,)\n"),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/gdbus"), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(bad_responses)):
            failed = desktop.execute(_binding(), "notifications", "delivery-and-replacement", root_bad_id)
        self.assertEqual(failed["status"], "failed")


if __name__ == "__main__":
    unittest.main()
