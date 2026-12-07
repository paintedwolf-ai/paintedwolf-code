"""Unit and broken-app negative-control tests for portal file-chooser drivers."""
from __future__ import annotations

import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_portal_files
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}

_OPEN_FILE_LOG_ONE = """\
method call time=1.0 sender=:1.4 -> destination=org.freedesktop.portal.Desktop serial=10 path=/org/freedesktop/portal/desktop; interface=org.freedesktop.portal.FileChooser; member=OpenFile
   string "wayland:3f80a2c4e34f617538d3b8eca55576c0"
   string "Open project folder"
   array [
      dict entry(
         string "directory"
         variant             boolean true
      )
      dict entry(
         string "modal"
         variant             boolean true
      )
   ]
"""

_CANCEL_SIGNAL_LOG = """\
signal time=1.5 sender=:1.8 -> destination=:1.4 serial=22 path=/org/freedesktop/portal/desktop/request/1_4/t1; interface=org.freedesktop.portal.Request; member=Response
   uint32 1
   array []
"""


class _FakeAction:
    def __init__(self, callback=None, *, n_actions: int = 1, succeed: bool = True):
        self.nActions = n_actions
        self._callback = callback
        self._succeed = succeed

    def doAction(self, index: int) -> bool:
        if self._callback is not None:
            self._callback()
        return self._succeed


class _FakeNode:
    def __init__(self, role: int, name: str, *, children: list[_FakeNode] | None = None, on_action=None, visible: bool = True):
        self._role = role
        self.name = name
        self._children = children or []
        self._on_action = on_action
        self._visible = visible

    @property
    def childCount(self) -> int:
        return len(self._children)

    def getChildAtIndex(self, index: int) -> _FakeNode:
        return self._children[index]

    def getRole(self) -> int:
        return self._role

    def queryAction(self) -> _FakeAction:
        return _FakeAction(self._on_action)


class _FakeApp:
    def __init__(
        self,
        *,
        crash_after_clicks: int | None = None,
        health_status: int = 200,
        capture_complete: bool | None = True,
        enter_error: Exception | None = None,
    ):
        self._crash_after = crash_after_clicks
        self._clicks = 0
        self._health = health_status
        self._enter_error = enter_error
        self.observations = {"session": {}, "output_limit": False}
        if capture_complete is not None:
            self.observations["capture_complete"] = capture_complete
        self.process = SimpleNamespace(poll=self._poll, returncode=-6)
        self.stopped = False

    def _poll(self):
        if self._crash_after is not None and self._clicks >= self._crash_after:
            return -6  # SIGABRT
        return None

    def __enter__(self):
        if self._enter_error is not None:
            raise self._enter_error
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"app-stdout": b"", "app-stderr": b""}


class _FakeUI:
    """Matches real DesktopUI signatures: windows(), descendants(), visible(), find(role, name), click(name)."""

    ROLE_PUSH_BUTTON = 1
    ROLE_RADIO_BUTTON = 2

    def __init__(self, app: _FakeApp, *, on_open_click, controls: list[_FakeNode] | None = None):
        self.app = app
        self.on_open_click = on_open_click
        self.api = SimpleNamespace(
            ROLE_PUSH_BUTTON=self.ROLE_PUSH_BUTTON,
            ROLE_RADIO_BUTTON=self.ROLE_RADIO_BUTTON,
        )
        self.controls = controls if controls is not None else [_FakeNode(self.ROLE_PUSH_BUTTON, "Open a folder\u2026")]
        self.clicked_names: list[str] = []

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def windows(self, deadline=None):
        yield ({"pid": 123}, object())

    def descendants(self, window, deadline=None):
        yield from self.controls

    def visible(self, node) -> bool:
        return getattr(node, "_visible", True)

    def find(self, role: int, name: str):
        for node in self.controls:
            if node.getRole() == role and node.name == name and self.visible(node):
                return node
        raise CaseUnavailable("not-found")

    def click(self, name: str) -> None:
        node = self.find(self.ROLE_PUSH_BUTTON, name)
        self.clicked_names.append(name)
        if node._on_action is not None:
            node._on_action()
        if "Open a folder" in name:
            self.app._clicks += 1
            self.on_open_click(self.app._clicks)


class _FakeMonitor:
    def __init__(self, state: dict):
        self.state = state

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def snapshot(self) -> str:
        return self.state["log"]


