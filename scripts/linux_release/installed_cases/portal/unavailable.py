"""Observe an installed folder chooser against a private bus without a portal provider."""
from contextlib import contextmanager
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
from xml.sax.saxutils import escape

from ..app import InstalledApp
from ..desktop_notifications_extended import _discover_real_session_and_atspi_buses
from ..desktop_ui import DesktopUI, interactive_window, retry_inventory
from ..records import CaseFailed, CaseUnavailable

PORTAL = "org.freedesktop.portal.Desktop"
_UNAVAILABLE = "The desktop file chooser portal is unavailable"

# This user-owned bus has no activation directories or systemd activation.
_CONFIG = """<busconfig>
<type>session</type><auth>EXTERNAL</auth><listen>{address}</listen>
<policy context="default"><allow own="*"/><allow send_destination="*"/>
<allow receive_sender="*"/></policy>
</busconfig>"""


@contextmanager
def without_portal():
    daemon = shutil.which("dbus-daemon")
    busctl = shutil.which("busctl")
    _, atspi = _discover_real_session_and_atspi_buses()
    if not (daemon and busctl and atspi):
        raise CaseUnavailable("private-session-bus-and-desktop-accessibility-required")
    with tempfile.TemporaryDirectory(prefix="pw-chooser-bus-") as scratch:
        directory = Path(scratch)
        config = directory / "bus.conf"
        socket = directory / "bus"
        address = "unix:path=" + str(socket)
        config.write_text(_CONFIG.format(address=escape(address)))
        process = subprocess.Popen(
            [daemon, "--nofork", "--config-file=" + str(config)],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        bridge = None
        try:
            deadline = time.monotonic() + 3
            while not socket.is_socket() and process.poll() is None and time.monotonic() < deadline:
                time.sleep(.05)
            if not socket.is_socket() or process.poll() is not None:
                raise CaseUnavailable("private-chooser-bus-did-not-start")
            def absent():
                reply = subprocess.run(
                    [busctl, "--address=" + address, "call", "org.freedesktop.DBus",
                     "/org/freedesktop/DBus", "org.freedesktop.DBus", "NameHasOwner", "s", PORTAL],
                    capture_output=True, text=True, timeout=4, check=False,
                )
                return reply.returncode == 0 and reply.stdout.strip() == "b false"
            if not absent():
                raise CaseFailed("private-chooser-bus-has-unexpected-portal-owner")
            bridge = subprocess.Popen(
                ["/usr/bin/python3", str(Path(__file__).with_name("accessibility_bus.py")), address, atspi],
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            )
            deadline = time.monotonic() + 4
            while bridge.poll() is None and time.monotonic() < deadline:
                check = subprocess.run(
                    [busctl, "--address=" + address, "call", "org.a11y.Bus", "/org/a11y/bus",
                     "org.a11y.Bus", "GetAddress"], capture_output=True, text=True, timeout=3,
                )
                if check.returncode == 0 and check.stdout.strip() == 's "' + atspi + '"':
                    break
                time.sleep(.05)
            else:
                raise CaseUnavailable("private-chooser-accessibility-discovery-unavailable")
            yield address, atspi, absent
        finally:
            for owned in (bridge, process):
                if owned is not None:
                    owned.terminate()
                    try:
                        owned.wait(timeout=3)
                    except subprocess.TimeoutExpired:
                        owned.kill()
                        owned.wait()


def open_folder_without_portal(binding: dict) -> dict:
    from ..desktop_portal_files import _click_open_folder, _navigate_to_home_for_open_folder
    from ..ui_adapter import dismiss_first_run_gate

    with without_portal() as (address, atspi, absent):
        app = InstalledApp(binding, dbus_session_bus_address=address, at_spi_bus_address=atspi)
        with app, DesktopUI(app) as ui:
            interactive_window(app)
            dismiss_first_run_gate(ui)
            _navigate_to_home_for_open_folder(ui)
            _click_open_folder(ui)
            notice = _error_notice(ui)
            healthy = app.request("GET", "/health")["status"] == 200 and app.process.poll() is None
            if not (healthy and absent()):
                raise CaseFailed("folder-chooser-loss-did-not-preserve-the-app-and-absent-service")
            return {"alive": healthy, "structured_error_surfaced": True, "error_notice": notice,
                    "portal_owner_present": False, "interactive_window": interactive_window(app)}


def _error_notice(ui: DesktopUI) -> str:
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    label = (node.name or "").strip()
                    if _UNAVAILABLE in label and ui.visible(node):
                        return label[:360]
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(.1)
    raise CaseFailed("installed-app-did-not-surface-folder-portal-unavailability")
