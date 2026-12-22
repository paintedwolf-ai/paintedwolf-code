"""Unit and broken-app negative-control tests for extended notification drivers."""
from __future__ import annotations

import json
from pathlib import Path
import socket
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import app as app_mod, desktop, desktop_notifications_extended as ne
from linux_release.installed_cases import notification_chat as chat, notification_delivery as delivery
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}


class _NativeError(Exception):
    """Shape of a GLib.Error raised by pyatspi for a vanished accessible."""

    def __init__(self, domain: str, code: int):
        super().__init__(f'{domain}: The application no longer exists ({code})')
        self.domain, self.code = domain, code


class _FakeApp:
    def __init__(
        self,
        *,
        health_status: int = 200,
        post_health: int | None = None,
        crash_on_second_check: bool = False,
        capture_complete: bool = True,
    ):
        self._health = health_status
        self._post_health = health_status if post_health is None else post_health
        self._crash_on_second = crash_on_second_check
        self._checks = 0
        self.observations = {"capture_complete": capture_complete, "output_limit": False}
        self.process = SimpleNamespace(poll=self._poll, returncode=-11)
        self.stopped = False

    def _poll(self):
        self._checks += 1
        if self._crash_on_second and self._checks >= 2:
            return -11
        return None

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health if self._checks <= 1 else self._post_health}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeBus:
    def __init__(
        self,
        *,
        events: list[dict] | None = None,
        on_restore_events: list[dict] | None = None,
        bus_address: str = "unix:path=/tmp/fake-notif-bus",
        at_spi_bus_address: str | None = "unix:path=/run/user/1002/at-spi/bus_0",
    ):
        self._events = list(events or [])
        self._on_restore_events = list(on_restore_events or [])
        self.bus_address = bus_address
        self.at_spi_bus_address = at_spi_bus_address
        self.dropped = False
        self.restored = False
        self.emitted = False
        self.emitted_id: int | None = None

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def events(self) -> list[dict]:
        return list(self._events)

    def drop_service(self) -> None:
        self.dropped = True

    def restore_service(self, *, inhibited: bool = False) -> None:
        self.restored = True
        self._events.extend(self._on_restore_events)

    def emit_activation_and_action(self, notification_id: int = 1) -> None:
        self.emitted = True
        self.emitted_id = notification_id