class PortalFileDriverTests(unittest.TestCase):
    def _run_case(
        self,
        case: str,
        *,
        app: _FakeApp | None = None,
        emit_open_call: bool = True,
        emit_second_open_call: bool = True,
        emit_cancel_response: bool = True,
        emit_second_cancel_response: bool = True,
        dismiss_succeeds: bool = True,
        open_log_override: str | None = None,
        window_ok: bool = True,
        small_screen_result: dict | Exception | None = None,
        portal_loss_result: dict | Exception | None = None,
        dbus_monitor_present: bool = True,
        gdbus_stdout: bytes = b"(true,)\n",
        gdbus_rc: int = 0,
    ) -> dict:
        app = app or _FakeApp()
        mon_state = {"log": "", "dismiss_calls": 0}

        def on_open(n: int):
            if n == 1 and emit_open_call:
                mon_state["log"] += open_log_override if open_log_override is not None else _OPEN_FILE_LOG_ONE
            elif n >= 2 and emit_second_open_call:
                mon_state["log"] += _OPEN_FILE_LOG_ONE

        def on_dismiss(env):
            mon_state["dismiss_calls"] += 1
            if not dismiss_succeeds:
                return False
            if mon_state["dismiss_calls"] == 1 and emit_cancel_response:
                mon_state["log"] += _CANCEL_SIGNAL_LOG
            elif mon_state["dismiss_calls"] >= 2 and emit_second_cancel_response:
                mon_state["log"] += _CANCEL_SIGNAL_LOG
            return True

        def fake_small_screen(binding):
            if isinstance(small_screen_result, Exception):
                raise small_screen_result
            if small_screen_result is None:
                raise CaseUnavailable("small-screen-viewport-and-folder-return-fixture-not-configured-in-session")
            return small_screen_result

        def fake_loss(binding):
            if isinstance(portal_loss_result, Exception):
                raise portal_loss_result
            if portal_loss_result is None:
                raise CaseUnavailable("isolated-no-portal-dbus-fixture-not-configured-in-session")
            return portal_loss_result

        def fake_which(name: str):
            if name == "dbus-monitor" and not dbus_monitor_present:
                return None
            return f"/usr/bin/{name}"

        win_return = {"visible": window_ok, "defunct": not window_ok, "sensitive": window_ok}
        clock = {"t": 0.0}

        def fast_mono():
            clock["t"] += 5.0
            return clock["t"]

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(desktop_portal_files, "InstalledApp", return_value=app),
                mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":99"}),
                mock.patch.object(desktop_portal_files, "interactive_window", return_value=win_return),
                mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", side_effect=lambda env: _FakeMonitor(mon_state)),
                mock.patch.object(desktop_portal_files, "DesktopUI", side_effect=lambda a: _FakeUI(a, on_open_click=on_open)),
                mock.patch.object(desktop_portal_files, "_dismiss_portal_dialog", side_effect=on_dismiss),
                mock.patch.object(desktop_portal_files, "_verify_small_screen_geometry_and_folder_return", side_effect=fake_small_screen),
                mock.patch.object(desktop_portal_files, "_verify_portal_loss_fail_closed", side_effect=fake_loss),
                mock.patch.object(desktop_portal_files.shutil, "which", side_effect=fake_which),
                mock.patch.object(desktop_portal_files.subprocess, "run", return_value=SimpleNamespace(returncode=gdbus_rc, stdout=gdbus_stdout)),
                mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
                mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=fast_mono),
            ):
                result = desktop_portal_files.execute_portal_file_case(BINDING, "external-files", case, root)
            doc = json.loads((root / "external-files" / case / "execution.json").read_text())
            return {**result, "observations": doc["observations"]}

    # 1. external-files/small-screen-folder-picker
    def test_small_screen_folder_picker_full_pass_and_honest_partial_unverified(self):
        passed = self._run_case(
            "small-screen-folder-picker",
            small_screen_result={"small_screen_constrained": True, "returned_folder_path": "/tmp/fixture"},
        )
        self.assertEqual(passed["status"], "passed")
        calls = passed["observations"]["portal_open_file_calls"]
        self.assertEqual(len(calls), 1)
        self.assertTrue(calls[0]["directory"])
        self.assertTrue(calls[0]["modal"])
        self.assertTrue(calls[0]["parent_window"].startswith("wayland:"))
        self.assertEqual(passed["observations"]["sub_assertions"]["portal_open_file_and_cancel"], "passed")
        self.assertEqual(passed["observations"]["sub_assertions"]["small_screen_geometry_and_folder_return"], "passed")

        # Partial pass (no small-screen viewport / folder return fixture) MUST return unverified, never passed
        partial = self._run_case("small-screen-folder-picker", small_screen_result=None)
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["sub_assertions"]["portal_open_file_and_cancel"], "passed")
        self.assertIn("unverified", partial["observations"]["sub_assertions"]["small_screen_geometry_and_folder_return"])

    def test_small_screen_folder_picker_negative_controls_fail_closed(self):
        # Zero portal D-Bus call -> failed
        self.assertEqual(self._run_case("small-screen-folder-picker", emit_open_call=False)["status"], "failed")
        # App crashes with SIGABRT on click -> failed
        self.assertEqual(
            self._run_case("small-screen-folder-picker", app=_FakeApp(crash_after_clicks=1))["status"], "failed"
        )
        # Window defunct / focus lost -> failed
        self.assertEqual(self._run_case("small-screen-folder-picker", window_ok=False)["status"], "failed")
        # Engine unhealthy -> failed
        self.assertEqual(self._run_case("small-screen-folder-picker", app=_FakeApp(health_status=503))["status"], "failed")
        # Missing parent_window / directory in OpenFile -> failed
        bad_call = 'interface=org.freedesktop.portal.FileChooser; member=OpenFile\n   string ""\n'
        self.assertEqual(self._run_case("small-screen-folder-picker", open_log_override=bad_call)["status"], "failed")
        # Portal dismiss fails -> failed
        self.assertEqual(self._run_case("small-screen-folder-picker", dismiss_succeeds=False)["status"], "failed")
        # Small-screen contract returns missing returned_folder_path -> failed
        self.assertEqual(
            self._run_case(
                "small-screen-folder-picker",
                small_screen_result={"small_screen_constrained": True, "returned_folder_path": ""},
            )["status"],
            "failed",
        )
        # capture_complete=False on passing run -> failed
        self.assertEqual(
            self._run_case(
                "small-screen-folder-picker",
                app=_FakeApp(capture_complete=False),
                small_screen_result={"small_screen_constrained": True, "returned_folder_path": "/tmp/fixture"},
            )["status"],
            "failed",
        )

    def test_small_screen_folder_picker_preserves_unverified_when_prerequisites_missing(self):
        out = self._run_case("small-screen-folder-picker", dbus_monitor_present=False)
        self.assertEqual(out["status"], "unverified")
        self.assertEqual(out["observations"]["reason"], "dbus-monitor-unavailable")

        # gdbus NameHasOwner returns (false,) with rc=0 -> MUST be unverified, not passed/failed
        no_portal = self._run_case("small-screen-folder-picker", gdbus_stdout=b"(false,)\n", gdbus_rc=0)
        self.assertEqual(no_portal["status"], "unverified")
        self.assertEqual(no_portal["observations"]["reason"], "xdg-desktop-portal-unavailable")

        # Pre-launch CaseUnavailable with capture_complete=None MUST preserve unverified (never overwrite to failed)
        pre_launch = self._run_case(
            "small-screen-folder-picker",
            app=_FakeApp(capture_complete=None, enter_error=CaseUnavailable("no-graphical-session")),
        )
        self.assertEqual(pre_launch["status"], "unverified")
        self.assertEqual(pre_launch["observations"]["reason"], "no-graphical-session")

    # 2. external-files/portal-cancel-denial-and-loss
    def test_portal_cancel_denial_and_loss_full_pass_and_honest_partial_unverified(self):
        passed = self._run_case(
            "portal-cancel-denial-and-loss",
            portal_loss_result={"alive": True, "structured_error_surfaced": True},
        )
        self.assertEqual(passed["status"], "passed")
        self.assertEqual(passed["observations"]["sub_assertions"]["cancel_and_reopen"], "passed")
        self.assertEqual(passed["observations"]["sub_assertions"]["portal_loss_fail_closed"], "passed")
        self.assertTrue(passed["observations"]["second_cancel_response_observed"])

        partial = self._run_case("portal-cancel-denial-and-loss", portal_loss_result=None)
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["sub_assertions"]["cancel_and_reopen"], "passed")
        self.assertIn("unverified", partial["observations"]["sub_assertions"]["portal_loss_fail_closed"])

    def test_portal_cancel_denial_and_loss_negative_controls_fail_closed(self):
        # Missing first response=1 cancel signal -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", emit_cancel_response=False)["status"], "failed"
        )
        # Missing second response=1 cancel signal -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", emit_second_cancel_response=False)["status"], "failed"
        )
        # Portal dismiss returns False -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", dismiss_succeeds=False)["status"], "failed"
        )
        # Second reopen fails to emit OpenFile -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", emit_second_open_call=False)["status"], "failed"
        )
        # App crashes on cancel -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", app=_FakeApp(crash_after_clicks=1))["status"], "failed"
        )
        # Unhandled portal loss (app crashes or no structured error) -> failed
        self.assertEqual(
            self._run_case(
                "portal-cancel-denial-and-loss",
                portal_loss_result={"alive": False, "structured_error_surfaced": False},
            )["status"],
            "failed",
        )
        # capture_complete=False on passing run -> failed
        self.assertEqual(
            self._run_case(
                "portal-cancel-denial-and-loss",
                app=_FakeApp(capture_complete=False),
                portal_loss_result={"alive": True, "structured_error_surfaced": True},
            )["status"],
            "failed",
        )

    # 3. Direct helper coverage: onboarding, _click_open_folder, _DbusPortalMonitor, _dismiss_portal_dialog, hooks
    def test_dismiss_onboarding_selects_files_and_chat_radio_then_continues(self):
        app = _FakeApp()
        ui = _FakeUI(app, on_open_click=lambda _n: None, controls=[])
        step = {"idx": 0}

        def advance_to_welcome():
            step["idx"] = 1
            ui.controls = [_FakeNode(_FakeUI.ROLE_PUSH_BUTTON, "Get started", on_action=advance_to_home)]

        def advance_to_home():
            step["idx"] = 2
            ui.controls = [_FakeNode(_FakeUI.ROLE_PUSH_BUTTON, "Open a folder\u2026")]

        ui.controls = [
            _FakeNode(_FakeUI.ROLE_RADIO_BUTTON, "Files and chat"),
            _FakeNode(_FakeUI.ROLE_PUSH_BUTTON, "Continue", on_action=advance_to_welcome),
        ]
        with mock.patch.object(desktop_portal_files.time, "sleep", return_value=None):
            clicked = desktop_portal_files._dismiss_onboarding(ui)
        self.assertEqual(clicked, ["Files and chat", "Continue", "Get started"])

    def test_click_open_folder_raises_case_failed_when_missing(self):
        app = _FakeApp()
        ui = _FakeUI(app, on_open_click=lambda _n: None, controls=[])
        clock = {"t": 0.0}

        def tick():
            clock["t"] += 10.0
            return clock["t"]

        with (
            mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
            mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=tick),
        ):
            with self.assertRaises(CaseFailed):
                desktop_portal_files._click_open_folder(ui)

    def test_dbus_portal_monitor_reads_pipe_and_handles_terminate_and_kill(self):
        r_fd, w_fd = os.pipe()
        os.write(w_fd, b"member=OpenFile\n")
        os.close(w_fd)
        reader = os.fdopen(r_fd, "rb", buffering=0)
        fake_proc = SimpleNamespace(
            stdout=reader,
            terminate=mock.Mock(),
            communicate=mock.Mock(return_value=(b"tail", b"")),
            kill=mock.Mock(),
        )
        with (
            mock.patch.object(desktop_portal_files.subprocess, "Popen", return_value=fake_proc),
            mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
        ):
            with desktop_portal_files._DbusPortalMonitor({"DISPLAY": ":99"}) as mon:
                snap = mon.snapshot()
            self.assertIn("member=OpenFile", snap)
            self.assertIn("tail", mon._buf)
            fake_proc.terminate.assert_called_once()
        reader.close()

        # Timeout on communicate falls back to kill()
        kill_proc = SimpleNamespace(
            stdout=None,
            terminate=mock.Mock(),
            communicate=mock.Mock(side_effect=RuntimeError("timeout")),
            kill=mock.Mock(),
        )
        with (
            mock.patch.object(desktop_portal_files.subprocess, "Popen", return_value=kill_proc),
            mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
        ):
            with desktop_portal_files._DbusPortalMonitor({"DISPLAY": ":99"}):
                pass
            kill_proc.kill.assert_called_once()

    def test_dismiss_portal_dialog_atspi_and_xdotool_fallback(self):
        invoked = {"called": False}
        cancel_btn = _FakeNode(1, "Cancel", on_action=lambda: invoked.__setitem__("called", True))
        portal_app = _FakeNode(0, "xdg-desktop-portal-gtk", children=[cancel_btn])
        other_app = _FakeNode(0, "gnome-shell", children=[])
        desktop_node = _FakeNode(0, "desktop", children=[other_app, portal_app])
        fake_pyatspi = SimpleNamespace(
            ROLE_PUSH_BUTTON=1,
            Registry=SimpleNamespace(getDesktop=lambda _idx: desktop_node),
        )
        with mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}):
            self.assertTrue(desktop_portal_files._dismiss_portal_dialog({"DISPLAY": ":99"}))
        self.assertTrue(invoked["called"])

        # Fallback to xdotool when no portal AT-SPI window exists
        empty_desktop = _FakeNode(0, "desktop", children=[])
        fake_pyatspi_empty = SimpleNamespace(
            ROLE_PUSH_BUTTON=1,
            Registry=SimpleNamespace(getDesktop=lambda _idx: empty_desktop),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi_empty}),
            mock.patch.object(desktop_portal_files.shutil, "which", return_value="/usr/bin/xdotool"),
            mock.patch.object(desktop_portal_files.subprocess, "run", return_value=SimpleNamespace(returncode=0)),
        ):
            self.assertTrue(desktop_portal_files._dismiss_portal_dialog({"DISPLAY": ":99"}))

        # Returns False when neither AT-SPI nor xdotool is available
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi_empty}),
            mock.patch.object(desktop_portal_files.shutil, "which", return_value=None),
        ):
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({}))

    def test_default_unimplemented_hooks_and_unknown_case_fail_honestly(self):
        with self.assertRaises(CaseUnavailable):
            desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
        with self.assertRaises(CaseUnavailable):
            desktop_portal_files._verify_portal_loss_fail_closed(BINDING)
        with tempfile.TemporaryDirectory() as tmp:
            out = desktop_portal_files.execute_portal_file_case(BINDING, "external-files", "unknown-case", Path(tmp))
            self.assertEqual(out["status"], "unverified")

    def test_desktop_dispatcher_routes_both_portal_file_cases(self):
        sentinel = {"status": "passed", "id": "sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            for capability, case in sorted(desktop_portal_files.PORTAL_FILE_CASES):
                with mock.patch.object(desktop, "execute_portal_file_case", return_value=sentinel) as mocked:
                    out = desktop.execute(BINDING, capability, case, Path(tmp))
                self.assertEqual(out, sentinel)
                mocked.assert_called_once()

    def test_navigate_to_home_from_focused_project_via_brand_or_switcher(self):
        # Path 1: Brand button ("Painted Wolf Code") returns to HomeView exposing "Open a folder…".
        state = {"view": "project"}

        class _FocusedUI:
            api = SimpleNamespace(ROLE_PUSH_BUTTON=1, ROLE_RADIO_BUTTON=2)

            def windows(self, _deadline=None):
                if state["view"] == "project":
                    btns = [_FakeNode(1, "Painted Wolf Code"), _FakeNode(1, "Switch project \u2014 alpha")]
                else:
                    btns = [_FakeNode(1, "Open a folder\u2026")]
                return [(None, _FakeNode(0, "win", children=btns))]

            def descendants(self, win, _deadline=None):
                return list(win._children)

            def visible(self, node):
                return node._visible

            def click(self, label):
                if label == "Painted Wolf Code":
                    state["view"] = "home"

        with mock.patch.object(desktop_portal_files.time, "sleep", return_value=None):
            actions = desktop_portal_files._navigate_to_home_for_open_folder(_FocusedUI())
            self.assertEqual(actions, ["Painted Wolf Code"])
            self.assertEqual(desktop_portal_files._click_open_folder(_FocusedUI()), "Open a folder\u2026")

        # Path 2: Project switcher ("Switch project — alpha") -> "Manage all projects…" -> HomeView.
        switcher_state = {"view": "project"}

        class _SwitcherUI:
            api = SimpleNamespace(ROLE_PUSH_BUTTON=1, ROLE_RADIO_BUTTON=2)

            def windows(self, _deadline=None):
                if switcher_state["view"] == "project":
                    btns = [_FakeNode(1, "Switch project \u2014 alpha")]
                elif switcher_state["view"] == "launcher":
                    btns = [_FakeNode(1, "Manage all projects\u2026")]
                else:
                    btns = [_FakeNode(1, "Open a folder\u2026")]
                return [(None, _FakeNode(0, "win", children=btns))]

            def descendants(self, win, _deadline=None):
                return list(win._children)

            def visible(self, node):
                return node._visible

            def click(self, label):
                if label == "Switch project \u2014 alpha":
                    switcher_state["view"] = "launcher"
                elif label == "Manage all projects\u2026":
                    switcher_state["view"] = "home"

        with mock.patch.object(desktop_portal_files.time, "sleep", return_value=None):
            actions = desktop_portal_files._navigate_to_home_for_open_folder(_SwitcherUI())
            self.assertEqual(actions, ["Switch project \u2014 alpha", "Manage all projects\u2026"])
            self.assertEqual(desktop_portal_files._click_open_folder(_SwitcherUI()), "Open a folder\u2026")

        # Negative control: missing "Open a folder…" after navigation fails closed with visible buttons.
        class _BrokenUI:
            api = SimpleNamespace(ROLE_PUSH_BUTTON=1, ROLE_RADIO_BUTTON=2)

            def windows(self, _deadline=None):
                return [(None, _FakeNode(0, "win", children=[_FakeNode(1, "Settings")]))]

            def descendants(self, win, _deadline=None):
                return list(win._children)

            def visible(self, node):
                return True

            def click(self, _label):
                pass

        with (
            mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
            mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=[0.0, 0.0, 0.0, 10.0, 10.0, 10.0]),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                desktop_portal_files._click_open_folder(_BrokenUI())
            self.assertEqual(ctx.exception.observations, {"visible_push_buttons": ["Settings"]})

    def test_picker_activates_only_the_exact_fixture_folder_and_accept_control(self):
        for accept_action in (True, False):
            with self.subTest(accept_action=accept_action):
                def node(name, x, *, children=(), role=0):
                    accessible = _FakeNode(role, name, children=list(children))
                    extent = SimpleNamespace(x=x, y=10, width=8, height=4)
                    accessible.queryComponent = lambda: SimpleNamespace(getExtents=lambda _: extent)
                    return accessible
                accept = node("Select", 120, role=1)
                accept.queryAction = lambda: _FakeAction(succeed=accept_action)
                portal = node("xdg-desktop-portal-gtk", 0, children=[
                    node("Home", 20), node("probe-extra", 40), node("probe", 80), accept,
                ])
                desktop_node = node("Desktop", 0, children=[node("Other application", 10), portal])
                atspi = SimpleNamespace(Registry=SimpleNamespace(getDesktop=lambda _: desktop_node),
                                        DESKTOP_COORDS=0, ROLE_PUSH_BUTTON=1)
                with mock.patch.dict(sys.modules, {"pyatspi": atspi}), \
                        mock.patch.object(desktop_portal_files.subprocess, "run") as run, \
                        mock.patch.object(desktop_portal_files.time, "sleep"):
                    result = desktop_portal_files._select_portal_folder_via_ui({}, "99", Path("/tmp/probe"))
                commands = [call.args[0] for call in run.call_args_list]
                self.assertEqual(commands[0], ["xdotool", "windowactivate", "--sync", "99"])
                positions = [cmd[3] for cmd in commands if cmd[1] == "mousemove"]
                self.assertEqual(positions, ["24", "84"] if accept_action else ["24", "84", "124"])
                self.assertEqual(result, {"clicked_button": "Select", "target_dir": "/tmp/probe"})

    def test_picker_with_no_accessible_accept_button_uses_the_portal_keyboard(self):
        atspi = SimpleNamespace(Registry=SimpleNamespace(getDesktop=lambda _: _FakeNode(0, "Desktop")))
        with mock.patch.dict(sys.modules, {"pyatspi": atspi}), \
                mock.patch.object(desktop_portal_files.subprocess, "run") as run, \
                mock.patch.object(desktop_portal_files.time, "sleep"):
            result = desktop_portal_files._select_portal_folder_via_ui({}, "42", Path("/tmp/probe"))
        self.assertIsNone(result["clicked_button"])
        self.assertEqual(run.call_args.args[0], ["xdotool", "key", "--clearmodifiers", "Return"])

    def test_parse_accepted_folder_uris_and_small_screen_return_driver(self):
        accepted_log = (
            'signal time=2.0 sender=:1.8 -> destination=:1.4 serial=30 '
            'path=/org/freedesktop/portal/desktop/request/1_4/t2; '
            'interface=org.freedesktop.portal.Request; member=Response\n'
            '   uint32 0\n'
            '   array [\n'
            '      dict entry(\n'
            '         string "uris"\n'
            '         variant array [ string "file:///home/paintedwolf-test/d253-pick-folder" ]\n'
            '      )\n'
            '   ]\n'
        )
        self.assertEqual(
            desktop_portal_files._parse_accepted_folder_uris(accepted_log),
            ["file:///home/paintedwolf-test/d253-pick-folder"],
        )
        self.assertEqual(desktop_portal_files._parse_accepted_folder_uris(_CANCEL_SIGNAL_LOG), [])

        # Without xrandr/xdotool, _verify_small_screen_geometry_and_folder_return raises CaseUnavailable honestly
        with mock.patch.object(desktop_portal_files.shutil, "which", return_value=None):
            with self.assertRaises(CaseUnavailable):
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)

        # With mocked xrandr (800x600) + xdotool + portal Response uint32 0, returns structured contract
        fake_app = _FakeApp()
        fake_app.observations["session"] = {"Display": ":0", "Type": "x11"}

        selected = []
        wrong_folder = False

        def select_folder(_env, _wid, path):
            self.assertTrue(path.is_dir())
            selected.append(path)
            return {"clicked_button": "Select"}

        class _FakeMonitor:
            def __init__(self, _env):
                pass
            def __enter__(self):
                return self
            def __exit__(self, *args):
                return False
            def snapshot(self):
                if wrong_folder:
                    return accepted_log
                return accepted_log.replace("file:///home/paintedwolf-test/d253-pick-folder", selected[-1].as_uri())

        def fake_run(cmd, **kwargs):
            if cmd[0] == "/usr/bin/xrandr" and "--current" in cmd:
                return SimpleNamespace(returncode=0, stdout="Screen 0: current 1280 x 900\n   800x600 60.00\n", stderr="")
            if cmd[0] == "/usr/bin/xrandr" and "-s" in cmd:
                return SimpleNamespace(returncode=0, stdout="", stderr="")
            if cmd[0] == "/usr/bin/xdotool" and "search" in cmd:
                return SimpleNamespace(returncode=0, stdout="23071331\n", stderr="")
            if cmd[0] == "/usr/bin/xdotool" and "getwindowgeometry" in cmd:
                return SimpleNamespace(returncode=0, stdout="WINDOW=23071331\nX=2\nY=40\nWIDTH=798\nHEIGHT=575\n", stderr="")
            return SimpleNamespace(returncode=0, stdout="", stderr="")

        with (
            mock.patch.dict(desktop_portal_files.os.environ, {"DISPLAY": ":0"}, clear=False),
            mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(desktop_portal_files, "InstalledApp", return_value=fake_app),
            mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
            mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
            mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", _FakeMonitor),
            mock.patch.object(desktop_portal_files, "DesktopUI", lambda _a: _FakeUI(_a, on_open_click=lambda: None)),
            mock.patch.object(desktop_portal_files, "_dismiss_onboarding", return_value=[]),
            mock.patch.object(desktop_portal_files, "_navigate_to_home_for_open_folder", return_value=[]),
            mock.patch.object(desktop_portal_files, "_click_open_folder", return_value="Open a folder\u2026"),
            mock.patch.object(desktop_portal_files, "_select_portal_folder_via_ui", side_effect=select_folder),
            mock.patch.object(desktop_portal_files, "_verify_app_alive_and_focused", return_value={"health": 200}),
            mock.patch.object(desktop_portal_files.subprocess, "run", side_effect=fake_run),
            mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
        ):
            res = desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
            wrong_folder = True
            with self.assertRaisesRegex(CaseFailed, "different folder"):
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
        self.assertTrue(res["small_screen_constrained"])
        self.assertEqual(res["viewport"], "800x600")
        self.assertEqual(res["response_code"], 0)
        self.assertEqual(res["returned_folder_path"], str(selected[0]))
        self.assertFalse(selected[0].exists())
