"""Check private portal absence, bounded lifetime and visible failure witnesses."""
from contextlib import ExitStack, nullcontext
import json
from pathlib import Path
import tempfile
import socket
import subprocess
from types import SimpleNamespace
import unittest
import xml.etree.ElementTree as ET
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.portal import accessibility_bus, unavailable
from linux_release.installed_cases.records import CaseFailed


class PortalLossTests(unittest.TestCase):
    def test_bus_has_no_activation_directory_and_cleans_its_own_process(self):
        for owner in (False, True):
            with self.subTest(owner=owner), socket.socket(socket.AF_UNIX) as listener:
                daemon = MagicMock()
                daemon.poll.return_value = None
                bridge = MagicMock()
                bridge.poll.return_value = None
                def start(argv, **kwargs):
                    if argv[0] == "/usr/bin/python3":
                        return bridge
                    config, = [arg.split("=", 1)[1] for arg in argv if arg.startswith("--config-file=")]
                    self.assertNotIn("servicedir", Path(config).read_text())
                    address = ET.parse(config).getroot().findtext("listen").removeprefix("unix:path=")
                    listener.bind(address)
                    return daemon
                with patch.object(unavailable.shutil, "which", side_effect=lambda name: name), \
                        patch.object(unavailable, "_discover_real_session_and_atspi_buses", return_value=("real", "unix:atspi")), \
                        patch.object(unavailable.subprocess, "Popen", side_effect=start), \
                        patch.object(unavailable.subprocess, "run", side_effect=lambda args, **_: SimpleNamespace(
                            returncode=0, stdout='s "unix:atspi"' if args[-1] == "GetAddress"
                            else ("b true" if owner else "b false"))):
                    if owner:
                        with self.assertRaises(CaseFailed), unavailable.without_portal():
                            self.fail("an occupied bus reached the case")
                    else:
                        daemon.wait.side_effect = [subprocess.TimeoutExpired("test", 3), 0]
                        with unavailable.without_portal() as (address, atspi, absent):
                            self.assertTrue(address.startswith("unix:path="))
                            self.assertEqual(atspi, "unix:atspi")
                            self.assertTrue(absent())
                        daemon.kill.assert_called_once()
                daemon.terminate.assert_called_once()

    def test_error_notice_requires_current_visible_app_text(self):
        ui = MagicMock()
        ui.api.ROLE_LIST_ITEM = 1
        window = object()
        hidden = SimpleNamespace(getRole=lambda: 1, name=unavailable._UNAVAILABLE + " hidden")
        unrelated = SimpleNamespace(getRole=lambda: 1, name="The folder is empty")
        shown = SimpleNamespace(getRole=lambda: 1, name=unavailable._UNAVAILABLE + " (service not found)")
        ui.windows.return_value = [(object(), window)]
        ui.descendants.return_value = [hidden, unrelated, shown]
        ui.visible.side_effect = lambda node: node is shown
        self.assertEqual(unavailable._error_notice(ui), shown.name)

    def test_actual_notice_and_refusal_require_a_single_directory_request(self):
        call = {"method": "OpenFile", "directory": True, "sender": ":1.12",
                "parent_window": "x11:230", "denial": "org.freedesktop.portal.Error.NotAllowed"}
        failures = [
            (dict(call, directory=False), True, "missing-owned-denial-call"),
            (call, False, "owner-was-not-released"),
            (call, True, None),
        ]
        for record, gone, failure in failures:
            with self.subTest(record=record, gone=gone), tempfile.TemporaryDirectory() as root, ExitStack() as scope:
                trace = Path(root) / "calls.jsonl"
                trace.write_text(json.dumps(record) + "\n")
                app = MagicMock()
                app.request.return_value = {"status": 200}
                app.process.poll.return_value = None
                ui = object()
                scope.enter_context(patch.object(unavailable, "InstalledApp", return_value=app))
                scope.enter_context(patch.object(unavailable, "DesktopUI", return_value=nullcontext(ui)))
                scope.enter_context(patch.object(unavailable, "without_portal",
                                                 return_value=nullcontext(("address", "atspi", lambda: gone))))
                scope.enter_context(patch.object(unavailable, "refusing_portal", return_value=nullcontext(trace)))
                scope.enter_context(patch.object(unavailable, "interactive_window", return_value={"visible": True}))
                scope.enter_context(patch("linux_release.installed_cases.ui_adapter.dismiss_first_run_gate"))
                files = "linux_release.installed_cases.desktop_portal_files."
                scope.enter_context(patch(files + "_navigate_to_home_for_open_folder"))
                click = scope.enter_context(patch(files + "_click_open_folder"))
                scope.enter_context(patch.object(unavailable, "_error_notice", side_effect=lambda _, expected: expected))
                if failure:
                    with self.assertRaisesRegex(CaseFailed, failure):
                        unavailable.open_folder_without_portal({})
                else:
                    observation = unavailable.open_folder_without_portal({})
                    self.assertFalse(observation["portal_owner_present"])
                    self.assertEqual(observation["denied_call"], call)
                    self.assertEqual(observation["denial_notice"], "File chooser access denied")
                    self.assertEqual(click.call_count, 2)

    def test_private_bus_services_expose_only_the_admitted_methods(self):
        from unittest.mock import Mock
        gio, glib = MagicMock(), MagicMock()
        gio.DBusConnectionFlags.AUTHENTICATION_CLIENT = 1
        gio.DBusConnectionFlags.MESSAGE_BUS_CONNECTION = 2
        connection = gio.DBusConnection.new_for_address_sync.return_value
        variant = lambda kind, value: (kind, value)
        glib.Variant.side_effect = variant
        repo = SimpleNamespace(Gio=gio, GLib=glib)
        with patch.dict("sys.modules", {"gi": MagicMock(), "gi.repository": repo}), tempfile.TemporaryDirectory() as root:
            accessibility_bus.serve("private", "atspi")
            discover, properties = [c.args for c in connection.register_object.call_args_list]
            invocation = Mock()
            discover[2](None, ":1", "path", "interface", "GetAddress", None, invocation)
            invocation.return_value.assert_called_once_with(("(s)", ("atspi",)))
            self.assertEqual(properties[3](None, ":1", "path", "interface", "ScreenReaderEnabled"), ("b", False))
            trace = Path(root) / "calls"
            connection.register_object.reset_mock()
            accessibility_bus.serve("private", "atspi", str(trace))
            (binding,) = connection.register_object.call_args_list
            refuse = binding.args[2]
            arguments = Mock()
            arguments.unpack.return_value = ("wayland:test", "Open folder", {"directory": True})
            refuse(None, ":1.4", "path", "interface", "OpenFile", arguments, invocation)
            observed = json.loads(trace.read_text())
            self.assertEqual(observed["parent_window"], "wayland:test")
            self.assertIs(observed["directory"], True)
            self.assertEqual(observed["sender"], ":1.4")
            self.assertEqual(invocation.return_dbus_error.call_args.args[0], observed["denial"])
