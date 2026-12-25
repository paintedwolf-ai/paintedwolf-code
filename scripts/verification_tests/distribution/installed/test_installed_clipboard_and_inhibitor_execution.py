"""Unit and broken-app negative-control tests for clipboard and inhibitor drivers."""
from __future__ import annotations

import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_clipboard, logind_context, security
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"kind": "deb", "arch": "x86_64", "version": "1.1.0"},
    "package_kind": "deb",
    "arch": "x86_64",
    "version": "1.1.0",
    "desktop_bin": "/usr/bin/paintedwolf-code",
    "pw_bin": "/usr/bin/pw",
}


class _FakeState:
    def __init__(self, editable: bool = True):
        self.editable = editable

    def contains(self, state_id: int) -> bool:
        return self.editable and state_id == 99


class _FakeText:
    def __init__(self, getter):
        self._getter = getter

    @property
    def characterCount(self) -> int:
        return len(self._getter())

    def getText(self, start: int, end: int) -> str:
        return self._getter()[start:end]


class _FakeComponent:
    def __init__(self, focus_ok: bool = True):
        self.focus_ok = focus_ok
        self.focus_calls = 0

    def grabFocus(self) -> bool:
        self.focus_calls += 1
        return self.focus_ok


class _FakeAction:
    def __init__(self, on_click=None, *, n_actions: int = 1, error: Exception | None = None):
        self._on_click = on_click
        self.nActions = n_actions
        self._error = error

    def doAction(self, index: int) -> bool:
        if self._error is not None:
            raise self._error
        if self._on_click is not None:
            return bool(self._on_click(index))
        return True


class _FakeComposerNode:
    def __init__(
        self,
        *,
        name: str = "Message composer",
        role: int = 10,
        editable: bool = True,
        focus_ok: bool = True,
        text_getter=None,
        visible: bool = True,
        action: _FakeAction | None = None,
    ):
        self.name = name
        self.visible = visible
        self._role = role
        self._state = _FakeState(editable=editable)
        self._component = _FakeComponent(focus_ok=focus_ok)
        self._text = _FakeText(text_getter or (lambda: ""))
        self._action = action

    def getState(self):
        return self._state

    def getRole(self) -> int:
        return self._role

    def queryComponent(self):
        return self._component

    def queryText(self):
        return self._text

    def queryAction(self):
        if self._action is None:
            raise RuntimeError("no action interface")
        return self._action


