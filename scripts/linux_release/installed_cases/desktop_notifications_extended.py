"""Observe installed desktop notifications on an isolated session D-Bus.

Active chat cases require real product delivery, withdrawal or activation. Settings
test notifications cover inhibition and missing service capabilities.
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .notification_chat import notification_chat
from .notification_delivery import notification_delivery
from .records import CaseFailed, CaseUnavailable, retain
from .ui_adapter import dismiss_first_run_gate

EXTENDED_NOTIFICATION_CASES = frozenset({
    ("notifications", "activation-token-and-chat"),
    ("notifications", "delivery-and-replacement"),
    ("notifications", "inhibition-and-service-loss"),
    ("notifications", "missing-actions"),
})

_MOCK_NOTIFICATIONS_SERVICE_PY = """\
import json, os, sys
from pathlib import Path
import gi
gi.require_version("Gio", "2.0")
gi.require_version("GLib", "2.0")
from gi.repository import Gio, GLib

trace_path = Path(sys.argv[1])
caps = json.loads(sys.argv[2])
inhibited = sys.argv[3].lower() == "true"
cmd_path = Path(sys.argv[4])
atspi_address = sys.argv[5] if len(sys.argv) > 5 else ""
real_session_address = sys.argv[6] if len(sys.argv) > 6 else ""

NOTIF_XML = '''<node>
  <interface name="org.freedesktop.Notifications">
    <method name="GetCapabilities"><arg type="as" direction="out"/></method>
    <method name="GetServerInformation">
      <arg type="s" direction="out"/><arg type="s" direction="out"/>
      <arg type="s" direction="out"/><arg type="s" direction="out"/>
    </method>
    <method name="Notify">
      <arg type="s" direction="in"/><arg type="u" direction="in"/>
      <arg type="s" direction="in"/><arg type="s" direction="in"/>
      <arg type="s" direction="in"/><arg type="as" direction="in"/>
      <arg type="a{sv}" direction="in"/><arg type="i" direction="in"/>
      <arg type="u" direction="out"/>
    </method>
    <method name="CloseNotification"><arg type="u" direction="in"/></method>
    <property name="Inhibited" type="b" access="read"/>
    <signal name="ActivationToken"><arg type="u"/><arg type="s"/></signal>
    <signal name="ActionInvoked"><arg type="u"/><arg type="s"/></signal>
  </interface>
</node>'''

A11Y_XML = '''<node>
  <interface name="org.a11y.Bus">
    <method name="GetAddress"><arg type="s" direction="out"/></method>
  </interface>
  <interface name="org.a11y.Status">
    <property name="IsEnabled" type="b" access="readwrite"/>
    <property name="ScreenReaderEnabled" type="b" access="readwrite"/>
  </interface>
</node>'''

PORTAL_SETTINGS_XML = '''<node>
  <interface name="org.freedesktop.portal.Settings">
    <method name="Read">
      <arg type="s" direction="in"/><arg type="s" direction="in"/>
      <arg type="v" direction="out"/>
    </method>
    <method name="ReadOne">
      <arg type="s" direction="in"/><arg type="s" direction="in"/>
      <arg type="v" direction="out"/>
    </method>
    <method name="ReadAll">
      <arg type="as" direction="in"/>
      <arg type="a{sa{sv}}" direction="out"/>
    </method>
    <property name="version" type="u" access="read"/>
  </interface>
</node>'''

next_id = [1]
def log(ev):
    with trace_path.open("a", encoding="utf-8") as f:
        f.write(json.dumps(ev) + "\\n")

def on_notif_method(conn, sender, path, iface, method, params, inv):
    if method == "GetCapabilities":
        log({"method": "GetCapabilities", "caps": caps})
        inv.return_value(GLib.Variant("(as)", (caps,)))
    elif method == "GetServerInformation":
        inv.return_value(GLib.Variant("(ssss)", ("pw-mock", "pw", "1.0", "1.2")))
    elif method == "Notify":
        app_name, replaces_id, icon, summary, body, actions, hints, timeout = params.unpack()
        nid = replaces_id if replaces_id else next_id[0]
        if not replaces_id:
            next_id[0] += 1
        log({"method": "Notify", "id": nid, "replaces_id": replaces_id, "app_name": app_name, "summary": summary, "body": body, "actions": list(actions)})
        inv.return_value(GLib.Variant("(u)", (nid,)))
    elif method == "CloseNotification":
        log({"method": "CloseNotification", "id": params.unpack()[0]})
        inv.return_value(None)

