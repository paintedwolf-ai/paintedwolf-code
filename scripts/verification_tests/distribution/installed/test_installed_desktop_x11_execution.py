"""Unit tests and negative controls for native X11 windowing/geometry-recovery driver."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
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


def _completed(stdout: bytes = b"", returncode: int = 0) -> subprocess.CompletedProcess:
    return subprocess.CompletedProcess(args=["xdotool"], returncode=returncode, stdout=stdout, stderr=b"")


class DesktopX11GeometryRecoveryTests(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name)

    def _read_execution(self, capability: str, case: str, root: Path | None = None) -> dict:
        return json.loads(((root or self.root) / capability / case / "execution.json").read_text())

    def test_unimplemented_x11_cases_remain_unverified_and_arbitrary_inputs_refused(self):
        bad = {**_binding(), "case_inputs": {"desktop": {"command": "echo hi"}}}
        with self.assertRaises(ValueError):
            desktop.execute(bad, "windowing", "geometry-recovery", self.root)

        for cap, case in (
            ("clipboard", "text-and-image-clipboard"),
            ("clipboard", "primary-selection"),
            ("input", "app-menu-and-shortcuts"),
            ("notifications", "delivery-and-replacement"),
        ):
            res = desktop.execute(_binding(), cap, case, self.root)
            self.assertEqual(res["status"], "unverified")
            self.assertEqual(
                self._read_execution(cap, case)["observations"]["reason"],
                "native-desktop-interaction-driver-required",
            )

    def test_geometry_recovery_passes_when_installed_window_resizes_and_restores(self):
        responses = iter([
            _completed(b"123456\n"),
            _completed(b"WINDOW=123456\nX=10\nY=20\nWIDTH=800\nHEIGHT=500\nSCREEN=0\n"),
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
                patch.object(x11, "_descendant_pids", return_value=[IDENTITY["pid"]]), \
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

    def test_find_app_window_traverses_three_hop_pw_launch_descendant_tree(self):
        # pw-launch (4242) -> pw-launch-entry (4300) -> painted-wolf-code (4400) owns X11 window 987654
        app = _FakeApp(_binding())

        def fake_run(cmd, **kw):
            if cmd == ["/usr/bin/xdotool", "search", "--onlyvisible", "--pid", "4400"]:
                return _completed(b"987654\n", returncode=0)
            return _completed(b"", returncode=1)

        with patch.object(x11, "_descendant_pids", return_value=[4242, 4300, 4400]), \
                patch.object(x11.subprocess, "run", side_effect=fake_run) as run_mock:
            wid = x11._find_app_window_id("/usr/bin/xdotool", ENV, app)

        self.assertEqual(wid, "987654")
        self.assertEqual(run_mock.call_count, 3)

    def test_negative_control_broken_app_ignores_resize_fails(self):
        responses = iter([
            _completed(b"123456\n"),
            _completed(b"WINDOW=123456\nX=10\nY=20\nWIDTH=800\nHEIGHT=500\nSCREEN=0\n"),
            _completed(b""),
            _completed(b""),
            # Broken app stayed at 800x500 instead of applying 960x680 resize
            _completed(b"WINDOW=123456\nX=10\nY=20\nWIDTH=800\nHEIGHT=500\nSCREEN=0\n"),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "_descendant_pids", return_value=[IDENTITY["pid"]]), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xdotool"), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "windowing", "geometry-recovery", self.root)

        self.assertEqual(result["status"], "failed")
        self.assertIn("ignored resize", self._read_execution("windowing", "geometry-recovery")["observations"]["reason"])

    def test_negative_control_broken_app_resets_geometry_on_restart_fails(self):
        responses = iter([
            _completed(b"123456\n"),
            _completed(b"WINDOW=123456\nX=10\nY=20\nWIDTH=800\nHEIGHT=500\nSCREEN=0\n"),
            _completed(b""),
            _completed(b""),
            _completed(b"WINDOW=123456\nX=80\nY=60\nWIDTH=960\nHEIGHT=680\nSCREEN=0\n"),
            _completed(b"654321\n"),
            # Broken app reset to 800x500 instead of restoring 960x680 on restart
            _completed(b"WINDOW=654321\nX=10\nY=20\nWIDTH=800\nHEIGHT=500\nSCREEN=0\n"),
        ])
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11, "process_identity", return_value=IDENTITY), \
                patch.object(x11, "_descendant_pids", return_value=[IDENTITY["pid"]]), \
                patch.object(x11, "interactive_window", return_value={"visible": True}), \
                patch.object(x11.shutil, "which", return_value="/usr/bin/xdotool"), \
                patch.object(x11.subprocess, "run", side_effect=lambda *a, **kw: next(responses)):
            result = desktop.execute(_binding(), "windowing", "geometry-recovery", self.root)

        self.assertEqual(result["status"], "failed")
        self.assertIn("did not restore", self._read_execution("windowing", "geometry-recovery")["observations"]["reason"])

    def test_missing_xdotool_fails_closed_to_unverified(self):
        with patch.object(x11, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(x11, "session_environment", return_value=ENV), \
                patch.object(x11.shutil, "which", return_value=None):
            result = desktop.execute(_binding(), "windowing", "geometry-recovery", self.root)

        self.assertEqual(result["status"], "unverified")
        self.assertEqual(
            self._read_execution("windowing", "geometry-recovery")["observations"]["reason"],
            "x11-window-tool-unavailable",
        )


if __name__ == "__main__":
    unittest.main()