class IsolatedNotificationsBusTests(unittest.TestCase):
    def test_bus_lifecycle_signals_drop_and_cleanup_on_enter_failure(self):
        class _FakeProc:
            def __init__(self, *, exit_rc=None):
                self.exit_rc = exit_rc
                self.terminated = False

            def poll(self):
                return self.exit_rc

            def terminate(self):
                self.terminated = True

            def wait(self, timeout=None):
                return 0

            def kill(self):
                self.terminated = True

        # Missing dbus-daemon -> CaseUnavailable
        with mock.patch.object(ne.shutil, "which", return_value=None):
            with self.assertRaises(CaseUnavailable):
                with ne._IsolatedNotificationsBus(capabilities=["body"]):
                    pass

        # Happy enter + events + emit + drop + exit cleanup
        procs = []

        def fake_popen(argv, **kwargs):
            if argv[0] == "dbus-daemon":
                sock = Path(argv[2].split("unix:path=", 1)[1])
                sock.write_text("", encoding="utf-8")
                p = _FakeProc()
                procs.append(p)
                return p
            trace = Path(argv[2])
            trace.write_text(json.dumps({"event": "ready"}) + "\n", encoding="utf-8")
            p = _FakeProc()
            procs.append(p)
            return p

        with (
            mock.patch.object(ne.shutil, "which", return_value="/usr/bin/dbus-daemon"),
            mock.patch.object(
                ne,
                "_discover_real_session_and_atspi_buses",
                return_value=("unix:path=/run/user/1002/bus", "unix:path=/run/user/1002/at-spi/bus_0"),
            ),
            mock.patch.object(ne.subprocess, "Popen", side_effect=fake_popen),
            mock.patch.object(ne.time, "sleep", return_value=None),
        ):
            bus = ne._IsolatedNotificationsBus(capabilities=["body", "actions"], inhibited=True)
            with bus as active:
                tmpdir = active.tmpdir
                self.assertIsNotNone(tmpdir)
                self.assertTrue(tmpdir.exists())
                # Simulate signal completion trace before emit check
                assert active.trace_path is not None
                def _append_trace_on_cmd(orig_write):
                    def wrapped(self_path, text, *args, **kwargs):
                        res = orig_write(self_path, text, *args, **kwargs)
                        if self_path == active.cmd_path:
                            if text.startswith("emit_activation_and_action"):
                                with active.trace_path.open("a", encoding="utf-8") as f:
                                    f.write(json.dumps({"event": "emitted_activation_and_action"}) + "\n")
                            elif text == "drop_notifications":
                                with active.trace_path.open("a", encoding="utf-8") as f:
                                    f.write(json.dumps({"event": "notifications_service_dropped"}) + "\n")
                            elif text.startswith("restore_notifications"):
                                with active.trace_path.open("a", encoding="utf-8") as f:
                                    f.write(json.dumps({"event": "notifications_service_restored"}) + "\n")
                        return res
                    return wrapped
                with mock.patch.object(Path, "write_text", _append_trace_on_cmd(Path.write_text)):
                    active.emit_activation_and_action(notification_id=7)
                    active.drop_service()
                    active.restore_service(inhibited=False)
            self.assertTrue(all(p.terminated for p in procs))
            self.assertFalse(tmpdir.exists())

        # Service exits prematurely during __enter__ -> dbus-daemon terminated & tmpdir deleted (no leak!)
        leaked_dirs = []
        orig_mkdtemp = ne.tempfile.mkdtemp

        def track_mkdtemp(**kwargs):
            d = orig_mkdtemp(**kwargs)
            leaked_dirs.append(Path(d))
            return d

        def failing_service_popen(argv, **kwargs):
            if argv[0] == "dbus-daemon":
                sock = Path(argv[2].split("unix:path=", 1)[1])
                sock.write_text("", encoding="utf-8")
                p = _FakeProc()
                procs.append(p)
                return p
            p = _FakeProc(exit_rc=1)
            procs.append(p)
            return p

        with (
            mock.patch.object(ne.shutil, "which", return_value="/usr/bin/dbus-daemon"),
            mock.patch.object(
                ne,
                "_discover_real_session_and_atspi_buses",
                return_value=("unix:path=/run/user/1002/bus", "unix:path=/run/user/1002/at-spi/bus_0"),
            ),
            mock.patch.object(ne.tempfile, "mkdtemp", side_effect=track_mkdtemp),
            mock.patch.object(ne.subprocess, "Popen", side_effect=failing_service_popen),
            mock.patch.object(ne.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseUnavailable):
                with ne._IsolatedNotificationsBus(capabilities=["body"]):
                    pass
        self.assertTrue(procs[-2].terminated)
        self.assertFalse(leaked_dirs[-1].exists())

    def test_drop_service_falls_back_to_stop_on_timeout_and_early_exit(self):
        class _FakeProc:
            def __init__(self, poll_results):
                self._poll_results = list(poll_results)
                self.terminated = False

            def poll(self):
                if len(self._poll_results) > 1:
                    return self._poll_results.pop(0)
                return self._poll_results[0]

            def terminate(self):
                self.terminated = True

            def wait(self, timeout=None):
                return 0

            def kill(self):
                self.terminated = True

        with tempfile.TemporaryDirectory(prefix="pw-drop-service-") as tmp:
            root = Path(tmp)

            # 1. Service stays alive without emitting notifications_service_dropped -> sleeps and falls back to stop
            bus_timeout = ne._IsolatedNotificationsBus(capabilities=["body"])
            bus_timeout.cmd_path = root / "cmd_timeout"
            bus_timeout.trace_path = root / "trace_timeout.jsonl"
            bus_timeout.trace_path.write_text("", encoding="utf-8")
            proc_timeout = _FakeProc([None])
            bus_timeout._service = proc_timeout
            with mock.patch.object(ne.time, "sleep", return_value=None) as sleep_mock:
                bus_timeout.drop_service()
            self.assertEqual(bus_timeout.cmd_path.read_text(encoding="utf-8"), "drop_notifications")
            self.assertEqual(sleep_mock.call_count, 40)
            self.assertTrue(proc_timeout.terminated)
            self.assertIsNone(bus_timeout._service)

            # 2. Service exits mid-wait before emitting event -> breaks early and falls back to stop
            bus_exit = ne._IsolatedNotificationsBus(capabilities=["body"])
            bus_exit.cmd_path = root / "cmd_exit"
            bus_exit.trace_path = root / "trace_exit.jsonl"
            bus_exit.trace_path.write_text("", encoding="utf-8")
            proc_exit = _FakeProc([None, 1])
            bus_exit._service = proc_exit
            with mock.patch.object(ne.time, "sleep", return_value=None) as sleep_mock:
                bus_exit.drop_service()
            self.assertEqual(bus_exit.cmd_path.read_text(encoding="utf-8"), "drop_notifications")
            self.assertEqual(sleep_mock.call_count, 0)
            self.assertTrue(proc_exit.terminated)
            self.assertIsNone(bus_exit._service)


class ExtendedNotificationExecutionTests(unittest.TestCase):
    def _exec(self, case: str, *, app: _FakeApp | None = None, bus: _FakeBus | None = None,
              window_ok: bool = True, activation=None, delivered=None) -> dict:
        app = app or _FakeApp()
        bus = bus or _FakeBus()
        win = {"visible": window_ok, "defunct": not window_ok, "sensitive": window_ok}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(ne, "InstalledApp", return_value=app) as app_cls,
                mock.patch.object(ne, "_IsolatedNotificationsBus", return_value=bus),
                mock.patch.object(ne, "interactive_window", return_value=win),
                mock.patch.object(ne, "notification_chat", side_effect=activation),
                mock.patch.object(ne, "notification_delivery", side_effect=delivered),
                mock.patch.object(
                    ne,
                    "_open_notifications_settings_and_trigger",
                    return_value={"opened_settings": True, "opened_notifications_tab": True, "clicked_send_test": True},
                ),
                mock.patch.object(
                    ne,
                    "_wait_for_notify_count",
                    side_effect=lambda b, minimum, timeout=5.0: [ev for ev in b.events() if ev.get("method") == "Notify"],
                ),
                mock.patch.object(ne.time, "sleep", return_value=None),
            ):
                res = desktop.execute(BINDING, "notifications", case, root)
            app_cls.assert_called_once_with(
                BINDING,
                dbus_session_bus_address=bus.bus_address,
                at_spi_bus_address=bus.at_spi_bus_address,
            )
            doc = json.loads((root / "notifications" / case / "execution.json").read_text())
            return {**res, "observations": doc["observations"]}

    def test_missing_actions_honest_unverified_full_pass_and_negative_controls(self):
        # Honest unverified when no active-turn notification fired
        partial = self._exec("missing-actions")
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["sub_assertions"]["installed_app_alive_without_actions_cap"], "passed")
        self.assertIn("unverified", partial["observations"]["sub_assertions"]["installed_app_missing_actions_fallback"])

        # Full pass when Notify observed on connected isolated bus with empty actions
        passed = self._exec("missing-actions", bus=_FakeBus(events=[{"method": "Notify", "actions": []}]))
        self.assertEqual(passed["status"], "passed")

        # Broken-app negative control: app sends actions despite missing 'actions' capability -> failed
        bad_actions = self._exec("missing-actions", bus=_FakeBus(events=[{"method": "Notify", "actions": ["default", "Open"]}]))
        self.assertEqual(bad_actions["status"], "failed")

    def test_inhibition_and_service_loss_full_pass_honest_unverified_and_negative_controls(self):
        bus = _FakeBus()
        partial = self._exec("inhibition-and-service-loss", bus=bus)
        self.assertEqual(partial["status"], "unverified")
        self.assertTrue(bus.dropped)
        self.assertEqual(partial["observations"]["sub_assertions"]["installed_app_survives_service_loss"], "passed")

        # Reading Inhibited alone without Notify + recovery MUST NOT falsely pass (Decisions 080/083/095)
        still_unverified = self._exec(
            "inhibition-and-service-loss",
            bus=_FakeBus(events=[{"property": "Inhibited", "value": True}]),
        )
        self.assertEqual(still_unverified["status"], "unverified")
        self.assertIn(
            "unverified",
            still_unverified["observations"]["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"],
        )

        # Full pass: Notify + Inhibited=True observed, survives drop, then Notify + Inhibited=False after restore
        full_bus = _FakeBus(
            events=[{"method": "Notify", "id": 1, "actions": []}, {"property": "Inhibited", "value": True}],
            on_restore_events=[{"method": "Notify", "id": 2, "actions": []}, {"property": "Inhibited", "value": False}],
        )
        passed = self._exec("inhibition-and-service-loss", bus=full_bus)
        self.assertEqual(passed["status"], "passed")
        self.assertTrue(full_bus.dropped)
        self.assertTrue(full_bus.restored)
        self.assertEqual(
            passed["observations"]["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"],
            "passed",
        )

        # Broken-app negative control: app crashes on D-Bus service disconnect -> failed
        crashed = self._exec("inhibition-and-service-loss", app=_FakeApp(crash_on_second_check=True))
        self.assertEqual(crashed["status"], "failed")

        # Unhealthy engine after disconnect -> failed
        unhealthy = self._exec("inhibition-and-service-loss", app=_FakeApp(health_status=200, post_health=503))
        self.assertEqual(unhealthy["status"], "failed")

    def test_trigger_selects_visible_test_button_and_refuses_duplicate_or_stale_controls(self):
        ui = mock.MagicMock()
        ui.__enter__.return_value = ui
        ui.api.ROLE_PUSH_BUTTON = 43
        ui.windows.return_value = [({"pid": 71}, object())]

        def button(name):
            node = mock.MagicMock()
            node.name = name
            node.getRole.return_value = 43
            node.queryAction.return_value.nActions = 1
            node.queryAction.return_value.doAction.return_value = True
            return node

        send, settings = button("Send test notification"), button("Settings")
        with mock.patch.object(ne, "DesktopUI", return_value=ui), mock.patch.object(ne, "dismiss_first_run_gate", return_value=[]):
            ui.descendants.return_value = [settings, send]
            self.assertTrue(ne._open_notifications_settings_and_trigger(_FakeApp())["clicked_send_test"])
            settings.queryAction.assert_not_called()
            send.queryAction.return_value.doAction.assert_called_once_with(0)
            ui.descendants.return_value = [send, button("Send test notification")]
            result = ne._open_notifications_settings_and_trigger(_FakeApp())
            self.assertEqual(result["ambiguous_control"], "Send test notification")
            send.queryAction.return_value.doAction.assert_called_once()
            ui.windows.side_effect = CaseUnavailable("normal-native-window-observation-deadline")
            result = ne._open_notifications_settings_and_trigger(_FakeApp())
            self.assertEqual(result["inventory_error"], "normal-native-window-observation-deadline")
            self.assertFalse(result["clicked_send_test"])

    def test_atspi_settings_trigger_and_wait_helpers(self):
        clicked: list[str] = []

        class _Node:
            def __init__(self, name: str):
                self.name = name

            def getRole(self):
                return 43

            def queryAction(self):
                name = self.name

                class _Act:
                    nActions = 1

                    def doAction(self, idx: int) -> bool:
                        clicked.append(name)
                        return True

                return _Act()

        class _FakeUI:
            api = type("API", (), {"ROLE_PUSH_BUTTON": 43, "ROLE_PAGE_TAB": 37, "ROLE_TOGGLE_BUTTON": 60})

            def __init__(self, app):
                self.app = app
                self._stage = 0

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def visible(self, node) -> bool:
                return True

            def windows(self, deadline: float):
                return [({"pid": 1}, "win")]

            def descendants(self, window, deadline: float):
                if "Notifications" in clicked:
                    return [_Node("Send test notification")]
                if "Settings" in clicked:
                    return [_Node("Notifications")]
                return [_Node("Settings")]

        with (
            mock.patch.object(ne, "DesktopUI", _FakeUI),
            mock.patch.object(ne, "dismiss_first_run_gate", return_value=[]),
            mock.patch.object(ne.time, "sleep", return_value=None),
        ):
            steps = ne._open_notifications_settings_and_trigger(_FakeApp())
        self.assertEqual(
            steps,
            {"opened_settings": True, "opened_notifications_tab": True, "clicked_send_test": True},
        )
        self.assertEqual(clicked, ["Settings", "Notifications", "Send test notification"])

        bus = _FakeBus(events=[{"method": "Notify", "id": 1}])
        self.assertEqual(len(ne._wait_for_notify_count(bus, 1, timeout=0.1)), 1)

    def test_activation_requires_observed_chat_routing_and_complete_capture(self):
        case = "activation-token-and-chat"
        partial = self._exec(case, activation=CaseUnavailable('no measured X11 desktop'))
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["reason"], "no measured X11 desktop")
        self.assertEqual(self._exec(case, activation=CaseFailed('no routed chat'))["status"], "failed")
        self.assertEqual(self._exec(case, app=_FakeApp(crash_on_second_check=True))["status"], "failed")
        self.assertEqual(self._exec(case, window_ok=False)["status"], "failed")
        self.assertEqual(self._exec(case, app=_FakeApp(capture_complete=False))["status"], "failed")
        accepted = self._exec(case)
        self.assertEqual(accepted["status"], "passed")
        self.assertEqual(
            accepted["observations"]["sub_assertions"]["installed_app_activation_and_chat_navigation"], "passed",
        )

    def test_delivery_and_replacement_requires_both_native_delivery_and_withdrawal(self):
        case = 'delivery-and-replacement'
        self.assertEqual(self._exec(case, delivered=CaseUnavailable('missing native window'))['status'], 'unverified')
        self.assertEqual(self._exec(case, delivered=CaseFailed('first notification retained'))['status'], 'failed')
        self.assertEqual(self._exec(case, app=_FakeApp(capture_complete=False))['status'], 'failed')
        accepted = self._exec(case)
        self.assertEqual(accepted['status'], 'passed')
        self.assertEqual(accepted['observations']['sub_assertions']['installed_app_notification_delivery_and_replacement'], 'passed')

    def test_delivery_holds_the_actual_turn_after_composer_submission(self):
        events = []
        ui, provider, turn, bus = (mock.MagicMock() for _ in range(4))
        bus.events.return_value = []
        provider.finished.wait.side_effect = lambda *_: events.append('held') or True
        turn.submit.side_effect = lambda: events.append('send')
        provider.release.set.side_effect = lambda: events.append('release')
        ui._active_x11_window.return_value = 'other'
        notice = {'id': 7}
        with (
            mock.patch.object(delivery, '_background_owned_window', side_effect=lambda *_: events.append('background') or 'owned'),
            mock.patch.object(delivery.time, 'sleep'),
            mock.patch.object(delivery, '_finished_notice', return_value=notice),
        ):
            self.assertEqual(delivery._background_turn(ui, {}, 'xdotool', {}, provider, turn, bus),
                             ('owned', notice))
        self.assertEqual(events[:4], ['send', 'held', 'background', 'release'])

    def test_delivery_binds_two_withdrawals_to_the_owned_chat_window(self):
        app, bus, ui, provider, turn = [mock.MagicMock() for _ in range(5)]
        for resource in (ui, provider, turn):
            resource.__enter__.return_value = resource
        identity = {'pid': 91}
        environment = {'DISPLAY': ':3'}
        observations = {'initial': {'interactive_window': {'ui_identity': identity}}}
        turn.session_id = 'owned-session'
        ui._x11_session_env.return_value = environment
        ui._descendant_pids.return_value = [91, 92]
        ui._activate_x11_window.return_value = 'owned-window'
        ui._x11_window_is_owned_active.return_value = True
        provider.errors = []
        bus.events.return_value = []
        notifications = [dict(id=value) for value in (7, 9)]
        with (
            mock.patch.object(delivery.shutil, 'which', return_value='/usr/bin/xdotool'),
            mock.patch.object(delivery, 'DesktopUI', return_value=ui),
            mock.patch.object(delivery, 'GuiToolTurn', return_value=turn),
            mock.patch.object(delivery, '_HeldCompletion', return_value=provider),
            mock.patch.object(delivery, '_background_turn', side_effect=[
                ('owned-window', notice) for notice in notifications
            ]),
            mock.patch.object(delivery, '_wait_withdrawal') as withdraw,
        ):
            delivery.notification_delivery(app, bus, observations)
        self.assertEqual(observations['session_id'], 'owned-session')
        self.assertEqual(observations['first_withdrawal'], 7)
        self.assertEqual(observations['second_withdrawal'], 9)
        self.assertEqual(withdraw.call_args_list, [mock.call(bus, 0, 7), mock.call(bus, 0, 9)])
        self.assertEqual(ui._activate_x11_window.call_args_list, [
            mock.call(environment, '/usr/bin/xdotool', window_id='owned-window', pids=[91, 92]),
        ] * 2)

    def test_withdrawal_requires_the_exact_new_notification_id(self):
        initial = {'method': 'CloseNotification', 'id': 7}
        foreign = {'method': 'CloseNotification', 'id': 8}
        with mock.patch.object(delivery.time, 'monotonic', side_effect=[0, 1]):
            delivery._wait_withdrawal(_FakeBus(events=[initial, foreign, initial]), 1, 7)
        with mock.patch.object(delivery.time, 'monotonic', side_effect=[0, 1, 15]), \
                mock.patch.object(delivery.time, 'sleep'):
            with self.assertRaisesRegex(CaseFailed, 'withdraw its exact notification'):
                delivery._wait_withdrawal(_FakeBus(events=[initial, foreign]), 1, 7)

    def test_activation_uses_exact_notification_id_and_requires_focus_and_reply(self):
        app, bus, ui, turn, provider = [mock.MagicMock() for _ in range(5)]
        for resource in (ui, turn, provider):
            resource.__enter__.return_value = resource
        events = []
        turn.submit.side_effect = lambda: events.append('send')
        provider.release.set.side_effect = lambda: events.append('release')
        turn.session_id = 'owned-session'
        provider.finished.wait.side_effect = lambda *_: events.append('held') or True
        provider.errors = []
        ui._x11_session_env.return_value = {'DISPLAY': ':7'}
        ui._active_x11_window.return_value = 'other'
        observations = {'initial': {'interactive_window': {'ui_identity': {'pid': 99}}}}
        notice = {'id': 19}
        with (
            mock.patch.object(chat, 'DesktopUI', return_value=ui),
            mock.patch.object(chat, 'GuiToolTurn', return_value=turn),
            mock.patch.object(chat, '_HeldCompletion', return_value=provider),
            mock.patch.object(chat.shutil, 'which', return_value='/usr/bin/xdotool'),
            mock.patch.object(chat, '_background_owned_window', side_effect=lambda *_: events.append('background') or 'owned'),
            mock.patch.object(chat, '_finished_notice', return_value=notice),
            mock.patch.object(chat, '_await_activated_chat') as verify,
            mock.patch.object(chat.time, 'sleep'),
            mock.patch.object(chat.subprocess, 'run', return_value=SimpleNamespace(stdout='710\n')),
        ):
            chat.notification_chat(app, bus, observations)
        self.assertEqual(events[:4], ['send', 'held', 'background', 'release'])
        ui.click.assert_called_once_with('New chat')
        bus.emit_activation_and_action.assert_called_once_with(19, token='pw-qualification_TIME710')
        verify.assert_called_once_with(ui, {'DISPLAY': ':7'}, '/usr/bin/xdotool', 'owned', {'pid': 99},
                                       {'session_id': 'owned-session'})
        self.assertEqual(observations['notify_event'], notice)
        self.assertTrue(observations['activation_signals_observed'])

    def test_activation_fails_if_window_is_active_but_original_reply_never_appears(self):
        ui = mock.MagicMock()
        ui._x11_window_is_owned_active.return_value = True
        ui.windows.return_value = [(None, object())]
        ui.descendants.return_value = []
        observations = {}
        with mock.patch.object(chat.time, 'monotonic', side_effect=[0, 1, 20]), \
                mock.patch.object(chat.time, 'sleep'):
            with self.assertRaisesRegex(CaseFailed, 'restore the completed chat'):
                chat._await_activated_chat(ui, {}, 'xdotool', 'owned', {'pid': 99}, observations)
        self.assertTrue(observations['owned_window_raised'])
        self.assertFalse(observations['visible_fixture_reply'])

    def test_activation_rescans_after_a_vanished_node_from_the_live_desktop(self):
        stale = mock.MagicMock()
        stale.name = None
        type(stale).name = mock.PropertyMock(side_effect=_NativeError('atspi_error', 0))
        reply = mock.MagicMock()
        reply.name = chat._RESULT
        ui = mock.MagicMock()
        ui._x11_window_is_owned_active.return_value = True
        ui.windows.return_value = [(None, object())]
        ui.descendants.side_effect = [[stale], [reply]]
        ui.visible.return_value = True
        observations = {}
        with mock.patch.object(chat, 'retry_inventory', return_value=True) as retry, \
                mock.patch.object(chat.time, 'monotonic', return_value=0), mock.patch.object(chat.time, 'sleep'):
            chat._await_activated_chat(ui, {}, 'xdotool', 'owned', {'pid': 99}, observations)
        self.assertTrue(observations['visible_fixture_reply'])
        self.assertEqual(retry.call_count, 1)
        with mock.patch.object(chat, 'retry_inventory', return_value=False), \
                mock.patch.object(chat.time, 'monotonic', return_value=0), mock.patch.object(chat.time, 'sleep'):
            ui.descendants.side_effect = [[stale]]
            with self.assertRaises(_NativeError):
                chat._await_activated_chat(ui, {}, 'xdotool', 'owned', {'pid': 99}, {})

    def test_native_desktop_error_fails_only_its_case_and_keeps_observations(self):
        def activation(app, bus, observations):
            observations['background'] = {'alternate_composer': True}
            raise _NativeError('atspi_error', 0)
        failed = self._exec("activation-token-and-chat", activation=activation)
        self.assertEqual(failed["status"], "failed")
        self.assertEqual(failed["observations"]["reason"], "native-desktop-observation-error")
        self.assertEqual(failed["observations"]["native_error"]["domain"], "atspi_error")
        self.assertEqual(failed["observations"]["background"], {'alternate_composer': True})
        with self.assertRaises(AttributeError):
            self._exec("activation-token-and-chat", activation=AttributeError('driver defect'))

    def test_activation_reply_can_be_accessible_text_with_no_element_name(self):
        ui, node = mock.MagicMock(), mock.MagicMock()
        node.name = ''
        node.getRole.return_value = ui.api.ROLE_PARAGRAPH
        text = node.queryText.return_value
        text.characterCount = len(chat._RESULT)
        text.getText.return_value = chat._RESULT
        self.assertTrue(chat._shows_fixture_reply(ui, node))
        ui.visible.return_value = False
        self.assertFalse(chat._shows_fixture_reply(ui, node))
        ui.visible.return_value = True
        text.getText.return_value = 'another chat'
        self.assertFalse(chat._shows_fixture_reply(ui, node))

    def test_activation_never_minimizes_a_foreign_x11_window(self):
        ui = mock.Mock()
        ui._active_x11_window.return_value = '17'
        ui._x11_window_is_owned_active.return_value = False
        with mock.patch.object(chat.subprocess, 'run') as run:
            with self.assertRaisesRegex(CaseUnavailable, 'not the measured active X11 window'):
                chat._background_owned_window(ui, {}, 'xdotool', {'pid': 13})
        run.assert_not_called()

    def test_held_completion_only_renames_a_released_final_reply(self):
        provider = chat._HeldCompletion()
        with (
            mock.patch.object(provider.release, 'wait', side_effect=[True, False]) as wait,
            mock.patch.object(chat.ProviderFixture, 'completion', side_effect=[
                {'choices': [{'message': {'content': None}}]},
                {'choices': [{'message': {'content': 'Fixture complete.'}}]},
                {'choices': [{'message': {'content': 'Fixture complete.'}}]},
            ]),
        ):
            self.assertIsNone(provider.completion({})['choices'][0]['message']['content'])
            self.assertFalse(provider.finished.is_set())
            self.assertEqual(provider.completion({})['choices'][0]['message']['content'], chat._RESULT)
            self.assertTrue(provider.finished.is_set())
            with self.assertRaisesRegex(ValueError, 'did not release'):
                provider.completion({})
        self.assertEqual(wait.call_args_list, [mock.call(30), mock.call(30)])

    def test_background_window_requires_an_observed_focus_change(self):
        ui = mock.MagicMock()
        ui._active_x11_window.side_effect = ['owned', 'owned', 'other']
        with (
            mock.patch.object(chat.subprocess, 'run') as run,
            mock.patch.object(chat.time, 'monotonic', side_effect=[0, 1, 2]),
            mock.patch.object(chat.time, 'sleep'),
        ):
            self.assertEqual(chat._background_owned_window(ui, {}, 'xdotool', {}), 'owned')
        run.assert_called_once_with(['xdotool', 'windowminimize', 'owned'], env={},
                                    capture_output=True, check=True, timeout=5)

    def test_reply_requires_visible_exact_accessible_content(self):
        ui, node = mock.MagicMock(), mock.MagicMock()
        node.name = chat._RESULT
        self.assertTrue(chat._shows_fixture_reply(ui, node))
        ui.visible.return_value = False
        self.assertFalse(chat._shows_fixture_reply(ui, node))
        ui.visible.return_value = True
        node.name = ''
        node.getRole.return_value = -1
        self.assertFalse(chat._shows_fixture_reply(ui, node))
        node.getRole.return_value = ui.api.ROLE_TEXT
        node.queryText.side_effect = NotImplementedError
        self.assertFalse(chat._shows_fixture_reply(ui, node))

    def test_finished_notice_requires_an_app_delivered_actionable_identity(self):
        event = {'method': 'Notify', 'summary': 'Painted Wolf Code', 'body': 'Finished — Fixture',
                 'id': 12, 'replaces_id': 0, 'actions': ['default', 'Open']}
        with mock.patch.object(chat.time, 'monotonic', side_effect=[0, 20]):
            self.assertEqual(chat._finished_notice(_FakeBus(events=[event]), 0, 0), event)
        for events in ([{**event, 'actions': []}], [event, event], [{**event, 'summary': 'Foreign app'}]):
            with self.subTest(events=events), mock.patch.object(chat.time, 'monotonic', side_effect=[0, 20]), \
                    mock.patch.object(chat.time, 'sleep'):
                with self.assertRaises(CaseFailed):
                    chat._finished_notice(_FakeBus(events=events), 0, 0)

    def test_case_unavailable_before_app_launch_stays_unverified(self):
        class _FailingBus:
            def __enter__(self):
                raise CaseUnavailable("dbus-daemon-unavailable")

            def __exit__(self, *args):
                return False

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with mock.patch.object(ne, "_IsolatedNotificationsBus", return_value=_FailingBus()):
                res = desktop.execute(BINDING, "notifications", "missing-actions", root)
            doc = json.loads((root / "notifications/missing-actions/execution.json").read_text())
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(doc["observations"]["reason"], "dbus-daemon-unavailable")

    def test_unknown_notification_case_returns_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            res = ne.execute_extended_notification_case(BINDING, "notifications", "unknown", Path(tmp))
        self.assertEqual(res["status"], "unverified")

    def test_installed_app_isolated_dbus_session_bus_address_validation(self):
        # Keep the AF_UNIX socket path short even when TMPDIR is deeply nested.
        with tempfile.TemporaryDirectory(dir="/tmp", prefix="pw-dbus-app-") as tmp:
            root = Path(tmp)
            fake_home = root / "home"
            fake_home.mkdir()
            launcher_path = root / "pw-launch"
            launcher_path.write_text("#!/bin/sh\n", encoding="utf-8")
            launcher_identity = {"sha256": "0" * 64, "bytes": 10, "mode": 0o755, "device": 1, "inode": 1}
            binding = {**BINDING, "launcher": {"path": str(launcher_path), **launcher_identity}}

            class _StopAtPopen(RuntimeError):
                def __init__(self, env: dict):
                    super().__init__("captured")
                    self.env = env

            def run_launch(bus_addr: str, atspi_addr: str | None = None):
                inst = app_mod.InstalledApp(
                    binding,
                    dbus_session_bus_address=bus_addr,
                    at_spi_bus_address=atspi_addr,
                )
                with (
                    mock.patch.object(app_mod, "require_owned_guest", return_value=None),
                    mock.patch.object(app_mod, "graphical_session", return_value={"display": ":99"}),
                    mock.patch.object(app_mod, "session_environment", return_value={"DISPLAY": ":99"}),
                    mock.patch.object(app_mod.Path, "home", return_value=fake_home),
                    mock.patch.object(
                        app_mod,
                        "file_identity",
                        return_value={"header": b"", **launcher_identity},
                    ),
                    mock.patch.object(
                        app_mod.subprocess,
                        "Popen",
                        side_effect=lambda *a, **kw: (_ for _ in ()).throw(_StopAtPopen(kw["env"])),
                    ),
                ):
                    inst.launch()

            # 1. Invalid scheme -> ValueError
            with self.assertRaisesRegex(ValueError, "unix:path="):
                run_launch("tcp:host=127.0.0.1,port=1234")

            # 2. Nonexistent socket path -> FileNotFoundError
            with self.assertRaises(FileNotFoundError):
                run_launch(f"unix:path={root / 'missing.sock'}")

            # 3. Regular file (not a socket) -> CaseUnavailable
            not_a_sock = root / "regular.file"
            not_a_sock.write_text("not-a-socket", encoding="utf-8")
            with self.assertRaisesRegex(CaseUnavailable, "isolated session bus socket is unavailable"):
                run_launch(f"unix:path={not_a_sock}")

            # 4. Valid user-owned Unix domain socket -> injects DBUS_SESSION_BUS_ADDRESS and AT_SPI_BUS_ADDRESS
            sock_path = root / "bus.sock"
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as srv:
                srv.bind(str(sock_path))
                expected_addr = f"unix:path={sock_path}"
                expected_atspi = "unix:path=/run/user/1002/at-spi/bus_0"
                with self.assertRaises(_StopAtPopen) as captured:
                    run_launch(expected_addr, expected_atspi)
                # 5. Invalid AT-SPI bus address -> ValueError
                with self.assertRaisesRegex(ValueError, "unix:"):
                    run_launch(expected_addr, "tcp:host=127.0.0.1,port=1234")
            self.assertEqual(captured.exception.env["DBUS_SESSION_BUS_ADDRESS"], expected_addr)
            self.assertEqual(captured.exception.env["AT_SPI_BUS_ADDRESS"], expected_atspi)

    def test_discover_real_session_and_atspi_buses_via_busctl(self):
        fake_res = SimpleNamespace(
            returncode=0,
            stdout=b'{"type":"s","data":["unix:path=/run/user/1002/at-spi/bus_0"]}\n',
        )
        with (
            mock.patch.dict(ne.os.environ, {"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}, clear=True),
            mock.patch.object(ne.shutil, "which", return_value="/usr/bin/busctl"),
            mock.patch.object(ne.subprocess, "run", return_value=fake_res),
        ):
            real_sess, atspi = ne._discover_real_session_and_atspi_buses()
        self.assertEqual(real_sess, "unix:path=/run/user/1002/bus")
        self.assertEqual(atspi, "unix:path=/run/user/1002/at-spi/bus_0")

    def test_discover_real_session_and_atspi_buses_runtime_socket_and_env_override(self):
        with tempfile.TemporaryDirectory(prefix="pw-runtime-bus-") as tmp:
            sock_path = Path(tmp) / "bus"
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as srv:
                srv.bind(str(sock_path))
                expected_atspi = "unix:path=/run/user/1002/at-spi/bus_0"
                with (
                    mock.patch.dict(ne.os.environ, {"AT_SPI_BUS_ADDRESS": expected_atspi}, clear=True),
                    mock.patch.object(ne, "Path", return_value=sock_path),
                    mock.patch.object(ne.subprocess, "run") as run_mock,
                ):
                    real_sess, atspi = ne._discover_real_session_and_atspi_buses()
                self.assertEqual(real_sess, f"unix:path={sock_path}")
                self.assertEqual(atspi, expected_atspi)
                run_mock.assert_not_called()

            # Missing runtime socket (OSError) and no AT_SPI_BUS_ADDRESS -> (None, None)
            missing_sock = Path(tmp) / "missing-bus"
            with (
                mock.patch.dict(ne.os.environ, {}, clear=True),
                mock.patch.object(ne, "Path", return_value=missing_sock),
                mock.patch.object(ne.subprocess, "run") as run_mock,
            ):
                real_sess, atspi = ne._discover_real_session_and_atspi_buses()
            self.assertIsNone(real_sess)
            self.assertIsNone(atspi)
            run_mock.assert_not_called()

    def test_discover_real_session_and_atspi_buses_busctl_failure_returns_none(self):
        session_addr = "unix:path=/run/user/1002/bus"

        # Timeout / subprocess failure -> returns (real_session, None)
        with (
            mock.patch.dict(ne.os.environ, {"DBUS_SESSION_BUS_ADDRESS": session_addr}, clear=True),
            mock.patch.object(ne.shutil, "which", return_value="/usr/bin/busctl"),
            mock.patch.object(ne.subprocess, "run", side_effect=subprocess.TimeoutExpired("busctl", 5)),
        ):
            real_sess, atspi = ne._discover_real_session_and_atspi_buses()
        self.assertEqual(real_sess, session_addr)
        self.assertIsNone(atspi)

        # Malformed JSON stdout -> ValueError caught -> returns (real_session, None)
        bad_json = SimpleNamespace(returncode=0, stdout=b"not-json")
        with (
            mock.patch.dict(ne.os.environ, {"DBUS_SESSION_BUS_ADDRESS": session_addr}, clear=True),
            mock.patch.object(ne.shutil, "which", return_value="/usr/bin/busctl"),
            mock.patch.object(ne.subprocess, "run", return_value=bad_json),
        ):
            real_sess, atspi = ne._discover_real_session_and_atspi_buses()
        self.assertEqual(real_sess, session_addr)
        self.assertIsNone(atspi)