def on_notif_get_prop(conn, sender, path, iface, prop):
    if prop == "Inhibited":
        log({"property": "Inhibited", "value": inhibited})
        return GLib.Variant("b", inhibited)
    return None

flags = Gio.DBusConnectionFlags.AUTHENTICATION_CLIENT | Gio.DBusConnectionFlags.MESSAGE_BUS_CONNECTION
bus_addr = os.environ["DBUS_SESSION_BUS_ADDRESS"]

# Dedicated connection for org.freedesktop.Notifications so drop_service() can
# sever it cleanly without disrupting org.a11y.Bus or org.freedesktop.portal.Desktop.
notif_conn = Gio.DBusConnection.new_for_address_sync(bus_addr, flags, None, None)
notif_info = Gio.DBusNodeInfo.new_for_xml(NOTIF_XML)
notif_conn.register_object("/org/freedesktop/Notifications", notif_info.interfaces[0], on_notif_method, on_notif_get_prop, None)
Gio.bus_own_name_on_connection(notif_conn, "org.freedesktop.Notifications", Gio.BusNameOwnerFlags.NONE, None, None)

# Bridge connection on the isolated bus exposing real desktop AT-SPI discovery
# and read-only org.freedesktop.portal.Settings forwarding so GTK/WebKitGTK
# initializes its accessible tree and desktop settings cleanly.
bridge_conn = Gio.DBusConnection.new_for_address_sync(bus_addr, flags, None, None)
real_conn = None
if real_session_address:
    try:
        real_conn = Gio.DBusConnection.new_for_address_sync(real_session_address, flags, None, None)
    except Exception:
        real_conn = None

a11y_state = {"IsEnabled": True, "ScreenReaderEnabled": False}
if atspi_address:
    a11y_info = Gio.DBusNodeInfo.new_for_xml(A11Y_XML)
    def on_a11y_method(conn, sender, path, iface, method, params, inv):
        if method == "GetAddress":
            inv.return_value(GLib.Variant("(s)", (atspi_address,)))
    def on_a11y_get_prop(conn, sender, path, iface, prop):
        if prop in a11y_state:
            return GLib.Variant("b", a11y_state[prop])
        return None
    def on_a11y_set_prop(conn, sender, path, iface, prop, value):
        if prop in a11y_state:
            a11y_state[prop] = bool(value.unpack())
            return True
        return False
    bridge_conn.register_object("/org/a11y/bus", a11y_info.interfaces[0], on_a11y_method, None, None)
    bridge_conn.register_object("/org/a11y/bus", a11y_info.interfaces[1], None, on_a11y_get_prop, on_a11y_set_prop)
    Gio.bus_own_name_on_connection(bridge_conn, "org.a11y.Bus", Gio.BusNameOwnerFlags.NONE, None, None)

portal_info = Gio.DBusNodeInfo.new_for_xml(PORTAL_SETTINGS_XML)
def on_portal_method(conn, sender, path, iface, method, params, inv):
    if real_conn is not None:
        try:
            reply_sig = "(a{sa{sv}})" if method == "ReadAll" else "(v)"
            reply = real_conn.call_sync(
                "org.freedesktop.portal.Desktop",
                "/org/freedesktop/portal/desktop",
                "org.freedesktop.portal.Settings",
                method,
                params,
                GLib.VariantType.new(reply_sig),
                Gio.DBusCallFlags.NONE,
                2000,
                None,
            )
            inv.return_value(reply)
            return
        except Exception:
            pass
    if method == "ReadAll":
        inv.return_value(GLib.Variant("(a{sa{sv}})", ({},)))
    else:
        inv.return_dbus_error("org.freedesktop.portal.Error.NotFound", "Requested setting not found")

