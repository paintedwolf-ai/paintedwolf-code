"""Check private portal absence, bounded lifetime and visible failure witnesses."""
from pathlib import Path
import socket
import subprocess
from types import SimpleNamespace
import unittest
import xml.etree.ElementTree as ET
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.portal import unavailable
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
        window = object()
        hidden = SimpleNamespace(getRole=lambda: 1, name=unavailable._UNAVAILABLE + " hidden")
        unrelated = SimpleNamespace(getRole=lambda: 1, name="The folder is empty")
        shown = SimpleNamespace(getRole=lambda: 1, name=unavailable._UNAVAILABLE + " (service not found)")
        ui.windows.return_value = [(object(), window)]
        ui.descendants.return_value = [hidden, unrelated, shown]
        ui.visible.side_effect = lambda node: node is shown
        self.assertEqual(unavailable._error_notice(ui), shown.name)
