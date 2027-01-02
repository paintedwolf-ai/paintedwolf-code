"""Unit and negative-control tests for clipboard/primary-selection installed driver."""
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

from linux_release.installed_cases import desktop, desktop_primary_selection as dps
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-1.1.0-rc1-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0-rc1"},
}


class _FakeApp:
    def __init__(self, *, health_status: int = 200, capture_complete: bool = True, output_limit: bool = False):
        self.health_status = health_status
        self.process = SimpleNamespace(pid=4200, poll=lambda: None)
        self.observations = {
            "session": {"display": ":99", "xdg_runtime_dir": "/run/user/1000"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        if method == "GET" and path == "/health":
            return {"status": self.health_status}
        raise AssertionError(f"unexpected request {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeComposer:
    def __init__(self, *, name: str = "Describe your idea", role: int = 10, focus_ok: bool = True, width: int = 400, text_fn=None):
        self.name = name
        self._role = role
        self._focus_ok = focus_ok
        self._width = width
        self._text_fn = text_fn or (lambda: "")

    def getRole(self) -> int:
        return self._role

    def getState(self):
        return SimpleNamespace(contains=lambda s: s == 99)

    def queryComponent(self):
        return SimpleNamespace(
            grabFocus=lambda: self._focus_ok,
            getExtents=lambda coord: SimpleNamespace(x=100, y=500, width=self._width, height=40),
        )

    def queryText(self):
        fn = self._text_fn

        class _Txt:
            @property
            def characterCount(self) -> int:
                return len(fn())

            def getText(self, start: int, end: int) -> str:
                return fn()[start:end]

        return _Txt()


class _FakeNavNode:
    def __init__(self, name: str, *, role: int = 43, on_action=None, n_actions: int = 1):
        self.name = name
        self._role = role
        self._on_action = on_action
        self._n_actions = n_actions

    def getRole(self) -> int:
        return self._role

    def getState(self):
        return SimpleNamespace(contains=lambda s: False)

    def queryAction(self):
        on_action = self._on_action
        n_actions = self._n_actions

        def _do_action(index: int) -> bool:
            if on_action is not None:
                return bool(on_action(index))
            return True

        return SimpleNamespace(nActions=n_actions, doAction=_do_action)


class _FakeDesktopUI:
    def __init__(self, app, nodes):
        self.app = app
        self.nodes = nodes
        self.api = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            ROLE_PUSH_BUTTON=43,
            ROLE_PAGE_TAB=37,
            ROLE_LIST_ITEM=33,
            STATE_EDITABLE=99,
            DESKTOP_COORDS=0,
        )

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def visible(self, node) -> bool:
        return True

    def click(self, label: str) -> None:
        raise CaseUnavailable(f"absent-{label}")

    def windows(self, deadline: float):
        return [({"pid": 4242, "window_id": "0x555"}, "win")]

    def descendants(self, window, deadline: float):
        if callable(self.nodes):
            return list(self.nodes())
        return list(self.nodes)


class PrimarySelectionDriverTests(unittest.TestCase):
    def _run_case(
        self,
        *,
        app: _FakeApp | None = None,
        paste_primary: bool = True,
        atspi_exposes_text: bool = True,
        leak_clipboard: bool = False,
        clobber_clipboard: bool = False,
        focus_ok: bool = True,
        composer_width: int = 400,
        xclip_path: str | None = "/usr/bin/xclip",
        xdotool_path: str | None = "/usr/bin/xdotool",
        duplicate_primary: bool = False,
    ) -> tuple[dict, dict]:
        app = app or _FakeApp()
        selections = {"clipboard": "", "primary": ""}
        pasted = {"text": ""}
        composer = _FakeComposer(
            focus_ok=focus_ok,
            width=composer_width,
            text_fn=(lambda: pasted["text"]) if atspi_exposes_text else (lambda: ""),
        )

        def fake_which(name: str):
            return {"xclip": xclip_path, "xdotool": xdotool_path}.get(name)

        def fake_set(sel: str, text: str, env: dict, xclip_bin: str):
            selections[sel] = text

        def fake_read(sel: str, env: dict, xclip_bin: str) -> str:
            if clobber_clipboard and sel == "clipboard":
                return selections["primary"]
            return selections[sel]

        def fake_middle_click(
            x: int,
            y: int,
            env: dict,
            xdotool_bin: str,
            *,
            window_id=None,
            pids=None,
            focus_callback=None,
            geometry_callback=None,
            before_middle_click=None,
            focus_state_callback=None,
        ):
            if focus_callback is not None:
                focus_callback()
            if before_middle_click is not None:
                before_middle_click()
            if leak_clipboard:
                pasted["text"] = selections["clipboard"] + selections["primary"]
            elif duplicate_primary:
                pasted["text"] = selections["primary"] + selections["primary"]
            elif paste_primary:
                pasted["text"] = selections["primary"]
            return window_id

        def fake_subproc_run(cmd, **kwargs):
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x555\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if len(cmd) >= 4 and cmd[1] == "key" and cmd[-1] == "ctrl+c" and pasted["text"]:
                selections["clipboard"] = pasted["text"]
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        ticks = iter([0.0] * 10 + [10.0, 10.1, 10.2, 20.0])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(dps.shutil, "which", side_effect=fake_which),
                mock.patch.object(dps, "InstalledApp", return_value=app),
                mock.patch.object(dps, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(dps, "session_environment", return_value={"DISPLAY": ":99"}),
                mock.patch.object(dps, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, [composer])),
                mock.patch.object(dps, "_set_x11_selection", side_effect=fake_set),
                mock.patch.object(dps, "_read_x11_selection", side_effect=fake_read),
                mock.patch.object(dps, "_middle_click_point", side_effect=fake_middle_click),
                mock.patch.object(dps, "_x11_window_local_client_pid", return_value=app.process.pid),
                mock.patch.object(dps.subprocess, "run", side_effect=fake_subproc_run),
                mock.patch.object(dps.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
                mock.patch.object(dps.time, "sleep", return_value=None),
            ):
                res = dps.execute_primary_selection(BINDING, root)
                doc = json.loads((root / "clipboard" / "primary-selection" / "execution.json").read_text())
                return res, doc["observations"]

    def test_primary_selection_passes_and_preserves_clipboard(self):
        app = _FakeApp()
        res, obs = self._run_case(app=app)
        self.assertEqual(res["status"], "passed")
        self.assertIs(obs["primary_marker_observed"], True)
        self.assertIs(obs["clipboard_preserved"], True)
        self.assertIs(obs["clipboard_marker_leaked_into_composer"], False)
        self.assertEqual(obs["composer_center"], {"x": 300, "y": 520})
        self.assertTrue(app.stopped)

    def test_broken_app_negative_controls_fail_closed(self):
        for label, kwargs in [
            ("primary_not_pasted", {"paste_primary": False}),
            ("duplicate_primary_paste", {"duplicate_primary": True}),
            ("duplicate_primary_paste_copy_readback", {"duplicate_primary": True, "atspi_exposes_text": False}),
            ("clipboard_leaked_into_composer", {"leak_clipboard": True}),
            ("clipboard_clobbered", {"clobber_clipboard": True}),
            ("focus_refused", {"focus_ok": False}),
            ("zero_extents", {"composer_width": 0}),
            ("unhealthy_engine", {"app": _FakeApp(health_status=500)}),
            ("incomplete_capture", {"app": _FakeApp(capture_complete=False)}),
        ]:
            with self.subTest(label=label):
                res, _ = self._run_case(**kwargs)
                self.assertEqual(res["status"], "failed")

    def test_missing_tools_returns_unverified(self):
        res, obs = self._run_case(xclip_path=None)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "installed-desktop-primary-selection-tools-unavailable")

    def test_helpers_xclip_never_uses_stderr_pipe_and_middle_click_targets_window(self):
        captured: dict = {}

        class _FakeProc:
            def __init__(self, args, **kwargs):
                captured["args"] = args
                captured["kwargs"] = kwargs
                self.stdin = io.BytesIO()

            def wait(self, timeout=None):
                captured["closed"] = self.stdin.closed
                return 0

        with mock.patch.object(dps.subprocess, "Popen", side_effect=_FakeProc):
            dps._set_x11_selection("primary", "hello", {"DISPLAY": ":99"}, "/usr/bin/xclip")
        self.assertEqual(captured["args"], ["/usr/bin/xclip", "-selection", "primary", "-i"])
        self.assertNotEqual(captured["kwargs"]["stderr"], subprocess.PIPE)
        self.assertTrue(captured["closed"])

        with mock.patch.object(
            dps.subprocess, "run", return_value=SimpleNamespace(returncode=0, stdout=b"kept", stderr=b"")
        ):
            self.assertEqual(dps._read_x11_selection("clipboard", {}, "/usr/bin/xclip"), "kept")
        with mock.patch.object(
            dps.subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"fail")
        ):
            with self.assertRaises(CaseFailed):
                dps._read_x11_selection("clipboard", {}, "/usr/bin/xclip")

        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            for pid, comm, ppid in ((100, "pw-launch", 1), (200, "painted-wolf-code", 100)):
                (proc / str(pid)).mkdir()
                (proc / str(pid) / "stat").write_text(f"{pid} ({comm}) S {ppid} 1 1 0\n")
            self.assertEqual(dps._descendant_pids([100], proc_root=proc), [100, 200])

        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x888\n", stderr=b"")
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no wm")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no wm")
            if cmd[1] == "getwindowfocus":
                return SimpleNamespace(returncode=0, stdout=b"0x888\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[100, 200]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=100),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_run),
        ):
            wid = dps._middle_click_point(300, 520, {"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[100])
        self.assertEqual(wid, "0x888")
        self.assertEqual(calls[-1], ["/usr/bin/xdotool", "mousemove", "300", "520", "click", "2"])

    def test_primary_selection_passes_via_app_copy_readback_when_atspi_empty(self):
        app = _FakeApp()
        res, obs = self._run_case(app=app, paste_primary=True, atspi_exposes_text=False)
        self.assertEqual(res["status"], "passed")
        self.assertIs(obs["primary_marker_observed"], True)
        self.assertIs(obs["clipboard_preserved"], True)
        self.assertEqual(obs["observation_channel"], "app_copy_readback")

    def test_middle_click_orders_activate_focus_left_click_primary_and_middle_click(self):
        events: list[str] = []

        def fake_run(cmd, **kwargs):
            events.append(" ".join(cmd[1:]))
            if cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x555\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(dps.subprocess, "run", side_effect=fake_run):
            wid = dps._middle_click_point(
                300,
                520,
                {"DISPLAY": ":99"},
                "/usr/bin/xdotool",
                window_id="0x555",
                focus_callback=lambda: events.append("grabFocus"),
                before_middle_click=lambda: events.append("setPrimary"),
            )
        self.assertEqual(wid, "0x555")
        self.assertEqual(
            events,
            [
                "windowactivate --sync 0x555",
                "getactivewindow",
                "grabFocus",
                "getwindowgeometry --shell 0x555",
                "mousemove 300 520 click 1",
                "setPrimary",
                "getactivewindow",
                "mousemove 300 520 click 2",
            ],
        )

    def test_desktop_dispatcher_routes_primary_selection(self):
        sentinel = {"status": "passed", "id": "primary-selection"}
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(desktop, "execute_primary_selection", return_value=sentinel) as m:
                out = desktop.execute(BINDING, "clipboard", "primary-selection", Path(tmp))
        self.assertEqual(out, sentinel)
        m.assert_called_once()

    def test_find_installed_composer_navigates_welcome_shell_without_toggling_settings(self):
        clock = {"t": 0.0}
        stage = {"value": "welcome"}
        polls_after_settings = {"count": 0}
        clicks: list[str] = []
        composer = _FakeComposer(name="API key")

        def click_settings(_idx: int) -> bool:
            clicks.append("Settings")
            stage["value"] = "settings_opening"
            return True

        def click_ai_providers(_idx: int) -> bool:
            clicks.append("AI providers")
            stage["value"] = "ai_providers"
            return True

        def click_add_provider(_idx: int) -> bool:
            clicks.append("Add AI provider")
            stage["value"] = "add_form"
            return True

        settings_btn = _FakeNavNode(" Settings ", role=43, on_action=click_settings)
        ai_providers_tab = _FakeNavNode("AI providers", role=37, on_action=click_ai_providers)
        add_provider_btn = _FakeNavNode("Add AI provider", role=43, on_action=click_add_provider)

        def current_nodes():
            if stage["value"] == "welcome":
                return [settings_btn]
            if stage["value"] == "settings_opening":
                polls_after_settings["count"] += 1
                if polls_after_settings["count"] == 1:
                    return [settings_btn]
                stage["value"] = "settings_open"
            if stage["value"] == "settings_open":
                return [settings_btn, ai_providers_tab]
            if stage["value"] == "ai_providers":
                return [settings_btn, ai_providers_tab, add_provider_btn]
            return [settings_btn, ai_providers_tab, add_provider_btn, composer]

        ui = _FakeDesktopUI(_FakeApp(), current_nodes)
        with (
            mock.patch.object(dps.time, "monotonic", side_effect=lambda: clock["t"]),
            mock.patch.object(dps.time, "sleep", side_effect=lambda dt: clock.__setitem__("t", clock["t"] + dt)),
        ):
            identity, found = dps._find_installed_composer(ui, timeout=5.0)

        self.assertEqual(identity["window_id"], "0x555")
        self.assertIs(found, composer)
        self.assertEqual(clicks, ["Settings", "AI providers", "Add AI provider"])
        self.assertEqual(polls_after_settings["count"], 2)

    def test_find_installed_composer_throttles_repeat_clicks_and_recovers_from_action_error(self):
        clock = {"t": 0.0}
        attempts = {"count": 0}
        clicks: list[float] = []
        composer = _FakeComposer(name="API key")

        def click_add_provider(_idx: int) -> bool:
            attempts["count"] += 1
            if attempts["count"] == 1:
                raise RuntimeError("stale AT-SPI node")
            clicks.append(round(clock["t"], 2))
            return True

        add_provider_btn = _FakeNavNode("Add AI provider", role=43, on_action=click_add_provider)

        def current_nodes():
            if len(clicks) >= 2:
                return [add_provider_btn, composer]
            return [add_provider_btn]

        ui = _FakeDesktopUI(_FakeApp(), current_nodes)
        with (
            mock.patch.object(dps.time, "monotonic", side_effect=lambda: clock["t"]),
            mock.patch.object(dps.time, "sleep", side_effect=lambda dt: clock.__setitem__("t", clock["t"] + dt)),
        ):
            _, found = dps._find_installed_composer(ui, timeout=5.0)

        self.assertIs(found, composer)
        self.assertEqual(attempts["count"], 3)
        self.assertEqual(len(clicks), 2)
        self.assertGreaterEqual(clicks[1] - clicks[0], 1.0)

    def test_primary_selection_query_text_not_implemented_with_valid_geometry_passes_via_app_copy_readback(self):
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

        no_text = _NoTextGeometryNode()
        self.assertEqual(dps._read_atspi_text(no_text), "")

        app = _FakeApp()
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=100)
        selections: dict[str, str] = {}
        pasted = {"text": ""}
        xdotool_cmds: list[list[str]] = []

        def fake_set(sel, val, _env, _xclip):
            selections[sel] = val

        def fake_read(sel, _env, _xclip):
            return selections.get(sel, "")

        def fake_middle_click(cx, cy, _env, _xdotool, **_kwargs):
            self.assertEqual((cx, cy), (300, 230))
            pasted["text"] = selections["primary"]
            return "0x42"

        def fake_subproc_run(cmd, **_kwargs):
            xdotool_cmds.append(cmd)
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if len(cmd) >= 4 and cmd[1] == "key" and cmd[-1] == "ctrl+c":
                selections["clipboard"] = pasted["text"]
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        ticks = iter([0.0, 0.5, 3.0, 3.1, 3.2, 10.0])
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(dps.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dps, "InstalledApp", return_value=app),
            mock.patch.object(dps, "session_environment", return_value={"DISPLAY": ":99"}),
            mock.patch.object(dps, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dps, "DesktopUI", return_value=fake_ui),
            mock.patch.object(dps, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(dps, "_find_installed_composer", return_value=({"pid": 4242, "window_id": "0x42"}, no_text)),
            mock.patch.object(dps, "_set_x11_selection", side_effect=fake_set),
            mock.patch.object(dps, "_read_x11_selection", side_effect=fake_read),
            mock.patch.object(dps, "_middle_click_point", side_effect=fake_middle_click),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_subproc_run),
            mock.patch.object(dps.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
            mock.patch.object(dps.time, "sleep", return_value=None),
        ):
            res = dps.execute_primary_selection(BINDING, Path(tmp))
            obs = json.loads((Path(tmp) / "clipboard" / "primary-selection" / "execution.json").read_text())["observations"]

        self.assertEqual(res["status"], "passed")
        self.assertEqual(obs["observation_channel"], "app_copy_readback")
        self.assertTrue(obs["clipboard_preserved"])
        self.assertIn(
            ["/usr/bin/xdotool", "mousemove", "300", "230", "click", "1"],
            xdotool_cmds,
        )

    def test_primary_selection_missing_component_without_geometry_returns_unverified(self):
        class _NoComponentNode:
            name = "Describe your idea"

            def getRole(self):
                return 79

            def queryText(self):
                raise NotImplementedError()

            def queryComponent(self):
                raise NotImplementedError()

        no_comp = _NoComponentNode()
        self.assertIsNone(dps._focus_composer(no_comp))
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0)
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(dps.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dps, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dps, "session_environment", return_value={"DISPLAY": ":99"}),
            mock.patch.object(dps, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dps, "DesktopUI", return_value=fake_ui),
            mock.patch.object(dps, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(dps, "_find_installed_composer", return_value=({"pid": 4242, "window_id": "0x42"}, no_comp)),
            mock.patch.object(dps, "_middle_click_point") as middle_click,
            mock.patch.object(dps, "_readback_primary_via_app_copy") as readback,
        ):
            res = dps.execute_primary_selection(BINDING, Path(tmp))
            obs = json.loads((Path(tmp) / "clipboard" / "primary-selection" / "execution.json").read_text())["observations"]

        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "installed-app-composer-component-unavailable")
        middle_click.assert_not_called()
        readback.assert_not_called()

    def test_primary_selection_explicit_focus_refusal_and_unexpected_atspi_errors_fail_closed(self):
        dispatched_input: list[list[str]] = []

        def ok_x11_run(cmd, **_kwargs):
            if len(cmd) >= 2 and cmd[1] in ("key", "mousemove"):
                dispatched_input.append(cmd)
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(dps.subprocess, "run", side_effect=ok_x11_run):
            with self.assertRaises(CaseFailed):
                dps._middle_click_point(
                    300,
                    520,
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    window_id="0x42",
                    focus_callback=lambda: False,
                )

            with self.assertRaises(CaseFailed):
                dps._readback_primary_via_app_copy(
                    _FakeComposer(focus_ok=False),
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "primary-marker",
                    "clip-marker",
                    window_id="0x42",
                )
        self.assertEqual(dispatched_input, [])

        ui = _FakeDesktopUI(_FakeApp(), [])
        broken_comp_node = SimpleNamespace(queryComponent=mock.Mock(side_effect=RuntimeError("dbus broken")))
        with self.assertRaises(CaseFailed):
            dps._focus_composer(broken_comp_node)
        with self.assertRaises(CaseFailed):
            dps._composer_center(ui, broken_comp_node)

        broken_grab_node = SimpleNamespace(
            queryComponent=lambda: SimpleNamespace(grabFocus=mock.Mock(side_effect=RuntimeError("focus crashed")))
        )
        with self.assertRaises(CaseFailed):
            dps._focus_composer(broken_grab_node)

        broken_text_node = SimpleNamespace(queryText=mock.Mock(side_effect=RuntimeError("text crashed")))
        with self.assertRaises(CaseFailed):
            dps._read_atspi_text(broken_text_node)

    def test_primary_selection_failed_or_lost_x11_activation_with_unavailable_atspi_sends_zero_global_input(self):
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
            ("geometry_outside_owned_window", "outside_window", "installed-app-composer-geometry-outside-window"),
        ):
            with self.subTest(label=label):
                composer = _GeometryOnlyNoStateNode()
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
                        geo = b"X=0\nY=0\nWIDTH=200\nHEIGHT=200\n" if mode == "outside_window" else b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n"
                        return SimpleNamespace(returncode=0, stdout=geo, stderr=b"")
                    return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

                with (
                    tempfile.TemporaryDirectory() as tmp,
                    mock.patch.object(dps.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                    mock.patch.object(dps, "InstalledApp", return_value=_FakeApp()),
                    mock.patch.object(dps, "session_environment", return_value={"DISPLAY": ":99"}),
                    mock.patch.object(dps, "interactive_window", return_value={"visible": True}),
                    mock.patch.object(dps, "DesktopUI", return_value=fake_ui),
                    mock.patch.object(dps, "_dismiss_onboarding_if_present", return_value=[]),
                    mock.patch.object(dps, "_find_installed_composer", return_value=({"pid": 4242, "window_id": "0x42"}, composer)),
                    mock.patch.object(dps, "_set_x11_selection"),
                    mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
                    mock.patch.object(dps.subprocess, "run", side_effect=fake_subproc_run),
                ):
                    res = dps.execute_primary_selection(BINDING, Path(tmp))
                    obs = json.loads((Path(tmp) / "clipboard" / "primary-selection" / "execution.json").read_text())["observations"]

                self.assertEqual(res["status"], "unverified")
                self.assertIn(expected_reason, obs["reason"])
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
        with mock.patch.object(dps.subprocess, "run", side_effect=fake_lost_readback_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._readback_primary_via_app_copy(
                    _GeometryOnlyNoStateNode(),
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "primary-marker",
                    "clip-marker",
                    ui=fake_ui,
                    window_id="0x42",
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertEqual(dispatched_readback_input, [])

    def test_primary_selection_post_click_and_post_first_key_focus_loss_stops_before_next_global_input(self):
        # 1) Initial activation + left-click + before_middle_click succeed, then active window changes before click 2.
        mc_events: list[str] = []
        active_wid = {"wid": b"0x42\n"}

        def fake_mc_run(cmd, **_kwargs):
            mc_events.append(" ".join(cmd[1:]))
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=active_wid["wid"], stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        def on_before_middle_click():
            mc_events.append("setPrimary")
            active_wid["wid"] = b"0x999\n"

        with mock.patch.object(dps.subprocess, "run", side_effect=fake_mc_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._middle_click_point(
                    300,
                    230,
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    window_id="0x42",
                    focus_callback=lambda: None,
                    before_middle_click=on_before_middle_click,
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertIn("mousemove 300 230 click 1", mc_events)
        self.assertIn("setPrimary", mc_events)
        self.assertNotIn("mousemove 300 230 click 2", mc_events)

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
        with mock.patch.object(dps.subprocess, "run", side_effect=fake_readback_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._readback_primary_via_app_copy(
                    _GeomOnlyNode(),
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "primary-marker",
                    "clip-marker",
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

        class _LosingFocusComposer(_FakeComposer):
            def getState(self):
                return SimpleNamespace(contains=lambda sid: sid == 100 and state_focused["val"])

        def fake_atspi_run(cmd, **_kwargs):
            atspi_events.append(" ".join(cmd[1:]))
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if cmd[1] == "key" and cmd[-1] == "ctrl+a":
                state_focused["val"] = False
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        focus_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=100))
        with mock.patch.object(dps.subprocess, "run", side_effect=fake_atspi_run):
            out = dps._readback_primary_via_app_copy(
                _LosingFocusComposer(focus_ok=True),
                {"DISPLAY": ":99"},
                "/usr/bin/xclip",
                "/usr/bin/xdotool",
                "primary-marker",
                "clip-marker",
                ui=focus_ui,
                window_id="0x42",
            )
        self.assertEqual(out, ("", False))
        self.assertIn("key --clearmodifiers ctrl+a", atspi_events)
        self.assertNotIn("key --clearmodifiers ctrl+c", atspi_events)

    def test_primary_selection_misplaced_focus_negative_control_rejects_copy_readback(self):
        class _UnfocusedComposer(_FakeComposer):
            def getState(self):
                # Editable (99) but NOT focused (100): another control holds focus.
                return SimpleNamespace(contains=lambda state_id: state_id == 99)

            def queryText(self):
                raise NotImplementedError()

        composer = _UnfocusedComposer(focus_ok=True)
        app = _FakeApp()
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.api = SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=100)
        selections: dict[str, str] = {}
        other_control_buf = {"text": ""}

        def fake_set(sel, val, _env, _xclip):
            selections[sel] = val

        def fake_read(sel, _env, _xclip):
            return selections.get(sel, "")

        def fake_middle_click(_cx, _cy, _env, _xdotool, **_kwargs):
            # Simulate paste landing in some OTHER focused control instead of composer.
            other_control_buf["text"] = selections["primary"]
            return "0x42"

        def fake_subproc_run(cmd, **_kwargs):
            if len(cmd) >= 2 and cmd[1] in ("getactivewindow", "getwindowfocus"):
                return SimpleNamespace(returncode=0, stdout=b"0x42\n", stderr=b"")
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=1280\nHEIGHT=800\n", stderr=b"")
            if len(cmd) >= 4 and cmd[1] == "key" and cmd[-1] == "ctrl+c":
                selections["clipboard"] = other_control_buf["text"]
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        ticks = iter([0.0, 0.5, 3.0, 3.1, 3.2, 10.0])
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(dps.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dps, "InstalledApp", return_value=app),
            mock.patch.object(dps, "session_environment", return_value={"DISPLAY": ":99"}),
            mock.patch.object(dps, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dps, "DesktopUI", return_value=fake_ui),
            mock.patch.object(dps, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(dps, "_find_installed_composer", return_value=({"pid": 4242, "window_id": "0x42"}, composer)),
            mock.patch.object(dps, "_set_x11_selection", side_effect=fake_set),
            mock.patch.object(dps, "_read_x11_selection", side_effect=fake_read),
            mock.patch.object(dps, "_middle_click_point", side_effect=fake_middle_click),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_subproc_run),
            mock.patch.object(dps.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
            mock.patch.object(dps.time, "sleep", return_value=None),
        ):
            res = dps.execute_primary_selection(BINDING, Path(tmp))
            obs = json.loads((Path(tmp) / "clipboard" / "primary-selection" / "execution.json").read_text())["observations"]

        self.assertEqual(res["status"], "failed")
        self.assertIs(obs["primary_marker_observed"], False)
        self.assertEqual(obs["observation_channel"], "none")

    def test_activate_x11_window_accepts_owned_sibling_and_pid_windows_but_rejects_foreign(self):
        def fake_sibling(cmd, **_kwargs):
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n0x200\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x200\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_sibling),
        ):
            wid = dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid, 0), 0x200)

        def fake_owned_pid(cmd, **_kwargs):
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x300\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_owned_pid),
        ):
            wid = dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid, 0), 0x300)

        # PID-namespace positive: search --pid is empty, --class dev.paintedwolf.code discovers
        # 0x400, getwindowpid returns inner PID 2, and authoritative XRes host PID confirms 4242
        # (without xprop or getwindowclassname).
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
            mock.patch.object(dps.shutil, "which", return_value=None),
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_pidns),
        ):
            wid = dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid, 0), 0x401)

        def fake_foreign_pid(cmd, **_kwargs):
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x100\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(
                dps,
                "_x11_window_local_client_pid",
                side_effect=lambda _env, wid: 4242 if int(wid, 0) == 0x100 else 9999,
            ),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_foreign_pid),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")

        # Same-label foreign target & spoofed _NET_WM_PID negative controls:
        # foreign XRes host PID (9999) or unavailable XRes (None) MUST refuse without activating.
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
                mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
                mock.patch.object(dps, "_x11_window_local_client_pid", return_value=xres_pid),
                mock.patch.object(dps.subprocess, "run", side_effect=fake_same_label_foreign),
            ):
                with self.assertRaises(CaseUnavailable) as neg_ctx:
                    dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
            self.assertEqual(str(neg_ctx.exception), expected_err)
            self.assertEqual([c for c in seen_cmds if c[1] in ("windowactivate", "windowfocus")], [])

        # Foreign --pid hit masking valid namespaced window: BOTH windows present at once.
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
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(
                dps,
                "_x11_window_local_client_pid",
                side_effect=lambda _env, wid: 4242 if int(wid, 0) == 0x400 else 9999,
            ),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_both_present),
        ):
            wid_both = dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", pids=[4242])
        self.assertEqual(int(wid_both, 0), 0x400)
        self.assertNotIn(["/usr/bin/xdotool", "windowactivate", "--sync", "0x999"], both_cmds)

    def test_primary_selection_wrong_sibling_foreign_ewmh_and_wayland_display_scoping_fail_closed(self):
        # 1) Pinned window_id="0x100" must reject a sibling window 0x200 of the same PID.
        def fake_pinned_sibling(cmd, **_kwargs):
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x200\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_pinned_sibling),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._activate_x11_window(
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
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_foreign_ewmh),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._activate_x11_window(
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
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_wrong_sibling_geo),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._readback_primary_via_app_copy(
                    composer_in_100,
                    {"DISPLAY": ":99"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "primary-marker",
                    "clip-marker",
                    ui=fake_ui,
                    pids=[4242],
                )
        self.assertEqual(str(ctx.exception), "installed-app-composer-geometry-outside-window")
        self.assertEqual(dispatched_keys, [])

        # 4) Stale DISPLAY in os.environ must not leak into Wayland session.
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.dict(os.environ, {"DISPLAY": ":0"}, clear=False),
            mock.patch.object(dps.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dps, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dps, "interactive_window", return_value={"visible": True}),
            mock.patch.object(
                dps,
                "session_environment",
                return_value={"WAYLAND_DISPLAY": "wayland-0", "XDG_SESSION_TYPE": "wayland"},
            ),
        ):
            res = dps.execute_primary_selection(BINDING, Path(tmp))
            obs = json.loads((Path(tmp) / "clipboard" / "primary-selection" / "execution.json").read_text())["observations"]
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "installed-desktop-x11-display-unavailable")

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
                wid = b"0x555\n" if focused["done"] else b"0x999\n"
                return SimpleNamespace(returncode=0, stdout=wid, stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(dps.subprocess, "run", side_effect=fake_run):
            wid = dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x555")

        self.assertEqual(wid, "0x555")
        self.assertEqual(
            calls,
            [
                ["/usr/bin/xdotool", "windowactivate", "--sync", "0x555"],
                ["/usr/bin/xdotool", "getactivewindow"],
                ["/usr/bin/xdotool", "windowfocus", "--sync", "0x555"],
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
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            if cmd[1] == "getwindowfocus":
                # Even if windowfocus moved X11 input focus to the owned window while
                # EWMH _NET_ACTIVE_WINDOW stayed on a stale foreign window, we must fail closed.
                return SimpleNamespace(returncode=0, stdout=b"0x555\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(
                dps,
                "_x11_window_local_client_pid",
                side_effect=lambda _env, wid: 4242 if int(wid, 0) == 0x555 else 9999,
            ),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x555", pids=[4242])
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertEqual(
            calls,
            [
                ["/usr/bin/xdotool", "windowactivate", "--sync", "0x555"],
                ["/usr/bin/xdotool", "getactivewindow"],
                ["/usr/bin/xdotool", "windowfocus", "--sync", "0x555"],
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
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dps, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dps, "_x11_window_local_client_pid", return_value=4242),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_run),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dps._activate_x11_window({"DISPLAY": ":99"}, "/usr/bin/xdotool", window_id="0x555", pids=[4242])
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
            mock.patch.object(dps._x11_ownership.shutil, "which", return_value="/usr/bin/gdbus"),
            mock.patch.object(dps.subprocess, "run", side_effect=fake_run),
        ):
            wid = dps._activate_x11_window(env, "/usr/bin/xdotool", window_id="0x555")
        self.assertEqual(wid, "0x555")
        self.assertEqual(calls[0][0], "/usr/bin/gdbus")
        self.assertIn("OverviewActive", calls[0])
        self.assertIn("<false>", calls[0])
        self.assertEqual(calls[1], ["/usr/bin/xdotool", "windowactivate", "--sync", "0x555"])