def on_portal_get_prop(conn, sender, path, iface, prop):
    if prop == "version":
        return GLib.Variant("u", 2)
    return None

bridge_conn.register_object("/org/freedesktop/portal/desktop", portal_info.interfaces[0], on_portal_method, on_portal_get_prop, None)
Gio.bus_own_name_on_connection(bridge_conn, "org.freedesktop.portal.Desktop", Gio.BusNameOwnerFlags.NONE, None, None)

log({"event": "ready", "caps": caps, "inhibited": inhibited, "a11y_bridged": bool(atspi_address), "portal_forwarded": real_conn is not None})

loop = GLib.MainLoop()
def poll_cmd():
    global notif_conn, inhibited
    if cmd_path.exists():
        raw = cmd_path.read_text(encoding="utf-8").strip()
        cmd_path.unlink(missing_ok=True)
        if raw.startswith("emit_activation_and_action") and notif_conn is not None:
            parts = raw.split(":", 2)
            nid = int(parts[1]) if len(parts) >= 2 and parts[1].isdigit() else max(1, next_id[0] - 1)
            token = parts[2] if len(parts) == 3 else "pw-activation-token-test"
            notif_conn.emit_signal(None, "/org/freedesktop/Notifications", "org.freedesktop.Notifications",
                                   "ActivationToken", GLib.Variant("(us)", (nid, token)))
            notif_conn.emit_signal(None, "/org/freedesktop/Notifications", "org.freedesktop.Notifications",
                                   "ActionInvoked", GLib.Variant("(us)", (nid, "default")))
            log({"event": "emitted_activation_and_action", "id": nid})
        elif raw == "drop_notifications":
            if notif_conn is not None:
                try:
                    notif_conn.close_sync(None)
                except Exception:
                    pass
                notif_conn = None
            log({"event": "notifications_service_dropped"})
        elif raw.startswith("restore_notifications"):
            parts = raw.split(":", 1)
            inhibited = len(parts) == 2 and parts[1].lower() == "true"
            if notif_conn is not None:
                try:
                    notif_conn.close_sync(None)
                except Exception:
                    pass
            notif_conn = Gio.DBusConnection.new_for_address_sync(bus_addr, flags, None, None)
            notif_conn.register_object("/org/freedesktop/Notifications", notif_info.interfaces[0], on_notif_method, on_notif_get_prop, None)
            Gio.bus_own_name_on_connection(notif_conn, "org.freedesktop.Notifications", Gio.BusNameOwnerFlags.NONE, None, None)
            log({"event": "notifications_service_restored", "inhibited": inhibited})
        elif raw == "quit":
            loop.quit()
            return False
    return True

GLib.timeout_add(50, poll_cmd)
loop.run()
"""


def _discover_real_session_and_atspi_buses() -> tuple[str | None, str | None]:
    """Resolve the host desktop's real session D-Bus and AT-SPI bus addresses."""
    real_session = os.environ.get("DBUS_SESSION_BUS_ADDRESS")
    if not real_session:
        runtime_bus = Path(f"/run/user/{os.getuid()}/bus")
        try:
            info = runtime_bus.stat()
            if info.st_uid == os.getuid() and stat.S_ISSOCK(info.st_mode):
                real_session = f"unix:path={runtime_bus}"
        except OSError:
            real_session = None

    atspi_addr = os.environ.get("AT_SPI_BUS_ADDRESS")
    if atspi_addr and atspi_addr.startswith("unix:") and "\0" not in atspi_addr:
        return real_session, atspi_addr

    if real_session and shutil.which("busctl"):
        try:
            res = subprocess.run(
                [
                    "busctl",
                    f"--address={real_session}",
                    "--json=short",
                    "call",
                    "org.a11y.Bus",
                    "/org/a11y/bus",
                    "org.a11y.Bus",
                    "GetAddress",
                ],
                stdin=subprocess.DEVNULL,
                capture_output=True,
                timeout=5,
                check=False,
                env={**os.environ, "LC_ALL": "C"},
            )
            if res.returncode == 0 and len(res.stdout) <= 4096:
                parsed = json.loads(res.stdout)
                data = parsed.get("data") if isinstance(parsed, dict) else None
                if (
                    isinstance(data, list)
                    and len(data) == 1
                    and isinstance(data[0], str)
                    and data[0].startswith("unix:")
                    and "\0" not in data[0]
                ):
                    return real_session, data[0]
        except (OSError, subprocess.SubprocessError, ValueError):
            pass

    return real_session, None


