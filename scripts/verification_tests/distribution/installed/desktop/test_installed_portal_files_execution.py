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
         string "handle_token"
         variant             string "t1"
      )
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

_OPEN_FILE_LOG_TWO = """\
method call time=2.0 sender=:1.4 -> destination=org.freedesktop.portal.Desktop serial=11 path=/org/freedesktop/portal/desktop; interface=org.freedesktop.portal.FileChooser; member=OpenFile
   string "wayland:3f80a2c4e34f617538d3b8eca55576c0"
   string "Open project folder"
   array [
      dict entry(
         string "handle_token"
         variant             string "t2"
      )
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

_OPEN_FILE_LOG_NO_TOKEN = """\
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

_CANCEL_SIGNAL_LOG_TWO = """\
signal time=2.5 sender=:1.8 -> destination=:1.4 serial=23 path=/org/freedesktop/portal/desktop/request/1_4/t2; interface=org.freedesktop.portal.Request; member=Response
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
        self.pid = 1771
        self.flags = {1, 2, 3, 4, 5} if visible else set()
        self.parent = None
        for child in self._children:
            if child is not None:
                child.parent = self

    def getState(self):
        return SimpleNamespace(contains=self.flags.__contains__)

    def get_process_id(self):
        return self.pid

    @property
    def childCount(self) -> int:
        return len(self._children)

    def getChildAtIndex(self, index: int) -> _FakeNode:
        return self._children[index]

    def getRole(self) -> int:
        return self._role

    def queryAction(self) -> _FakeAction:
        return _FakeAction(self._on_action)


def _api(get_desktop):
    return SimpleNamespace(
        ROLE_PUSH_BUTTON=1, ROLE_DIALOG=22, ROLE_FRAME=23, ROLE_FILE_CHOOSER=24,
        STATE_SHOWING=1, STATE_SENSITIVE=2, STATE_ENABLED=3, STATE_VISIBLE=4,
        STATE_ACTIVE=5, STATE_SELECTED=6, STATE_DEFUNCT=9, DESKTOP_COORDS=0,
        Registry=SimpleNamespace(getDesktop=get_desktop),
    )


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
        second_open_log_override: str | None = None,
        window_ok: bool = True,
        small_screen_result: dict | Exception | None = None,
        portal_loss_result: dict | Exception | None = None,
        dbus_monitor_present: bool = True,
        gdbus_stdout: bytes = b"(true,)\n",
        gdbus_rc: int = 0,
    ) -> dict:
        app = app or _FakeApp()
        mon_state = {"log": "", "open_calls": 0, "dismiss_calls": 0}

        def on_open(n: int):
            mon_state["open_calls"] = n
            if n == 1 and emit_open_call:
                mon_state["log"] += open_log_override if open_log_override is not None else _OPEN_FILE_LOG_ONE
            elif n >= 2 and emit_second_open_call:
                mon_state["log"] += second_open_log_override if second_open_log_override is not None else _OPEN_FILE_LOG_TWO

        def on_dismiss(env):
            mon_state["dismiss_calls"] += 1
            if not dismiss_succeeds:
                return False
            if mon_state["open_calls"] <= 1 and emit_cancel_response:
                mon_state["log"] += _CANCEL_SIGNAL_LOG
            elif mon_state["open_calls"] >= 2 and emit_second_cancel_response:
                mon_state["log"] += _CANCEL_SIGNAL_LOG_TWO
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
        self.assertEqual(self._run_case("small-screen-folder-picker", emit_cancel_response=False)["status"], "failed")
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

    def test_gtk4_inactive_frame_requires_stable_exact_x11_focus(self):
        actions = []
        button = _FakeNode(1, "Cancel", on_action=lambda: actions.append("cancel"))
        frame = _FakeNode(22, "Choose", children=[button])
        portal = _FakeNode(0, "Portal", children=[frame])
        desktop = _FakeNode(0, "desktop", children=[portal])
        api = _api(lambda _: desktop)
        frame.flags.remove(api.STATE_ACTIVE)
        chooser = desktop_portal_files.chooser
        env = {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"}
        dismiss = desktop_portal_files._dismiss_portal_dialog
        with (
            mock.patch.dict(sys.modules, {"pyatspi": api}),
            mock.patch.object(chooser, "backend", return_value=(1771, True)) as backend,
            mock.patch.object(chooser, "process_identity", return_value={"start_time_ticks": 41}) as identity,
            mock.patch.object(chooser.DesktopUI, "_active_x11_window", return_value="17") as active,
            mock.patch.object(chooser.DesktopUI, "_x11_window_local_client_pid", return_value=1771) as pid,
            mock.patch.object(chooser.subprocess, "run") as title,
        ):
            title.return_value.stdout = "Choose\n"
            self.assertTrue(dismiss(env))
            self.assertEqual(title.call_args.args[0], ["xdotool", "getwindowname", "17"])
            self.assertFalse(dismiss(dict(env, WAYLAND_DISPLAY="wayland-0")))
            self.assertFalse(dismiss(dict(env, XDG_SESSION_TYPE="wayland")))
            self.assertFalse(dismiss({}))
            backend.return_value = (1771, False)
            self.assertFalse(dismiss(env))
            backend.return_value = (1771, True)
            pid.return_value = 1772
            self.assertFalse(dismiss(env))
            pid.return_value = 1771
            title.return_value.stdout = "Choose another\n"
            self.assertFalse(dismiss(env))
            title.return_value.stdout = "Choose\n"
            active.side_effect = ["17", "18"]
            self.assertFalse(dismiss(env))
            active.side_effect = ["17", "17", "18", "18"]
            self.assertFalse(dismiss(env))
            active.side_effect = None
            identity.side_effect = [41, 41, 42, 42]
            self.assertFalse(dismiss(env))
            identity.side_effect = None
            title.side_effect = OSError()
            self.assertFalse(dismiss(env))
            title.side_effect = None
            portal._children.append(_FakeNode(22, "Choose"))
            self.assertFalse(dismiss(env))
            self.assertEqual(actions, ["cancel"])

    def test_dismiss_portal_dialog_uses_verified_atspi_cancel_only(self):
        actions = []
        cancel = _FakeNode(1, "Cancel", on_action=lambda: actions.append("cancel"))
        frame = _FakeNode(22, "Choose", children=[None, _FakeNode(1, "Cancel", visible=False), cancel])
        portal = _FakeNode(0, "Portal", children=[frame])
        unrelated = _FakeNode(0, "portal-impostor", children=[_FakeNode(22, "Other", children=[cancel])])
        unrelated.pid = 99
        desktop = _FakeNode(0, "desktop", children=[unrelated, portal])
        api = _api(lambda _: desktop)
        chooser = desktop_portal_files.chooser
        path = Path("/usr/libexec/xdg-desktop-portal-gtk")
        with (
            mock.patch.dict(sys.modules, {"pyatspi": api}),
            mock.patch.object(Path, "stat", return_value=SimpleNamespace(st_uid=os.getuid())),
            mock.patch.object(Path, "readlink", autospec=True,
                              side_effect=lambda p: path if p.parent.name == "1771" else Path("/tmp/portal")),
            mock.patch.object(desktop_portal_files.subprocess, "run") as run_mock,
        ):
            self.assertTrue(desktop_portal_files._dismiss_portal_dialog({}))
            cancel.flags.remove(api.STATE_ENABLED)
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({}))
            path = Path("/usr/libexec/xdg-desktop-portal-gnome")
            portal.toolkitName, portal.toolkitVersion = "GTK", "4.14.2"
            self.assertTrue(desktop_portal_files._dismiss_portal_dialog({}))
            portal.toolkitVersion = "3.24.0"
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({}))
            portal.toolkitVersion = "4.14.2"
            cancel.flags.remove(api.STATE_SENSITIVE)
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({}))
            cancel.flags.add(api.STATE_SENSITIVE)
            cancel.pid = 1772
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({}))
            cancel.pid = 1771
            portal._children.append(_FakeNode(22, "Second dialog"))
            self.assertIsNone(chooser.active_dialog(api))
            self.assertEqual(actions, ["cancel", "cancel"])
            run_mock.assert_not_called()

        # AT-SPI exception returns False without invoking xdotool or global Escape
        broken_pyatspi = SimpleNamespace(
            ROLE_PUSH_BUTTON=1,
            Registry=SimpleNamespace(getDesktop=mock.Mock(side_effect=RuntimeError("atspi down"))),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": broken_pyatspi}),
            mock.patch.object(desktop_portal_files.subprocess, "run") as run_mock,
        ):
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({"DISPLAY": ":99"}))
        run_mock.assert_not_called()

    def test_dismiss_portal_dialog_never_dispatches_escape_for_unmapped_or_unactionable_target(self):
        empty_desktop = _FakeNode(0, "desktop", children=[])
        fake_pyatspi_empty = SimpleNamespace(
            ROLE_PUSH_BUTTON=1,
            Registry=SimpleNamespace(getDesktop=lambda _idx: empty_desktop),
        )

        # Unmapped portal dialog -> returns False with zero subprocess / Escape dispatches
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi_empty}),
            mock.patch.object(desktop_portal_files.subprocess, "run") as run_mock,
        ):
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({"DISPLAY": ":99"}))
        run_mock.assert_not_called()

        # Unactionable (not visible) AT-SPI Cancel -> returns False with zero subprocess / Escape dispatches
        unvisible_cancel = _FakeNode(1, "Cancel", visible=False)
        portal_app = _FakeNode(0, "xdg-desktop-portal-gtk", children=[unvisible_cancel])
        desktop_unvisible = _FakeNode(0, "desktop", children=[portal_app])
        fake_pyatspi_unvisible = SimpleNamespace(
            ROLE_PUSH_BUTTON=1,
            Registry=SimpleNamespace(getDesktop=lambda _idx: desktop_unvisible),
        )
        with (
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi_unvisible}),
            mock.patch.object(desktop_portal_files.subprocess, "run") as run_mock,
        ):
            self.assertFalse(desktop_portal_files._dismiss_portal_dialog({"DISPLAY": ":99"}))
        run_mock.assert_not_called()

    def test_missing_native_fixture_and_unknown_case_remain_unverified(self):
        with mock.patch.object(desktop_portal_files.shutil, "which", return_value=None):
            with self.assertRaises(CaseUnavailable):
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
        with mock.patch("linux_release.installed_cases.portal.unavailable.shutil.which", return_value=None), \
                self.assertRaises(CaseUnavailable):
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

    def test_dismiss_portal_and_wait_for_cancel_one_shot_dismissal_and_delayed_response(self):
        # Delayed dialog (maps on poll 3) + delayed D-Bus Response (arrives 2 polls AFTER dismissal):
        # ZERO premature Escape dispatches, ONLY 1 Cancel action delivered, zero duplicate dismissals.
        state = {"poll": 0, "snapshot_reads": 0, "cancel_clicked": 0, "clicked_at_read": None}
        clock = {"t": 0.0}

        def on_cancel():
            state["cancel_clicked"] += 1
            state["clicked_at_read"] = state["snapshot_reads"]
            state["poll_at_click"] = state["poll"]

        frame = _FakeNode(22, "Chooser", children=[_FakeNode(1, "Cancel", on_action=on_cancel)])
        portal = _FakeNode(0, "portal", children=[frame])

        def get_desktop(_idx):
            state["poll"] += 1
            return _FakeNode(0, "desktop", children=[] if state["poll"] < 3 else [portal])

        class _DelayedMonitor:
            def snapshot(self) -> str:
                state["snapshot_reads"] += 1
                # Emit the exact Response signal only 2 reads AFTER the single Cancel click.
                if (
                    state["clicked_at_read"] is not None
                    and state["snapshot_reads"] >= state["clicked_at_read"] + 3
                ):
                    return (
                        "signal sender=:1.42 -> destination=:1.4 "
                        "path=/org/freedesktop/portal/desktop/request/1_4/t1; "
                        "interface=org.freedesktop.portal.Request; member=Response\n"
                        "   uint32 1\n"
                    )
                return ""

        fake_pyatspi = _api(get_desktop)

        def fake_sleep(dt):
            clock["t"] += dt

        with (
            mock.patch.object(desktop_portal_files.chooser, "backend", return_value=(1771, False)),
            mock.patch.dict(sys.modules, {"pyatspi": fake_pyatspi}),
            mock.patch.object(desktop_portal_files.subprocess, "run") as run_mock,
            mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=lambda: clock["t"]),
            mock.patch.object(desktop_portal_files.time, "sleep", side_effect=fake_sleep),
        ):
            dismissed, count = desktop_portal_files._dismiss_portal_and_wait_for_cancel(
                _DelayedMonitor(),
                {"DISPLAY": ":99"},
                1,
                request_path="/org/freedesktop/portal/desktop/request/1_4/t1",
                timeout=5.0,
            )
        self.assertTrue(dismissed)
        self.assertEqual(count, 1)
        self.assertEqual(state["poll"], state["poll_at_click"])  # Only observe D-Bus after dismissal
        self.assertEqual(state["cancel_clicked"], 1)
        self.assertEqual(state["snapshot_reads"], 5)  # Waited 2 extra polls for delayed D-Bus readback
        run_mock.assert_not_called()

    def test_portal_cancel_response_attribution_requires_exact_request_path(self):
        open_with_token = (
            "method call time=1.0 sender=:1.4 -> destination=org.freedesktop.portal.Desktop serial=10 "
            "path=/org/freedesktop/portal/desktop; interface=org.freedesktop.portal.FileChooser; member=OpenFile\n"
            '   string "wayland:3f80a2c4e34f617538d3b8eca55576c0"\n'
            '   string "Open project folder"\n'
            "   array [\n"
            '      dict entry(\n         string "handle_token"\n         variant             string "tok_ours"\n      )\n'
            '      dict entry(\n         string "directory"\n         variant             boolean true\n      )\n'
            '      dict entry(\n         string "modal"\n         variant             boolean true\n      )\n'
            "   ]\n"
        )
        same_sender_wrong_path = (
            "signal time=1.5 sender=:1.8 -> destination=:1.4 serial=22 "
            "path=/org/freedesktop/portal/desktop/request/1_4/tok_other; "
            "interface=org.freedesktop.portal.Request; member=Response\n"
            "   uint32 1\n"
        )
        other_sender_response = (
            "signal time=1.5 sender=:1.8 -> destination=:1.99 serial=23 "
            "path=/org/freedesktop/portal/desktop/request/1_99/tok_ours; "
            "interface=org.freedesktop.portal.Request; member=Response\n"
            "   uint32 1\n"
        )
        matching_signal = (
            "signal time=1.6 sender=:1.8 -> destination=:1.4 serial=24 "
            "path=/org/freedesktop/portal/desktop/request/1_4/tok_ours; "
            "interface=org.freedesktop.portal.Request; member=Response\n"
            "   uint32 1\n"
        )

        calls = desktop_portal_files._parse_open_file_calls(open_with_token)
        self.assertEqual(calls[0]["request_path"], "/org/freedesktop/portal/desktop/request/1_4/tok_ours")
        # Same-sender wrong-path and other-sender responses are BOTH rejected
        self.assertEqual(
            desktop_portal_files._count_portal_cancel_responses(
                same_sender_wrong_path + other_sender_response,
                request_path=calls[0]["request_path"],
            ),
            0,
        )
        self.assertEqual(
            desktop_portal_files._count_portal_cancel_responses(
                same_sender_wrong_path + other_sender_response + matching_signal,
                request_path=calls[0]["request_path"],
            ),
            1,
        )
        # Missing exact request_path NEVER counts any cancel response
        self.assertEqual(
            desktop_portal_files._count_portal_cancel_responses(matching_signal, request_path=""),
            0,
        )

        # Method-return attribution proves exact request_path when handle_token is absent
        open_with_method_return = (
            _OPEN_FILE_LOG_NO_TOKEN
            + "method return time=1.1 sender=:1.8 -> destination=:1.4 reply_serial=10\n"
            + '   object path "/org/freedesktop/portal/desktop/request/1_4/from_reply"\n'
        )
        reply_calls = desktop_portal_files._parse_open_file_calls(open_with_method_return)
        self.assertEqual(reply_calls[0]["request_path"], "/org/freedesktop/portal/desktop/request/1_4/from_reply")

        # Missing exact request_path (neither handle_token nor method return) -> unverified on Step 1 and Step 2
        no_token_calls = desktop_portal_files._parse_open_file_calls(_OPEN_FILE_LOG_NO_TOKEN)
        self.assertEqual(no_token_calls[0]["request_path"], "")

        unattributed_step1 = self._run_case(
            "portal-cancel-denial-and-loss",
            open_log_override=_OPEN_FILE_LOG_NO_TOKEN,
        )
        self.assertEqual(unattributed_step1["status"], "unverified")
        self.assertEqual(unattributed_step1["observations"]["reason"], "portal-request-path-unattributed")

        unattributed_step2 = self._run_case(
            "portal-cancel-denial-and-loss",
            second_open_log_override=_OPEN_FILE_LOG_NO_TOKEN,
        )
        self.assertEqual(unattributed_step2["status"], "unverified")
        self.assertEqual(unattributed_step2["observations"]["reason"], "portal-request-path-unattributed")

        # End-to-end negative control: same-sender wrong-path Response uint32 1 MUST fail closed
        clock = {"t": 0.0}

        def fast_mono():
            clock["t"] += 5.0
            return clock["t"]

        mon_state = {"log": ""}

        def on_open(n: int):
            if n == 1:
                mon_state["log"] += open_with_token

        def on_dismiss(_env):
            mon_state["log"] += same_sender_wrong_path + other_sender_response
            return True

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = _FakeApp()
            with (
                mock.patch.object(desktop_portal_files, "InstalledApp", return_value=app),
                mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":99"}),
                mock.patch.object(
                    desktop_portal_files,
                    "interactive_window",
                    return_value={"visible": True, "defunct": False, "sensitive": True},
                ),
                mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", side_effect=lambda _env: _FakeMonitor(mon_state)),
                mock.patch.object(desktop_portal_files, "DesktopUI", side_effect=lambda a: _FakeUI(a, on_open_click=on_open)),
                mock.patch.object(desktop_portal_files, "_dismiss_portal_dialog", side_effect=on_dismiss),
                mock.patch.object(desktop_portal_files.shutil, "which", return_value="/usr/bin/dbus-monitor"),
                mock.patch.object(
                    desktop_portal_files.subprocess,
                    "run",
                    return_value=SimpleNamespace(returncode=0, stdout=b"(true,)\n"),
                ),
                mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
                mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=fast_mono),
            ):
                out = desktop_portal_files.execute_portal_file_case(
                    BINDING, "external-files", "portal-cancel-denial-and-loss", root
                )
            self.assertEqual(out["status"], "failed")

    def test_picker_activates_only_the_owned_selected_fixture_folder(self):
        for owner, selected, success in ((1771, True, True), (1771, False, False), (2222, True, False)):
            with self.subTest(owner=owner, selected=selected):
                events = []
                folder = _FakeNode(0, "probe")
                accept = _FakeNode(1, "Select", on_action=lambda: events.append("accept"))
                frame = _FakeNode(22, "Choose", children=[_FakeNode(0, "Home"), accept])
                portal = _FakeNode(0, "portal", children=[frame])
                api = _api(lambda _: _FakeNode(0, "desktop", children=[portal]))

                def click(_env, node, _api):
                    events.append(node.name)
                    if node.name == "Home":
                        frame._children.extend([_FakeNode(0, "probe-extra"), folder])
                    elif selected:
                        folder.flags.add(api.STATE_SELECTED)
                    return True

                with (
                    mock.patch.dict(sys.modules, {"pyatspi": api}),
                    mock.patch.object(desktop_portal_files.chooser, "backend", return_value=(1771, False)),
                    mock.patch.object(desktop_portal_files.DesktopUI, "_x11_window_local_client_pid", return_value=owner),
                    mock.patch.object(desktop_portal_files.DesktopUI, "_active_x11_window", return_value="99"),
                    mock.patch.object(desktop_portal_files, "_click_atspi_extents", side_effect=click),
                    mock.patch.object(desktop_portal_files.time, "sleep"),
                    mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=range(20)),
                ):
                    result = desktop_portal_files._select_portal_folder_via_ui({}, "99", Path("/tmp/probe"))
                expected = ["Home", "probe"] if owner == 1771 else []
                self.assertEqual(events, expected + (["accept"] if success else []))
                self.assertEqual(result["clicked_button"], "Select" if success else None)

    def test_missing_chooser_never_sends_global_return(self):
        api = _api(lambda _: _FakeNode(0, "desktop"))
        with (
            mock.patch.dict(sys.modules, {"pyatspi": api}),
            mock.patch.object(desktop_portal_files.subprocess, "run") as run,
            mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=[0, 9]),
        ):
            result = desktop_portal_files._select_portal_folder_via_ui({}, "42", Path("/tmp/probe"))
        self.assertIsNone(result["clicked_button"])
        run.assert_not_called()

    def test_parse_accepted_folder_uris_and_small_screen_return_driver(self):
        accepted_log = (
            'signal time=2.0 sender=:1.8 -> destination=:1.4 serial=30 '
            'path=/org/freedesktop/portal/desktop/request/1_4/t2; '
            'interface=org.freedesktop.portal.Request; member=Response\n'
            '   uint32 0\n'
            '   array [\n'
            '      dict entry(\n'
            '         string "uris"\n'
            '         variant array [ string "file:///home/paintedwolf-test/d253-pick-folder" '
            'string "file:///home/paintedwolf-test/d253-pick-folder" ]\n'
            '      )\n'
            '   ]\n'
            'signal time=2.1 sender=:1.8 -> destination=:1.4 serial=31 '
            'path=/org/freedesktop/portal/desktop/request/1_4/other; '
            'interface=org.freedesktop.portal.Request; member=Response\n'
            '   uint32 0\n'
            '   array [\n'
            '      dict entry(\n'
            '         string "uris"\n'
            '         variant array [ string "file:///home/paintedwolf-test/wrong-folder" ]\n'
            '      )\n'
            '   ]\n'
        )
        self.assertEqual(
            desktop_portal_files._parse_accepted_folder_uris(
                accepted_log, request_path="/org/freedesktop/portal/desktop/request/1_4/t2"
            ),
            ["file:///home/paintedwolf-test/d253-pick-folder"],
        )
        self.assertEqual(
            desktop_portal_files._parse_accepted_folder_uris(
                accepted_log, request_path="/org/freedesktop/portal/desktop/request/1_4/missing"
            ),
            [],
        )
        self.assertEqual(desktop_portal_files._parse_accepted_folder_uris(_CANCEL_SIGNAL_LOG), [])

        # Refusal for unsupported environments: missing tools, Wayland session, missing DISPLAY,
        # xrandr --current without 800x600, and xrandr -s 800x600 failure (which must NOT restore orig_mode).
        with mock.patch.object(desktop_portal_files.shutil, "which", return_value=None):
            with self.assertRaises(CaseUnavailable) as missing:
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
        self.assertEqual(missing.exception.precondition, "x11-tools-missing")

        # The controller's own environment does not decide: the measured X11 session supplies DISPLAY.
        ambient = {k: v for k, v in desktop_portal_files.os.environ.items() if k != "DISPLAY"}
        for controller_env in ({**ambient, "XDG_SESSION_TYPE": "wayland"}, ambient):
            session_app = _FakeApp()
            session_app.observations["session"] = {"Type": "x11", "Display": ""}
            with (
                mock.patch.dict(desktop_portal_files.os.environ, controller_env, clear=True),
                mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(desktop_portal_files, "InstalledApp", return_value=session_app),
                mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":1"}),
                mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
                mock.patch.object(
                    desktop_portal_files.subprocess, "run",
                    return_value=SimpleNamespace(returncode=0, stdout="Screen 0: current 1280 x 900\n", stderr=""),
                ) as xrandr,
            ):
                with self.assertRaises(CaseUnavailable) as no_mode:
                    desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
            self.assertEqual(no_mode.exception.precondition, "800x600-mode-unavailable")
            self.assertEqual(xrandr.call_args.kwargs["env"]["DISPLAY"], ":1")
            self.assertTrue(session_app.stopped)

        wl_app = _FakeApp()
        wl_app.observations["session"] = {"Type": "wayland", "Display": ":0"}
        with (
            mock.patch.dict(
                desktop_portal_files.os.environ,
                {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"},
                clear=False,
            ),
            mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(desktop_portal_files, "InstalledApp", return_value=wl_app),
            mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
        ):
            with self.assertRaises(CaseUnavailable) as wayland:
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
        self.assertEqual(wayland.exception.precondition, "session-not-x11")
        self.assertTrue(wl_app.stopped)

        no_800_app = _FakeApp()
        no_800_app.observations["session"] = {"Type": "x11", "Display": ":0"}
        with (
            mock.patch.dict(
                desktop_portal_files.os.environ,
                {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"},
                clear=False,
            ),
            mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(desktop_portal_files, "InstalledApp", return_value=no_800_app),
            mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
            mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
            mock.patch.object(
                desktop_portal_files.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout="Screen 0: current 1280 x 900\n   1024x768 60.00\n", stderr=""),
            ),
        ):
            with self.assertRaises(CaseUnavailable):
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)

        set_fail_cmds: list[list[str]] = []

        def fake_set_fail(cmd, **kwargs):
            set_fail_cmds.append(list(cmd))
            if "--current" in cmd:
                return SimpleNamespace(returncode=0, stdout="Screen 0: current 1280 x 900\n   800x600 60.00\n", stderr="")
            return SimpleNamespace(returncode=1, stdout="", stderr="mode failed")

        set_fail_app = _FakeApp()
        set_fail_app.observations["session"] = {"Type": "x11", "Display": ":0"}
        with (
            mock.patch.dict(
                desktop_portal_files.os.environ,
                {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"},
                clear=False,
            ),
            mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(desktop_portal_files, "InstalledApp", return_value=set_fail_app),
            mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
            mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
            mock.patch.object(desktop_portal_files.subprocess, "run", side_effect=fake_set_fail),
        ):
            with self.assertRaises(CaseUnavailable):
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
        self.assertEqual(set_fail_cmds, [["/usr/bin/xrandr", "--current"], ["/usr/bin/xrandr", "-s", "800x600"]])

        # Happy path: mocked xrandr (800x600) + xdotool + portal OpenFile + Response uint32 0,
        # verifies structured contract AND restoration of original display mode + cleanup of created fixture dir.
        with tempfile.TemporaryDirectory() as fake_home:
            home_path = Path(fake_home)
            fake_app = _FakeApp()
            fake_app.observations["session"] = {"Display": ":0", "Type": "x11"}
            run_cmds: list[list[str]] = []
            selected_folders: list[Path] = []
            wrong_folder = False

            def select_fixture(_env, _wid, fixture):
                self.assertTrue(fixture.is_dir())
                self.assertEqual(fixture.parent, home_path)
                selected_folders.append(fixture)
                return {"clicked_button": "Select"}

            class _FakeSmallScreenMonitor:
                def __init__(self, _env):
                    self.calls = 0

                def __enter__(self):
                    return self

                def __exit__(self, *args):
                    return False

                def snapshot(self):
                    self.calls += 1
                    if self.calls == 1:
                        return _OPEN_FILE_LOG_TWO
                    if wrong_folder:
                        return _OPEN_FILE_LOG_TWO + accepted_log
                    return _OPEN_FILE_LOG_TWO + accepted_log.replace(
                        "file:///home/paintedwolf-test/d253-pick-folder",
                        selected_folders[-1].as_uri(),
                    )

            search_polls = {"n": 0}

            def fake_run(cmd, **kwargs):
                run_cmds.append(list(cmd))
                if cmd[0] == "/usr/bin/xrandr" and "--current" in cmd:
                    return SimpleNamespace(returncode=0, stdout="Screen 0: current 1280 x 900\n   800x600 60.00\n", stderr="")
                if cmd[0] == "/usr/bin/xrandr" and "-s" in cmd:
                    return SimpleNamespace(returncode=0, stdout="", stderr="")
                if cmd[0] == "/usr/bin/xdotool" and "search" in cmd:
                    search_polls["n"] += 1
                    return SimpleNamespace(returncode=0, stdout="" if search_polls["n"] == 1 else "23071331\n", stderr="")
                if cmd[0] == "/usr/bin/xdotool" and "getwindowgeometry" in cmd:
                    return SimpleNamespace(returncode=0, stdout="WINDOW=23071331\nX=2\nY=40\nWIDTH=798\nHEIGHT=575\n", stderr="")
                return SimpleNamespace(returncode=0, stdout="", stderr="")

            with (
                mock.patch.dict(
                    desktop_portal_files.os.environ,
                    {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"},
                    clear=False,
                ),
                mock.patch.object(desktop_portal_files.Path, "home", return_value=home_path),
                mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(desktop_portal_files, "InstalledApp", return_value=fake_app),
                mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
                mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
                mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", _FakeSmallScreenMonitor),
                mock.patch.object(desktop_portal_files, "DesktopUI", lambda _a: _FakeUI(_a, on_open_click=lambda _n: None)),
                mock.patch.object(desktop_portal_files, "_dismiss_onboarding", return_value=[]),
                mock.patch.object(desktop_portal_files, "_navigate_to_home_for_open_folder", return_value=[]),
                mock.patch.object(desktop_portal_files, "_click_open_folder", return_value="Open a folder\u2026"),
                mock.patch.object(desktop_portal_files, "_select_portal_folder_via_ui", side_effect=select_fixture),
                mock.patch.object(desktop_portal_files, "_verify_app_alive_and_focused", return_value={"health": 200}),
                mock.patch.object(desktop_portal_files.subprocess, "run", side_effect=fake_run),
                mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
            ):
                res = desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
                wrong_folder = True
                with self.assertRaisesRegex(CaseFailed, "different folder"):
                    desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
                wrong_folder = False
            self.assertTrue(res["small_screen_constrained"])
            self.assertEqual(res["viewport"], "800x600")
            self.assertEqual(res["response_code"], 0)
            self.assertEqual(res["returned_folder_path"], str(selected_folders[0]))
            self.assertIn(["/usr/bin/xrandr", "-s", "1280x900"], run_cmds)
            self.assertEqual(len(selected_folders), 2)
            self.assertNotEqual(selected_folders[0], selected_folders[1])
            self.assertTrue(all(not fixture.exists() for fixture in selected_folders))

            # Failure paths (missing portal window AND missing Response uint32 0) MUST still restore original display mode!
            for fail_mode in ("no_portal_window", "no_response"):
                fail_cmds: list[list[str]] = []
                clock = {"t": 0.0}

                def tick():
                    clock["t"] += 5.0
                    return clock["t"]

                class _EmptyMonitor:
                    def __init__(self, _env):
                        pass

                    def __enter__(self):
                        return self

                    def __exit__(self, *args):
                        return False

                    def snapshot(self):
                        return ""

                def fake_fail_run(cmd, **kwargs):
                    fail_cmds.append(list(cmd))
                    if cmd[0] == "/usr/bin/xrandr" and "--current" in cmd:
                        return SimpleNamespace(returncode=0, stdout="Screen 0: current 1280 x 900\n   800x600 60.00\n", stderr="")
                    if cmd[0] == "/usr/bin/xrandr" and "-s" in cmd:
                        return SimpleNamespace(returncode=0, stdout="", stderr="")
                    if cmd[0] == "/usr/bin/xdotool" and "search" in cmd:
                        out = "" if fail_mode == "no_portal_window" else "23071331\n"
                        return SimpleNamespace(returncode=0, stdout=out, stderr="")
                    return SimpleNamespace(returncode=0, stdout="WIDTH=798\nHEIGHT=575\n", stderr="")

                preexisting = home_path / "pw-small-screen-pick-fixture"
                if fail_mode == "no_response":
                    preexisting.mkdir(parents=True, exist_ok=True)
                fail_app = _FakeApp()
                fail_app.observations["session"] = {"Display": ":0", "Type": "x11"}
                with (
                    mock.patch.dict(
                        desktop_portal_files.os.environ,
                        {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"},
                        clear=False,
                    ),
                    mock.patch.object(desktop_portal_files.Path, "home", return_value=home_path),
                    mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                    mock.patch.object(desktop_portal_files, "InstalledApp", return_value=fail_app),
                    mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
                    mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
                    mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", _EmptyMonitor),
                    mock.patch.object(desktop_portal_files, "DesktopUI", lambda _a: _FakeUI(_a, on_open_click=lambda _n: None)),
                    mock.patch.object(desktop_portal_files, "_dismiss_onboarding", return_value=[]),
                    mock.patch.object(desktop_portal_files, "_navigate_to_home_for_open_folder", return_value=[]),
                    mock.patch.object(desktop_portal_files, "_click_open_folder", return_value="Open a folder\u2026"),
                    mock.patch.object(desktop_portal_files, "_select_portal_folder_via_ui", return_value={"clicked_button": None}),
                    mock.patch.object(desktop_portal_files.subprocess, "run", side_effect=fake_fail_run),
                    mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
                    mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=tick),
                ):
                    with self.assertRaises(CaseFailed):
                        desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
                self.assertIn(["/usr/bin/xrandr", "-s", "1280x900"], fail_cmds)
                self.assertTrue(fail_app.stopped)
                self.assertEqual(
                    list(home_path.glob("pw-small-screen-pick-*")),
                    [preexisting] if fail_mode == "no_response" else [],
                )
                if fail_mode == "no_response":
                    self.assertTrue(preexisting.exists())
                    preexisting.rmdir()

            # Non-empty created target_dir ignores OSError during rmdir cleanup without masking result.
            nonempty_app = _FakeApp()
            nonempty_app.observations["session"] = {"Display": ":0", "Type": "x11"}

            def create_marker_during_select(env, wid, tdir):
                result = select_fixture(env, wid, tdir)
                (tdir / "keep.txt").write_text("x")
                return result

            with (
                mock.patch.dict(
                    desktop_portal_files.os.environ,
                    {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"},
                    clear=False,
                ),
                mock.patch.object(desktop_portal_files.Path, "home", return_value=home_path),
                mock.patch.object(desktop_portal_files.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(desktop_portal_files, "InstalledApp", return_value=nonempty_app),
                mock.patch.object(desktop_portal_files, "session_environment", return_value={"DISPLAY": ":0"}),
                mock.patch.object(desktop_portal_files, "_check_portal_available", return_value=None),
                mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", _FakeSmallScreenMonitor),
                mock.patch.object(desktop_portal_files, "DesktopUI", lambda _a: _FakeUI(_a, on_open_click=lambda _n: None)),
                mock.patch.object(desktop_portal_files, "_dismiss_onboarding", return_value=[]),
                mock.patch.object(desktop_portal_files, "_navigate_to_home_for_open_folder", return_value=[]),
                mock.patch.object(desktop_portal_files, "_click_open_folder", return_value="Open a folder\u2026"),
                mock.patch.object(desktop_portal_files, "_select_portal_folder_via_ui", side_effect=create_marker_during_select),
                mock.patch.object(desktop_portal_files, "_verify_app_alive_and_focused", return_value={"health": 200}),
                mock.patch.object(
                    desktop_portal_files.subprocess,
                    "run",
                    side_effect=lambda cmd, **kw: SimpleNamespace(
                        returncode=0,
                        stdout=(
                            "800x600 60.00\n"
                            if "--current" in cmd
                            else ("23071331\n" if "search" in cmd else "")
                        ),
                        stderr="",
                    ),
                ),
                mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
            ):
                desktop_portal_files._verify_small_screen_geometry_and_folder_return(BINDING)
            self.assertEqual((selected_folders[-1] / "keep.txt").read_text(), "x")

    def test_select_portal_folder_via_ui_atspi_and_fallbacks(self):
        class _ExtNode(_FakeNode):
            def __init__(self, role: int, name: str, *, rect=(10, 20, 100, 40), comp_error=False, action_error=False, child_error=False, **kwargs):
                super().__init__(role, name, **kwargs)
                self._rect = rect
                self._comp_error = comp_error
                self._action_error = action_error
                self._child_error = child_error

            def getChildAtIndex(self, index: int):
                if self._child_error:
                    raise RuntimeError("child-error")
                return super().getChildAtIndex(index)

            def queryComponent(self):
                if self._comp_error:
                    raise RuntimeError("comp-error")
                x, y, w, h = self._rect
                return SimpleNamespace(getExtents=lambda _coords: SimpleNamespace(x=x, y=y, width=w, height=h))

            def queryAction(self):
                if self._action_error:
                    raise RuntimeError("action-error")
                return super().queryAction()

        # Direct helper checks: _collect_atspi_nodes (None child + child error) & _click_atspi_extents (zero + error)
        bad_child_node = _ExtNode(0, "broken", children=[_ExtNode(0, "c")], child_error=True)
        root_node = _ExtNode(0, "root", children=[None, bad_child_node])
        collected = desktop_portal_files._collect_atspi_nodes(root_node)
        self.assertEqual(len(collected), 2)

        fake_pyatspi_mod = SimpleNamespace(DESKTOP_COORDS=0, ROLE_PUSH_BUTTON=1)
        self.assertFalse(
            desktop_portal_files._click_atspi_extents({"DISPLAY": ":0"}, _ExtNode(1, "z", rect=(0, 0, 0, 0)), fake_pyatspi_mod)
        )
        self.assertFalse(
            desktop_portal_files._click_atspi_extents({"DISPLAY": ":0"}, _ExtNode(1, "e", comp_error=True), fake_pyatspi_mod)
        )
