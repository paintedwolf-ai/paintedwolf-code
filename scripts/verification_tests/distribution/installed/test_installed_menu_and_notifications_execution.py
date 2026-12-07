"""Unit and negative-control tests for app-menu-and-shortcuts and notifications drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_menu_notifications as dmn
from linux_release.installed_cases.records import CaseUnavailable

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


class _FakeMenuNode:
    def __init__(self, name: str, role: int, *, on_action=None, action_ok: bool = True):
        self.name = name
        self._role = role
        self._on_action = on_action
        self._action_ok = action_ok

    def getRole(self) -> int:
        return self._role

    def queryAction(self):
        node = self

        class _Act:
            nActions = 1

            def doAction(self, idx: int) -> bool:
                if node._on_action is not None:
                    node._on_action()
                return node._action_ok

        return _Act()


class _FakeDesktopUI:
    def __init__(self, app, nodes_fn):
        self.app = app
        self._nodes_fn = nodes_fn
        self.api = SimpleNamespace(
            ROLE_COMBO_BOX=11,
            ROLE_PUSH_BUTTON=12,
            ROLE_MENU=13,
            ROLE_TOGGLE_BUTTON=14,
            ROLE_MENU_ITEM=21,
            ROLE_CHECK_MENU_ITEM=22,
            ROLE_RADIO_MENU_ITEM=23,
            ROLE_LIST_ITEM=24,
        )

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def visible(self, node) -> bool:
        return True

    def windows(self, deadline: float):
        return [({"pid": 4242, "window_id": "0x555"}, "win")]

    def descendants(self, window, deadline: float):
        return list(self._nodes_fn())


class MenuAndNotificationsDriverTests(unittest.TestCase):
    def _run_menu(
        self,
        *,
        app: _FakeApp,
        menu_opens: bool = True,
        menu_dismisses: bool = True,
        dismiss_on_attempt: int = 1,
        action_ok: bool = True,
        has_menu_control: bool = True,
        xdotool_path: str | None = "/usr/bin/xdotool",
        session_locked: bool = False,
    ) -> tuple[dict, dict]:
        state = {"open": False, "escape_calls": 0}

        def on_open():
            if menu_opens:
                state["open"] = True

        menu_ctrl = _FakeMenuNode("App menu", 11, on_action=on_open, action_ok=action_ok)
        menu_items = [_FakeMenuNode("Settings", 21), _FakeMenuNode("Quit", 21)]

        def get_nodes():
            out = [menu_ctrl] if has_menu_control else []
            if state["open"]:
                out.extend(menu_items)
            return out

        def fake_send_key(env, xdotool_bin, keyspec, *, window_id=None, pids=None, activate=True):
            state.setdefault("events", []).append(("send_key", keyspec, activate))
            if keyspec == "Escape":
                state["escape_calls"] += 1
                if menu_dismisses and state["escape_calls"] >= dismiss_on_attempt:
                    state["open"] = False
            return window_id

        def fake_activate(env, xdotool_bin, *, window_id=None, pids=None):
            state.setdefault("events", []).append(("activate", window_id))
            return window_id

        ticks = iter([0.0] * 16 + [10.0, 20.0, 30.0])

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(dmn.shutil, "which", return_value=xdotool_path),
                mock.patch.object(dmn, "InstalledApp", return_value=app),
                mock.patch.object(dmn, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(dmn, "session_environment", return_value={"DISPLAY": ":99"}),
                mock.patch.object(dmn, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, get_nodes)),
                mock.patch.object(dmn, "_activate_x11_window", side_effect=fake_activate),
                mock.patch.object(dmn, "_send_window_key", side_effect=fake_send_key),
                mock.patch.object(dmn, "_active_x11_window_id", return_value="0x555"),
                mock.patch.object(dmn, "_is_session_locked", return_value=session_locked),
                mock.patch.object(dmn.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
                mock.patch.object(dmn.time, "sleep", return_value=None),
            ):
                res = dmn.execute_app_menu_and_shortcuts(BINDING, root)
                doc = json.loads((root / "input" / "app-menu-and-shortcuts" / "execution.json").read_text())
                return res, doc["observations"]

    def test_app_menu_passes_when_menu_opens_and_dismisses_via_escape(self):
        app = _FakeApp()
        res, obs = self._run_menu(app=app)
        self.assertEqual(res["status"], "passed")
        self.assertEqual(obs["opened_menu_items"], ["Settings", "Quit"])
        self.assertIs(obs["menu_dismissed_by_escape"], True)
        self.assertEqual(obs["escape_attempts"], 1)
        self.assertTrue(app.stopped)

        # Retry Escape succeeds if the first key only woke an idle X11 screensaver
        app_retry = _FakeApp()
        res_retry, obs_retry = self._run_menu(app=app_retry, dismiss_on_attempt=2)
        self.assertEqual(res_retry["status"], "passed")
        self.assertEqual(obs_retry["escape_attempts"], 2)
        self.assertIs(obs_retry["menu_dismissed_by_escape"], True)

    def test_app_menu_broken_app_negative_controls_fail_closed(self):
        for label, kwargs in [
            ("menu_refuses_action", {"action_ok": False}),
            ("menu_never_opens", {"menu_opens": False}),
            ("menu_stuck_open_after_escape", {"menu_dismisses": False}),
            ("unhealthy_engine", {"app": _FakeApp(health_status=500)}),
            ("incomplete_capture", {"app": _FakeApp(capture_complete=False)}),
        ]:
            with self.subTest(label=label):
                app = kwargs.pop("app", _FakeApp())
                res, _ = self._run_menu(app=app, **kwargs)
                self.assertEqual(res["status"], "failed")

    def test_app_menu_missing_tools_or_control_returns_unverified(self):
        res, obs = self._run_menu(app=_FakeApp(), xdotool_path=None)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "xdotool-unavailable")

        res2, obs2 = self._run_menu(app=_FakeApp(), has_menu_control=False)
        self.assertEqual(res2["status"], "unverified")
        self.assertEqual(obs2["reason"], "installed-app-menu-control-not-found")

    def test_notifications_honestly_returns_unverified_and_fails_on_broken_app(self):
        def run_notif(app: _FakeApp, bus_owner: bool = True) -> tuple[dict, dict]:
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                with (
                    mock.patch.object(dmn, "InstalledApp", return_value=app),
                    mock.patch.object(dmn, "interactive_window", return_value={"window": "ok"}),
                    mock.patch.object(dmn, "session_environment", return_value={"DISPLAY": ":99"}),
                    mock.patch.object(dmn.shutil, "which", return_value="/usr/bin/gdbus"),
                    mock.patch.object(dmn, "_check_notification_bus_owner", return_value=bus_owner),
                ):
                    res = dmn.execute_notification_delivery_and_replacement(BINDING, root)
                    doc = json.loads(
                        (root / "notifications" / "delivery-and-replacement" / "execution.json").read_text()
                    )
                    return res, doc["observations"]

        res, obs = run_notif(_FakeApp(), bus_owner=True)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["sub_assertions"]["installed_app_launch_and_health"], "passed")
        self.assertEqual(obs["sub_assertions"]["notification_bus_service_present"], "passed")
        self.assertIn("unverified", obs["sub_assertions"]["installed_app_notification_delivery_and_replacement"])

        res_bad, _ = run_notif(_FakeApp(health_status=503))
        self.assertEqual(res_bad["status"], "failed")

        res_inc, _ = run_notif(_FakeApp(capture_complete=False))
        self.assertEqual(res_inc["status"], "failed")

    def test_helpers_descendant_pids_window_key_and_bus_owner(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            for pid, comm, ppid in ((100, "pw-launch", 1), (200, "painted-wolf-code", 100)):
                (proc / str(pid)).mkdir()
                (proc / str(pid) / "stat").write_text(f"{pid} ({comm}) S {ppid} 1 1 0\n")
            self.assertEqual(dmn._descendant_pids([100], proc_root=proc), [100, 200])

        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[1] == "-c":
                return SimpleNamespace(returncode=0, stdout=b"200\n", stderr=b"")
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x777\n", stderr=b"")
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no wm")
            if cmd[1] in {"getactivewindow", "getwindowfocus"}:
                return SimpleNamespace(returncode=0, stdout=b"0x777\n", stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"(true,)\n", stderr=b"")

        with (
            mock.patch.object(dmn, "_descendant_pids", return_value=[100, 200]),
            mock.patch.object(dmn.subprocess, "run", side_effect=fake_run),
        ):
            wid = dmn._send_window_key({"DISPLAY": ":99"}, "/usr/bin/xdotool", "Escape", pids=[100])
            self.assertEqual(wid, "0x777")
            self.assertTrue(dmn._check_notification_bus_owner({"DISPLAY": ":99"}, "/usr/bin/gdbus"))

        with mock.patch.object(
            dmn.subprocess,
            "run",
            return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"err"),
        ):
            self.assertFalse(dmn._check_notification_bus_owner({}, "/usr/bin/gdbus"))
            with self.assertRaises(CaseUnavailable):
                dmn._send_window_key({}, "/usr/bin/xdotool", "Escape", window_id="0x1")

    def test_desktop_dispatcher_routes_menu_and_notification_cases(self):
        sentinel = {"status": "unverified", "id": "sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            for cap, case in sorted(dmn.MENU_AND_NOTIFICATION_CASES):
                with mock.patch.object(desktop, "execute_menu_or_notification_case", return_value=sentinel) as m:
                    out = desktop.execute(BINDING, cap, case, Path(tmp))
                self.assertEqual(out, sentinel)
                m.assert_called_once()

    def test_app_menu_locked_session_returns_unverified_and_helpers_cover_lock_probes(self):
        res, obs = self._run_menu(app=_FakeApp(), menu_dismisses=False, session_locked=True)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "desktop-session-locked-blocks-x11-keyboard-delivery")
        self.assertIs(obs["session_locked"], True)
        self.assertEqual(obs["active_window_id_after_escape"], "0x555")

        # _active_x11_window_id success and failure
        with mock.patch.object(
            dmn.subprocess, "run", return_value=SimpleNamespace(returncode=0, stdout=b"18874383\n")
        ):
            self.assertEqual(dmn._active_x11_window_id({"DISPLAY": ":0"}, "/usr/bin/xdotool"), "18874383")
        with mock.patch.object(
            dmn.subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout=b"")
        ):
            self.assertIsNone(dmn._active_x11_window_id({"DISPLAY": ":0"}, "/usr/bin/xdotool"))

        # _is_session_locked via loginctl LockedHint=yes
        with (
            mock.patch.object(dmn.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(
                dmn.subprocess, "run", return_value=SimpleNamespace(returncode=0, stdout=b"yes\n")
            ),
        ):
            self.assertTrue(dmn._is_session_locked({}, {"id": "3"}))

        # _is_session_locked via gdbus org.gnome.ScreenSaver.GetActive (true,)
        with (
            mock.patch.object(dmn.shutil, "which", side_effect=lambda name: "/usr/bin/gdbus" if name == "gdbus" else None),
            mock.patch.object(
                dmn.subprocess, "run", return_value=SimpleNamespace(returncode=0, stdout=b"(true,)\n")
            ),
        ):
            self.assertTrue(dmn._is_session_locked({}, {}))

        # _is_session_locked returns False when unlocked
        with (
            mock.patch.object(dmn.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(
                dmn.subprocess, "run", return_value=SimpleNamespace(returncode=0, stdout=b"no\n")
            ),
        ):
            self.assertFalse(dmn._is_session_locked({}, {"id": "3"}))

    def test_app_menu_ignores_list_items_and_activates_window_before_focusing_menu_item(self):
        order: list[str] = []
        state = {"open": False}
        menu_ctrl = _FakeMenuNode("App menu", 11, on_action=lambda: state.__setitem__("open", True))
        home_list_item = _FakeMenuNode("Describe it", 24)
        menu_item = _FakeMenuNode("File", 21)

        def get_nodes():
            nodes = [menu_ctrl, home_list_item]
            if state["open"]:
                nodes.append(menu_item)
            return nodes

        def fake_activate(env, xdotool_bin, *, window_id=None, pids=None):
            order.append("activate")
            return window_id or "0x555"

        def fake_focus(ui, deadline):
            order.append("focus")
            return True

        def fake_send_key(env, xdotool_bin, keyspec, *, window_id=None, pids=None, activate=True):
            order.append(f"key:{keyspec}:activate={activate}")
            state["open"] = False
            return window_id

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(dmn.shutil, "which", return_value="/usr/bin/xdotool"),
                mock.patch.object(dmn, "InstalledApp", return_value=_FakeApp()),
                mock.patch.object(dmn, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(dmn, "session_environment", return_value={"DISPLAY": ":99"}),
                mock.patch.object(dmn, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, get_nodes)),
                mock.patch.object(dmn, "_activate_x11_window", side_effect=fake_activate),
                mock.patch.object(dmn, "_focus_first_visible_menu_item", side_effect=fake_focus),
                mock.patch.object(dmn, "_send_window_key", side_effect=fake_send_key),
                mock.patch.object(dmn.time, "sleep", return_value=None),
            ):
                res = dmn.execute_app_menu_and_shortcuts(BINDING, root)
                doc = json.loads((root / "input" / "app-menu-and-shortcuts" / "execution.json").read_text())
        self.assertEqual(res["status"], "passed")
        self.assertEqual(doc["observations"]["baseline_menu_items_count"], 0)
        self.assertEqual(doc["observations"]["opened_menu_items"], ["File"])
        self.assertEqual(order, ["activate", "focus", "key:Escape:activate=False"])

    def test_x11_pointer_click_and_escape_require_owned_active_window_and_x11_session(self):
        # 1. Wayland session with stale DISPLAY MUST NOT authorize X11 input
        self.assertFalse(dmn._is_x11_session({"Type": "wayland"}, {"DISPLAY": ":0", "XDG_SESSION_TYPE": "wayland"}))
        self.assertFalse(dmn._is_x11_session({}, {"DISPLAY": ":0", "WAYLAND_DISPLAY": "wayland-0"}))
        self.assertTrue(dmn._is_x11_session({"Type": "x11"}, {"DISPLAY": ":99", "XDG_SESSION_TYPE": "x11"}))

        with mock.patch.object(dmn.subprocess, "run") as run_mock:
            self.assertFalse(
                dmn._click_x11_point(
                    {"DISPLAY": ":0", "XDG_SESSION_TYPE": "wayland"},
                    "/usr/bin/xdotool",
                    (120, 80),
                    window_id="0x555",
                    session={"Type": "wayland"},
                )
            )
            self.assertFalse(
                dmn._click_x11_point(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    (120, 80),
                    window_id=None,
                    session={"Type": "x11"},
                )
            )
            run_mock.assert_not_called()

        # 2. Active window mismatch -> _click_x11_point refuses without mousemove, _send_window_key refuses Escape
        def wrong_active_run(cmd, **kwargs):
            if cmd[1] in {"getactivewindow", "getwindowfocus"}:
                return SimpleNamespace(returncode=0, stdout=b"0x999\n", stderr=b"")
            raise AssertionError(f"unexpected xdotool command when wrong window active: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=wrong_active_run):
            self.assertFalse(
                dmn._click_x11_point(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    (120, 80),
                    window_id="0x555",
                    session={"Type": "x11"},
                )
            )
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    "Escape",
                    window_id="0x555",
                    activate=False,
                )
            self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")

        # 3. Point outside owned window geometry -> refuses without mousemove
        geo_out = b"WINDOW=1365\nX=100\nY=50\nWIDTH=800\nHEIGHT=600\n"

        def outside_geo_run(cmd, **kwargs):
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"0x555\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=geo_out, stderr=b"")
            raise AssertionError(f"unexpected xdotool command for out-of-bounds click: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=outside_geo_run):
            self.assertFalse(
                dmn._click_x11_point(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    (20, 20),
                    window_id="0x555",
                    session={"Type": "x11"},
                )
            )

        # 4. Point inside owned active X11 window -> clicks via mousemove without --sync
        clicked_cmds: list[list[str]] = []

        def inside_geo_run(cmd, **kwargs):
            clicked_cmds.append(cmd)
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"1365\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                return SimpleNamespace(returncode=0, stdout=geo_out, stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with mock.patch.object(dmn.subprocess, "run", side_effect=inside_geo_run):
            self.assertTrue(
                dmn._click_x11_point(
                    {"DISPLAY": ":99"},
                    "/usr/bin/xdotool",
                    (150, 100),
                    window_id="0x555",
                    session={"Type": "x11"},
                )
            )
        self.assertEqual(clicked_cmds[-1], ["/usr/bin/xdotool", "mousemove", "150", "100", "click", "1"])

    def test_app_menu_wayland_session_with_stale_display_returns_unverified(self):
        app = _FakeApp()
        app.observations["session"] = {"Type": "wayland", "xdg_runtime_dir": "/run/user/1000"}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.dict(dmn.os.environ, {"DISPLAY": ":0"}, clear=False),
                mock.patch.object(dmn.shutil, "which", return_value="/usr/bin/xdotool"),
                mock.patch.object(dmn, "InstalledApp", return_value=app),
                mock.patch.object(dmn, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(
                    dmn,
                    "session_environment",
                    return_value={"XDG_SESSION_TYPE": "wayland", "WAYLAND_DISPLAY": "wayland-0"},
                ),
                mock.patch.object(dmn.subprocess, "run") as run_mock,
            ):
                res = dmn.execute_app_menu_and_shortcuts(BINDING, root)
                doc = json.loads((root / "input" / "app-menu-and-shortcuts" / "execution.json").read_text())
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(doc["observations"]["reason"], "x11-session-required-for-xdotool-input")
        run_mock.assert_not_called()

    def test_activate_and_send_key_enforce_windowfocus_for_gnome_x11(self):
        cmds: list[list[str]] = []
        state = {"focused": False}

        def fake_run(cmd, **_kwargs):
            cmds.append(cmd)
            if cmd[1] == "windowactivate":
                # Simulate GNOME Shell returning 0 without moving _NET_ACTIVE_WINDOW or input focus.
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "windowfocus":
                state["focused"] = True
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] in {"getactivewindow", "getwindowfocus"}:
                wid = b"25165839\n" if state["focused"] else b"999\n"
                return SimpleNamespace(returncode=0, stdout=wid, stderr=b"")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dmn._x11_ownership, "dismiss_gnome_shell_overview") as overview_mock,
            mock.patch.object(dmn.subprocess, "run", side_effect=fake_run),
        ):
            wid = dmn._send_window_key(
                {"DISPLAY": ":0"},
                "/usr/bin/xdotool",
                "Escape",
                window_id="25165839",
                activate=True,
            )
        self.assertEqual(wid, "25165839")
        overview_mock.assert_called_once()
        actions = [c[1] for c in cmds]
        self.assertIn("windowfocus", actions)
        self.assertEqual(actions[-3:], ["windowfocus", "getwindowfocus", "key"])

    def test_send_window_key_fails_closed_on_focus_failure_or_foreign_focus_or_stale_active(self):
        # 1a. Non-zero windowfocus --sync MUST NOT dispatch key
        cmds_rc: list[list[str]] = []

        def focus_rc_fail(cmd, **_kwargs):
            cmds_rc.append(cmd)
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"25165839\n", stderr=b"")
            if cmd[1] == "windowfocus":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"focus denied")
            raise AssertionError(f"unexpected command after windowfocus failure: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=focus_rc_fail):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=False
                )
        self.assertIn("installed-app-x11-window-focus-failed", str(ctx.exception))
        self.assertNotIn("key", [c[1] for c in cmds_rc])

        # 1b. Exception from windowfocus --sync MUST NOT dispatch key
        cmds_exc: list[list[str]] = []

        def focus_exc_fail(cmd, **_kwargs):
            cmds_exc.append(cmd)
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"25165839\n", stderr=b"")
            if cmd[1] == "windowfocus":
                raise dmn.subprocess.TimeoutExpired(cmd=cmd, timeout=5)
            raise AssertionError(f"unexpected command after windowfocus exception: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=focus_exc_fail):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=False
                )
        self.assertIn("installed-app-x11-window-focus-failed", str(ctx.exception))
        self.assertNotIn("key", [c[1] for c in cmds_exc])

        # 2. Foreign getwindowfocus (even after getactivewindow matches and windowfocus exits 0) -> NO key
        cmds_foreign_focus: list[list[str]] = []

        def foreign_focus_run(cmd, **_kwargs):
            cmds_foreign_focus.append(cmd)
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"25165839\n", stderr=b"")
            if cmd[1] == "windowfocus":
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "getwindowfocus":
                return SimpleNamespace(returncode=0, stdout=b"999999\n", stderr=b"")
            raise AssertionError(f"unexpected command when getwindowfocus is foreign: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=foreign_focus_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=False
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-focused")
        self.assertNotIn("key", [c[1] for c in cmds_foreign_focus])

        # 2b. getwindowfocus raising OSError -> NO key
        def focus_query_exc(cmd, **_kwargs):
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"25165839\n", stderr=b"")
            if cmd[1] == "windowfocus":
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] == "getwindowfocus":
                raise OSError("x11 lost")
            raise AssertionError(f"unexpected command when getwindowfocus raises: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=focus_query_exc):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=False
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-focused")

        # 3. Stale active: _NET_ACTIVE_WINDOW foreign while getwindowfocus is owned -> NO key
        cmds_stale: list[list[str]] = []

        def stale_active_run(cmd, **_kwargs):
            cmds_stale.append(cmd)
            if cmd[1] == "getactivewindow":
                return SimpleNamespace(returncode=0, stdout=b"999999\n", stderr=b"")
            if cmd[1] == "getwindowfocus":
                return SimpleNamespace(returncode=0, stdout=b"25165839\n", stderr=b"")
            raise AssertionError(f"unexpected command on stale foreign _NET_ACTIVE_WINDOW: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=stale_active_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=False
                )
        self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-active")
        self.assertNotIn("key", [c[1] for c in cmds_stale])

        # 4. Ownership proof via XRes: foreign host PID and xres-unavailable both fail closed before input
        with (
            mock.patch.object(dmn, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dmn, "_x11_window_local_client_pid", return_value=9999),
            mock.patch.object(dmn.subprocess, "run") as run_mock,
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"},
                    "/usr/bin/xdotool",
                    "Escape",
                    window_id="25165839",
                    pids=[4242],
                    activate=False,
                )
            self.assertEqual(str(ctx.exception), "installed-app-x11-window-not-owned")
            run_mock.assert_not_called()

        with (
            mock.patch.object(dmn, "_descendant_pids", return_value=[4242]),
            mock.patch.object(dmn, "_x11_window_local_client_pid", return_value=None),
            mock.patch.object(dmn.subprocess, "run") as run_mock,
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._activate_x11_window(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", window_id="25165839", pids=[4242]
                )
            self.assertEqual(str(ctx.exception), "installed-app-x11-xres-unavailable")
            run_mock.assert_not_called()

        # 5. Activation fallback failure: windowactivate raises/fails AND windowfocus fails -> NO key
        cmds_fallback: list[list[str]] = []

        def fallback_fail_run(cmd, **_kwargs):
            cmds_fallback.append(cmd)
            if cmd[1] == "windowactivate":
                raise OSError("activate crashed")
            if cmd[1] in {"getactivewindow", "getwindowfocus"}:
                return SimpleNamespace(returncode=0, stdout=b"999999\n", stderr=b"")
            if cmd[1] == "windowfocus":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"focus failed")
            raise AssertionError(f"unexpected command after activation+focus failure: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=fallback_fail_run):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=True
                )
        self.assertIn("installed-app-x11-window-activation-failed", str(ctx.exception))
        self.assertNotIn("key", [c[1] for c in cmds_fallback])

        # 5b. windowactivate exits 0 without moving focus AND fallback windowfocus fails -> NO key
        cmds_zero_fallback: list[list[str]] = []

        def zero_act_fallback_fail(cmd, **_kwargs):
            cmds_zero_fallback.append(cmd)
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            if cmd[1] in {"getactivewindow", "getwindowfocus"}:
                return SimpleNamespace(returncode=0, stdout=b"999999\n", stderr=b"")
            if cmd[1] == "windowfocus":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"focus denied")
            raise AssertionError(f"unexpected command after fallback focus failure: {cmd}")

        with mock.patch.object(dmn.subprocess, "run", side_effect=zero_act_fallback_fail):
            with self.assertRaises(CaseUnavailable) as ctx:
                dmn._send_window_key(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", "Escape", window_id="25165839", activate=True
                )
        self.assertIn("installed-app-x11-window-focus-failed", str(ctx.exception))
        self.assertNotIn("key", [c[1] for c in cmds_zero_fallback])
