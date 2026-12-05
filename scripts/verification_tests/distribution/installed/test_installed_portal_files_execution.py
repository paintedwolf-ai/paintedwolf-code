"""Unit and broken-app negative-control tests for portal file-chooser drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_portal_files
from linux_release.installed_cases.records import CaseUnavailable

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


class _FakeApp:
    def __init__(self, *, crash_after_clicks: int | None = None, health_status: int = 200, capture_complete: bool = True):
        self._crash_after = crash_after_clicks
        self._clicks = 0
        self._health = health_status
        self.observations = {"session": {}, "capture_complete": capture_complete, "output_limit": False}
        self.process = SimpleNamespace(poll=self._poll, returncode=-6)
        self.stopped = False

    def _poll(self):
        if self._crash_after is not None and self._clicks >= self._crash_after:
            return -6  # SIGABRT
        return None

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeUI:
    def __init__(self, app: _FakeApp, *, on_open_click):
        self.app = app
        self.on_open_click = on_open_click
        self.api = SimpleNamespace(ROLE_PUSH_BUTTON=1)

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def find(self, role: int, label: str, timeout: float = 0.5):
        if "Open a folder" in label:
            return object()
        raise CaseUnavailable("not-found")

    def click(self, role: int, label: str) -> None:
        if "Open a folder" in label:
            self.app._clicks += 1
            self.on_open_click(self.app._clicks)
            return
        raise CaseUnavailable("not-found")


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
        open_log_override: str | None = None,
        window_ok: bool = True,
        portal_loss_result: dict | Exception | None = None,
        dbus_monitor_present: bool = True,
    ) -> dict:
        app = app or _FakeApp()
        mon_state = {"log": ""}

        def on_open(n: int):
            if n == 1 and emit_open_call:
                mon_state["log"] += open_log_override if open_log_override is not None else _OPEN_FILE_LOG_ONE
            elif n >= 2 and emit_second_open_call:
                mon_state["log"] += _OPEN_FILE_LOG_ONE

        def on_dismiss(env):
            if emit_cancel_response:
                mon_state["log"] += _CANCEL_SIGNAL_LOG
            return True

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
        # Fast monotonic ticks so timeout negative controls return immediately.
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
                mock.patch.object(desktop_portal_files, "_verify_portal_loss_fail_closed", side_effect=fake_loss),
                mock.patch.object(desktop_portal_files.shutil, "which", side_effect=fake_which),
                mock.patch.object(desktop_portal_files.subprocess, "run", return_value=SimpleNamespace(returncode=0)),
                mock.patch.object(desktop_portal_files.time, "sleep", return_value=None),
                mock.patch.object(desktop_portal_files.time, "monotonic", side_effect=fast_mono),
            ):
                result = desktop_portal_files.execute_portal_file_case(BINDING, "external-files", case, root)
            doc = json.loads((root / "external-files" / case / "execution.json").read_text())
            return {**result, "observations": doc["observations"]}

    # 1. external-files/small-screen-folder-picker
    def test_small_screen_folder_picker_passes_on_valid_portal_call_and_focus_restore(self):
        out = self._run_case("small-screen-folder-picker")
        self.assertEqual(out["status"], "passed")
        calls = out["observations"]["portal_open_file_calls"]
        self.assertEqual(len(calls), 1)
        self.assertTrue(calls[0]["directory"])
        self.assertTrue(calls[0]["modal"])
        self.assertTrue(calls[0]["parent_window"].startswith("wayland:"))

    def test_small_screen_folder_picker_negative_controls_fail_closed(self):
        # Zero portal D-Bus call -> failed
        self.assertEqual(
            self._run_case("small-screen-folder-picker", emit_open_call=False)["status"],
            "failed",
        )
        # App crashes with SIGABRT on click -> failed
        self.assertEqual(
            self._run_case("small-screen-folder-picker", app=_FakeApp(crash_after_clicks=1))["status"],
            "failed",
        )
        # Window defunct / focus lost -> failed
        self.assertEqual(
            self._run_case("small-screen-folder-picker", window_ok=False)["status"],
            "failed",
        )
        # Missing parent_window / directory in OpenFile -> failed
        bad_call = 'interface=org.freedesktop.portal.FileChooser; member=OpenFile\n   string ""\n'
        self.assertEqual(
            self._run_case("small-screen-folder-picker", open_log_override=bad_call)["status"],
            "failed",
        )

    def test_small_screen_folder_picker_missing_dbus_monitor_returns_unverified(self):
        out = self._run_case("small-screen-folder-picker", dbus_monitor_present=False)
        self.assertEqual(out["status"], "unverified")
        self.assertEqual(out["observations"]["reason"], "dbus-monitor-unavailable")

    # 2. external-files/portal-cancel-denial-and-loss
    def test_portal_cancel_denial_and_loss_full_pass_and_honest_partial_unverified(self):
        # Full pass when cancel+reopen AND unavailable-portal fail-closed both succeed
        passed = self._run_case(
            "portal-cancel-denial-and-loss",
            portal_loss_result={"alive": True, "structured_error_surfaced": True},
        )
        self.assertEqual(passed["status"], "passed")
        self.assertEqual(passed["observations"]["sub_assertions"]["cancel_and_reopen"], "passed")
        self.assertEqual(passed["observations"]["sub_assertions"]["portal_loss_fail_closed"], "passed")

        # Partial pass (no-portal fixture unavailable) MUST return unverified, never passed
        partial = self._run_case("portal-cancel-denial-and-loss", portal_loss_result=None)
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["sub_assertions"]["cancel_and_reopen"], "passed")
        self.assertIn("unverified", partial["observations"]["sub_assertions"]["portal_loss_fail_closed"])

    def test_portal_cancel_denial_and_loss_negative_controls_fail_closed(self):
        # Missing response=1 cancel signal -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", emit_cancel_response=False)["status"],
            "failed",
        )
        # Second reopen fails to emit OpenFile -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", emit_second_open_call=False)["status"],
            "failed",
        )
        # App crashes on cancel -> failed
        self.assertEqual(
            self._run_case("portal-cancel-denial-and-loss", app=_FakeApp(crash_after_clicks=1))["status"],
            "failed",
        )
        # Unhandled portal loss (app crashes or no structured error) -> failed
        self.assertEqual(
            self._run_case(
                "portal-cancel-denial-and-loss",
                portal_loss_result={"alive": False, "structured_error_surfaced": False},
            )["status"],
            "failed",
        )

    def test_desktop_dispatcher_routes_both_portal_file_cases(self):
        sentinel = {"status": "passed", "id": "sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            for capability, case in sorted(desktop_portal_files.PORTAL_FILE_CASES):
                with mock.patch.object(desktop, "execute_portal_file_case", return_value=sentinel) as mocked:
                    out = desktop.execute(BINDING, capability, case, Path(tmp))
                self.assertEqual(out, sentinel)
                mocked.assert_called_once()
