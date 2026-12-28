"""Unit and negative-control tests for clipboard/no-clipboard-manager and clipboard/ownership-lifetime drivers."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_clipboard_lifetime as dcl
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable
from linux_release.installed_cases.x11 import ownership as x11_ownership

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-1.1.0-rc1-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0-rc1"},
}


class _FakeApp:
    def __init__(self, *, health_status: int = 200, post_health: int | None = None, capture_complete: bool = True, output_limit: bool = False):
        self.health_status = health_status
        self.post_health = health_status if post_health is None else post_health
        self.health_calls = 0
        self.process = SimpleNamespace(pid=6100, poll=lambda: None)
        self.observations = {
            "session": {"display": ":94"},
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
            self.health_calls += 1
            return {"status": self.health_status if self.health_calls == 1 else self.post_health}
        raise AssertionError(f"unexpected request {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeNode:
    def __init__(self, name: str, role: int):
        self.name = name
        self._role = role

    def getRole(self) -> int:
        return self._role

    def queryAction(self):
        class _Act:
            nActions = 1

            def doAction(self, idx: int) -> bool:
                return True

        return _Act()

    def queryComponent(self):
        class _Comp:
            def grabFocus(self) -> bool:
                return True

        return _Comp()


class _FakeDesktopUI:
    def __init__(self, app, nodes):
        self.app = app
        self._nodes = nodes
        self.api = SimpleNamespace(
            ROLE_PUSH_BUTTON=11,
            ROLE_PAGE_TAB=12,
            ROLE_LIST_ITEM=13,
            ROLE_ENTRY=14,
            ROLE_TEXT=15,
        )

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def visible(self, node) -> bool:
        return True

    def windows(self, deadline: float):
        return [({"pid": 6101, "window_id": "0x94"}, "win")]

    def descendants(self, window, deadline: float):
        return list(self._nodes)


class ClipboardLifetimeDriverTests(unittest.TestCase):
    def _run_case(
        self,
        case: str,
        *,
        app: _FakeApp,
        managers: list[str] | None = None,
        xclip_path: str | None = "/usr/bin/xclip",
        xdotool_path: str | None = "/usr/bin/xdotool",
        has_entry: bool = True,
        serve_canary_while_running: bool = True,
        persist_canary_after_exit: bool = False,
        replacement_matches: bool = True,
        hang_on_read: bool = False,
    ) -> tuple[dict, dict]:
        clipboard_state = {"text": "", "owned": False}

        def fake_copy(app_obj, ui, env, xdotool_bin, canary):
            if serve_canary_while_running:
                clipboard_state["text"] = canary
                clipboard_state["owned"] = True
            else:
                clipboard_state["text"] = "WRONG-VALUE"
                clipboard_state["owned"] = True
            return {"entry_name": "Filter providers…", "entry_role": 14, "window_id": "0x94"}

        orig_stop = app.stop

        def stop_and_drop():
            orig_stop()
            if not persist_canary_after_exit:
                clipboard_state["owned"] = False
                clipboard_state["text"] = ""

        app.stop = stop_and_drop

        def fake_read(env, xclip_bin, *, timeout=5.0):
            if hang_on_read:
                raise CaseFailed("xclip CLIPBOARD read hung waiting on selection owner")
            if clipboard_state["owned"]:
                return {"returncode": 0, "text": clipboard_state["text"], "stderr": "", "elapsed_seconds": 0.005}
            return {"returncode": 1, "text": "", "stderr": "Error: target STRING not available", "elapsed_seconds": 0.003}

        def fake_write(env, xclip_bin, text, *, timeout=5.0):
            clipboard_state["owned"] = True
            clipboard_state["text"] = text if replacement_matches else "STALE-OWNER"

        def fake_which(name: str):
            if name == "xclip":
                return xclip_path
            if name == "xdotool":
                return xdotool_path
            return None

        nodes = [_FakeNode("Filter providers…", 14)] if has_entry else []

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            copy_patch = (
                mock.patch.object(dcl, "_copy_canary_from_installed_app", side_effect=fake_copy)
                if has_entry
                else mock.patch.object(
                    dcl,
                    "_copy_canary_from_installed_app",
                    side_effect=CaseUnavailable("installed-clipboard-control-not-found:editable-entry"),
                )
            )
            with (
                mock.patch.object(dcl.shutil, "which", side_effect=fake_which),
                mock.patch.object(dcl, "_detect_clipboard_managers", return_value=list(managers or [])),
                mock.patch.object(dcl, "InstalledApp", return_value=app),
                mock.patch.object(dcl, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(dcl, "session_environment", return_value={"DISPLAY": ":94"}),
                mock.patch.object(dcl, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, nodes)),
                copy_patch,
                mock.patch.object(dcl, "_read_clipboard", side_effect=fake_read),
                mock.patch.object(dcl, "_write_clipboard", side_effect=fake_write),
            ):
                res = dcl.execute_clipboard_lifetime_case(BINDING, "clipboard", case, root)
                doc = json.loads((root / "clipboard" / case / "execution.json").read_text())
                return res, doc["observations"]

    def test_no_clipboard_manager_and_ownership_lifetime_pass_happy_paths(self):
        app1 = _FakeApp()
        res1, obs1 = self._run_case("no-clipboard-manager", app=app1)
        self.assertEqual(res1["status"], "passed")
        self.assertTrue(all(r["matched_canary"] for r in obs1["reads_while_running"]))
        self.assertFalse(obs1["post_exit_read"]["still_served_canary"])
        self.assertTrue(app1.stopped)

        app2 = _FakeApp()
        res2, obs2 = self._run_case("ownership-lifetime", app=app2)
        self.assertEqual(res2["status"], "passed")
        self.assertTrue(obs2["replacement_read"]["matched_replacement"])
        self.assertTrue(app2.stopped)

    def test_broken_app_negative_controls_fail_closed(self):
        cases = [
            ("missing_canary_while_running", "no-clipboard-manager", {"serve_canary_while_running": False}),
            ("xclip_hang_while_reading", "ownership-lifetime", {"hang_on_read": True}),
            ("replacement_handoff_broken", "ownership-lifetime", {"replacement_matches": False}),
            ("unhealthy_engine_pre", "no-clipboard-manager", {"app": _FakeApp(health_status=500)}),
            ("unhealthy_engine_post", "ownership-lifetime", {"app": _FakeApp(health_status=200, post_health=503)}),
            ("incomplete_capture", "no-clipboard-manager", {"app": _FakeApp(capture_complete=False)}),
        ]
        for label, case_name, kwargs in cases:
            with self.subTest(label=label):
                app = kwargs.pop("app", _FakeApp())
                res, _ = self._run_case(case_name, app=app, **kwargs)
                self.assertEqual(res["status"], "failed")

    def test_missing_tools_or_present_clipboard_manager_returns_unverified(self):
        res1, obs1 = self._run_case("no-clipboard-manager", app=_FakeApp(), xclip_path=None)
        self.assertEqual(res1["status"], "unverified")
        self.assertEqual(obs1["reason"], "xclip-unavailable")

        res2, obs2 = self._run_case("ownership-lifetime", app=_FakeApp(), xdotool_path=None)
        self.assertEqual(res2["status"], "unverified")
        self.assertEqual(obs2["reason"], "xdotool-unavailable")

        res3, obs3 = self._run_case("no-clipboard-manager", app=_FakeApp(), managers=[12345])
        self.assertEqual(res3["status"], "unverified")
        self.assertEqual(obs3["reason"], "clipboard-manager-present-in-session")

        res4, obs4 = self._run_case("no-clipboard-manager", app=_FakeApp(), persist_canary_after_exit=True)
        self.assertEqual(res4["status"], "unverified")
        self.assertEqual(obs4["reason"], "hidden-clipboard-manager-persisted-selection-after-exit")

        res5, obs5 = self._run_case("ownership-lifetime", app=_FakeApp(), has_entry=False)
        self.assertEqual(res5["status"], "unverified")
        self.assertIn("installed-clipboard-control-not-found", obs5["reason"])

    def test_fd_safe_xclip_and_proc_helpers(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            for pid, comm, ppid in ((100, "pw-launch", 1), (200, "painted-wolf-code", 100), (300, "copyq", 1)):
                (proc / str(pid)).mkdir()
                (proc / str(pid) / "stat").write_text(f"{pid} ({comm}) S {ppid} 1 1 0\n")
                (proc / str(pid) / "comm").write_text(f"{comm}\n")
            self.assertEqual(dcl._descendant_pids([100], proc_root=proc), [100, 200])
            x11 = mock.MagicMock()
            with mock.patch.object(dcl.ctypes, "CDLL", return_value=x11):
                x11.XOpenDisplay.return_value = 10
                x11.XInternAtom.return_value = 11
                x11.XGetSelectionOwner.return_value = 12
                self.assertEqual(dcl._detect_clipboard_managers(":94"), [12])
                x11.XGetSelectionOwner.assert_called_once_with(10, 11)
                x11.XCloseDisplay.assert_called_once_with(10)

        # _write_clipboard must redirect stdout and stderr to DEVNULL (zero PIPE deadlock!)
        fake_proc = mock.MagicMock()
        fake_proc.returncode = 0
        fake_proc.communicate.return_value = (None, None)
        with mock.patch.object(dcl.subprocess, "Popen", return_value=fake_proc) as popen_mock:
            dcl._write_clipboard({"DISPLAY": ":94"}, "/usr/bin/xclip", "hello")
        kwargs = popen_mock.call_args.kwargs
        self.assertEqual(kwargs["stdin"], subprocess.PIPE)
        self.assertEqual(kwargs["stdout"], subprocess.DEVNULL)
        self.assertEqual(kwargs["stderr"], subprocess.DEVNULL)

        with mock.patch.object(
            dcl.subprocess,
            "run",
            side_effect=subprocess.TimeoutExpired(cmd=["xclip"], timeout=5.0),
        ):
            with self.assertRaises(CaseFailed):
                dcl._read_clipboard({"DISPLAY": ":94"}, "/usr/bin/xclip")

        # Test _copy_canary_from_installed_app end-to-end with mocked ownership activation and xdotool
        app = _FakeApp()
        ui = _FakeDesktopUI(app, [_FakeNode("Settings", 11), _FakeNode("Filter providers…", 14)])
        with (
            mock.patch.object(dcl, "activate_x11_window_with_reason", return_value=("0x94", None)),
            mock.patch.object(dcl, "active_x11_window", return_value="0x94"),
            mock.patch.object(
                dcl.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout=b"0x94\n", stderr=b""),
            ),
        ):
            info = dcl._copy_canary_from_installed_app(app, ui, {"DISPLAY": ":94"}, "/usr/bin/xdotool", "CANARY")
        self.assertEqual(info["entry_name"], "Filter providers…")
        self.assertEqual(info["window_id"], "0x94")

    def test_prelaunch_unavailable_and_wayland_guard_preserve_unverified(self):
        class _PreLaunchUnavailableApp:
            def __init__(self):
                # Mirrors real InstalledApp before launch(): capture_complete is NOT set.
                self.observations = {}
                self.stopped = False

            def __enter__(self):
                raise CaseUnavailable("guest already has a running engine")

            def __exit__(self, *args):
                return False

            def stop(self) -> None:
                self.stopped = True

            def streams(self) -> dict[str, bytes]:
                return {"stdout": b"", "stderr": b""}

        app_pre = _PreLaunchUnavailableApp()
        res_pre, obs_pre = self._run_case("no-clipboard-manager", app=app_pre)
        self.assertEqual(res_pre["status"], "unverified")
        self.assertEqual(obs_pre["reason"], "guest already has a running engine")
        self.assertTrue(app_pre.stopped)

        app_wayland = _FakeApp()
        app_wayland.observations["session"] = {"Type": "wayland"}
        res_wl, obs_wl = self._run_case("ownership-lifetime", app=app_wayland)
        self.assertEqual(res_wl["status"], "unverified")
        self.assertEqual(obs_wl["reason"], "x11-clipboard-driver-requires-x11-session")

    def test_desktop_dispatcher_routes_clipboard_lifetime_cases(self):
        sentinel = {"status": "passed", "id": "clip-sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            for cap, case in sorted(dcl.CLIPBOARD_LIFETIME_CASES):
                with mock.patch.object(desktop, "execute_clipboard_lifetime_case", return_value=sentinel) as m:
                    out = desktop.execute(BINDING, cap, case, Path(tmp))
                self.assertEqual(out, sentinel)
                m.assert_called_once()

    def test_single_pass_navigation_and_copy_error_paths(self):
        class _StatefulUI(_FakeDesktopUI):
            def __init__(self, app, stages):
                super().__init__(app, [])
                self.api.ROLE_RADIO_BUTTON = 44
                self.api.STATE_EDITABLE = None
                self._stages = stages
                self._idx = 0

            def windows(self, deadline: float):
                return [({"pid": 123}, object())]

            def descendants(self, window, deadline: float):
                stage = self._stages[min(self._idx, len(self._stages) - 1)]
                self._idx += 1
                return list(stage)

        app = _FakeApp()
        stages = [
            [_FakeNode("Files and chat — workspace", 44)],
            [_FakeNode("Continue", 11)],
            [_FakeNode("Settings", 11)],
            [_FakeNode("Settings", 11), _FakeNode("AI providers", 11)],
            [_FakeNode("Settings", 11), _FakeNode("Add AI provider", 11)],
            [_FakeNode("Endpoint URL", 14)],
        ]
        ui = _StatefulUI(app, stages)
        ticks = iter([float(i) for i in range(40)])
        with (
            mock.patch.object(dcl.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
            mock.patch.object(dcl.time, "sleep", return_value=None),
        ):
            _, entry, dismissed, navigated = dcl._find_or_open_editable_entry(ui, timeout=60.0)
        self.assertEqual(entry.name, "Endpoint URL")
        self.assertEqual(dismissed, ["Files and chat", "Continue"])
        self.assertEqual(navigated, ["Settings", "AI providers", "Add AI provider"])

        # Timeout when no entry appears -> CaseUnavailable
        empty_ui = _StatefulUI(app, [[]])
        ticks2 = iter([0.0, 0.0, 25.0])
        with (
            mock.patch.object(dcl.time, "monotonic", side_effect=lambda: next(ticks2, 25.0)),
            mock.patch.object(dcl.time, "sleep", return_value=None),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "installed-clipboard-control-not-found:editable-entry"):
                dcl._find_or_open_editable_entry(empty_ui, timeout=1.0)

        # Missing/unowned X11 window -> CaseUnavailable
        entry_ui = _StatefulUI(app, [[_FakeNode("Endpoint URL", 14)]])
        with mock.patch.object(
            dcl, "activate_x11_window_with_reason", return_value=(None, "x11-window-activation-failed")
        ):
            with self.assertRaisesRegex(CaseUnavailable, "x11-window-activation-failed"):
                dcl._copy_canary_from_installed_app(app, entry_ui, {"DISPLAY": ":94"}, "/usr/bin/xdotool", "C")

        # Owned activation succeeds, grabFocus error ignored, xdotool key failure -> CaseUnavailable
        bad_focus_entry = _FakeNode("Endpoint URL", 14)
        bad_focus_entry.queryComponent = mock.Mock(side_effect=RuntimeError("no focus"))
        entry_ui2 = _StatefulUI(app, [[bad_focus_entry]])
        with (
            mock.patch.object(dcl, "activate_x11_window_with_reason", return_value=("0x99", None)),
            mock.patch.object(dcl, "active_x11_window", return_value="0x99"),
            mock.patch.object(
                dcl.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"key failed"),
            ),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "xdotool-clipboard-copy-failed"):
                dcl._copy_canary_from_installed_app(app, entry_ui2, {"DISPLAY": ":94"}, "/usr/bin/xdotool", "C")

        # Unknown case -> unverified
        with tempfile.TemporaryDirectory() as tmp:
            res = dcl.execute_clipboard_lifetime_case(BINDING, "clipboard", "unknown-case", Path(tmp))
        self.assertEqual(res["status"], "unverified")

    def test_copy_canary_owned_geometry_click_and_focus_loss_guards(self):
        class _ExtentsNode(_FakeNode):
            def queryComponent(self):
                class _Comp:
                    def grabFocus(self) -> bool:
                        return True

                    def getExtents(self, _coord_type):
                        return SimpleNamespace(x=100, y=200, width=80, height=24)

                return _Comp()

        app = _FakeApp()
        env = {"DISPLAY": ":94"}

        # 1. Owned active-window entry coordinates trigger the click before keyboard input.
        ui_owned = _FakeDesktopUI(app, [_ExtentsNode("Filter providers…", 14)])
        ui_owned.api.DESKTOP_COORDS = 1
        cmds_owned: list[list[str]] = []

        def _record_run(cmd, **_kw):
            cmds_owned.append(list(cmd))
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dcl, "activate_x11_window_with_reason", return_value=("0x94", None)),
            mock.patch.object(dcl, "x11_point_in_window", return_value=True) as pt_mock,
            mock.patch.object(dcl, "active_x11_window", return_value="0x94"),
            mock.patch.object(dcl.subprocess, "run", side_effect=_record_run),
        ):
            info = dcl._copy_canary_from_installed_app(app, ui_owned, env, "/usr/bin/xdotool", "CANARY")
        self.assertEqual(info["window_id"], "0x94")
        pt_mock.assert_called_once_with(env, "/usr/bin/xdotool", "0x94", 140, 212)
        self.assertEqual(cmds_owned[0], ["/usr/bin/xdotool", "mousemove", "140", "212", "click", "1"])
        self.assertEqual([c[1] for c in cmds_owned[1:]], ["key", "type", "key", "key"])

        # 2. Window focus changing before typing raises CaseUnavailable with zero keystrokes.
        ui_lost = _FakeDesktopUI(app, [_ExtentsNode("Filter providers…", 14)])
        ui_lost.api.DESKTOP_COORDS = 1
        cmds_lost: list[list[str]] = []

        def _record_lost(cmd, **_kw):
            cmds_lost.append(list(cmd))
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dcl, "activate_x11_window_with_reason", return_value=("0x94", None)),
            mock.patch.object(dcl, "x11_point_in_window", return_value=True),
            mock.patch.object(dcl, "active_x11_window", side_effect=["0x94", "0xother"]),
            mock.patch.object(dcl.subprocess, "run", side_effect=_record_lost),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "x11-window-activation-failed"):
                dcl._copy_canary_from_installed_app(app, ui_lost, env, "/usr/bin/xdotool", "CANARY")
        self.assertEqual(cmds_lost, [["/usr/bin/xdotool", "mousemove", "140", "212", "click", "1"]])

        # 3. No click outside owned window geometry; typing still runs while window stays active.
        ui_outside = _FakeDesktopUI(app, [_ExtentsNode("Filter providers…", 14)])
        ui_outside.api.DESKTOP_COORDS = 1
        cmds_outside: list[list[str]] = []

        def _record_outside(cmd, **_kw):
            cmds_outside.append(list(cmd))
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dcl, "activate_x11_window_with_reason", return_value=("0x94", None)),
            mock.patch.object(dcl, "x11_point_in_window", return_value=False) as pt_out_mock,
            mock.patch.object(dcl, "active_x11_window", return_value="0x94"),
            mock.patch.object(dcl.subprocess, "run", side_effect=_record_outside),
        ):
            dcl._copy_canary_from_installed_app(app, ui_outside, env, "/usr/bin/xdotool", "CANARY")
        pt_out_mock.assert_called_once_with(env, "/usr/bin/xdotool", "0x94", 140, 212)
        self.assertEqual([c[1] for c in cmds_outside], ["key", "type", "key", "key"])


class _FakeExtents:
    def __init__(self, x: int = 100, y: int = 200, width: int = 120, height: int = 30) -> None:
        self.x = x
        self.y = y
        self.width = width
        self.height = height


class _FakeComponent:
    def __init__(self, extents: _FakeExtents | None = None) -> None:
        self.grabbed = False
        self._extents = extents or _FakeExtents()

    def grabFocus(self) -> bool:
        self.grabbed = True
        return True

    def getExtents(self, _coord_type) -> _FakeExtents:
        return self._extents


class _FakeEditableEntry:
    def __init__(self, extents: _FakeExtents | None = None) -> None:
        self.name = "Filter providers"
        self._comp = _FakeComponent(extents=extents)

    def queryComponent(self) -> _FakeComponent:
        return self._comp

    def getRole(self) -> int:
        return 79


class _FakeOwnershipUI:
    class api:
        DESKTOP_COORDS = 0


class _FakePidApp:
    def __init__(self, pid: int = 4242) -> None:
        self.process = mock.MagicMock(pid=pid)


def _patch_x11_ownership_run(fake_run):
    """Bind fake_run into real x11.ownership helpers without modifying production default-arg signatures."""
    def _activate(env, xdotool_bin, *, window_id=None, pids=None, diag=None):
        return x11_ownership.activate_x11_window_with_reason(
            env,
            xdotool_bin,
            window_id=window_id,
            pids=pids,
            find_fn=lambda e, b, **kw: x11_ownership.find_x11_window_ids(
                e, b, descendants_fn=lambda p: list(p), run=fake_run, **kw
            ),
            class_find_fn=lambda e, b, **kw: x11_ownership.find_x11_class_window_ids(e, b, run=fake_run, **kw),
            ownership_fn=lambda e, w, pinned, owned: x11_ownership.x11_window_ownership_status(
                e, w, pinned, owned, local_pid_fn=lambda e2, w2: x11_ownership.x11_window_local_client_pid(e2, w2, run=fake_run)
            ),
            active_fn=lambda e, b: x11_ownership.active_x11_window(e, b, run=fake_run),
            run=fake_run,
            diag=diag,
        )

    return (
        mock.patch.object(dcl, "activate_x11_window_with_reason", side_effect=_activate),
        mock.patch.object(
            dcl,
            "active_x11_window",
            side_effect=lambda e, b: x11_ownership.active_x11_window(e, b, run=fake_run),
        ),
        mock.patch.object(
            dcl,
            "x11_point_in_window",
            side_effect=lambda e, b, w, x, y: x11_ownership.x11_point_in_window(e, b, w, x, y, run=fake_run),
        ),
        mock.patch.object(dcl.subprocess, "run", side_effect=fake_run),
    )


class ClipboardLifetimeX11OwnershipTests(unittest.TestCase):
    def test_clipboard_lifetime_composes_ownership_and_verifies_windowfocus_fallback(self) -> None:
        entry = _FakeEditableEntry()
        calls: list[list[str]] = []
        focused = {"wid": "99999"}

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[0] == sys.executable:
                return subprocess.CompletedProcess(cmd, 0, stdout=b"4242\n", stderr=b"")
            if cmd[0] == "/usr/bin/gdbus":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")
            sub = cmd[1]
            if sub == "windowactivate":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")
            if sub == "windowfocus":
                focused["wid"] = cmd[-1]
                return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")
            if sub == "getactivewindow":
                return subprocess.CompletedProcess(cmd, 0, stdout=f"{focused['wid']}\n".encode(), stderr=b"")
            if sub == "getwindowgeometry":
                geom = b"WINDOW=23068687\nX=0\nY=0\nWIDTH=800\nHEIGHT=600\n"
                return subprocess.CompletedProcess(cmd, 0, stdout=geom, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        env = {"DISPLAY": ":0", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/fake-bus"}
        p1, p2, p3, p4 = _patch_x11_ownership_run(fake_run)
        with (
            mock.patch.object(
                dcl,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            mock.patch.object(x11_ownership.shutil, "which", return_value="/usr/bin/gdbus"),
            p1, p2, p3, p4,
        ):
            obs = dcl._copy_canary_from_installed_app(
                _FakePidApp(), _FakeOwnershipUI(), env, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
            )

        self.assertTrue(obs["used_windowfocus_fallback"])
        self.assertTrue(entry._comp.grabbed)
        self.assertEqual(obs["window_id"], "23068687")
        self.assertTrue(any(cmd[0] == "/usr/bin/gdbus" and "OverviewActive" in cmd for cmd in calls))
        subcommands = [cmd[1] for cmd in calls if cmd[0] == "/usr/bin/xdotool"]
        self.assertIn("windowactivate", subcommands)
        self.assertIn("windowfocus", subcommands)
        self.assertIn("mousemove", subcommands)
        mousemove_cmd = next(cmd for cmd in calls if cmd[0] == "/usr/bin/xdotool" and cmd[1] == "mousemove")
        self.assertNotIn("--sync", mousemove_cmd)

    def test_clipboard_lifetime_fails_closed_when_focus_stays_on_foreign_window_after_fallback(self) -> None:
        entry = _FakeEditableEntry()
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[0] == sys.executable:
                return subprocess.CompletedProcess(cmd, 0, stdout=b"4242\n", stderr=b"")
            if cmd[1] in ("getactivewindow", "getwindowfocus"):
                return subprocess.CompletedProcess(cmd, 0, stdout=b"99999\n", stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        p1, p2, p3, p4 = _patch_x11_ownership_run(fake_run)
        with (
            mock.patch.object(
                dcl,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            p1, p2, p3, p4,
        ):
            with self.assertRaises(CaseUnavailable):
                dcl._copy_canary_from_installed_app(
                    _FakePidApp(), _FakeOwnershipUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
                )

        self.assertFalse(entry._comp.grabbed)
        xdotool_subs = [cmd[1] for cmd in calls if cmd[0] == "/usr/bin/xdotool"]
        self.assertIn("windowfocus", xdotool_subs)
        self.assertNotIn("mousemove", xdotool_subs)
        self.assertNotIn("type", xdotool_subs)
        self.assertNotIn("key", xdotool_subs)

    def test_clipboard_lifetime_fails_closed_on_xres_unavailable_and_focus_drift(self) -> None:
        entry = _FakeEditableEntry()
        with (
            mock.patch.object(
                dcl,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            mock.patch.object(
                dcl,
                "activate_x11_window_with_reason",
                return_value=(None, "x11-xres-unavailable"),
            ),
            mock.patch.object(dcl.subprocess, "run") as xres_run_mock,
        ):
            with self.assertRaises(CaseUnavailable):
                dcl._copy_canary_from_installed_app(
                    _FakePidApp(), _FakeOwnershipUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
                )
        self.assertFalse(entry._comp.grabbed)
        xres_run_mock.assert_not_called()

        # Owned activation succeeds, but focus drifts before keyboard copy -> fail closed without typing.
        with (
            mock.patch.object(
                dcl,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            mock.patch.object(
                dcl,
                "activate_x11_window_with_reason",
                return_value=("23068687", None),
            ),
            mock.patch.object(dcl, "x11_point_in_window", return_value=False),
            mock.patch.object(dcl, "active_x11_window", return_value="99999"),
            mock.patch.object(dcl.subprocess, "run") as run_mock,
        ):
            with self.assertRaises(CaseUnavailable):
                dcl._copy_canary_from_installed_app(
                    _FakePidApp(), _FakeOwnershipUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
                )
        run_mock.assert_not_called()

    def test_clipboard_lifetime_skips_windowfocus_when_windowactivate_already_focused_target(self) -> None:
        entry = _FakeEditableEntry()
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[0] == sys.executable:
                return subprocess.CompletedProcess(cmd, 0, stdout=b"4242\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"23068687\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                geom = b"WINDOW=23068687\nX=0\nY=0\nWIDTH=800\nHEIGHT=600\n"
                return subprocess.CompletedProcess(cmd, 0, stdout=geom, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        p1, p2, p3, p4 = _patch_x11_ownership_run(fake_run)
        with (
            mock.patch.object(
                dcl,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            p1, p2, p3, p4,
        ):
            obs = dcl._copy_canary_from_installed_app(
                _FakePidApp(), _FakeOwnershipUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
            )

        self.assertFalse(obs["used_windowfocus_fallback"])
        subcommands = [cmd[1] for cmd in calls if cmd[0] == "/usr/bin/xdotool"]
        self.assertIn("windowactivate", subcommands)
        self.assertIn("getactivewindow", subcommands)
        self.assertNotIn("windowfocus", subcommands)