class _FakeApp:
    def __init__(
        self,
        *,
        health_status: int = 200,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        self.health_status = health_status
        self.process = SimpleNamespace(poll=lambda: None)
        self.observations = {
            "session": {"display": ":99", "xdg_runtime_dir": "/run/user/1000"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def request(self, method: str, path: str) -> dict:
        if method == "GET" and path == "/health":
            return {"status": self.health_status}
        raise AssertionError(f"unexpected request {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeDesktopUI:
    def __init__(self, app, nodes: list[_FakeComposerNode]):
        self.app = app
        self.nodes = nodes
        self.api = SimpleNamespace(
            ROLE_PUSH_BUTTON=1,
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            STATE_EDITABLE=99,
        )

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def click(self, label: str) -> None:
        raise CaseUnavailable(f"button-{label}-absent")

    def visible(self, node) -> bool:
        return bool(getattr(node, "visible", True))

    def windows(self, deadline: float):
        return [({"pid": 4242, "window_id": "0x123"}, "window")]

    def descendants(self, window, deadline: float):
        return list(self.nodes)


class ClipboardDriverTests(unittest.TestCase):
    def _run_clipboard(
        self,
        *,
        app: _FakeApp,
        composer: _FakeComposerNode,
        receive_paste: bool = True,
        atspi_exposes_text: bool = True,
        xclip_path: str | None = "/usr/bin/xclip",
        xdotool_path: str | None = "/usr/bin/xdotool",
        image_paste_side_effect=None,
    ) -> dict:
        clipboard_buf = {"text": ""}
        pasted_buf = {"text": ""}

        if receive_paste and atspi_exposes_text:
            composer._text = _FakeText(lambda: pasted_buf["text"])

        def fake_which(name: str):
            return {"xclip": xclip_path, "xdotool": xdotool_path}.get(name)

        def fake_set_clip(text: str, env: dict, xclip_bin: str) -> None:
            clipboard_buf["text"] = text

        def fake_read_clip(env: dict, xclip_bin: str) -> str:
            return clipboard_buf["text"]

        def fake_paste(
            env: dict,
            xdotool_bin: str,
            *,
            window_id: str | None = None,
            pids: list[int] | None = None,
            focus_callback=None,
            click_point=None,
            geometry_callback=None,
            focus_state_callback=None,
        ) -> str | None:
            if focus_callback is not None:
                focus_callback()
            if geometry_callback is not None:
                geometry_callback()
            if focus_state_callback is not None:
                focus_state_callback()
            if receive_paste:
                pasted_buf["text"] = clipboard_buf["text"]
            return window_id

        def fake_subproc_run(cmd, **kwargs):
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x123\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if len(cmd) >= 4 and cmd[1] == "key" and cmd[-1] == "ctrl+c" and pasted_buf["text"]:
                clipboard_buf["text"] = pasted_buf["text"]
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(desktop_clipboard.shutil, "which", side_effect=fake_which),
                mock.patch.object(desktop_clipboard, "InstalledApp", return_value=app),
                mock.patch.object(
                    desktop_clipboard,
                    "session_environment",
                    return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"},
                ),
                mock.patch.object(desktop_clipboard, "interactive_window", return_value={"window": "0x123"}),
                mock.patch.object(
                    desktop_clipboard,
                    "DesktopUI",
                    side_effect=lambda a: _FakeDesktopUI(a, [composer]),
                ),
                mock.patch.object(desktop_clipboard, "_set_x11_clipboard", side_effect=fake_set_clip),
                mock.patch.object(desktop_clipboard, "_read_x11_clipboard", side_effect=fake_read_clip),
                mock.patch.object(desktop_clipboard, "_send_paste_keystroke", side_effect=fake_paste),
                mock.patch.object(
                    desktop_clipboard,
                    "verify_image_clipboard_paste",
                    side_effect=image_paste_side_effect
                    or (
                        lambda _ui, _env, _xclip, send_paste: {
                            "baseline_image_chip_present": False,
                            "negative_control_corrupt_png_rejected": True,
                            "clipboard_png_readback_matched": True,
                            "image_paste_target_window_id": send_paste(),
                            "image_chip_observed": True,
                            "chip_removed_after_click": True,
                        }
                    ),
                ),
                mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
                mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_subproc_run),
                mock.patch.object(desktop_clipboard.time, "sleep", return_value=None),
            ):
                result = desktop_clipboard.execute_text_and_image_clipboard(BINDING, root)
                doc = json.loads(
                    (root / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text()
                )
                return {**result, "observations": doc["observations"]}

    def test_text_and_image_paste_observed_in_composer_returns_passed(self):
        app = _FakeApp()
        composer = _FakeComposerNode()
        result = self._run_clipboard(app=app, composer=composer, receive_paste=True)
        self.assertEqual(result["status"], "passed")
        obs = result["observations"]
        self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "passed")
        self.assertEqual(obs["sub_assertions"]["image_clipboard_paste"], "passed")
        self.assertIs(obs["marker_observed_in_composer_atspi"], True)
        self.assertIs(obs["composer_focused"], True)
        self.assertEqual(obs["composer"]["pid"], 4242)
        self.assertTrue(app.stopped)

    def test_image_paste_case_failed_marks_image_sub_assertion_failed(self):
        app = _FakeApp()
        composer = _FakeComposerNode()
        result = self._run_clipboard(
            app=app,
            composer=composer,
            receive_paste=True,
            image_paste_side_effect=CaseFailed(
                "installed app composer did not attach pasted X11 CLIPBOARD PNG"
            ),
        )
        self.assertEqual(result["status"], "failed")
        obs = result["observations"]
        self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "passed")
        self.assertEqual(obs["sub_assertions"]["image_clipboard_paste"], "failed")
        self.assertEqual(obs["error_type"], "CaseFailed")

    def test_broken_app_missing_pasted_marker_in_composer_fails_closed(self):
        app = _FakeApp()
        composer = _FakeComposerNode(text_getter=lambda: "")
        # Advance monotonic clock cleanly past the 5s paste wait after onboarding + composer lookup.
        ticks = iter([0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 10.0, 10.1, 20.0])
        with mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: next(ticks, 100.0)):
            result = self._run_clipboard(app=app, composer=composer, receive_paste=False)
        self.assertEqual(result["status"], "failed")
        obs = result["observations"]
        self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "failed")
        self.assertIs(obs["marker_observed_in_composer_atspi"], False)
        self.assertEqual(obs["error_type"], "CaseFailed")

    def test_broken_app_refusing_composer_focus_fails_closed(self):
        app = _FakeApp()
        composer = _FakeComposerNode(focus_ok=False)
        result = self._run_clipboard(app=app, composer=composer, receive_paste=True)
        self.assertEqual(result["status"], "failed")
        self.assertIs(result["observations"]["composer_focused"], False)
        self.assertEqual(result["observations"]["error_type"], "CaseFailed")

    def test_broken_app_unhealthy_engine_fails_closed(self):
        app = _FakeApp(health_status=500)
        composer = _FakeComposerNode()
        result = self._run_clipboard(app=app, composer=composer, receive_paste=True)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(result["observations"]["engine_health"], 500)

    def test_incomplete_capture_fails_closed(self):
        app = _FakeApp(capture_complete=False)
        composer = _FakeComposerNode()
        result = self._run_clipboard(app=app, composer=composer, receive_paste=True)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(
            result["observations"]["reason"],
            "installed-app-capture-incomplete-or-output-limit",
        )

    def test_missing_clipboard_tools_reports_unverified(self):
        app = _FakeApp()
        composer = _FakeComposerNode()
        result = self._run_clipboard(app=app, composer=composer, xclip_path=None)
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(
            result["observations"]["reason"],
            "installed-desktop-clipboard-tools-unavailable",
        )
        self.assertIs(result["observations"]["xclip_present"], False)

    def test_text_paste_observed_via_sentinel_app_copy_readback_when_atspi_empty(self):
        app = _FakeApp()
        composer = _FakeComposerNode(text_getter=lambda: "")
        ticks = iter([0.0] * 8 + [10.0, 10.1, 10.2, 20.0])
        with mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: next(ticks, 100.0)):
            result = self._run_clipboard(
                app=app, composer=composer, receive_paste=True, atspi_exposes_text=False
            )
        self.assertEqual(result["status"], "passed")
        obs = result["observations"]
        self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "passed")
        self.assertEqual(obs["sub_assertions"]["image_clipboard_paste"], "passed")
        self.assertEqual(obs["observation_channel"], "app_copy_readback")
        self.assertIs(obs["marker_observed_in_composer_atspi"], False)

    def test_send_paste_activates_then_focuses_clicks_and_pastes_and_reads_xclip(self):
        events: list[str] = []

        def fake_run(cmd, **kwargs):
            if cmd[0] == "/usr/bin/xclip":
                return SimpleNamespace(returncode=0, stdout=b"hello", stderr=b"")
            events.append(" ".join(cmd[1:]))
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no wm")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no wm")
            if cmd[1] == "getwindowfocus":
                return SimpleNamespace(returncode=0, stdout=b"0x123\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
        ):
            self.assertEqual(desktop_clipboard._read_x11_clipboard({"DISPLAY": ":99"}, "/usr/bin/xclip"), "hello")
            wid = desktop_clipboard._send_paste_keystroke(
                {"DISPLAY": ":99"},
                "/usr/bin/xdotool",
                window_id="0x123",
                focus_callback=lambda: events.append("grabFocus"),
                click_point=(320, 240),
            )
        self.assertEqual(wid, "0x123")
        self.assertEqual(
            events,
            [
                "windowactivate --sync 0x123",
                "windowfocus --sync 0x123",
                "getactivewindow",
                "getwindowfocus",
                "grabFocus",
                "getwindowgeometry --shell 0x123",
                "mousemove 320 240 click 1",
                "getactivewindow",
                "getwindowfocus",
                "key --clearmodifiers ctrl+v",
            ],
        )

        with mock.patch.object(
            desktop_clipboard.subprocess,
            "run",
            return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"err"),
        ):
            self.assertEqual(desktop_clipboard._read_x11_clipboard({}, "/usr/bin/xclip"), "")

        ui = _FakeDesktopUI(_FakeApp(), [])
        comp = SimpleNamespace(getExtents=lambda coord: SimpleNamespace(x=100, y=200, width=80, height=40))
        node = SimpleNamespace(queryComponent=lambda: comp)
        self.assertEqual(desktop_clipboard._composer_center(ui, node), (140, 220))
        self.assertIsNone(desktop_clipboard._composer_center(ui, SimpleNamespace()))

    def test_desktop_dispatcher_routes_clipboard_case(self):
        sentinel = {"status": "unverified", "case": "text-and-image-clipboard"}
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(
                desktop,
                "execute_text_and_image_clipboard",
                return_value=sentinel,
            ) as mocked:
                out = desktop.execute(BINDING, "clipboard", "text-and-image-clipboard", Path(tmp))
        self.assertEqual(out, sentinel)
        mocked.assert_called_once()

    def test_set_x11_clipboard_never_passes_stderr_pipe_to_xclip(self):
        captured: dict = {}

        class _FakeProc:
            def __init__(self, args, **kwargs):
                captured["args"] = args
                captured["kwargs"] = kwargs
                self.stdin = io.BytesIO()
                self.killed = False

            def wait(self, timeout=None):
                captured["stdin_closed"] = self.stdin.closed
                captured["wait_timeout"] = timeout
                return 0

            def kill(self):
                self.killed = True

        with mock.patch.object(desktop_clipboard.subprocess, "Popen", side_effect=_FakeProc):
            desktop_clipboard._set_x11_clipboard("hello-marker", {"DISPLAY": ":99"}, "/usr/bin/xclip")

        self.assertEqual(captured["args"], ["/usr/bin/xclip", "-selection", "clipboard", "-i"])
        self.assertNotEqual(captured["kwargs"]["stderr"], subprocess.PIPE)
        self.assertEqual(captured["kwargs"]["stdout"], subprocess.DEVNULL)
        self.assertTrue(captured["stdin_closed"])
        self.assertEqual(captured["wait_timeout"], 5)

    def test_set_x11_clipboard_reports_nonzero_and_timeout_as_unavailable(self):
        class _FailingProc:
            def __init__(self, args, **kwargs):
                self.stdin = io.BytesIO()
                kwargs["stderr"].write(b"Error: Can't open display: :99\n")

            def wait(self, timeout=None):
                return 1

        with mock.patch.object(desktop_clipboard.subprocess, "Popen", side_effect=_FailingProc):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._set_x11_clipboard("x", {"DISPLAY": ":99"}, "/usr/bin/xclip")
        self.assertIn("xclip-clipboard-write-failed: rc=1", str(ctx.exception))
        self.assertIn("Can't open display", str(ctx.exception))

        killed = {"called": False}

        class _TimeoutProc:
            def __init__(self, args, **kwargs):
                self.stdin = io.BytesIO()
                self._waits = 0

            def wait(self, timeout=None):
                self._waits += 1
                if self._waits == 1:
                    raise subprocess.TimeoutExpired("xclip", timeout or 5)
                return -9

            def kill(self):
                killed["called"] = True

        with mock.patch.object(desktop_clipboard.subprocess, "Popen", side_effect=_TimeoutProc):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._set_x11_clipboard("x", {"DISPLAY": ":99"}, "/usr/bin/xclip")
        self.assertIn("xclip-clipboard-write-timed-out", str(ctx.exception))
        self.assertTrue(killed["called"])

    def test_send_paste_keystroke_resolves_and_activates_installed_window(self):
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x420001\n", stderr=b"")
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no EWMH WM")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no EWMH WM")
            if cmd[1] == "getwindowfocus":
                return SimpleNamespace(returncode=0, stdout=b"0x420001\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
        ):
            wid = desktop_clipboard._send_paste_keystroke(
                {"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242]
            )

        self.assertEqual(wid, "0x420001")
        self.assertEqual(
            calls,
            [
                ["/usr/bin/xdotool", "search", "--onlyvisible", "--pid", "4242"],
                ["/usr/bin/xdotool", "windowactivate", "--sync", "0x420001"],
                ["/usr/bin/xdotool", "windowfocus", "--sync", "0x420001"],
                ["/usr/bin/xdotool", "getactivewindow"],
                ["/usr/bin/xdotool", "getwindowfocus"],
                ["/usr/bin/xdotool", "getactivewindow"],
                ["/usr/bin/xdotool", "getwindowfocus"],
                ["/usr/bin/xdotool", "key", "--clearmodifiers", "ctrl+v"],
            ],
        )

    def test_activate_x11_window_falls_back_to_windowfocus_when_windowactivate_exits_zero_without_focus(self):
        calls: list[list[str]] = []
        focused = {"done": False}

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "windowfocus":
                focused["done"] = True
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "getactivewindow":
                wid = b"0x420001\n" if focused["done"] else b"0x999999\n"
                return SimpleNamespace(returncode=0, stdout=wid, stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run):
            wid = desktop_clipboard._activate_x11_window(
                {"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x420001"
            )

        self.assertEqual(wid, "0x420001")
        self.assertEqual(
            calls,
            [
                ["/usr/bin/xdotool", "windowactivate", "--sync", "0x420001"],
                ["/usr/bin/xdotool", "getactivewindow"],
                ["/usr/bin/xdotool", "windowfocus", "--sync", "0x420001"],
                ["/usr/bin/xdotool", "getactivewindow"],
            ],
        )

    def test_activate_x11_window_fails_closed_when_foreign_window_remains_active_after_windowfocus(self):
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[1] in ("windowactivate", "windowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x999999\n", stderr=b"")
            if cmd[1] == "getwindowfocus":
                # Even if windowfocus moved X11 input focus to the owned window while
                # EWMH _NET_ACTIVE_WINDOW stayed on a stale foreign window, we must fail closed.
                return SimpleNamespace(returncode=0, stdout=b"0x420001\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(
                desktop_clipboard,
                "_x11_window_local_client_pid",
                side_effect=lambda _env, wid: 4242 if int(wid, 0) == 0x420001 else 9999,
            ),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._activate_x11_window(
                    {"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x420001", pids=[4242]
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertEqual(
            calls,
            [
                ["/usr/bin/xdotool", "windowactivate", "--sync", "0x420001"],
                ["/usr/bin/xdotool", "getactivewindow"],
                ["/usr/bin/xdotool", "windowfocus", "--sync", "0x420001"],
                ["/usr/bin/xdotool", "getactivewindow"],
            ],
        )

    def test_activate_x11_window_fallback_windowfocus_nonzero_after_zero_activate_fails_closed(self):
        def fake_run(cmd, **kwargs):
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "windowfocus":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"focus denied")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x999999\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._activate_x11_window(
                    {"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x420001", pids=[4242]
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")

    def test_activate_x11_window_dismisses_gnome_overview_before_windowactivate(self):
        calls: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            calls.append(list(cmd))
            if cmd[0] == "/usr/bin/xdotool" and cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x555\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        env = {"DISPLAY": ":99", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}
        with (
            mock.patch.object(desktop_clipboard._x11_ownership.shutil, "which", return_value="/usr/bin/gdbus"),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
        ):
            wid = desktop_clipboard._activate_x11_window(env, "/usr/bin/xdotool", window_id="0x555")
        self.assertEqual(wid, "0x555")
        self.assertEqual(calls[0][0], "/usr/bin/gdbus")
        self.assertIn("OverviewActive", calls[0])
        self.assertIn("<false>", calls[0])
        self.assertEqual(calls[1], ["/usr/bin/xdotool", "windowactivate", "--sync", "0x555"])

    def test_clipboard_missing_component_without_valid_geometry_returns_unverified_without_passing_paste(self):
        class _NoComponentNode:
            name = "Describe your idea"

            def getRole(self):
                return 79

            def queryText(self):
                raise NotImplementedError()

            def queryComponent(self):
                raise NotImplementedError()

        class _ZeroExtentsNoFocusNode:
            name = "Describe your idea"

            def getRole(self):
                return 79

            def queryText(self):
                raise NotImplementedError()

            def queryComponent(self):
                return SimpleNamespace(
                    grabFocus=mock.Mock(side_effect=NotImplementedError()),
                    getExtents=lambda _coord: SimpleNamespace(x=0, y=0, width=0, height=0),
                )

        for label, composer in (
            ("missing_component", _NoComponentNode()),
            ("zero_extents_without_focus", _ZeroExtentsNoFocusNode()),
        ):
            with self.subTest(label=label):
                self.assertEqual(desktop_clipboard._read_atspi_text(composer), "")
                self.assertIsNone(desktop_clipboard._focus_composer(composer))

                app = _FakeApp()
                fake_ui = mock.MagicMock()
                fake_ui.__enter__.return_value = fake_ui
                fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0)

                with (
                    tempfile.TemporaryDirectory() as tmp,
                    mock.patch.object(desktop_clipboard.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                    mock.patch.object(desktop_clipboard, "InstalledApp", return_value=app),
                    mock.patch.object(
                        desktop_clipboard,
                        "session_environment",
                        return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"},
                    ),
                    mock.patch.object(desktop_clipboard, "interactive_window", return_value={"visible": True}),
                    mock.patch.object(desktop_clipboard, "DesktopUI", return_value=fake_ui),
                    mock.patch.object(desktop_clipboard, "_dismiss_onboarding_if_present", return_value=[]),
                    mock.patch.object(
                        desktop_clipboard,
                        "_find_installed_composer",
                        return_value=({"pid": 4242, "window_id": "0x42"}, composer),
                    ),
                    mock.patch.object(desktop_clipboard, "_send_paste_keystroke") as send_paste,
                    mock.patch.object(desktop_clipboard, "_readback_pasted_via_app_copy") as readback,
                ):
                    res = desktop_clipboard.execute_text_and_image_clipboard(BINDING, Path(tmp))
                    obs = json.loads(
                        (Path(tmp) / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text()
                    )["observations"]

                self.assertEqual(res["status"], "unverified")
                self.assertEqual(obs["reason"], "installed-app-composer-component-unavailable")
                self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "not_run")
                self.assertTrue(obs["composer_component_unavailable"])
                send_paste.assert_not_called()
                readback.assert_not_called()

    def test_clipboard_query_text_not_implemented_with_valid_geometry_passes_via_app_copy_readback(self):
        class _NoTextGeometryNode:
            name = "Describe your idea"

            def getRole(self):
                return 79

            def getState(self):
                return SimpleNamespace(contains=lambda state_id: state_id in (99, 100))

            def queryText(self):
                raise NotImplementedError()

            def queryComponent(self):
                return SimpleNamespace(
                    grabFocus=mock.Mock(side_effect=NotImplementedError()),
                    getExtents=lambda _coord: SimpleNamespace(x=100, y=200, width=400, height=60),
                )

        composer = _NoTextGeometryNode()
        app = _FakeApp()
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=100)

        clipboard_buf = {"text": ""}
        pasted_buf = {"text": ""}
        xdotool_cmds: list[list[str]] = []

        def fake_set(text, _env, _xclip):
            clipboard_buf["text"] = text

        def fake_read(_env, _xclip):
            return clipboard_buf["text"]

        def fake_paste(_env, _xdotool, *, click_point=None, **_kwargs):
            self.assertEqual(click_point, (300, 230))
            pasted_buf["text"] = clipboard_buf["text"]
            return "0x42"

        def fake_subproc_run(cmd, **_kwargs):
            xdotool_cmds.append(cmd)
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if len(cmd) >= 4 and cmd[1] == "key" and cmd[-1] == "ctrl+c":
                clipboard_buf["text"] = pasted_buf["text"]
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        ticks = iter([0.0, 0.5, 3.0, 3.1, 3.2, 10.0])
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(desktop_clipboard.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(desktop_clipboard, "InstalledApp", return_value=app),
            mock.patch.object(
                desktop_clipboard,
                "session_environment",
                return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"},
            ),
            mock.patch.object(desktop_clipboard, "interactive_window", return_value={"visible": True}),
            mock.patch.object(desktop_clipboard, "DesktopUI", return_value=fake_ui),
            mock.patch.object(desktop_clipboard, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(
                desktop_clipboard,
                "_find_installed_composer",
                return_value=({"pid": 4242, "window_id": "0x42"}, composer),
            ),
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard", side_effect=fake_set),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", side_effect=fake_read),
            mock.patch.object(desktop_clipboard, "_send_paste_keystroke", side_effect=fake_paste),
            mock.patch.object(
                desktop_clipboard,
                "verify_image_clipboard_paste",
                return_value={
                    "baseline_image_chip_present": False,
                    "negative_control_corrupt_png_rejected": True,
                    "clipboard_png_readback_matched": True,
                    "image_chip_observed": True,
                    "chip_removed_after_click": True,
                },
            ),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_subproc_run),
            mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
            mock.patch.object(desktop_clipboard.time, "sleep", return_value=None),
        ):
            res = desktop_clipboard.execute_text_and_image_clipboard(BINDING, Path(tmp))
            obs = json.loads(
                (Path(tmp) / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text()
            )["observations"]

        self.assertEqual(res["status"], "passed")
        self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "passed")
        self.assertEqual(obs["sub_assertions"]["image_clipboard_paste"], "passed")
        self.assertEqual(obs["observation_channel"], "app_copy_readback")
        self.assertEqual(obs["composer_center"], {"x": 300, "y": 230})
        self.assertIn(
            ["/usr/bin/xdotool", "mousemove", "300", "230", "click", "1"],
            xdotool_cmds,
        )

    def test_clipboard_explicit_focus_refusal_and_unexpected_atspi_errors_fail_closed(self):
        key_cmds: list[list[str]] = []

        def ok_x11_run(cmd, **_kwargs):
            if len(cmd) >= 2 and cmd[1] == "key":
                key_cmds.append(cmd)
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=ok_x11_run):
            with self.assertRaises(CaseFailed):
                desktop_clipboard._send_paste_keystroke(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    window_id="0x42",
                    focus_callback=lambda: False,
                    click_point=(100, 100),
                )
            with self.assertRaises(CaseFailed):
                desktop_clipboard._send_paste_keystroke(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    window_id="0x42",
                    focus_callback=lambda: True,
                    focus_state_callback=lambda: False,
                )
        self.assertEqual(key_cmds, [])

        refusing_readback_node = _FakeComposerNode(focus_ok=False)
        with (
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", side_effect=lambda _e, _x: "pw-clipboard-sentinel-x"),
            mock.patch.object(desktop_clipboard.secrets, "token_hex", return_value="x"),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=ok_x11_run),
        ):
            with self.assertRaises(CaseFailed):
                desktop_clipboard._readback_pasted_via_app_copy(
                    refusing_readback_node,
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "marker",
                    window_id="0x42",
                )
        self.assertEqual(key_cmds, [])

        ui = _FakeDesktopUI(_FakeApp(), [])
        broken_comp_node = SimpleNamespace(queryComponent=mock.Mock(side_effect=RuntimeError("dbus broken")))
        with self.assertRaises(CaseFailed):
            desktop_clipboard._focus_composer(broken_comp_node)
        with self.assertRaises(CaseFailed):
            desktop_clipboard._composer_center(ui, broken_comp_node)

        broken_grab_node = SimpleNamespace(
            queryComponent=lambda: SimpleNamespace(grabFocus=mock.Mock(side_effect=RuntimeError("focus crashed")))
        )
        with self.assertRaises(CaseFailed):
            desktop_clipboard._focus_composer(broken_grab_node)

        broken_text_node = SimpleNamespace(queryText=mock.Mock(side_effect=RuntimeError("text crashed")))
        with self.assertRaises(CaseFailed):
            desktop_clipboard._read_atspi_text(broken_text_node)

    def test_clipboard_failed_or_lost_x11_activation_with_unavailable_atspi_sends_zero_global_input(self):
        class _GeometryOnlyNoStateNode:
            name = "Describe your idea"

            def getRole(self):
                return 79

            def getState(self):
                raise NotImplementedError()

            def queryText(self):
                raise NotImplementedError()

            def queryComponent(self):
                return SimpleNamespace(
                    grabFocus=mock.Mock(side_effect=NotImplementedError()),
                    getExtents=lambda _coord: SimpleNamespace(x=100, y=200, width=400, height=60),
                )

        for label, mode, expected_reason in (
            ("both_activation_calls_fail", "activate_fail", "installed-app-x11-window-activation-failed"),
            ("other_window_is_active", "wrong_active", "installed-app-x11-window-not-active"),
            ("conflicting_window_coordinates", "duplicate", "installed-app-x11-window-geometry-invalid"),
            ("geometry_outside_owned_window", "outside_window", "installed-app-composer-geometry-outside-window"),
        ):
            with self.subTest(label=label):
                composer = _GeometryOnlyNoStateNode()
                app = _FakeApp()
                fake_ui = mock.MagicMock()
                fake_ui.__enter__.return_value = fake_ui
                fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0)
                dispatched_input: list[list[str]] = []

                def fake_subproc_run(cmd, **_kwargs):
                    if len(cmd) >= 2 and cmd[1] in ("key", "mousemove"):
                        dispatched_input.append(cmd)
                    if mode == "activate_fail" and cmd[1] in ("windowactivate", "windowfocus"):
                        return SimpleNamespace(returncode=1, stdout=b"", stderr=b"failed")
                    if cmd[1] in ("getactivewindow", "getwindowfocus"):
                        wid = b"0x999\n" if mode == "wrong_active" else b"0x42\n"
                        return SimpleNamespace(returncode=0, stdout=wid, stderr=b"")
                    if cmd[1] == "getwindowgeometry":
                        # When mode == outside_window, window ends at x=200 while composer center is x=300.
                        geo = b"X=0\nY=0\nWIDTH=200\nHEIGHT=200\n" if mode == "outside_window" else b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n"
                        if mode == "duplicate":
                            geo = b"X=1000\n" + geo
                        return SimpleNamespace(returncode=0, stdout=geo, stderr=b"")
                    return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

                with (
                    tempfile.TemporaryDirectory() as tmp,
                    mock.patch.object(desktop_clipboard.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                    mock.patch.object(desktop_clipboard, "InstalledApp", return_value=app),
                    mock.patch.object(desktop_clipboard, "session_environment", return_value={"DISPLAY": ":99"}),
                    mock.patch.object(desktop_clipboard, "interactive_window", return_value={"visible": True}),
                    mock.patch.object(desktop_clipboard, "DesktopUI", return_value=fake_ui),
                    mock.patch.object(desktop_clipboard, "_dismiss_onboarding_if_present", return_value=[]),
                    mock.patch.object(
                        desktop_clipboard,
                        "_find_installed_composer",
                        return_value=({"pid": 4242, "window_id": "0x42"}, composer),
                    ),
                    mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
                    mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
                    mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_subproc_run),
                ):
                    res = desktop_clipboard.execute_text_and_image_clipboard(BINDING, Path(tmp))
                    obs = json.loads(
                        (Path(tmp) / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text()
                    )["observations"]

                self.assertEqual(res["status"], "unverified")
                self.assertIn(expected_reason, obs["reason"])
                self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "not_run")
                self.assertEqual(dispatched_input, [])

        # Also verify copy readback itself refuses to click or send Ctrl+A/C when window focus is lost before readback.
        dispatched_readback_input: list[list[str]] = []

        def fake_lost_readback_run(cmd, **_kwargs):
            if len(cmd) >= 2 and cmd[1] in ("key", "mousemove"):
                dispatched_readback_input.append(cmd)
            if cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        fake_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0))
        with (
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", return_value="pw-clipboard-sentinel-x"),
            mock.patch.object(desktop_clipboard.secrets, "token_hex", return_value="x"),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_lost_readback_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._readback_pasted_via_app_copy(
                    _GeometryOnlyNoStateNode(),
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "marker",
                    ui=fake_ui,
                    window_id="0x42",
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertEqual(dispatched_readback_input, [])

    def test_clipboard_post_click_and_post_first_key_focus_loss_stops_before_next_global_key(self):
        # 1) Initial activation succeeds, geometry click runs, then active window changes before ctrl+v.
        paste_events: list[str] = []
        active_wid = {"wid": b"0x42\n"}

        def fake_paste_run(cmd, **_kwargs):
            paste_events.append(" ".join(cmd[1:]))
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=active_wid["wid"], stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if cmd[1] == "mousemove":
                active_wid["wid"] = b"0x999\n"
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_paste_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._send_paste_keystroke(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    window_id="0x42",
                    focus_callback=lambda: None,
                    click_point=(300, 230),
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertIn("mousemove 300 230 click 1", paste_events)
        self.assertFalse(any(ev.startswith("key ") for ev in paste_events))

        # 2) Initial activation + click + ctrl+a succeed in readback, then active window changes before ctrl+c.
        class _GeomOnlyNode:
            def getState(self):
                raise NotImplementedError()

            def queryComponent(self):
                return SimpleNamespace(
                    grabFocus=mock.Mock(side_effect=NotImplementedError()),
                    getExtents=lambda _coord: SimpleNamespace(x=100, y=200, width=400, height=60),
                )

        readback_events: list[str] = []
        rb_active = {"wid": b"0x42\n"}

        def fake_readback_run(cmd, **_kwargs):
            readback_events.append(" ".join(cmd[1:]))
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=rb_active["wid"], stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if cmd[1] == "key" and cmd[-1] == "ctrl+a":
                rb_active["wid"] = b"0x999\n"
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        fake_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0))
        with (
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", return_value="pw-clipboard-sentinel-x"),
            mock.patch.object(desktop_clipboard.secrets, "token_hex", return_value="x"),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_readback_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._readback_pasted_via_app_copy(
                    _GeomOnlyNode(),
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "marker",
                    ui=fake_ui,
                    window_id="0x42",
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertIn("mousemove 300 230 click 1", readback_events)
        self.assertIn("key --clearmodifiers ctrl+a", readback_events)
        self.assertNotIn("key --clearmodifiers ctrl+c", readback_events)

        # 3) Known AT-SPI STATE_FOCUSED flips False after ctrl+a -> terminal before ctrl+c.
        state_focused = {"val": True}
        atspi_events: list[str] = []

        class _LosingFocusNode(_FakeComposerNode):
            def getState(self):
                return SimpleNamespace(contains=lambda sid: sid == 100 and state_focused["val"])

        def fake_atspi_run(cmd, **_kwargs):
            atspi_events.append(" ".join(cmd[1:]))
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if cmd[1] == "key" and cmd[-1] == "ctrl+a":
                state_focused["val"] = False
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        focus_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=100))
        with (
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", return_value="pw-clipboard-sentinel-x"),
            mock.patch.object(desktop_clipboard.secrets, "token_hex", return_value="x"),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_atspi_run),
        ):
            out = desktop_clipboard._readback_pasted_via_app_copy(
                _LosingFocusNode(focus_ok=True),
                {"DISPLAY": ":99"},
                "/usr/bin/xclip",
                "/usr/bin/xdotool",
                "marker",
                ui=focus_ui,
                window_id="0x42",
            )
        self.assertEqual(out, ("", False))
        self.assertIn("key --clearmodifiers ctrl+a", atspi_events)
        self.assertNotIn("key --clearmodifiers ctrl+c", atspi_events)

    def test_activate_x11_window_accepts_owned_sibling_and_pid_windows_but_rejects_foreign(self):
        # 1) Multi-window GTK/WebKitGTK app: search returns [0x100, 0x200]; Mutter activates 0x200.
        def fake_sibling(cmd, **_kwargs):
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n0x200\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x200\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_sibling),
        ):
            wid = desktop_clipboard._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid, 0), 0x200)

        # 2) Active window ID differs from searched ID, and authoritative XRes confirms owned PID.
        def fake_owned_pid(cmd, **_kwargs):
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x300\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_owned_pid),
        ):
            wid = desktop_clipboard._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid, 0), 0x300)

        # 3) PID-namespace positive: search --pid is empty, --class dev.paintedwolf.code discovers
        #    0x400, getwindowpid returns inner PID 2, and authoritative XRes host PID confirms 4242
        #    (without xprop or getwindowclassname).
        def fake_pidns(cmd, **_kwargs):
            if cmd[1] == "search" and "--pid" in cmd:
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"")
            if cmd[1] == "search" and "--class" in cmd and "dev.paintedwolf.code" in cmd:
                return SimpleNamespace(returncode=0, stdout=b"0x400\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x401\n", stderr=b"")
            if cmd[1] == "getwindowpid":
                return SimpleNamespace(returncode=0, stdout=b"2\n", stderr=b"")
            if cmd[1] == "getwindowname":
                return SimpleNamespace(returncode=0, stdout=b"Painted Wolf Code\n", stderr=b"")
            if cmd[1] in ("windowactivate", "windowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            return SimpleNamespace(returncode=1, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard.shutil, "which", return_value=None),
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_pidns),
        ):
            wid = desktop_clipboard._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid, 0), 0x401)

        # 4) Foreign active window (different XRes host PID) must STILL fail closed.
        def fake_foreign_pid(cmd, **_kwargs):
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(
                desktop_clipboard,
                "_x11_window_local_client_pid",
                side_effect=lambda _env, wid: 4242 if int(wid, 0) == 0x100 else 9999,
            ),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_foreign_pid),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")

        # 5) Same-label foreign target & spoofed _NET_WM_PID negative controls:
        #    foreign XRes host PID (9999) or unavailable XRes (None) MUST refuse without activating.
        for xres_pid, expected_err in (
            (9999, "installed-app-x11-window-not-active"),
            (None, "installed-app-x11-xres-unavailable"),
        ):
            seen_cmds: list[list[str]] = []

            def fake_same_label_foreign(cmd, **_kwargs):
                seen_cmds.append(cmd)
                if cmd[1] == "search" and "--pid" in cmd:
                    return SimpleNamespace(returncode=0, stdout=b"0x400\n", stderr=b"")
                if cmd[1] == "getwindowpid":
                    return SimpleNamespace(returncode=0, stdout=b"4242\n", stderr=b"")
                return SimpleNamespace(returncode=0, stdout=b"0x400\n", stderr=b"")

            with (
                mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
                mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=xres_pid),
                mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_same_label_foreign),
            ):
                with self.assertRaises(CaseUnavailable) as neg_ctx:
                    desktop_clipboard._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
            self.assertEqual(str(neg_ctx.exception), expected_err)
            self.assertEqual([c for c in seen_cmds if c[1] in ("windowactivate", "windowfocus")], [])

        # 6) Foreign --pid hit masking valid namespaced window: BOTH windows present at once.
        both_cmds: list[list[str]] = []

        def fake_both_present(cmd, **_kwargs):
            both_cmds.append(cmd)
            if cmd[1] == "search" and "--pid" in cmd:
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            if cmd[1:5] == ["search", "--onlyvisible", "--class", "dev.paintedwolf.code"]:
                return SimpleNamespace(returncode=0, stdout=b"0x999\n0x400\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x400\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(
                desktop_clipboard,
                "_x11_window_local_client_pid",
                side_effect=lambda _env, wid: 4242 if int(wid, 0) == 0x400 else 9999,
            ),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_both_present),
        ):
            wid_both = desktop_clipboard._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid_both, 0), 0x400)
        self.assertNotIn(["/usr/bin/xdotool", "windowactivate", "--sync", "0x999"], both_cmds)

    def test_clipboard_wrong_sibling_foreign_ewmh_and_wayland_display_scoping_fail_closed(self):
        # 1) Pinned window_id="0x100" must reject a sibling window 0x200 of the same PID.
        def fake_pinned_sibling(cmd, **_kwargs):
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x200\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_pinned_sibling),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._activate_x11_window(
                    {"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x100", pids=[4242]
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")

        # 2) Foreign EWMH getactivewindow (0x999) must NOT fall through to getwindowfocus (0x100).
        def fake_foreign_ewmh(cmd, **_kwargs):
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            if cmd[1] == "getwindowfocus":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n", stderr=b"")
            if cmd[1] == "getwindowpid":
                return SimpleNamespace(returncode=0, stdout=b"9999\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_foreign_ewmh),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._activate_x11_window(
                    {"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x100", pids=[4242]
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")

        # 3) Sibling window 0x200 active during PID discovery while composer is in 0x100 -> outside active window, zero keys.
        dispatched_keys: list[list[str]] = []

        def fake_wrong_sibling_geo(cmd, **_kwargs):
            if len(cmd) >= 2 and cmd[1] in ("key", "mousemove"):
                dispatched_keys.append(cmd)
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n0x200\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x200\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                # Active sibling 0x200 is at x=900..1300 while composer is at (300, 230).
                return SimpleNamespace(returncode=0, stdout=b"X=900\nY=0\nWIDTH=400\nHEIGHT=300\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        composer_in_100 = SimpleNamespace(
            queryComponent=lambda: SimpleNamespace(
                grabFocus=lambda: True,
                getExtents=lambda _coord: SimpleNamespace(x=100, y=200, width=400, height=60),
            )
        )
        fake_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0))
        with (
            mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[4242]),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", return_value="pw-clipboard-sentinel-x"),
            mock.patch.object(desktop_clipboard.secrets, "token_hex", return_value="x"),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_wrong_sibling_geo),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._readback_pasted_via_app_copy(
                    composer_in_100,
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "marker",
                    ui=fake_ui,
                    pids=[4242],
                )
        self.assertEqual(str(ctx.exception), "installed-app-composer-geometry-outside-window")
        self.assertEqual(dispatched_keys, [])

        # 4) Stale DISPLAY in os.environ must not leak into Wayland session.
        with (
            mock.patch.dict(os.environ, {"DISPLAY": ":0"}, clear=False),
            mock.patch.object(
                desktop_clipboard,
                "session_environment",
                return_value={"WAYLAND_DISPLAY": "wayland-0", "XDG_SESSION_TYPE": "wayland"},
            ),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._clipboard_env(_FakeApp())
        self.assertEqual(str(ctx.exception), "installed-desktop-x11-display-unavailable")

    def test_clipboard_misplaced_focus_negative_control_rejects_copy_readback(self):
        class _UnfocusedComposerNode(_FakeComposerNode):
            def getState(self):
                # Editable (99) but NOT focused (100): another control holds focus.
                return SimpleNamespace(contains=lambda state_id: state_id == 99)

            def queryText(self):
                raise NotImplementedError()

        composer = _UnfocusedComposerNode(focus_ok=True)
        app = _FakeApp()
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=100)

        clipboard_buf = {"text": ""}
        other_control_buf = {"text": ""}

        def fake_set(text, _env, _xclip):
            clipboard_buf["text"] = text

        def fake_read(_env, _xclip):
            return clipboard_buf["text"]

        def fake_paste(_env, _xdotool, **_kwargs):
            # Simulate paste landing in some OTHER focused control instead of composer.
            other_control_buf["text"] = clipboard_buf["text"]
            return "0x42"

        def fake_subproc_run(cmd, **_kwargs):
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if len(cmd) >= 4 and cmd[1] == "key" and cmd[-1] == "ctrl+c":
                clipboard_buf["text"] = other_control_buf["text"]
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        ticks = iter([0.0, 0.5, 3.0, 3.1, 3.2, 10.0])
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(desktop_clipboard.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(desktop_clipboard, "InstalledApp", return_value=app),
            mock.patch.object(
                desktop_clipboard,
                "session_environment",
                return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"},
            ),
            mock.patch.object(desktop_clipboard, "interactive_window", return_value={"visible": True}),
            mock.patch.object(desktop_clipboard, "DesktopUI", return_value=fake_ui),
            mock.patch.object(desktop_clipboard, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(
                desktop_clipboard,
                "_find_installed_composer",
                return_value=({"pid": 4242, "window_id": "0x42"}, composer),
            ),
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard", side_effect=fake_set),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", side_effect=fake_read),
            mock.patch.object(desktop_clipboard, "_send_paste_keystroke", side_effect=fake_paste),
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_subproc_run),
            mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
            mock.patch.object(desktop_clipboard.time, "sleep", return_value=None),
        ):
            res = desktop_clipboard.execute_text_and_image_clipboard(BINDING, Path(tmp))
            obs = json.loads(
                (Path(tmp) / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text()
            )["observations"]

        self.assertEqual(res["status"], "failed")
        self.assertEqual(obs["sub_assertions"]["text_clipboard_paste"], "failed")
        self.assertEqual(obs["observation_channel"], "none")

    def test_descendant_pids_bfs_finds_3hop_painted_wolf_code_under_pw_launch(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            # 100 (pw-launch) -> 200 (wrapper) -> 300 (painted-wolf-code)
            for pid, comm, ppid in (
                (100, "pw-launch", 1),
                (200, "sh", 100),
                (300, "painted-wolf-code", 200),
                (999, "unrelated", 1),
            ):
                pdir = proc / str(pid)
                pdir.mkdir()
                (pdir / "stat").write_text(f"{pid} ({comm}) S {ppid} 1 1 0\n")
            self.assertEqual(desktop_clipboard._descendant_pids([100], proc_root=proc), [100, 200, 300])

            def fake_run(cmd, **kwargs):
                if cmd[-1] == "300":
                    return SimpleNamespace(returncode=0, stdout=b"0x777\n", stderr=b"")
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"")

            with (
                mock.patch.object(desktop_clipboard, "_descendant_pids", return_value=[100, 200, 300]),
                mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
            ):
                self.assertEqual(
                    desktop_clipboard._find_x11_window_id({"DISPLAY": ":99"}, "/usr/bin/xdotool", [100]),
                    "0x777",
                )

    def test_send_paste_keystroke_nonzero_raises_unavailable(self):
        def fake_run(cmd, **kwargs):
            if cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x99\n", stderr=b"")
            if cmd[1] == "key":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"xtest failed")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_clipboard, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(desktop_clipboard.subprocess, "run", side_effect=fake_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._send_paste_keystroke(
                    {"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x99"
                )
        self.assertIn("xdotool-paste-keystroke-failed", str(ctx.exception))

    def test_find_installed_composer_prefers_non_search_and_reads_atspi_text_bounds(self):
        app = _FakeApp()
        search_box = _FakeComposerNode(name="Search conversations")
        composer = _FakeComposerNode(name="Message composer")
        ui = _FakeDesktopUI(app, [search_box, composer])
        _, chosen = desktop_clipboard._find_installed_composer(ui, timeout=1.0)
        self.assertIs(chosen, composer)

        empty_ui = _FakeDesktopUI(app, [])
        ticks = iter([0.0, 0.1, 2.0])
        with (
            mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: next(ticks, 10.0)),
            mock.patch.object(desktop_clipboard.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                desktop_clipboard._find_installed_composer(empty_ui, timeout=1.0)
        self.assertEqual(str(ctx.exception), "installed-app-composer-control-not-found")

        bad_node = SimpleNamespace(queryText=lambda: SimpleNamespace(characterCount=-1))
        with self.assertRaises(CaseFailed):
            desktop_clipboard._read_atspi_text(bad_node)
        empty_node = SimpleNamespace(queryText=lambda: SimpleNamespace(characterCount=0))
        self.assertEqual(desktop_clipboard._read_atspi_text(empty_node), "")

        clicked_labels: list[str] = []

        class _OnboardingUI(_FakeDesktopUI):
            def click(self, label: str) -> None:
                if label in ("Files and chat", "Continue", "Get started"):
                    clicked_labels.append(label)
                    self.nodes = [n for n in self.nodes if n.name != label]
                    return
                raise CaseUnavailable(f"absent-{label}")

        onboarding_nodes = [
            _FakeComposerNode(name="Files and chat", role=1, editable=False),
            _FakeComposerNode(name="Continue", role=1, editable=False),
            _FakeComposerNode(name="Get started", role=1, editable=False),
        ]
        with mock.patch.object(desktop_clipboard.time, "sleep", return_value=None):
            self.assertEqual(
                desktop_clipboard._dismiss_onboarding_if_present(_OnboardingUI(app, onboarding_nodes)),
                ["Files and chat", "Continue", "Get started"],
            )

    def test_find_installed_composer_navigates_welcome_shell_without_toggle_closing_settings(self):
        app = _FakeApp()
        clicked: list[str] = []
        hidden_entry = _FakeComposerNode(name="Hidden draft", editable=True, visible=False)
        provider_entry = _FakeComposerNode(name="API key", editable=True, visible=True)

        ui = _FakeDesktopUI(app, [])

        def click_add_provider(_idx: int) -> bool:
            clicked.append("Add AI provider")
            ui.nodes = [hidden_entry, settings_btn, ai_providers_tab, add_provider_btn, provider_entry]
            return True

        def click_ai_providers(_idx: int) -> bool:
            clicked.append("AI providers")
            ui.nodes = [hidden_entry, settings_btn, ai_providers_tab, add_provider_btn]
            return True

        def click_settings(_idx: int) -> bool:
            clicked.append("Settings")
            ui.nodes = [hidden_entry, settings_btn, ai_providers_tab]
            return True

        settings_btn = _FakeComposerNode(
            name="Settings",
            role=1,
            editable=False,
            action=_FakeAction(click_settings),
        )
        ai_providers_tab = _FakeComposerNode(
            name="AI providers",
            role=37,
            editable=False,
            action=_FakeAction(click_ai_providers),
        )
        add_provider_btn = _FakeComposerNode(
            name="Add AI provider",
            role=1,
            editable=False,
            action=_FakeAction(click_add_provider),
        )
        ui.nodes = [hidden_entry, settings_btn]

        clock = {"t": 0.0}

        def fake_sleep(dt: float) -> None:
            clock["t"] += dt

        with (
            mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: clock["t"]),
            mock.patch.object(desktop_clipboard.time, "sleep", side_effect=fake_sleep),
        ):
            _, chosen = desktop_clipboard._find_installed_composer(ui, timeout=5.0)

        self.assertIs(chosen, provider_entry)
        self.assertEqual(clicked, ["Settings", "AI providers", "Add AI provider"])

    def test_find_installed_composer_throttles_nav_retries_and_survives_action_errors(self):
        app = _FakeApp()
        click_times: list[tuple[str, float]] = []
        clock = {"t": 0.0}
        provider_entry = _FakeComposerNode(name="Provider name", editable=True, visible=True)
        ui = _FakeDesktopUI(app, [])

        def click_settings(_idx: int) -> bool:
            click_times.append(("Settings", round(clock["t"], 2)))
            return True

        ai_clicks = {"n": 0}

        def click_ai_providers(_idx: int) -> bool:
            ai_clicks["n"] += 1
            click_times.append(("AI providers", round(clock["t"], 2)))
            if ai_clicks["n"] >= 2:
                ui.nodes = [settings_btn, ai_providers_tab, flaky_add_btn]
            return True

        add_attempts = {"n": 0}

        def click_flaky_add(_idx: int) -> bool:
            add_attempts["n"] += 1
            if add_attempts["n"] == 1:
                raise RuntimeError("stale AT-SPI action")
            click_times.append(("Add AI provider", round(clock["t"], 2)))
            ui.nodes = [settings_btn, provider_entry]
            return True

        settings_btn = _FakeComposerNode(
            name="Settings",
            role=1,
            editable=False,
            action=_FakeAction(click_settings),
        )
        ai_providers_tab = _FakeComposerNode(
            name="AI providers",
            role=33,
            editable=False,
            action=_FakeAction(click_ai_providers),
        )
        flaky_add_btn = _FakeComposerNode(
            name="Add AI provider",
            role=1,
            editable=False,
            action=_FakeAction(click_flaky_add),
        )
        ui.nodes = [settings_btn]

        scans = {"n": 0}
        orig_descendants = ui.descendants

        def tracked_descendants(window, deadline):
            scans["n"] += 1
            # On scan 2, Settings is still alone (must not be toggle-closed).
            # On scan 3, AI providers appears.
            if scans["n"] == 3:
                ui.nodes = [settings_btn, ai_providers_tab]
            return orig_descendants(window, deadline)

        ui.descendants = tracked_descendants

        def fake_sleep(dt: float) -> None:
            clock["t"] += dt

        with (
            mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: clock["t"]),
            mock.patch.object(desktop_clipboard.time, "sleep", side_effect=fake_sleep),
        ):
            _, chosen = desktop_clipboard._find_installed_composer(ui, timeout=5.0)

        self.assertIs(chosen, provider_entry)
        # Settings was clicked only once (never toggle-closed even while waiting for AI providers).
        self.assertEqual([lbl for lbl, _ in click_times if lbl == "Settings"], ["Settings"])
        # AI providers retry was throttled by at least 1.0s.
        ai_ts = [t for lbl, t in click_times if lbl == "AI providers"]
        self.assertEqual(len(ai_ts), 2)
        self.assertGreaterEqual(ai_ts[1] - ai_ts[0], 1.0)
        # Flaky Add AI provider recovered after the first action exception.
        self.assertEqual(add_attempts["n"], 2)
        self.assertEqual([lbl for lbl, _ in click_times if lbl == "Add AI provider"], ["Add AI provider"])


class InhibitorLifetimeTests(unittest.TestCase):
    _LOCAL_X11 = {
        "pid": 100,
        "session_object": "/org/freedesktop/login1/session/c1",
        "binding": "direct-session",
        "Remote": False,
        "Active": True,
        "Type": "x11",
    }

    def test_positive_inhibitor_held_and_released_passes(self):
        uid = os.getuid()
        pw_pid = 9876
        held_row = ["sleep", "paintedwolf", "active-turn", "block", uid, pw_pid]

        def fake_run(binding, binary, args, timeout=15):
            # Give polling loop one iteration before completing.
            return {
                "launch_identity": {"pid": pw_pid},
                "exit_code": 0,
                "timed_out": False,
                "output_limit": False,
                "stdout": "held 2s\n",
                "stderr": "",
            }

        # baseline=[], during=[held_row], final=[]
        # Ensure future.done() returns False once so polling observes held_row.
        class _ImmediateExecutor:
            def __init__(self, max_workers=1):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def submit(self, fn, *args, **kwargs):
                res = fn(*args, **kwargs)
                state = {"checks": 0}

                class _Fut:
                    def done(self):
                        state["checks"] += 1
                        return state["checks"] > 1

                    def result(self):
                        return res

                return _Fut()

        inhibitor_seq = iter([[], [held_row], []])
        with (
            mock.patch.object(security, "execution_session", return_value=self._LOCAL_X11),
            mock.patch.object(security, "inhibitors", side_effect=lambda: next(inhibitor_seq)),
            mock.patch.object(security, "run", side_effect=fake_run),
            mock.patch.object(security, "ThreadPoolExecutor", _ImmediateExecutor),
            mock.patch.object(security.time, "sleep", return_value=None),
        ):
            status, obs, streams = security.inhibitor_lifetime(BINDING)

        self.assertEqual(status, "passed")
        self.assertEqual(obs["held"], [held_row])
        self.assertEqual(obs["after"], [])
        self.assertEqual(streams["stdout"], "held 2s\n")

    def test_broken_app_no_inhibitor_registered_fails_closed(self):
        pw_pid = 9877

        def fake_run(binding, binary, args, timeout=15):
            return {
                "launch_identity": {"pid": pw_pid},
                "exit_code": 0,
                "timed_out": False,
                "output_limit": False,
                "stdout": "",
                "stderr": "",
            }

        with (
            mock.patch.object(security, "execution_session", return_value=self._LOCAL_X11),
            mock.patch.object(security, "inhibitors", return_value=[]),
            mock.patch.object(security, "run", side_effect=fake_run),
            mock.patch.object(security.time, "sleep", return_value=None),
        ):
            status, obs, _ = security.inhibitor_lifetime(BINDING)

        self.assertEqual(status, "failed")
        self.assertEqual(obs["held"], [])

    def test_broken_app_leaked_inhibitor_after_exit_fails_closed(self):
        uid = os.getuid()
        pw_pid = 9878
        held_row = ["sleep", "paintedwolf", "active-turn", "block", uid, pw_pid]

        def fake_run(binding, binary, args, timeout=15):
            return {
                "launch_identity": {"pid": pw_pid},
                "exit_code": 0,
                "timed_out": False,
                "output_limit": False,
                "stdout": "",
                "stderr": "",
            }

        class _StepExecutor:
            def __init__(self, max_workers=1):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def submit(self, fn, *args, **kwargs):
                res = fn(*args, **kwargs)
                state = {"checks": 0}

                class _Fut:
                    def done(self):
                        state["checks"] += 1
                        return state["checks"] > 1

                    def result(self):
                        return res

                return _Fut()

        # baseline=[], during=[held_row], final=[held_row] (leaked!)
        inhibitor_seq = iter([[], [held_row], [held_row]])
        with (
            mock.patch.object(security, "execution_session", return_value=self._LOCAL_X11),
            mock.patch.object(security, "inhibitors", side_effect=lambda: next(inhibitor_seq)),
            mock.patch.object(security, "run", side_effect=fake_run),
            mock.patch.object(security, "ThreadPoolExecutor", _StepExecutor),
            mock.patch.object(security.time, "sleep", return_value=None),
        ):
            status, obs, _ = security.inhibitor_lifetime(BINDING)

        self.assertEqual(status, "failed")
        self.assertEqual(obs["after"], [held_row])

    def test_broken_app_nonzero_exit_fails_closed(self):
        uid = os.getuid()
        pw_pid = 9879
        held_row = ["sleep", "paintedwolf", "active-turn", "block", uid, pw_pid]

        def fake_run(binding, binary, args, timeout=15):
            return {
                "launch_identity": {"pid": pw_pid},
                "exit_code": 1,
                "timed_out": False,
                "output_limit": False,
                "stdout": "",
                "stderr": "failed",
            }

        inhibitor_seq = iter([[], [held_row], []])
        with (
            mock.patch.object(security, "execution_session", return_value=self._LOCAL_X11),
            mock.patch.object(security, "inhibitors", side_effect=lambda: next(inhibitor_seq, [])),
            mock.patch.object(security, "run", side_effect=fake_run),
            mock.patch.object(security.time, "sleep", return_value=None),
        ):
            status, obs, _ = security.inhibitor_lifetime(BINDING)

        self.assertEqual(status, "failed")
        self.assertEqual(obs["exit_code"], 1)

    def test_remote_or_non_graphical_session_returns_unverified(self):
        for bad_ctx in (
            {**self._LOCAL_X11, "Remote": True},
            {**self._LOCAL_X11, "Type": "tty"},
            {**self._LOCAL_X11, "Active": False},
        ):
            with mock.patch.object(security, "execution_session", return_value=bad_ctx):
                status, obs, _ = security.inhibitor_lifetime(BINDING)
            self.assertEqual(status, "unverified")
            self.assertEqual(obs["reason"], "inhibitor-requires-local-graphical-execution-session")

    def test_logind_context_preserves_gio_domain_and_code_when_remote_name_is_none(self):
        cgroups = Path(self.enterContext(tempfile.TemporaryDirectory())) / "cgroup"
        cgroups.write_text("0::/user.slice/session-1.scope\n")
        with (
            mock.patch.object(logind_context, "Path", return_value=cgroups),
            mock.patch.object(logind_context, "Reader", return_value=object()),
            mock.patch.object(
                logind_context,
                "observed",
                side_effect=logind_context.CallFailure(None, domain="g-io-error-quark", code=1),
            ),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                logind_context.execution_session()
        self.assertEqual(
            ctx.exception.observations,
            {
                "native_session_error": {
                    "remote_name": None,
                    "domain": "g-io-error-quark",
                    "code": 1,
                }
            },
        )

    def test_logind_reader_falls_back_to_runtime_user_bus_socket_when_session_env_stripped(self):
        import types

        class _FakeGLibError(Exception):
            pass

        class _FakeConn:
            def __init__(self, addr):
                self.addr = addr

        created = []

        class _FakeDBusConnection:
            @staticmethod
            def new_for_address_sync(address, flags, observer, cancellable):
                conn = _FakeConn(address)
                created.append((address, flags))
                return conn

        fake_gio = types.SimpleNamespace(
            BusType=types.SimpleNamespace(SYSTEM="SYS", SESSION="SESS"),
            DBusConnection=_FakeDBusConnection,
            DBusConnectionFlags=types.SimpleNamespace(
                AUTHENTICATION_CLIENT=1,
                MESSAGE_BUS_CONNECTION=2,
            ),
            bus_get_sync=lambda kind, _: (_ for _ in ()).throw(_FakeGLibError("no session env"))
            if kind == "SESS"
            else _FakeConn("system"),
        )
        fake_glib = types.SimpleNamespace(Error=_FakeGLibError)

        reader = object.__new__(logind_context.Reader)
        reader.gio = fake_gio
        reader.glib = fake_glib

        fake_stat = types.SimpleNamespace(st_uid=1002, st_mode=0o140600)
        fake_path = mock.MagicMock()
        fake_path.exists.return_value = True
        fake_path.stat.return_value = fake_stat
        fake_path.__str__.return_value = "/run/user/1002/bus"

        with (
            mock.patch.object(logind_context.os, "getuid", return_value=1002),
            mock.patch.object(logind_context, "Path", return_value=fake_path),
        ):
            conn = reader._connect_user_bus()

        self.assertEqual(conn.addr, "unix:path=/run/user/1002/bus")
        self.assertEqual(created, [("unix:path=/run/user/1002/bus", 3)])

    def test_resolve_execution_session_falls_back_to_active_local_graphical_session_when_sessionless(self):
        original = CaseUnavailable("typed-native-session-observation-unavailable")
        props = {
            "User": [1002, "/org/freedesktop/login1/user/_1002"],
            "Remote": False,
            "Active": True,
            "Type": "x11",
        }
        with (
            mock.patch.object(security, "execution_session", side_effect=original),
            mock.patch.object(security, "graphical_session", return_value={"id": "3", "Type": "x11", "Active": "yes", "Remote": "no"}),
            mock.patch.object(security, "bus_value", return_value=["/org/freedesktop/login1/session/_33"]),
            mock.patch.object(security, "_bus_property", side_effect=lambda path, iface, name, sig: props[name]),
            mock.patch.object(security.os, "getuid", return_value=1002),
            mock.patch.object(security.os, "getpid", return_value=4242),
        ):
            resolved = security._resolve_execution_session()

        self.assertEqual(
            resolved,
            {
                "pid": 4242,
                "session_object": "/org/freedesktop/login1/session/_33",
                "binding": "active-local-graphical-session",
                "Remote": False,
                "Active": True,
                "Type": "x11",
            },
        )

    def test_resolve_execution_session_preserves_original_error_when_graphical_session_unavailable(self):
        original = CaseUnavailable("typed-native-session-observation-unavailable")
        original.observations = {"native_session_error": {"remote_name": None, "domain": "g-io-error-quark", "code": 0}}
        with (
            mock.patch.object(security, "execution_session", side_effect=original),
            mock.patch.object(security, "graphical_session", side_effect=ValueError("no graphical session")),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                security._resolve_execution_session()
        self.assertIs(ctx.exception, original)
