"""Unit and broken-app negative-control tests for pure-Wayland installed drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_wayland
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}


class _FakeProc:
    def __init__(self):
        self.terminated = False

    def terminate(self):
        self.terminated = True

    def wait(self, timeout=None):
        return 0

    def kill(self):
        self.terminated = True


class _FakeSession:
    def __init__(
        self,
        *,
        display_env: str | None = None,
        xwayland_rc: int = 1,
        xwayland_nodes: int = 0,
        health: int = 200,
        paste_works: bool = True,
        copy_works: bool = True,
        tiling_shrinks: bool = True,
        tiling_resizes: bool = True,
        tiling_restores: bool = True,
        pid_changes: bool = False,
        scale2_halves: bool = True,
        csd_clears_deco: bool = True,
        has_physical_keyboard: bool = True,
        de_same_as_us: bool = False,
    ):
        self.env = {} if display_env is None else {"DISPLAY": display_env}
        self._xwayland_rc = xwayland_rc
        self._xwayland_nodes = xwayland_nodes
        self._health = health
        self._paste_works = paste_works
        self._copy_works = copy_works
        self._tiling_shrinks = tiling_shrinks
        self._tiling_resizes = tiling_resizes
        self._tiling_restores = tiling_restores
        self._pid_changes = pid_changes
        self._scale2_halves = scale2_halves
        self._csd_clears_deco = csd_clears_deco
        self._has_physical_keyboard = has_physical_keyboard
        self._de_same_as_us = de_same_as_us

        self._clipboard = ""
        self._composer_text = ""
        self._layout = "us"
        self._output = "HEADLESS-1"
        self._width = 1280
        self._height = 775
        self._border = "normal"
        self._deco_h = 25
        self._pid = 4242
        self._peer_alive = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def xwayland_processes(self):
        return self._xwayland_rc, "" if self._xwayland_rc == 1 else "123 Xwayland"

    def pw_nodes(self):
        node = {
            "id": 5,
            "output": self._output,
            "name": "Painted Wolf Code",
            "app_id": "dev.paintedwolf.code",
            "shell": "xdg_shell",
            "pid": self._pid,
            "visible": True,
            "focused": True,
            "border": self._border,
            "current_border_width": 2,
            "rect": {"x": 0, "y": self._deco_h, "width": self._width, "height": self._height},
            "deco_rect": {"x": 0, "y": 0, "width": self._width if self._deco_h else 0, "height": self._deco_h},
            "window_rect": {"x": 2 if self._deco_h else 0, "y": 0, "width": self._width, "height": self._height},
        }
        return [node], self._xwayland_nodes, 1

    def health_status(self):
        return self._health

    def swaymsg_json(self, kind: str):
        if kind == "get_outputs":
            return [
                {"name": "HEADLESS-1", "scale": 1.0, "rect": {"x": 0, "y": 0, "width": 1280, "height": 800}},
                {"name": "HEADLESS-2", "scale": 2.0, "rect": {"x": 1280, "y": 0, "width": 640, "height": 400}},
            ]
        return {}

    def swaymsg_cmd(self, command: str):
        if 'xkb_layout "us"' in command:
            self._layout = "us"
        elif 'xkb_layout "de"' in command:
            self._layout = "de"
        elif "resize set width 500 px" in command:
            if self._tiling_resizes:
                self._width = 500
        elif "move container to output HEADLESS-2" in command:
            self._output = "HEADLESS-2"
            if self._scale2_halves:
                self._width = 640
                self._height = 375
        elif "move container to output HEADLESS-1" in command:
            self._output = "HEADLESS-1"
            self._width = 1280
            self._height = 775
        elif "border none" in command:
            if self._csd_clears_deco:
                self._border = "none"
                self._deco_h = 0
                self._height = 800
        elif "border normal 2" in command:
            self._border = "normal"
            self._deco_h = 25
            self._height = 775
        return {"rc": 0, "stdout": "", "stderr": ""}

    def spawn_peer_window(self):
        self._peer_alive = True
        if self._tiling_shrinks:
            self._width = 640
        session = self

        class _Peer(_FakeProc):
            def terminate(self):
                super().terminate()
                session._peer_alive = False
                if session._tiling_restores:
                    session._width = 1280
                if session._pid_changes:
                    session._pid = 9999

        return _Peer()

    def focus_and_get_composer(self):
        return object()

    def read_composer_text(self, composer):
        return self._composer_text

    def clear_composer(self, composer):
        self._composer_text = ""

    def start_wl_copy(self, text: str):
        self._clipboard = text
        return _FakeProc()

    def send_vk_combos(self, *combos: str):
        for c in combos:
            if c == "ctrl+v" and self._paste_works:
                self._composer_text = self._clipboard
            elif c == "ctrl+c" and self._copy_works:
                self._clipboard = self._composer_text
            elif c == "backspace":
                self._composer_text = ""
        return 0, ""

    def type_text(self, text: str):
        self._composer_text += text
        return 0, ""

    def read_wl_paste(self):
        return 0, self._clipboard, ""

    def send_compositor_physical_keys(self, keycodes, altgr_pair):
        if not self._has_physical_keyboard:
            raise CaseUnavailable("non-us-layout-requires-compositor-governed-physical-keyboard")
        if self._layout == "de" and not self._de_same_as_us:
            self._composer_text = "zyö€"
        else:
            self._composer_text = "yz;e"

    def streams(self):
        return {"stdout": b"", "stderr": b""}


class PureWaylandDriverTests(unittest.TestCase):
    def _exec(self, capability: str, case: str, session: _FakeSession) -> dict:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(desktop_wayland, "PureWaylandSession", return_value=session),
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
            ):
                result = desktop_wayland.execute_pure_wayland_case(BINDING, capability, case, root)
            doc = json.loads((root / capability / case / "execution.json").read_text())
            return {**result, "observations": doc["observations"]}

    # 1. clipboard/no-xwayland
    def test_clipboard_no_xwayland_passes_roundtrip_with_zero_xwayland(self):
        out = self._exec("clipboard", "no-xwayland", _FakeSession())
        self.assertEqual(out["status"], "passed")
        self.assertIs(out["observations"]["paste_in_matched"], True)
        self.assertIs(out["observations"]["copy_out_matched"], True)

    def test_clipboard_no_xwayland_negative_controls_fail_closed(self):
        for label, kwargs in [
            ("missing_paste_in", {"paste_works": False}),
            ("missing_copy_out", {"copy_works": False}),
            ("xwayland_process_detected", {"xwayland_rc": 0}),
            ("display_env_leaked", {"display_env": ":0"}),
        ]:
            with self.subTest(label=label):
                out = self._exec("clipboard", "no-xwayland", _FakeSession(**kwargs))
                self.assertEqual(out["status"], "failed")

    # 2. windowing/tiling-and-multi-window
    def test_tiling_and_multi_window_passes_and_negative_controls_fail(self):
        self.assertEqual(self._exec("windowing", "tiling-and-multi-window", _FakeSession())["status"], "passed")
        for label, kwargs in [
            ("no_shrink", {"tiling_shrinks": False}),
            ("no_resize", {"tiling_resizes": False}),
            ("pid_changed", {"pid_changes": True}),
            ("unhealthy", {"health": 500}),
        ]:
            with self.subTest(label=label):
                self.assertEqual(
                    self._exec("windowing", "tiling-and-multi-window", _FakeSession(**kwargs))["status"],
                    "failed",
                )

    # 3. windowing/mixed-scale-monitors
    def test_mixed_scale_monitors_passes_and_negative_controls_fail(self):
        self.assertEqual(self._exec("windowing", "mixed-scale-monitors", _FakeSession())["status"], "passed")
        self.assertEqual(
            self._exec("windowing", "mixed-scale-monitors", _FakeSession(scale2_halves=False))["status"],
            "failed",
        )

    # 4. windowing/client-and-server-decorations
    def test_client_and_server_decorations_passes_and_negative_controls_fail(self):
        self.assertEqual(
            self._exec("windowing", "client-and-server-decorations", _FakeSession())["status"],
            "passed",
        )
        self.assertEqual(
            self._exec(
                "windowing", "client-and-server-decorations", _FakeSession(csd_clears_deco=False)
            )["status"],
            "failed",
        )

    # 5. input/non-us-layout (Decision 087: physical-key de vs us discrimination!)
    def test_non_us_layout_requires_physical_key_discrimination_and_rejects_identical_output(self):
        passed = self._exec("input", "non-us-layout", _FakeSession(has_physical_keyboard=True, de_same_as_us=False))
        self.assertEqual(passed["status"], "passed")
        self.assertIs(passed["observations"]["layouts_discriminated"], True)
        self.assertEqual(passed["observations"]["de_observed"], "zyö€")

        # Broken-app negative control: identical output under de and us MUST fail closed
        failed = self._exec("input", "non-us-layout", _FakeSession(has_physical_keyboard=True, de_same_as_us=True))
        self.assertEqual(failed["status"], "failed")
        self.assertIs(failed["observations"]["layouts_discriminated"], False)

        # Honest unavailable control: no compositor-governed physical keyboard (wtype-only) -> unverified
        unverified = self._exec("input", "non-us-layout", _FakeSession(has_physical_keyboard=False))
        self.assertEqual(unverified["status"], "unverified")
        self.assertEqual(
            unverified["observations"]["reason"],
            "non-us-layout-requires-compositor-governed-physical-keyboard",
        )

    def test_missing_sway_tooling_returns_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(desktop_wayland.shutil, "which", return_value=None):
                out = desktop_wayland.execute_pure_wayland_case(BINDING, "windowing", "mixed-scale-monitors", Path(tmp))
        self.assertEqual(out["status"], "unverified")

    def test_desktop_dispatcher_routes_all_five_pure_wayland_cases(self):
        sentinel = {"status": "passed", "id": "sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            for capability, case in sorted(desktop_wayland.PURE_WAYLAND_CASES):
                with mock.patch.object(desktop, "execute_pure_wayland_case", return_value=sentinel) as mocked:
                    out = desktop.execute(BINDING, capability, case, Path(tmp))
                self.assertEqual(out, sentinel)
                mocked.assert_called_once()