class _IsolatedNotificationsBus:
    """Isolated session dbus-daemon + controlled org.freedesktop.Notifications mock."""

    def __init__(self, *, capabilities: list[str], inhibited: bool = False):
        self.capabilities = list(capabilities)
        self.inhibited = inhibited
        self.tmpdir: Path | None = None
        self.bus_address: str = ""
        self.real_session_bus_address: str | None = None
        self.at_spi_bus_address: str | None = None
        self.trace_path: Path | None = None
        self.cmd_path: Path | None = None
        self._dbus: subprocess.Popen | None = None
        self._service: subprocess.Popen | None = None
        self._service_stderr = None

    def __enter__(self) -> _IsolatedNotificationsBus:
        if not shutil.which("dbus-daemon"):
            raise CaseUnavailable("dbus-daemon-unavailable")
        try:
            self.real_session_bus_address, self.at_spi_bus_address = _discover_real_session_and_atspi_buses()
            self.tmpdir = Path(tempfile.mkdtemp(prefix="pw-notif-bus-"))
            sock = self.tmpdir / "bus"
            self.bus_address = f"unix:path={sock}"
            self.trace_path = self.tmpdir / "trace.jsonl"
            self.cmd_path = self.tmpdir / "cmd.txt"
            svc_script = self.tmpdir / "mock_notif.py"
            svc_script.write_text(_MOCK_NOTIFICATIONS_SERVICE_PY, encoding="utf-8")

            env = dict(os.environ)
            env["DBUS_SESSION_BUS_ADDRESS"] = self.bus_address
            self._dbus = subprocess.Popen(
                ["dbus-daemon", "--session", f"--address={self.bus_address}", "--nofork"],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=env,
            )
            for _ in range(40):
                if sock.exists():
                    break
                time.sleep(0.05)
            if not sock.exists():
                raise CaseUnavailable("isolated-notifications-dbus-unavailable")

            self._service_stderr = (self.tmpdir / "service.stderr").open("wb")
            self._service = subprocess.Popen(
                [
                    "python3",
                    str(svc_script),
                    str(self.trace_path),
                    json.dumps(self.capabilities),
                    "true" if self.inhibited else "false",
                    str(self.cmd_path),
                    self.at_spi_bus_address or "",
                    self.real_session_bus_address or "",
                ],
                stdout=subprocess.DEVNULL,
                stderr=self._service_stderr,
                env=env,
            )
            for _ in range(40):
                if any(ev.get("event") == "ready" for ev in self.events()):
                    return self
                if self._service.poll() is not None:
                    raise CaseUnavailable("mock-notifications-gi-service-unavailable")
                time.sleep(0.05)
            raise CaseUnavailable("mock-notifications-service-ready-timeout")
        except BaseException:
            self._cleanup()
            raise

    def events(self) -> list[dict]:
        if self.trace_path is None or not self.trace_path.is_file():
            return []
        rows: list[dict] = []
        for line in self.trace_path.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except json.JSONDecodeError:
                continue
        return rows

    def emit_activation_and_action(self, notification_id: int = 1, *, token: str = "pw-activation-token-test") -> None:
        if self.cmd_path is None:
            raise CaseUnavailable("mock-notifications-bus-not-started")
        before = sum(1 for ev in self.events() if ev.get("event") == "emitted_activation_and_action")
        self.cmd_path.write_text(f"emit_activation_and_action:{int(notification_id)}:{token}", encoding="utf-8")
        for _ in range(30):
            if sum(1 for ev in self.events() if ev.get("event") == "emitted_activation_and_action") > before:
                return
            time.sleep(0.05)
        raise CaseUnavailable("mock-notifications-signal-emission-timeout")

    def restore_service(self, *, inhibited: bool = False) -> None:
        """Reconnect org.freedesktop.Notifications on the isolated bus to verify recovery."""
        if self._service is None or self._service.poll() is not None or self.cmd_path is None:
            raise CaseUnavailable("mock-notifications-service-stopped")
        before = sum(1 for ev in self.events() if ev.get("event") == "notifications_service_restored")
        self.cmd_path.write_text(
            f"restore_notifications:{'true' if inhibited else 'false'}", encoding="utf-8"
        )
        for _ in range(40):
            if sum(1 for ev in self.events() if ev.get("event") == "notifications_service_restored") > before:
                return
            if self._service.poll() is not None:
                break
            time.sleep(0.05)
        raise CaseUnavailable("mock-notifications-service-restore-timeout")

    def drop_service(self) -> None:
        """Disconnect org.freedesktop.Notifications mid-session while keeping AT-SPI/portal bridge up."""
        if self._service is not None and self._service.poll() is None and self.cmd_path is not None:
            self.cmd_path.write_text("drop_notifications", encoding="utf-8")
            for _ in range(40):
                if any(ev.get("event") == "notifications_service_dropped" for ev in self.events()):
                    return
                if self._service.poll() is not None:
                    break
                time.sleep(0.05)
        self._stop_service()

    def _stop_service(self) -> None:
        if self._service is not None:
            self._service.terminate()
            try:
                self._service.wait(timeout=2)
            except Exception:
                self._service.kill()
            self._service = None
        if self._service_stderr is not None:
            try:
                self._service_stderr.close()
            except OSError:
                pass
            self._service_stderr = None

    def _cleanup(self) -> None:
        self._stop_service()
        if self._dbus is not None:
            self._dbus.terminate()
            try:
                self._dbus.wait(timeout=2)
            except Exception:
                self._dbus.kill()
            self._dbus = None
        if self.tmpdir is not None:
            shutil.rmtree(self.tmpdir, ignore_errors=True)
            self.tmpdir = None

    def __exit__(self, *args) -> bool:
        self._cleanup()
        return False


