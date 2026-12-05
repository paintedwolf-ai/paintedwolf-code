"""Real installed-product drivers for extended Linux desktop notification cases.

Covers (Decisions 080/081/083):
1. notifications/activation-token-and-chat
2. notifications/inhibition-and-service-loss
3. notifications/missing-actions

Each case launches the real installed app (`InstalledApp`) against an isolated
session `dbus-daemon` hosting a controlled `org.freedesktop.Notifications`
service. Where live notification emission requires an active chat/provider turn
fixture not yet wired without private APIs, verifiable sub-assertions are
recorded and the overall status is honestly reported as `unverified` (never
faking a pass), while any app crash, engine `/health != 200`, broken capture,
or invalid notification payload fails closed (`CaseFailed`).
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

EXTENDED_NOTIFICATION_CASES = frozenset({
    ("notifications", "activation-token-and-chat"),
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

XML = '''<node>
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

next_id = [1]
def log(ev):
    with trace_path.open("a", encoding="utf-8") as f:
        f.write(json.dumps(ev) + "\\n")

def on_method(conn, sender, path, iface, method, params, inv):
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
        log({"method": "Notify", "id": nid, "app_name": app_name, "summary": summary, "actions": list(actions)})
        inv.return_value(GLib.Variant("(u)", (nid,)))
    elif method == "CloseNotification":
        log({"method": "CloseNotification", "id": params.unpack()[0]})
        inv.return_value(None)

def on_get_prop(conn, sender, path, iface, prop):
    if prop == "Inhibited":
        log({"property": "Inhibited", "value": inhibited})
        return GLib.Variant("b", inhibited)
    return None

conn = Gio.bus_get_sync(Gio.BusType.SESSION, None)
info = Gio.DBusNodeInfo.new_for_xml(XML)
conn.register_object("/org/freedesktop/Notifications", info.interfaces[0], on_method, on_get_prop, None)
Gio.bus_own_name_on_connection(conn, "org.freedesktop.Notifications", Gio.BusNameOwnerFlags.NONE, None, None)
log({"event": "ready", "caps": caps, "inhibited": inhibited})

loop = GLib.MainLoop()
def poll_cmd():
    if cmd_path.exists():
        raw = cmd_path.read_text(encoding="utf-8").strip()
        cmd_path.unlink(missing_ok=True)
        if raw == "emit_activation_and_action":
            conn.emit_signal(None, "/org/freedesktop/Notifications", "org.freedesktop.Notifications",
                             "ActivationToken", GLib.Variant("(us)", (1, "pw-activation-token-test")))
            conn.emit_signal(None, "/org/freedesktop/Notifications", "org.freedesktop.Notifications",
                             "ActionInvoked", GLib.Variant("(us)", (1, "default")))
            log({"event": "emitted_activation_and_action"})
        elif raw == "quit":
            loop.quit()
            return False
    return True

GLib.timeout_add(50, poll_cmd)
loop.run()
"""


class _IsolatedNotificationsBus:
    """Isolated session dbus-daemon + controlled org.freedesktop.Notifications mock."""

    def __init__(self, *, capabilities: list[str], inhibited: bool = False):
        self.capabilities = list(capabilities)
        self.inhibited = inhibited
        self.tmpdir: Path | None = None
        self.bus_address: str = ""
        self.trace_path: Path | None = None
        self.cmd_path: Path | None = None
        self._dbus: subprocess.Popen | None = None
        self._service: subprocess.Popen | None = None
        self._service_stderr = None

    def __enter__(self) -> _IsolatedNotificationsBus:
        if not shutil.which("dbus-daemon"):
            raise CaseUnavailable("dbus-daemon-unavailable")
        try:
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

    def emit_activation_and_action(self) -> None:
        if self.cmd_path is None:
            raise CaseUnavailable("mock-notifications-bus-not-started")
        self.cmd_path.write_text("emit_activation_and_action", encoding="utf-8")
        for _ in range(30):
            if any(ev.get("event") == "emitted_activation_and_action" for ev in self.events()):
                return
            time.sleep(0.05)
        raise CaseUnavailable("mock-notifications-signal-emission-timeout")

    def drop_service(self) -> None:
        """Disconnect/terminate org.freedesktop.Notifications mid-session (service loss)."""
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
        self.drop_service()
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


def execute_extended_notification_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    """Execute one of the 3 extended notification cases against InstalledApp + isolated D-Bus."""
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
            app = InstalledApp(binding, dbus_session_bus_address=bus.bus_address)
            app_launched = True
            with app:
                observations["initial"] = _assert_app_healthy(app, "launch")

                if case == "missing-actions":
                    observations["sub_assertions"]["mock_service_without_actions_ready"] = "passed"
                    observations["post_check"] = _assert_app_healthy(app, "missing-actions")
                    observations["sub_assertions"]["installed_app_alive_without_actions_cap"] = "passed"
                    notify_events = [ev for ev in bus.events() if ev.get("method") == "Notify"]
                    observations["notify_events"] = notify_events
                    if any(ev.get("actions") for ev in notify_events):
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = "failed"
                        raise CaseFailed("installed app sent notification actions despite missing 'actions' capability")
                    if notify_events:
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = "passed"
                        status = "passed"
                    else:
                        observations["sub_assertions"]["installed_app_missing_actions_fallback"] = (
                            "unverified: installed-app-notification-trigger-requires-active-turn-fixture"
                        )
                        raise CaseUnavailable("installed-app-notification-trigger-requires-active-turn-fixture")

                elif case == "inhibition-and-service-loss":
                    pre_drop_notify = [ev for ev in bus.events() if ev.get("method") == "Notify"]
                    observations["notify_events_while_inhibited"] = pre_drop_notify
                    if pre_drop_notify:
                        observations["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"] = "failed"
                        raise CaseFailed("installed app emitted notification while org.freedesktop.Notifications Inhibited=True")
                    bus.drop_service()
                    time.sleep(0.2)
                    observations["service_dropped"] = True
                    observations["after_service_loss"] = _assert_app_healthy(app, "service-loss")
                    observations["sub_assertions"]["installed_app_survives_service_loss"] = "passed"
                    inhibited_reads = [ev for ev in bus.events() if ev.get("property") == "Inhibited"]
                    observations["inhibited_property_reads"] = inhibited_reads
                    observations["sub_assertions"]["installed_app_inhibition_suppression_and_recovery"] = (
                        "unverified: installed-app-inhibition-trigger-and-recovery-not-wired"
                    )
                    raise CaseUnavailable("installed-app-inhibition-trigger-and-recovery-not-wired")

                elif case == "activation-token-and-chat":
                    bus.emit_activation_and_action()
                    time.sleep(0.2)
                    observations["activation_and_action_emitted"] = True
                    observations["after_activation_signal"] = _assert_app_healthy(app, "activation-signal")
                    observations["sub_assertions"]["installed_app_handles_activation_and_action_signals"] = "passed"
                    notify_events = [ev for ev in bus.events() if ev.get("method") == "Notify"]
                    observations["notify_events"] = notify_events
                    observations["sub_assertions"]["installed_app_activation_and_chat_navigation"] = (
                        "unverified: installed-app-activation-token-chat-routing-not-wired"
                    )
                    raise CaseUnavailable("installed-app-activation-token-chat-routing-not-wired")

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
