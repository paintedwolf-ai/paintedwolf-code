"""Observe a desktop folder refusal and the loss of its isolated portal provider."""
from contextlib import contextmanager
from pathlib import Path
import json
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
_UNAVAILABLE = "Desktop file chooser unavailable"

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


@contextmanager
def refusing_portal(address, atspi, absent):
    with tempfile.TemporaryDirectory(prefix="pw-chooser-denial-") as scratch:
        trace = Path(scratch) / "calls.jsonl"
        process = subprocess.Popen(
            ["/usr/bin/python3", str(Path(__file__).with_name("accessibility_bus.py")), address, atspi, str(trace)],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            deadline = time.monotonic() + 4
            while process.poll() is None and absent() and time.monotonic() < deadline:
                time.sleep(.05)
            if process.poll() is not None or absent():
                raise CaseUnavailable("private-folder-chooser-refusal-provider-did-not-start")
            yield trace
        finally:
            process.terminate()
            process.wait(timeout=4)


def open_folder_without_portal(binding: dict) -> dict:
    from ..desktop_portal_files import _click_open_folder, _navigate_to_home_for_open_folder
    from ..ui_adapter import dismiss_first_run_gate

    with without_portal() as (address, atspi, absent):
        app = InstalledApp(binding, dbus_session_bus_address=address, at_spi_bus_address=atspi)
        with app, DesktopUI(app) as ui:
            interactive_window(app)
            dismiss_first_run_gate(ui)
            _navigate_to_home_for_open_folder(ui)
            with refusing_portal(address, atspi, absent) as trace:
                _click_open_folder(ui)
                try:
                    denied = _error_notice(ui, "File chooser access denied")
                except (CaseFailed, CaseUnavailable) as error:
                    error.observations = {**getattr(error, "observations", {}),
                                          "chooser_calls": trace.read_text().splitlines()[:4] if trace.exists() else []}
                    raise
                calls = [json.loads(line) for line in trace.read_text().splitlines()]
                if (len(calls) != 1 or calls[0]["method"] != "OpenFile"
                        or not calls[0]["sender"].startswith(":")
                        or calls[0]["denial"] != "org.freedesktop.portal.Error.NotAllowed"
                        or calls[0]["directory"] is not True or not calls[0]["parent_window"]):
                    raise CaseFailed("installed-folder-chooser-missing-owned-denial-call")
            if not absent():
                raise CaseFailed("private-folder-chooser-owner-was-not-released")
            _click_open_folder(ui)
            notice = _error_notice(ui, _UNAVAILABLE)
            healthy = app.request("GET", "/health")["status"] == 200 and app.process.poll() is None
            if not (healthy and absent()):
                raise CaseFailed("folder-chooser-loss-did-not-preserve-the-app-and-absent-service")
            return {"alive": healthy, "structured_error_surfaced": True, "error_notice": notice,
                    "denial_notice": denied, "denied_call": calls[0],
                    "portal_owner_present": False, "interactive_window": interactive_window(app)}


def _error_notice(ui: DesktopUI, expected: str = _UNAVAILABLE) -> str:
    deadline = time.monotonic() + 15
    observed = set()
    while time.monotonic() < deadline:
        try:
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    label = (node.name or "").strip()
                    if label and node.getRole() == ui.api.ROLE_LIST_ITEM and ui.visible(node):
                        observed.add(label[:360])
                        if expected in label:
                            return label[:360]
        except Exception as error:
            if isinstance(error, CaseUnavailable) and time.monotonic() >= deadline:
                break
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(.1)
    error = CaseFailed("installed-app-did-not-surface-folder-chooser-result")
    error.observations = {"expected": expected, "observed_notice_rows": sorted(observed)[:12]}
    raise error