def _assert_app_healthy(app: InstalledApp, label: str) -> dict:
    if app.process.poll() is not None:
        raise CaseFailed(f"installed app exited unexpectedly during {label} (rc={app.process.returncode})")
    health = app.request("GET", "/health")
    if health["status"] != 200:
        raise CaseFailed(f"installed app /health returned {health['status']} during {label}")
    window = interactive_window(app)
    if not window.get("visible") or window.get("defunct"):
        raise CaseFailed(f"installed app window unhealthy during {label}: {window}")
    return {"health": health["status"], "interactive_window": window}


def _open_notifications_settings_and_trigger(app: InstalledApp, *, open_settings: bool = True) -> dict:
    """Follow the visible Settings controls to an actual test notification."""
    steps = {"opened_settings": False, "opened_notifications_tab": False, "clicked_send_test": False}
    targets = {"Send test notification": "clicked_send_test"}
    if open_settings:
        targets.update({"Notifications": "opened_notifications_tab", "Settings": "opened_settings"})
    with DesktopUI(app) as ui:
        if open_settings:
            onboarding = dismiss_first_run_gate(ui)
            if onboarding:
                steps["onboarding"] = onboarding
        deadline = time.monotonic() + 25
        visible_controls = set()
        roles = {ui.api.ROLE_PUSH_BUTTON, ui.api.ROLE_PAGE_TAB, ui.api.ROLE_TOGGLE_BUTTON}
        while app.process.poll() is None and time.monotonic() < deadline:
            controls = {}
            try:
                for _, window in ui.windows(deadline):
                    for node in ui.descendants(window, deadline):
                        label = node.name
                        role = node.getRole()
                        if role in roles and ui.visible(node):
                            if label and len(visible_controls) < 64:
                                visible_controls.add((int(role), label[:100]))
                            if label in targets:
                                controls.setdefault(label, []).append(node)
            except CaseUnavailable as error:
                steps["inventory_error"] = str(error)
                break
            except Exception as error:
                if retry_inventory(app, error):
                    continue
                raise
            target = next((label for label in targets if label in controls), None)
            if target is not None:
                if len(controls[target]) != 1:
                    steps["ambiguous_control"] = target
                    break
                action = controls[target][0].queryAction()
                if action.nActions != 1 or action.doAction(0) is not True:
                    steps["refused_control"] = target
                    break
                steps[targets.pop(target)] = True
                if steps["clicked_send_test"]:
                    break
                # A selected settings tab must not be closed while its content renders.
                if target == "Notifications":
                    targets.pop("Settings", None)
            time.sleep(0.1)
        if not steps["clicked_send_test"]:
            steps["observed_controls"] = sorted(visible_controls)
    return steps


