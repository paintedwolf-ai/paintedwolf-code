"""Unit and broken-app negative-control tests for pure-Wayland installed drivers."""
from __future__ import annotations

import io
import json
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_wayland
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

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

    def test_non_us_layout_requests_virtual_keyboard_helper(self):
        self.assertIs(desktop_wayland._HANDLERS[("input", "non-us-layout")][1], True)
        seen_kwargs: list[dict] = []

        def _capture_session(binding, **kwargs):
            seen_kwargs.append(kwargs)
            return _FakeSession(has_physical_keyboard=True, de_same_as_us=False)

        with tempfile.TemporaryDirectory() as tmp:
            with (
                mock.patch.object(desktop_wayland, "PureWaylandSession", side_effect=_capture_session),
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
            ):
                out = desktop_wayland.execute_pure_wayland_case(BINDING, "input", "non-us-layout", Path(tmp))
        self.assertEqual(out["status"], "passed")
        self.assertEqual(len(seen_kwargs), 1)
        self.assertIs(seen_kwargs[0]["need_vk_combo"], True)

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

    def test_streams_captured_after_exit_on_both_pass_and_failure(self):
        class _StreamSession(_FakeSession):
            def __init__(self, **kwargs):
                super().__init__(**kwargs)
                self._exited = False

            def __exit__(self, *args):
                self._exited = True
                return False

            def streams(self):
                return {"stdout": b"post-exit-out" if self._exited else b"", "stderr": b"post-exit-err" if self._exited else b""}

        for kwargs, expected_status in (({}, "passed"), ({"scale2_halves": False}, "failed")):
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                with (
                    mock.patch.object(desktop_wayland, "PureWaylandSession", return_value=_StreamSession(**kwargs)),
                    mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                    mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
                ):
                    out = desktop_wayland.execute_pure_wayland_case(BINDING, "windowing", "mixed-scale-monitors", root)
                self.assertEqual(out["status"], expected_status)
                ev_paths = {item["path"]: (root / item["path"]).read_bytes() for item in out["evidence"]}
                self.assertIn(b"post-exit-out", ev_paths.values())
                self.assertIn(b"post-exit-err", ev_paths.values())

    def test_extract_pw_nodes_and_scoped_xwayland_processes(self):
        tree = {
            "type": "root",
            "nodes": [
                {
                    "type": "output",
                    "name": "HEADLESS-1",
                    "nodes": [
                        {
                            "id": 7,
                            "type": "con",
                            "app_id": "dev.paintedwolf.code",
                            "name": "Painted Wolf Code",
                            "shell": "xdg_shell",
                            "pid": 500,
                            "visible": True,
                            "focused": True,
                            "border": "normal",
                            "current_border_width": 2,
                            "rect": {"x": 0, "y": 25, "width": 1280, "height": 775},
                            "deco_rect": {"x": 0, "y": 0, "width": 1280, "height": 25},
                            "window_rect": {"x": 2, "y": 0, "width": 1280, "height": 775},
                        }
                    ],
                    "floating_nodes": [{"id": 8, "type": "con", "shell": "xwayland", "name": "xapp"}],
                }
            ],
        }
        nodes, xw, xdg = desktop_wayland._extract_pw_nodes(tree)
        self.assertEqual(len(nodes), 1)
        self.assertEqual(nodes[0]["output"], "HEADLESS-1")
        self.assertEqual((xw, xdg), (1, 1))

        # Scoped xwayland_processes ignores unrelated host Xwayland and catches descendant Xwayland
        session = desktop_wayland.PureWaylandSession(BINDING)
        self.assertEqual(session.xwayland_processes(), (1, ""))
        session._sway_proc = SimpleNamespace(pid=200)
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            for pid, comm, ppid in (
                (200, "sway", 1),
                (201, "painted-wolf-code", 200),
                (999, "Xwayland", 1),  # unrelated host Xwayland
            ):
                (proc / str(pid)).mkdir()
                (proc / str(pid) / "stat").write_text(f"{pid} ({comm}) S {ppid} 1 1 0\n")
            self.assertEqual(session.xwayland_processes(proc_root=proc), (1, ""))

            # Now add Xwayland child of sway -> must be detected!
            (proc / "202").mkdir()
            (proc / "202" / "stat").write_text("202 (Xwayland) S 200 1 1 0\n")
            rc, matched = session.xwayland_processes(proc_root=proc)
            self.assertEqual(rc, 0)
            self.assertIn("202 Xwayland", matched)

    def test_pure_wayland_session_helpers_enter_exit_and_bound_launcher(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake_launcher = Path(tmp) / "custom-pw-launch"
            fake_launcher.write_text("#!/bin/sh\n")
            binding = {**BINDING, "launcher": {"path": str(fake_launcher)}}
            session = desktop_wayland.PureWaylandSession(binding, need_vk_combo=True)

            # Direct helper tests on session before/during lifecycle
            with self.assertRaises(CaseUnavailable):
                session.send_vk_combos("ctrl+v")
            with self.assertRaises(CaseUnavailable):
                session.send_compositor_physical_keys((21,), (100, 18))

            session.vk_bin = Path("/tmp/vk")
            session.us_xkb = Path("/tmp/us.xkb")
            with mock.patch.object(
                desktop_wayland.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout=b'{"ok": true}', stderr=b""),
            ):
                self.assertEqual(session.swaymsg_json("get_outputs"), {"ok": True})
                self.assertEqual(session.swaymsg_cmd("split h")["rc"], 0)
                self.assertEqual(session.send_vk_combos("ctrl+v"), (0, ""))
                self.assertEqual(session.type_text("abc"), (0, ""))
                self.assertEqual(session.read_wl_paste()[0], 0)
                session.clear_composer(object())

            with mock.patch.object(
                desktop_wayland.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"boom"),
            ):
                with self.assertRaises(CaseFailed):
                    session.swaymsg_json("get_tree")

            # read_composer_text positive + negative
            good_comp = SimpleNamespace(queryText=lambda: SimpleNamespace(characterCount=4, getText=lambda a, b: "zyö€"))
            self.assertEqual(session.read_composer_text(good_comp), "zyö€")
            bad_comp = SimpleNamespace(queryText=lambda: SimpleNamespace(characterCount=-1))
            with self.assertRaises(CaseFailed):
                session.read_composer_text(bad_comp)

            # start_wl_copy + spawn_peer_window
            fake_wl = SimpleNamespace(stdin=io.BytesIO())
            session.tmpdir = Path(tmp)
            with (
                mock.patch.object(desktop_wayland.subprocess, "Popen", return_value=fake_wl),
                mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
            ):
                p = session.start_wl_copy("hello")
                self.assertTrue(p.stdin.closed)
                peer = session.spawn_peer_window()
                self.assertIs(peer, fake_wl)

            # health_status reads daemon.json
            home_dir = Path(tmp) / "home"
            run_dir = Path(tmp) / "run"
            home_dir.mkdir(exist_ok=True)
            run_dir.mkdir(exist_ok=True)
            (home_dir / "daemon.json").write_text('{"host": "127.0.0.1", "port": 12345}')
            class _FakeResp:
                status = 200

                def __enter__(self):
                    return self

                def __exit__(self, *args):
                    return False

            with mock.patch.object(desktop_wayland.urllib.request, "urlopen", return_value=_FakeResp()):
                self.assertEqual(session.health_status(), 200)

            # Full __enter__ / __exit__ with mocked Popen/run verifies bound launcher is used!
            launched_cmds: list[list[str]] = []

            def fake_popen(cmd, **kwargs):
                launched_cmds.append(cmd)
                if cmd[0] == "dbus-daemon":
                    (session2.tmpdir / "run" / "bus").write_text("")
                elif cmd[0] == "sway":
                    (session2.tmpdir / "run" / "sway-ipc.1.sock").write_text("")
                    (session2.tmpdir / "run" / "wayland-1").write_text("")
                p = _FakeProc()
                p.pid = 777
                return p

            session2 = desktop_wayland.PureWaylandSession(binding, need_vk_combo=True)
            with (
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen),
                mock.patch.object(
                    desktop_wayland.subprocess,
                    "run",
                    return_value=SimpleNamespace(returncode=0, stdout=b"", stderr=b""),
                ),
                mock.patch.object(session2, "pw_nodes", return_value=([{"id": 1}], 0, 1)),
                mock.patch.object(session2, "health_status", return_value=200),
                mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
            ):
                with session2:
                    self.assertIn(str(fake_launcher), [c[0] for c in launched_cmds])
            self.assertEqual(session2.streams(), {"stdout": b"", "stderr": b""})

    def test_focus_and_get_composer_dismisses_files_and_chat_onboarding(self):
        session = desktop_wayland.PureWaylandSession(BINDING)
        clicked: list[str] = []

        class _State:
            def __init__(self, editable=False):
                self._editable = editable

            def contains(self, s):
                return s in (1, 2) or (self._editable and s == 3)

        class _Node:
            def __init__(self, name, role, editable=False, children=None):
                self.name = name
                self._role = role
                self._state = _State(editable)
                self._children = list(children or [])
                self.childCount = len(self._children)

            def getChildAtIndex(self, i):
                return self._children[i]

            def getRole(self):
                return self._role

            def getState(self):
                return self._state

            def queryAction(self):
                node = self

                class _Act:
                    nActions = 1

                    def doAction(self, idx):
                        clicked.append(node.name)
                        return True

                return _Act()

            def queryComponent(self):
                return SimpleNamespace(grabFocus=lambda: True)

            def queryText(self):
                return SimpleNamespace(characterCount=0, getText=lambda a, b: "")

        step = {"n": 0}
        composer_node = _Node("Describe your idea", 10, editable=True)

        def get_desktop(_idx):
            step["n"] += 1
            if not clicked:
                # Non-push-button card for "Files and chat"
                app = _Node("paintedwolf", 0, children=[_Node("Files and chat", 99)])
            elif len(clicked) == 1:
                app = _Node("paintedwolf", 0, children=[_Node("Continue", 1)])
            else:
                app = _Node("paintedwolf", 0, children=[composer_node])
            return _Node("desktop", 0, children=[app])

        fake_pyatspi = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            ROLE_PUSH_BUTTON=1,
            STATE_SHOWING=1,
            STATE_SENSITIVE=2,
            STATE_EDITABLE=3,
            Registry=SimpleNamespace(getDesktop=get_desktop),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            found = session.focus_and_get_composer()
        self.assertIs(found, composer_node)
        self.assertEqual(clicked, ["Files and chat", "Continue"])

    def test_pure_wayland_session_exports_and_restores_dbus_session_bus_address(self):
        import os

        for initial_dbus in (None, "unix:path=/tmp/outer-session-bus"):
            with tempfile.TemporaryDirectory() as tmp:
                fake_launcher = Path(tmp) / "pw-launch"
                fake_launcher.write_text("#!/bin/sh\n")
                binding = {**BINDING, "launcher": {"path": str(fake_launcher)}}
                session = desktop_wayland.PureWaylandSession(binding, need_vk_combo=False)

                def fake_popen(cmd, **kwargs):
                    if cmd[0] == "dbus-daemon":
                        (session.tmpdir / "run" / "bus").write_text("")
                    elif cmd[0] == "sway":
                        (session.tmpdir / "run" / "sway-ipc.1.sock").write_text("")
                        (session.tmpdir / "run" / "wayland-1").write_text("")
                    return SimpleNamespace(pid=1234, terminate=lambda: None, kill=lambda: None, wait=lambda timeout=2: 0)

                tree_json = json.dumps({
                    "nodes": [{
                        "app_id": "dev.paintedwolf.code",
                        "pid": 1234,
                        "shell": "xdg_shell",
                        "rect": {"x": 0, "y": 0, "width": 1280, "height": 800},
                        "deco_rect": {"x": 0, "y": 0, "width": 0, "height": 0},
                        "window_rect": {"x": 0, "y": 0, "width": 1280, "height": 800},
                    }]
                }).encode("utf-8")
                env_patch = {} if initial_dbus is None else {"DBUS_SESSION_BUS_ADDRESS": initial_dbus}
                with mock.patch.dict(os.environ, env_patch, clear=False):
                    if initial_dbus is None:
                        os.environ.pop("DBUS_SESSION_BUS_ADDRESS", None)
                    with (
                        mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                        mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen),
                        mock.patch.object(
                            desktop_wayland.subprocess,
                            "run",
                            return_value=SimpleNamespace(returncode=0, stdout=tree_json, stderr=b""),
                        ),
                        mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
                        mock.patch.object(session, "health_status", return_value=200),
                    ):
                        with session:
                            self.assertEqual(
                                os.environ.get("DBUS_SESSION_BUS_ADDRESS"),
                                session.env["DBUS_SESSION_BUS_ADDRESS"],
                            )
                    self.assertEqual(os.environ.get("DBUS_SESSION_BUS_ADDRESS"), initial_dbus)

    def test_focus_and_get_composer_matches_hyphenated_app_and_rejects_provider_form_impersonation(self):
        session = desktop_wayland.PureWaylandSession(BINDING)
        clicked: list[str] = []

        class _State:
            def __init__(self, editable=False):
                self._editable = editable

            def contains(self, s):
                return s in (1, 2) or (self._editable and s == 3)

        class _Node:
            def __init__(self, name, role, editable=False, children=None):
                self.name = name
                self._role = role
                self._state = _State(editable)
                self._children = list(children or [])
                self.childCount = len(self._children)

            def getChildAtIndex(self, i):
                return self._children[i]

            def getRole(self):
                return self._role

            def getState(self):
                return self._state

            def queryAction(self):
                node = self

                class _Act:
                    nActions = 1

                    def doAction(self, idx):
                        clicked.append(node.name)
                        return True

                return _Act()

            def queryComponent(self):
                return SimpleNamespace(grabFocus=lambda: True)

            def queryText(self):
                return SimpleNamespace(characterCount=0, getText=lambda a, b: "")

        # Positive: hyphenated owned app exposes the real named composer
        composer_node = _Node("Describe your idea…", 10, editable=True)
        fake_pyatspi = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            ROLE_PUSH_BUTTON=1,
            ROLE_PAGE_TAB=37,
            ROLE_LIST_ITEM=33,
            STATE_SHOWING=1,
            STATE_SENSITIVE=2,
            STATE_EDITABLE=3,
            Registry=SimpleNamespace(
                getDesktop=lambda _idx: _Node(
                    "desktop",
                    0,
                    children=[_Node("painted-wolf-code", 0, children=[composer_node])],
                )
            ),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            found = session.focus_and_get_composer()
        self.assertIs(found, composer_node)
        self.assertEqual(clicked, [])

        # Explicit negative control: only a visible provider-name entry (e.g. inside Add AI provider)
        # and Settings/Add AI provider buttons exist -> must NOT silently accept Provider name as composer
        provider_entry = _Node("Provider name", 10, editable=True)
        fake_pyatspi.Registry = SimpleNamespace(
            getDesktop=lambda _idx: _Node(
                "desktop",
                0,
                children=[
                    _Node(
                        "painted-wolf-code",
                        0,
                        children=[
                            _Node("Settings", 1),
                            _Node("Add AI provider", 1),
                            provider_entry,
                        ],
                    )
                ],
            )
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            with self.assertRaises(desktop_wayland.CaseFailed):
                session.focus_and_get_composer()
        self.assertEqual(clicked, [])

    def test_pure_wayland_session_restores_bus_env_on_enter_failure_and_body_exception(self):
        import os

        for initial_dbus, initial_atspi in (
            (None, None),
            ("unix:path=/tmp/outer-session-bus", "unix:path=/tmp/outer-atspi-bus"),
        ):
            # Case A1: post-export failure at sway initialization (no sockets created)
            with tempfile.TemporaryDirectory() as tmp:
                fake_launcher = Path(tmp) / "pw-launch"
                fake_launcher.write_text("#!/bin/sh\n")
                binding = {**BINDING, "launcher": {"path": str(fake_launcher)}}
                session = desktop_wayland.PureWaylandSession(binding, need_vk_combo=False)
                terminated: list[str] = []
                created_tmpdir: list[Path] = []

                def fake_popen_sway_fails(cmd, **kwargs):
                    if session.tmpdir is not None and not created_tmpdir:
                        created_tmpdir.append(session.tmpdir)
                    if cmd[0] == "dbus-daemon":
                        (session.tmpdir / "run" / "bus").write_text("")
                    return SimpleNamespace(
                        pid=1234,
                        terminate=lambda name=cmd[0]: terminated.append(name),
                        kill=lambda: None,
                        wait=lambda timeout=2: 0,
                    )

                with mock.patch.dict(os.environ, {}, clear=False):
                    if initial_dbus is None:
                        os.environ.pop("DBUS_SESSION_BUS_ADDRESS", None)
                    else:
                        os.environ["DBUS_SESSION_BUS_ADDRESS"] = initial_dbus
                    if initial_atspi is None:
                        os.environ.pop("AT_SPI_BUS_ADDRESS", None)
                    else:
                        os.environ["AT_SPI_BUS_ADDRESS"] = initial_atspi
                    with (
                        mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                        mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen_sway_fails),
                        mock.patch.object(
                            desktop_wayland.subprocess,
                            "run",
                            return_value=SimpleNamespace(returncode=0, stdout=b"", stderr=b""),
                        ),
                        mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
                    ):
                        with self.assertRaises(desktop_wayland.CaseUnavailable):
                            with session:
                                self.fail("should not enter body when sway fails to initialize")
                    self.assertEqual(os.environ.get("DBUS_SESSION_BUS_ADDRESS"), initial_dbus)
                    self.assertEqual(os.environ.get("AT_SPI_BUS_ADDRESS"), initial_atspi)
                    self.assertIn("dbus-daemon", terminated)
                    self.assertIn("sway", terminated)
                    self.assertIsNone(session.tmpdir)
                    self.assertTrue(created_tmpdir and not created_tmpdir[0].exists())

            # Case A2: post-export failure AFTER app launch & stdout/stderr FDs opened (health check fails)
            with tempfile.TemporaryDirectory() as tmp:
                fake_launcher = Path(tmp) / "pw-launch"
                fake_launcher.write_text("#!/bin/sh\n")
                binding = {**BINDING, "launcher": {"path": str(fake_launcher)}}
                session = desktop_wayland.PureWaylandSession(binding, need_vk_combo=False)
                terminated2: list[str] = []
                opened_fds: list[object] = []
                created_tmpdir2: list[Path] = []

                def fake_popen_health_fails(cmd, **kwargs):
                    if session.tmpdir is not None and not created_tmpdir2:
                        created_tmpdir2.append(session.tmpdir)
                    if cmd[0] == "dbus-daemon":
                        (session.tmpdir / "run" / "bus").write_text("")
                    elif cmd[0] == "sway":
                        (session.tmpdir / "run" / "sway-ipc.1.sock").write_text("")
                        (session.tmpdir / "run" / "wayland-1").write_text("")
                    elif cmd[0] == str(fake_launcher):
                        opened_fds.extend([kwargs.get("stdout"), kwargs.get("stderr")])
                    return SimpleNamespace(
                        pid=2345,
                        terminate=lambda name=cmd[0]: terminated2.append(name),
                        kill=lambda: None,
                        wait=lambda timeout=2: 0,
                    )

                ticks = iter([0.0, 1.0, 50.0])
                with mock.patch.dict(os.environ, {}, clear=False):
                    if initial_dbus is None:
                        os.environ.pop("DBUS_SESSION_BUS_ADDRESS", None)
                    else:
                        os.environ["DBUS_SESSION_BUS_ADDRESS"] = initial_dbus
                    if initial_atspi is None:
                        os.environ.pop("AT_SPI_BUS_ADDRESS", None)
                    else:
                        os.environ["AT_SPI_BUS_ADDRESS"] = initial_atspi
                    with (
                        mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                        mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen_health_fails),
                        mock.patch.object(
                            desktop_wayland.subprocess,
                            "run",
                            return_value=SimpleNamespace(returncode=0, stdout=b'{"nodes": []}', stderr=b""),
                        ),
                        mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
                        mock.patch.object(desktop_wayland.time, "monotonic", side_effect=lambda: next(ticks, 50.0)),
                        mock.patch.object(session, "health_status", return_value=503),
                    ):
                        with self.assertRaises(desktop_wayland.CaseFailed):
                            with session:
                                self.fail("should not enter body when app fails health check")
                    self.assertEqual(os.environ.get("DBUS_SESSION_BUS_ADDRESS"), initial_dbus)
                    self.assertEqual(os.environ.get("AT_SPI_BUS_ADDRESS"), initial_atspi)
                    self.assertIn("dbus-daemon", terminated2)
                    self.assertIn("sway", terminated2)
                    self.assertIn(str(fake_launcher), terminated2)
                    self.assertEqual(len(opened_fds), 2)
                    self.assertTrue(all(f is not None and f.closed for f in opened_fds))
                    self.assertIsNone(session._app_out_file)
                    self.assertIsNone(session._app_err_file)
                    self.assertIsNone(session.tmpdir)
                    self.assertTrue(created_tmpdir2 and not created_tmpdir2[0].exists())

            # Case B: exception raised inside `with session:` body
            with tempfile.TemporaryDirectory() as tmp:
                fake_launcher = Path(tmp) / "pw-launch"
                fake_launcher.write_text("#!/bin/sh\n")
                binding = {**BINDING, "launcher": {"path": str(fake_launcher)}}
                session = desktop_wayland.PureWaylandSession(binding, need_vk_combo=False)

                def fake_popen_ok(cmd, **kwargs):
                    if cmd[0] == "dbus-daemon":
                        (session.tmpdir / "run" / "bus").write_text("")
                    elif cmd[0] == "sway":
                        (session.tmpdir / "run" / "sway-ipc.1.sock").write_text("")
                        (session.tmpdir / "run" / "wayland-1").write_text("")
                    return SimpleNamespace(pid=1234, terminate=lambda: None, kill=lambda: None, wait=lambda timeout=2: 0)

                tree_json = json.dumps({
                    "nodes": [{
                        "app_id": "dev.paintedwolf.code",
                        "pid": 1234,
                        "shell": "xdg_shell",
                        "rect": {"x": 0, "y": 0, "width": 1280, "height": 800},
                        "deco_rect": {"x": 0, "y": 0, "width": 0, "height": 0},
                        "window_rect": {"x": 0, "y": 0, "width": 1280, "height": 800},
                    }]
                }).encode("utf-8")

                with mock.patch.dict(os.environ, {}, clear=False):
                    if initial_dbus is None:
                        os.environ.pop("DBUS_SESSION_BUS_ADDRESS", None)
                    else:
                        os.environ["DBUS_SESSION_BUS_ADDRESS"] = initial_dbus
                    if initial_atspi is None:
                        os.environ.pop("AT_SPI_BUS_ADDRESS", None)
                    else:
                        os.environ["AT_SPI_BUS_ADDRESS"] = initial_atspi
                    with (
                        mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                        mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen_ok),
                        mock.patch.object(
                            desktop_wayland.subprocess,
                            "run",
                            return_value=SimpleNamespace(returncode=0, stdout=tree_json, stderr=b""),
                        ),
                        mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
                        mock.patch.object(session, "health_status", return_value=200),
                    ):
                        with self.assertRaisesRegex(RuntimeError, "boom"):
                            with session:
                                self.assertEqual(
                                    os.environ.get("DBUS_SESSION_BUS_ADDRESS"),
                                    session.env["DBUS_SESSION_BUS_ADDRESS"],
                                )
                                self.assertIsNone(os.environ.get("AT_SPI_BUS_ADDRESS"))
                                raise RuntimeError("boom")
                    self.assertEqual(os.environ.get("DBUS_SESSION_BUS_ADDRESS"), initial_dbus)
                    self.assertEqual(os.environ.get("AT_SPI_BUS_ADDRESS"), initial_atspi)

    def test_pure_wayland_session_sequential_instances_remain_isolated(self):
        import os

        with tempfile.TemporaryDirectory() as tmp:
            fake_launcher = Path(tmp) / "pw-launch"
            fake_launcher.write_text("#!/bin/sh\n")
            binding = {**BINDING, "launcher": {"path": str(fake_launcher)}}
            tree_json = json.dumps({
                "nodes": [{
                    "app_id": "dev.paintedwolf.code",
                    "pid": 4321,
                    "shell": "xdg_shell",
                    "rect": {"x": 0, "y": 0, "width": 1280, "height": 800},
                    "deco_rect": {"x": 0, "y": 0, "width": 0, "height": 0},
                    "window_rect": {"x": 0, "y": 0, "width": 1280, "height": 800},
                }]
            }).encode("utf-8")

            seen_buses: list[str] = []
            seen_tmpdirs: list[Path] = []
            outer_dbus = "unix:path=/tmp/outer-seq-bus"
            outer_atspi = "unix:path=/tmp/outer-seq-atspi"

            with mock.patch.dict(
                os.environ,
                {"DBUS_SESSION_BUS_ADDRESS": outer_dbus, "AT_SPI_BUS_ADDRESS": outer_atspi},
                clear=False,
            ):
                for _ in range(2):
                    session = desktop_wayland.PureWaylandSession(binding, need_vk_combo=False)

                    def fake_popen(cmd, _s=session, **kwargs):
                        if cmd[0] == "dbus-daemon":
                            (_s.tmpdir / "run" / "bus").write_text("")
                        elif cmd[0] == "sway":
                            (_s.tmpdir / "run" / "sway-ipc.1.sock").write_text("")
                            (_s.tmpdir / "run" / "wayland-1").write_text("")
                        return SimpleNamespace(pid=4321, terminate=lambda: None, kill=lambda: None, wait=lambda timeout=2: 0)

                    with (
                        mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                        mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen),
                        mock.patch.object(
                            desktop_wayland.subprocess,
                            "run",
                            return_value=SimpleNamespace(returncode=0, stdout=tree_json, stderr=b""),
                        ),
                        mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
                        mock.patch.object(session, "health_status", return_value=200),
                    ):
                        with session:
                            seen_buses.append(os.environ["DBUS_SESSION_BUS_ADDRESS"])
                            seen_tmpdirs.append(session.tmpdir)
                            self.assertIsNone(os.environ.get("AT_SPI_BUS_ADDRESS"))
                            self.assertIn(4321, session._owned_app_pids)
                    self.assertEqual(os.environ.get("DBUS_SESSION_BUS_ADDRESS"), outer_dbus)
                    self.assertEqual(os.environ.get("AT_SPI_BUS_ADDRESS"), outer_atspi)
                    self.assertIsNone(session.tmpdir)

            self.assertEqual(len(set(seen_buses)), 2)
            self.assertEqual(len(set(seen_tmpdirs)), 2)
            self.assertTrue(all(not d.exists() for d in seen_tmpdirs))

    def test_focus_and_get_composer_ignores_foreign_same_name_app_and_persistent_radio_does_not_loop(self):
        session = desktop_wayland.PureWaylandSession(BINDING)
        session._owned_app_pids = {4242}
        clicked: list[str] = []

        class _State:
            def __init__(self, editable=False):
                self._editable = editable

            def contains(self, s):
                return s in (1, 2) or (self._editable and s == 3)

        class _Node:
            def __init__(self, name, role, editable=False, children=None, pid=None):
                self.name = name
                self._role = role
                self._state = _State(editable)
                self._children = list(children or [])
                self.childCount = len(self._children)
                self._pid = pid

            def get_process_id(self):
                return self._pid

            def getChildAtIndex(self, i):
                return self._children[i]

            def getRole(self):
                return self._role

            def getState(self):
                return self._state

            def queryAction(self):
                node = self

                class _Act:
                    nActions = 1

                    def doAction(self, idx):
                        clicked.append(node.name)
                        return True

                return _Act()

            def queryComponent(self):
                return SimpleNamespace(grabFocus=lambda: True)

            def queryText(self):
                return SimpleNamespace(characterCount=0, getText=lambda a, b: "")

        foreign_same_name_composer = _Node("Describe your idea", 10, editable=True)
        unowned_name_composer = _Node("Describe your idea", 10, editable=True)
        owned_composer = _Node("What would you like to work on?", 10, editable=True)

        def get_desktop(_idx):
            unowned_app = _Node("paintedwolf-helper", 0, pid=4242, children=[unowned_name_composer])
            foreign_same_name_app = _Node("dev.paintedwolf.code", 0, pid=9999, children=[foreign_same_name_composer])
            if "Continue" not in clicked:
                # "Files and chat" stays visible alongside "Continue" and an unrelated "Start new session"
                owned_app = _Node(
                    "dev.paintedwolf.code",
                    0,
                    pid=4242,
                    children=[
                        _Node("Start new session", 1),
                        _Node("Files and chat — workspace mode", 99),
                        _Node("Continue", 1),
                    ],
                )
            else:
                owned_app = _Node("dev.paintedwolf.code", 0, pid=4242, children=[owned_composer])
            return _Node("desktop", 0, children=[unowned_app, foreign_same_name_app, owned_app])

        fake_pyatspi = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            ROLE_PUSH_BUTTON=1,
            ROLE_PAGE_TAB=37,
            ROLE_LIST_ITEM=33,
            STATE_SHOWING=1,
            STATE_SENSITIVE=2,
            STATE_EDITABLE=3,
            Registry=SimpleNamespace(getDesktop=get_desktop),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            found = session.focus_and_get_composer()
        self.assertIs(found, owned_composer)
        self.assertEqual(clicked, ["Files and chat — workspace mode", "Continue"])

    def test_focus_and_get_composer_skips_unsupported_text_wrappers_and_fails_closed(self):
        session = desktop_wayland.PureWaylandSession(BINDING)

        class _State:
            def contains(self, s):
                return s in (1, 2, 3)

        class _Node:
            def __init__(self, name, role, *, text_mode="valid", component_mode="valid", children=None):
                self.name = name
                self._role = role
                self._text_mode = text_mode
                self._component_mode = component_mode
                self._children = list(children or [])
                self.childCount = len(self._children)

            def getChildAtIndex(self, i):
                return self._children[i]

            def getRole(self):
                return self._role

            def getState(self):
                return _State()

            def queryText(self):
                if self._text_mode == "not_impl":
                    raise NotImplementedError("AtspiText unsupported")
                if self._text_mode == "none":
                    return None
                if self._text_mode == "bad_len":
                    return SimpleNamespace(characterCount=-1, getText=lambda a, b: "")
                if self._text_mode == "no_gettext":
                    return SimpleNamespace(characterCount=0)
                return SimpleNamespace(characterCount=0, getText=lambda a, b: "")

            def queryComponent(self):
                if self._component_mode == "not_impl":
                    raise NotImplementedError("AtspiComponent unsupported")
                return SimpleNamespace(grabFocus=lambda: True)

        wrapper_not_impl = _Node("Describe your idea", 10, text_mode="not_impl")
        wrapper_none = _Node("Message", 10, text_mode="none")
        wrapper_bad_len = _Node("Ask anything", 10, text_mode="bad_len")
        wrapper_no_gettext = _Node("Chat input", 10, text_mode="no_gettext")
        valid_entry = _Node("What would you like to work on?", 10, text_mode="valid")

        fake_pyatspi = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            ROLE_PUSH_BUTTON=1,
            ROLE_PAGE_TAB=37,
            ROLE_LIST_ITEM=33,
            STATE_SHOWING=1,
            STATE_SENSITIVE=2,
            STATE_EDITABLE=3,
            Registry=SimpleNamespace(
                getDesktop=lambda _idx: _Node(
                    "desktop",
                    0,
                    children=[
                        _Node(
                            "Painted Wolf Code",
                            0,
                            children=[wrapper_not_impl, wrapper_none, wrapper_bad_len, wrapper_no_gettext, valid_entry],
                        )
                    ],
                )
            ),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            found = session.focus_and_get_composer()
        self.assertIs(found, valid_entry)

        # Fail closed when ONLY unsupported text wrappers exist
        fake_pyatspi.Registry = SimpleNamespace(
            getDesktop=lambda _idx: _Node(
                "desktop",
                0,
                children=[
                    _Node(
                        "Painted Wolf Code",
                        0,
                        children=[wrapper_not_impl, wrapper_none, wrapper_bad_len, wrapper_no_gettext],
                    )
                ],
            )
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            with self.assertRaises(desktop_wayland.CaseFailed):
                session.focus_and_get_composer()

        # Fail closed with CaseFailed when queryComponent() raises NotImplementedError
        bad_comp_entry = _Node("Describe your idea", 10, text_mode="valid", component_mode="not_impl")
        fake_pyatspi.Registry = SimpleNamespace(
            getDesktop=lambda _idx: _Node(
                "desktop",
                0,
                children=[_Node("Painted Wolf Code", 0, children=[bad_comp_entry])],
            )
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            with self.assertRaises(desktop_wayland.CaseFailed):
                session.focus_and_get_composer()

    def test_focus_and_get_clipboard_target_uses_explicit_provider_dialog_fallback_without_saving(self):
        session = desktop_wayland.PureWaylandSession(BINDING)
        session._owned_app_pids = {5151}
        clicked: list[str] = []

        class _State:
            def __init__(self, editable=False):
                self._editable = editable

            def contains(self, s):
                return s in (1, 2) or (self._editable and s == 3)

        class _Node:
            def __init__(self, name, role, editable=False, children=None, pid=None):
                self.name = name
                self._role = role
                self._state = _State(editable)
                self._children = list(children or [])
                self.childCount = len(self._children)
                self._pid = pid

            def get_process_id(self):
                return self._pid

            def getChildAtIndex(self, i):
                return self._children[i]

            def getRole(self):
                return self._role

            def getState(self):
                return self._state

            def queryAction(self):
                node = self

                class _Act:
                    nActions = 1

                    def doAction(self, idx):
                        clicked.append(node.name)
                        return True

                return _Act()

            def queryComponent(self):
                return SimpleNamespace(grabFocus=lambda: True)

            def queryText(self):
                return SimpleNamespace(characterCount=0, getText=lambda a, b: "")

        provider_entry = _Node("Provider name", 10, editable=True)
        foreign_provider_entry = _Node("Provider name", 10, editable=True)

        def get_desktop(_idx):
            foreign_app = _Node("painted-wolf-code", 0, pid=9999, children=[foreign_provider_entry])
            if "Settings" not in clicked:
                owned_app = _Node("painted-wolf-code", 0, pid=5151, children=[_Node("Settings", 1)])
            elif "AI providers" not in clicked:
                owned_app = _Node(
                    "painted-wolf-code",
                    0,
                    pid=5151,
                    children=[_Node("Settings", 1), _Node("AI providers", 33)],
                )
            elif "Add AI provider" not in clicked:
                owned_app = _Node(
                    "painted-wolf-code",
                    0,
                    pid=5151,
                    children=[_Node("Settings", 1), _Node("AI providers", 33), _Node("Add AI provider", 1)],
                )
            else:
                owned_app = _Node(
                    "painted-wolf-code",
                    0,
                    pid=5151,
                    children=[provider_entry, _Node("Save", 1)],
                )
            return _Node("desktop", 0, children=[foreign_app, owned_app])

        fake_pyatspi = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            ROLE_PUSH_BUTTON=1,
            ROLE_PAGE_TAB=37,
            ROLE_LIST_ITEM=33,
            STATE_SHOWING=1,
            STATE_SENSITIVE=2,
            STATE_EDITABLE=3,
            Registry=SimpleNamespace(getDesktop=get_desktop),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(session, "swaymsg_cmd", return_value={"rc": 0}),
            mock.patch.object(desktop_wayland.time, "sleep", return_value=None),
        ):
            found, meta = session.focus_and_get_clipboard_target()
        self.assertIs(found, provider_entry)
        self.assertEqual(meta, {"target_surface": "add-ai-provider-dialog", "target_field": "Provider name"})
        self.assertEqual(clicked, ["Settings", "AI providers", "Add AI provider"])
        self.assertNotIn("Save", clicked)

    def test_execute_pure_wayland_case_isolates_each_call_in_subprocess(self):
        seen_cmds: list[list[str]] = []
        seen_envs: list[dict[str, str]] = []
        seen_sessions: list[bool] = []
        seen_scratch_dirs: list[Path] = []

        class _FakeSubproc:
            pid = 0
            returncode = 0
            stdin = None
            stdout = None
            stderr = None

            def communicate(self, input=None, timeout=None):
                payload = json.dumps({"status": "passed", "observations": {"ok": True}}).encode("utf-8")
                return payload, b""

            def wait(self, timeout=None):
                return 0

        def fake_popen(cmd, **kwargs):
            seen_cmds.append(cmd)
            seen_envs.append(kwargs.get("env", {}))
            seen_sessions.append(bool(kwargs.get("start_new_session")))
            idx = cmd.index("--scratch-dir")
            sdir = Path(cmd[idx + 1])
            seen_scratch_dirs.append(sdir)
            # A pid_t and uid_t can each contribute ten decimal digits to Sway's socket name.
            socket_path = sdir / "run" / "sway-ipc.4294967295.2147483647.sock"
            self.assertLess(len(bytes(socket_path)), 108)
            self.assertEqual(sdir.stat().st_mode & 0o777, 0o700)
            (sdir / "sentinel.txt").write_text("alive")
            return _FakeSubproc()

        with tempfile.TemporaryDirectory() as tmp:
            with (
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen),
                mock.patch.object(tempfile, "tempdir", str(Path(tmp) / ("managed-run-" * 8))),
            ):
                Path(tempfile.gettempdir()).mkdir()
                r1 = desktop_wayland.execute_pure_wayland_case(BINDING, "clipboard", "no-xwayland", Path(tmp) / "r1")
                r2 = desktop_wayland.execute_pure_wayland_case(BINDING, "clipboard", "no-xwayland", Path(tmp) / "r2")
        self.assertEqual(r1["status"], "passed")
        self.assertEqual(r2["status"], "passed")
        self.assertEqual(len(seen_cmds), 2)
        self.assertEqual(seen_sessions, [True, True])
        self.assertEqual(seen_cmds[0][1:5], ["-m", "linux_release.installed_cases.desktop_wayland", "--run-case", "--scratch-dir"])
        self.assertNotIn("_PW_PURE_WAYLAND_INPROCESS", seen_envs[0])
        self.assertNotIn("_PW_PURE_WAYLAND_INPROCESS", seen_envs[1])
        self.assertEqual(len(set(seen_scratch_dirs)), 2)
        self.assertTrue(all(not d.exists() for d in seen_scratch_dirs))

    def test_execute_pure_wayland_case_timeout_kills_process_group_and_removes_scratch_dir(self):
        import os
        import subprocess as real_subprocess
        import time as real_time

        real_popen = real_subprocess.Popen
        captured: dict[str, object] = {}

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            pid_file = tmp_path / "grandchild.pid"
            child_script = (
                "import os, subprocess, sys, time\n"
                "from pathlib import Path\n"
                "scratch = Path(sys.argv[1])\n"
                "pid_file = Path(sys.argv[2])\n"
                "(scratch / 'sentinel.txt').write_text('owned-scratch')\n"
                "gc = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(60)'])\n"
                "pid_file.write_text(str(gc.pid))\n"
                "time.sleep(60)\n"
            )

            def spawn_hanging_child(cmd, **kwargs):
                idx = cmd.index("--scratch-dir")
                scratch_dir = Path(cmd[idx + 1])
                captured["scratch_dir"] = scratch_dir
                captured["start_new_session"] = kwargs.get("start_new_session")
                proc = real_popen(
                    [sys.executable, "-c", child_script, str(scratch_dir), str(pid_file)],
                    stdin=kwargs.get("stdin"),
                    stdout=kwargs.get("stdout"),
                    stderr=kwargs.get("stderr"),
                    env=kwargs.get("env"),
                    start_new_session=bool(kwargs.get("start_new_session")),
                )
                captured["child_pid"] = proc.pid
                for _ in range(100):
                    if pid_file.exists() and (scratch_dir / "sentinel.txt").exists():
                        break
                    real_time.sleep(0.02)
                return proc

            outer_dbus = "unix:path=/tmp/outer-timeout-bus"
            outer_atspi = "unix:path=/tmp/outer-timeout-atspi"
            with mock.patch.dict(
                os.environ,
                {"DBUS_SESSION_BUS_ADDRESS": outer_dbus, "AT_SPI_BUS_ADDRESS": outer_atspi},
                clear=False,
            ):
                with (
                    mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                    mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=spawn_hanging_child),
                ):
                    result = desktop_wayland.execute_pure_wayland_case(
                        BINDING,
                        "clipboard",
                        "no-xwayland",
                        tmp_path / "out",
                        subprocess_timeout=0.4,
                    )
                self.assertEqual(os.environ.get("DBUS_SESSION_BUS_ADDRESS"), outer_dbus)
                self.assertEqual(os.environ.get("AT_SPI_BUS_ADDRESS"), outer_atspi)

            self.assertEqual(result["status"], "failed")
            self.assertTrue(captured.get("start_new_session"))
            scratch_dir = captured["scratch_dir"]
            assert isinstance(scratch_dir, Path)
            self.assertFalse(scratch_dir.exists())
            self.assertTrue(pid_file.exists(), "child did not spawn grandchild before timeout")
            child_pid = int(captured["child_pid"])
            grandchild_pid = int(pid_file.read_text().strip())

            for pid in (child_pid, grandchild_pid):
                dead = False
                for _ in range(40):
                    try:
                        os.kill(pid, 0)
                    except ProcessLookupError:
                        dead = True
                        break
                    real_time.sleep(0.05)
                self.assertTrue(dead, f"process {pid} survived timeout cleanup")

    def test_execute_pure_wayland_case_handles_subprocess_failures_and_doc_unmount(self):
        import io

        with tempfile.TemporaryDirectory() as tmp:
            root1 = Path(tmp) / "out1"
            root2 = Path(tmp) / "out2"
            root3 = Path(tmp) / "out3"

            # Subprocess spawn OSError fails closed with retained failure
            with (
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=OSError("spawn-boom")),
            ):
                res_err = desktop_wayland.execute_pure_wayland_case(BINDING, "clipboard", "no-xwayland", root1)
            self.assertEqual(res_err["status"], "failed")
            self.assertEqual(
                json.loads((root1 / "clipboard" / "no-xwayland" / "execution.json").read_text())["observations"]["error_type"],
                "OSError",
            )

            # Non-zero exit code + doc_mount unmount cleanup
            umount_calls: list[list[str]] = []

            def fake_popen_rc(cmd, **kwargs):
                idx = cmd.index("--scratch-dir")
                doc_dir = Path(cmd[idx + 1]) / "run" / "doc"
                doc_dir.mkdir(parents=True, exist_ok=True)
                proc = mock.MagicMock()
                proc.pid = 0
                proc.communicate.return_value = (b"", b"stderr-detail")
                proc.returncode = 1
                proc.stdin = io.BytesIO()
                proc.stdout = io.BytesIO()
                proc.stderr = io.BytesIO()
                return proc

            with (
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/fusermount3"),
                mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen_rc),
                mock.patch.object(
                    desktop_wayland.subprocess,
                    "run",
                    side_effect=lambda cmd, **kw: umount_calls.append(list(cmd)),
                ),
            ):
                res_rc = desktop_wayland.execute_pure_wayland_case(BINDING, "clipboard", "no-xwayland", root2)
            self.assertEqual(res_rc["status"], "failed")
            obs_rc = json.loads((root2 / "clipboard" / "no-xwayland" / "execution.json").read_text())["observations"]
            self.assertEqual(obs_rc["error_type"], "SubprocessFailed")
            self.assertIn("stderr-detail", obs_rc["stderr_tail"])
            self.assertTrue(any(c and c[0] == "fusermount3" for c in umount_calls))

            # Invalid JSON stdout fails closed
            def fake_popen_bad_json(cmd, **kwargs):
                proc = mock.MagicMock()
                proc.pid = 0
                proc.communicate.return_value = (b"not-json", b"bad-out")
                proc.returncode = 0
                proc.stdin = None
                proc.stdout = None
                proc.stderr = None
                return proc

            with (
                mock.patch.object(desktop_wayland.shutil, "which", return_value="/usr/bin/tool"),
                mock.patch.object(desktop_wayland.subprocess, "Popen", side_effect=fake_popen_bad_json),
            ):
                res_json = desktop_wayland.execute_pure_wayland_case(BINDING, "clipboard", "no-xwayland", root3)
            self.assertEqual(res_json["status"], "failed")
            self.assertEqual(
                json.loads((root3 / "clipboard" / "no-xwayland" / "execution.json").read_text())["observations"]["reason"],
                "pure-wayland-subprocess-invalid-json",
            )

    def test_main_cli_entry_validates_args_and_serializes_case_result(self):
        import io
        import sys

        self.assertEqual(desktop_wayland._main([]), 2)
        self.assertEqual(desktop_wayland._main(["--run-case", "--unexpected"]), 2)

        with tempfile.TemporaryDirectory() as tmp:
            req = {
                "binding": BINDING,
                "capability": "clipboard",
                "case": "no-xwayland",
                "root": str(Path(tmp) / "out"),
            }
            fake_stdin = SimpleNamespace(buffer=io.BytesIO(json.dumps(req).encode("utf-8")))
            fake_stdout = io.StringIO()
            captured: dict[str, object] = {}

            def fake_inprocess(binding, capability, case, root, *, scratch_dir=None):
                captured["scratch_dir"] = scratch_dir
                return {"status": "passed", "case": case}

            with (
                mock.patch.object(sys, "stdin", fake_stdin),
                mock.patch.object(sys, "stdout", fake_stdout),
                mock.patch.object(desktop_wayland, "_execute_pure_wayland_case_inprocess", side_effect=fake_inprocess),
            ):
                rc = desktop_wayland._main(["--run-case", "--scratch-dir", str(Path(tmp) / "scratch")])
            self.assertEqual(rc, 0)
            self.assertEqual(captured["scratch_dir"], Path(tmp) / "scratch")
            self.assertEqual(json.loads(fake_stdout.getvalue()), {"status": "passed", "case": "no-xwayland"})
