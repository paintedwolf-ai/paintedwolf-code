"""Unit tests for the installed windowing/geometry-recovery desktop driver."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop
from linux_release.installed_cases.x11 import geometry_recovery as drv

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "painted-wolf-code.deb", "installation": "deb", "sha256": "a" * 64},
}


class _FakeApp:
    def __init__(self, _binding, *, health_status: int = 200, capture_complete: bool = True, output_limit: bool = False):
        self.process = type("Proc", (), {"pid": 4242})()
        self.observations = {
            "session": {"Type": "x11", "Display": ":0"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self._health_status = health_status

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def request(self, method: str, path: str, body=None):
        if method == "GET" and path == "/health":
            return {"status": self._health_status}
        return {"status": 200}

    def streams(self) -> dict[str, bytes]:
        return {"app-stdout": b"ok", "app-stderr": b""}


class InstalledGeometryRecoveryTests(unittest.TestCase):
    def test_geometry_witness_requires_new_logical_state_and_matches_visible_dimensions(self):
        target = {"x": 140, "y": 180, "width": 960, "height": 640}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "geometry.json"
            previous = drv._geometry_revision(path)
            logical = {**target, "version": 1, "width": 908, "height": 588}
            path.write_text(json.dumps(logical))
            self.assertEqual(drv._wait_for_persisted_geometry(path, previous), logical)
            with self.assertRaises(drv.CaseFailed):
                drv._wait_for_persisted_geometry(path, drv._geometry_revision(path), timeout=0)
        self.assertFalse(drv._geometry_matches({**target, "width": 1012}, target))
        self.assertFalse(drv._geometry_matches({**target, "x": 160}, target))

    def test_only_owned_windows_enter_geometry_measurement(self):
        env = {"DISPLAY": ":0"}
        pinned, pids = {"102"}, {4242}
        geometry = {"x": 4, "y": 8, "width": 1000, "height": 700}
        with patch.object(drv, "find_x11_window_ids", return_value=(["101", "102", "103"], pinned, pids)), \
                patch.object(drv, "x11_window_ownership_status", autospec=True,
                             side_effect=["foreign", "xres-unavailable", "owned"]) as ownership, \
                patch.object(drv, "_window_geometry", return_value=geometry) as measure:
            self.assertEqual(drv._find_owned_window(_FakeApp(BINDING), env, "xdotool"), ("103", geometry))
        self.assertEqual([call.args for call in ownership.call_args_list],
                         [(env, wid, pinned, pids) for wid in ("101", "102", "103")])
        measure.assert_called_once_with(env, "xdotool", "103")

    def test_geometry_recovery_positive_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake_home = Path(tmp) / "home"
            geom_path = fake_home / ".config/paintedwolf/window-geometry.json"

            # Positive control: move/resize persists, restart restores matching bounds, off-screen clamps on-screen.
            ev_ok = Path(tmp) / "ev_ok"
            ev_ok.mkdir()
            initial = {"x": 40, "y": 40, "width": 1200, "height": 800}
            moved = {"x": 140, "y": 110, "width": 960, "height": 640}
            restored = {"x": 144, "y": 114, "width": 960, "height": 640}
            clamped = {"x": 320, "y": 80, "width": 960, "height": 640}

            def _fake_move_resize(_env, _bin, _wid, tx, ty, tw, th):
                geom_path.parent.mkdir(parents=True, exist_ok=True)
                geom_path.write_text(
                    json.dumps({"version": 1, "x": float(tx), "y": float(ty), "width": float(tw), "height": float(th)}),
                    encoding="utf-8",
                )
                return moved

            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(drv, "require_owned_guest", autospec=True), \
                    patch.object(drv.shutil, "which", return_value="/usr/bin/xdotool"), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "session_environment", return_value={"DISPLAY": ":0"}), \
                    patch.object(drv, "dismiss_gnome_shell_overview"), \
                    patch.object(drv, "_display_geometry", return_value=(1920, 1080)), \
                    patch.object(drv, "_find_owned_window", side_effect=[("101", initial), ("102", restored), ("103", clamped)]), \
                    patch.object(drv, "_move_and_resize", side_effect=_fake_move_resize):
                res = desktop.execute(BINDING, "windowing", "geometry-recovery", ev_ok)
                self.assertEqual(res["status"], "passed")
                obs = json.loads((ev_ok / "windowing/geometry-recovery/execution.json").read_text())["observations"]
                self.assertTrue(obs["restored_matches_moved"])
                self.assertTrue(obs["clamped_on_screen"])
                self.assertEqual(obs["sub_assertions"]["move_resize_persisted"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["restart_geometry_restored"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["offscreen_geometry_clamped"]["status"], "passed")
                self.assertFalse(geom_path.exists())

            # Negative control 1: restart does NOT restore moved/resized geometry -> failed.
            ev_bad_restore = Path(tmp) / "ev_bad_restore"
            ev_bad_restore.mkdir()
            unrestored = {"x": 40, "y": 40, "width": 1200, "height": 800}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(drv, "require_owned_guest", autospec=True), \
                    patch.object(drv.shutil, "which", return_value="/usr/bin/xdotool"), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "session_environment", return_value={"DISPLAY": ":0"}), \
                    patch.object(drv, "dismiss_gnome_shell_overview"), \
                    patch.object(drv, "_display_geometry", return_value=(1920, 1080)), \
                    patch.object(drv, "_find_owned_window", side_effect=[("101", initial), ("102", unrestored)]), \
                    patch.object(drv, "_move_and_resize", side_effect=_fake_move_resize):
                res = desktop.execute(BINDING, "windowing", "geometry-recovery", ev_bad_restore)
                self.assertEqual(res["status"], "failed")
                obs = json.loads((ev_bad_restore / "windowing/geometry-recovery/execution.json").read_text())["observations"]
                self.assertEqual(obs["reason"], "window-geometry-not-restored-after-restart")

            # Negative control 2: off-screen geometry is NOT clamped on restart -> failed.
            ev_bad_clamp = Path(tmp) / "ev_bad_clamp"
            ev_bad_clamp.mkdir()
            still_offscreen = {"x": 9999, "y": 9999, "width": 960, "height": 640}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(drv, "require_owned_guest", autospec=True), \
                    patch.object(drv.shutil, "which", return_value="/usr/bin/xdotool"), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "session_environment", return_value={"DISPLAY": ":0"}), \
                    patch.object(drv, "dismiss_gnome_shell_overview"), \
                    patch.object(drv, "_display_geometry", return_value=(1920, 1080)), \
                    patch.object(drv, "_find_owned_window", side_effect=[("101", initial), ("102", restored), ("103", still_offscreen)]), \
                    patch.object(drv, "_move_and_resize", side_effect=_fake_move_resize):
                res = desktop.execute(BINDING, "windowing", "geometry-recovery", ev_bad_clamp)
                self.assertEqual(res["status"], "failed")
                obs = json.loads((ev_bad_clamp / "windowing/geometry-recovery/execution.json").read_text())["observations"]
                self.assertEqual(obs["reason"], "offscreen-window-geometry-not-clamped-on-restart")

            # Unavailability control: missing xdotool -> unverified.
            ev_unavail = Path(tmp) / "ev_unavail"
            ev_unavail.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(drv, "require_owned_guest", autospec=True), \
                    patch.object(drv.shutil, "which", return_value=None):
                res = desktop.execute(BINDING, "windowing", "geometry-recovery", ev_unavail)
                self.assertEqual(res["status"], "unverified")
                obs = json.loads((ev_unavail / "windowing/geometry-recovery/execution.json").read_text())["observations"]
                self.assertEqual(obs["reason"], "xdotool-unavailable")


if __name__ == "__main__":
    unittest.main()