def _wait_for_notify_count(bus: _IsolatedNotificationsBus, minimum: int, timeout: float = 5.0) -> list[dict]:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        events = [ev for ev in bus.events() if ev.get("method") == "Notify"]
        if len(events) >= minimum:
            return events
        time.sleep(0.1)
    return [ev for ev in bus.events() if ev.get("method") == "Notify"]


def execute_extended_notification_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    """Execute a declared native notification case against InstalledApp + isolated D-Bus."""
    if (capability, case) not in EXTENDED_NOTIFICATION_CASES:
        return retain(binding, capability, case, root, "unverified", {"reason": "unknown-notification-case"})

    caps = ["body"] if case == "missing-actions" else ["body", "actions"]
    inhibited = case == "inhibition-and-service-loss"
    observations: dict = {"case": f"{capability}/{case}", "mock_capabilities": caps, "mock_inhibited": inhibited, "sub_assertions": {}}
    app: InstalledApp | None = None
    app_launched = False
    status = "failed"
    try:
        with _IsolatedNotificationsBus(capabilities=caps, inhibited=inhibited) as bus:
            observations["bus_ready"] = True
            observations["dbus_session_bus_address"] = bus.bus_address
            observations["at_spi_bus_address_bridged"] = bool(bus.at_spi_bus_address)
            app = InstalledApp(
                binding,
                dbus_session_bus_address=bus.bus_address,
                at_spi_bus_address=bus.at_spi_bus_address,
            )
            app_launched = True
            with app:
                observations["initial"] = _assert_app_healthy(app, "launch")

                if case == "missing-actions":
                    observations["sub_assertions"]["mock_service_without_actions_ready"] = "passed"
                    before_notifies = len([ev for ev in bus.events() if ev.get("method") == "Notify"])
                    trigger = _open_notifications_settings_and_trigger(app)
                    observations["trigger"] = trigger
                    if not trigger.get("clicked_send_test"):
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = (
                            "unverified: installed-app-notification-trigger-not-clicked"
                        )
                        raise CaseUnavailable("installed-app-notification-trigger-not-clicked")
                    all_notifies = _wait_for_notify_count(bus, before_notifies + 1)
                    notify_events = all_notifies[before_notifies:]
                    observations["post_check"] = _assert_app_healthy(app, "missing-actions")
                    observations["sub_assertions"]["installed_app_alive_without_actions_cap"] = "passed"
                    observations["notify_events"] = notify_events
                    if any(ev.get("actions") for ev in notify_events):
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = "failed"
                        raise CaseFailed("installed app sent notification actions despite missing 'actions' capability")
                    if notify_events:
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = "passed"
                        status = "passed"
                    else:
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = (
                            "unverified: installed-app-notification-trigger-did-not-emit-notify"
                        )
                        raise CaseUnavailable("installed-app-notification-trigger-did-not-emit-notify")

                elif case == "inhibition-and-service-loss":
                    before_inhibited = len([ev for ev in bus.events() if ev.get("method") == "Notify"])
                    before_inhibited_reads = len([ev for ev in bus.events() if ev.get("property") == "Inhibited"])
                    trigger_inhibited = _open_notifications_settings_and_trigger(app)
                    observations["trigger_inhibited"] = trigger_inhibited
                    if not trigger_inhibited.get("clicked_send_test"):
                        observations["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"] = (
                            "unverified: installed-app-inhibited-trigger-not-clicked"
                        )
                        raise CaseUnavailable("installed-app-inhibited-trigger-not-clicked")
                    all_inhibited_notifies = _wait_for_notify_count(bus, before_inhibited + 1)
                    inhibited_notifies = all_inhibited_notifies[before_inhibited:]
                    all_reads_before_drop = [ev for ev in bus.events() if ev.get("property") == "Inhibited"]
                    inhibited_reads = all_reads_before_drop[before_inhibited_reads:]
                    observations["notify_events_while_inhibited"] = inhibited_notifies
                    observations["inhibited_property_reads_before_drop"] = inhibited_reads
                    inhibited_observed = bool(inhibited_notifies) and any(
                        ev.get("value") is True for ev in inhibited_reads
                    )
                    if inhibited_observed:
                        observations["sub_assertions"]["installed_app_inhibited_delivery_observed"] = "passed"

                    bus.drop_service()
                    time.sleep(0.2)
                    observations["service_dropped"] = True
                    trigger_dropped = _open_notifications_settings_and_trigger(app, open_settings=False)
                    observations["trigger_while_dropped"] = trigger_dropped
                    if not trigger_dropped.get("clicked_send_test"):
                        observations["sub_assertions"]["installed_app_survives_service_loss"] = (
                            "unverified: installed-app-service-loss-trigger-not-clicked"
                        )
                        raise CaseUnavailable("installed-app-service-loss-trigger-not-clicked")
                    observations["after_service_loss"] = _assert_app_healthy(app, "service-loss")
                    observations["sub_assertions"]["installed_app_survives_service_loss"] = "passed"

                    recovered = False
                    if inhibited_observed:
                        bus.restore_service(inhibited=False)
                        time.sleep(0.2)
                        observations["service_restored"] = True
                        before_restore = len([ev for ev in bus.events() if ev.get("method") == "Notify"])
                        before_restore_reads = len([ev for ev in bus.events() if ev.get("property") == "Inhibited"])
                        trigger_restore = _open_notifications_settings_and_trigger(app, open_settings=False)
                        observations["trigger_after_restore"] = trigger_restore
                        if not trigger_restore.get("clicked_send_test"):
                            observations["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"] = (
                                "unverified: installed-app-restore-trigger-not-clicked"
                            )
                            raise CaseUnavailable("installed-app-restore-trigger-not-clicked")
                        after_restore_all = _wait_for_notify_count(bus, before_restore + 1)
                        after_restore_notifies = after_restore_all[before_restore:]
                        all_inhibited_reads = [ev for ev in bus.events() if ev.get("property") == "Inhibited"]
                        after_restore_reads = all_inhibited_reads[before_restore_reads:]
                        observations["notify_events_after_restore"] = after_restore_notifies
                        observations["inhibited_property_reads_after_restore"] = after_restore_reads
                        observations["after_service_recovery"] = _assert_app_healthy(app, "service-recovery")
                        recovered = (
                            bool(after_restore_notifies)
                            and any(ev.get("value") is False for ev in after_restore_reads)
                        )
                    if inhibited_observed and recovered:
                        observations["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"] = "passed"
                        status = "passed"
                    else:
                        observations["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"] = (
                            "unverified: installed-app-inhibition-trigger-and-recovery-incomplete"
                        )
                        raise CaseUnavailable("installed-app-inhibition-trigger-and-recovery-incomplete")

                elif case == "activation-token-and-chat":
                    notification_chat(app, bus, observations)
                    observations["after_activation_signal"] = _assert_app_healthy(app, "activation-signal")
                    observations["sub_assertions"]["installed_app_activation_and_chat_navigation"] = "passed"
                    status = "passed"

                elif case == "delivery-and-replacement":
                    notification_delivery(app, bus, observations)
                    observations["after_delivery"] = _assert_app_healthy(app, "delivery-replacement")
                    observations["sub_assertions"]["installed_app_notification_delivery_and_replacement"] = "passed"
                    status = "passed"

    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"
    finally:
        if app is not None:
            app.stop()
            observations["desktop"] = app.observations

    if app_launched and app is not None and status != "failed" and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    streams = app.streams() if app is not None else None
    return retain(binding, capability, case, root, status, observations, streams)
