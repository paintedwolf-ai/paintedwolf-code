"""Real installed-product portal file-chooser drivers (external-files/*).

Covers:
1. external-files/small-screen-folder-picker
2. external-files/portal-cancel-denial-and-loss
"""
from __future__ import annotations

import os
from pathlib import Path
import re
import select
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window
from .records import CaseFailed, CaseUnavailable, retain

PORTAL_FILE_CASES = frozenset({
    ("external-files", "small-screen-folder-picker"),
    ("external-files", "portal-cancel-denial-and-loss"),
})

_LAYOUT_CHOICE_LABEL = "Files and chat"
_ONBOARDING_PRIORITY_LABELS = (
    "Skip",
    "Skip for now",
    "Continue without a local model",
    "Continue without configuring a model",
    "Continue",
    "Get started",
)
_OPEN_FOLDER_LABELS = ("Open a folder\u2026", "Open a folder...", "Open folder")
_HOME_NAV_LABELS = ("Painted Wolf Code", "All projects")
_PROJECT_SWITCHER_PREFIX = "Switch project"
_MANAGE_ALL_PROJECTS_LABELS = ("Manage all projects\u2026", "Manage all projects...")
_PORTAL_CANCEL_LABELS = ("Cancel", "_Cancel")
_PARENT_WINDOW_RE = re.compile(r'string "(x11:[0-9a-fA-F]+|wayland:[0-9a-fA-F]+)"')
_DBUS_SENDER_RE = re.compile(r"\bsender=([^\s;]+)")
_DBUS_SERIAL_RE = re.compile(r"\bserial=(\d+)")
_HANDLE_TOKEN_RE = re.compile(r'string "handle_token"\s+variant\s+string "([^"]+)"')
_NEXT_DBUS_MESSAGE_RE = re.compile(r"\n(?:method call|method return|signal|error)\b")
_CANCEL_RESPONSE_RE = re.compile(
    r"signal[^\n]*\bpath=([^\s;]+);\s*interface=org\.freedesktop\.portal\.Request;\s*member=Response\s*\n\s*uint32\s+1\b"
)


def _find_method_return_request_path(dbus_log: str, serial: str, sender: str) -> str:
    if not serial:
        return ""
    dest_re = rf"(?:destination|dest)={re.escape(sender)}\b[^\n]*" if sender else ""
    match = re.search(
        rf'method return[^\n]*{dest_re}\breply_serial={re.escape(serial)}\b[^\n]*\n\s*object path "(/org/freedesktop/portal/desktop/request/[^"]+)"',
        dbus_log,
    )
    return match.group(1) if match else ""


def _parse_open_file_calls(dbus_log: str) -> list[dict]:
    """Parse org.freedesktop.portal.FileChooser.OpenFile calls from dbus-monitor output."""
    calls: list[dict] = []
    chunks = dbus_log.split("member=OpenFile")
    for idx, chunk in enumerate(chunks[1:]):
        header = chunks[idx].rsplit("\n", 1)[-1]
        body_end = _NEXT_DBUS_MESSAGE_RE.search(chunk)
        window = chunk[: body_end.start() if body_end else 2000][:2000]
        parent_match = _PARENT_WINDOW_RE.search(window)
        has_directory = bool(re.search(r'string "directory"\s+variant\s+boolean true', window))
        has_modal = bool(re.search(r'string "modal"\s+variant\s+boolean true', window))
        sender_match = _DBUS_SENDER_RE.search(header)
        sender = sender_match.group(1) if sender_match else ""
        serial_match = _DBUS_SERIAL_RE.search(header)
        serial = serial_match.group(1) if serial_match else ""
        token_match = _HANDLE_TOKEN_RE.search(window)
        handle_token = token_match.group(1) if token_match else ""
        sender_token = sender[1:].replace(".", "_") if sender.startswith(":") else ""
        request_path = (
            f"/org/freedesktop/portal/desktop/request/{sender_token}/{handle_token}"
            if (sender_token and handle_token)
            else _find_method_return_request_path(dbus_log, serial, sender)
        )
        calls.append({
            "parent_window": parent_match.group(1) if parent_match else "",
            "directory": has_directory,
            "modal": has_modal,
            "sender": sender,
            "request_path": request_path,
        })
    return calls


def _count_portal_cancel_responses(dbus_log: str, *, request_path: str) -> int:
    """Count org.freedesktop.portal.Request.Response uint32 1 signals for the exact request_path."""
    if not request_path:
        return 0
    return sum(1 for path in _CANCEL_RESPONSE_RE.findall(dbus_log) if path == request_path)


def _parse_accepted_folder_uris(dbus_log: str, *, request_path: str = "") -> list[str]:
    """Extract returned file:// URIs from portal Request.Response signals with uint32 0 (accepted)."""
    uris: list[str] = []
    pattern = re.compile(
        r"signal[^\n]*\bpath=([^\s;]+);\s*interface=org\.freedesktop\.portal\.Request;\s*member=Response\s*\n\s*uint32\s+0\b"
    )
    for match in pattern.finditer(dbus_log):
        if request_path and match.group(1) != request_path:
            continue
        rest = dbus_log[match.end() :]
        next_msg = _NEXT_DBUS_MESSAGE_RE.search(rest)
        block = rest[: next_msg.start() if next_msg else 1200][:1200]
        for uri in re.findall(r'string "(file://[^"]+)"', block):
            if uri not in uris:
                uris.append(uri)
    return uris


def _check_portal_available(env: dict[str, str]) -> None:
    if not shutil.which("dbus-monitor"):
        raise CaseUnavailable("dbus-monitor-unavailable")
    if shutil.which("gdbus"):
        res = subprocess.run(
            [
                "gdbus", "call", "--session",
                "--dest", "org.freedesktop.DBus",
                "--object-path", "/org/freedesktop/DBus",
                "--method", "org.freedesktop.DBus.NameHasOwner",
                "org.freedesktop.portal.Desktop",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )
        stdout = (res.stdout or b"").decode("utf-8", "replace").lower()
        if res.returncode != 0 or "true" not in stdout:
            raise CaseUnavailable("xdg-desktop-portal-unavailable")


class _DbusPortalMonitor:
    """Capture live org.freedesktop.portal.FileChooser & Request traffic via dbus-monitor."""

    def __init__(self, env: dict[str, str]):
        self.env = env
        self.proc: subprocess.Popen | None = None
        self._buf = ""

    def __enter__(self) -> _DbusPortalMonitor:
        self.proc = subprocess.Popen(
            [
                "dbus-monitor",
                "--session",
                "interface='org.freedesktop.portal.FileChooser'",
                "interface='org.freedesktop.portal.Request'",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=self.env,
        )
        time.sleep(0.2)
        return self

    def __exit__(self, *args) -> bool:
        if self.proc is not None:
            self.proc.terminate()
            try:
                out, _ = self.proc.communicate(timeout=2)
                self._buf += out.decode("utf-8", "replace")
            except Exception:
                self.proc.kill()
        return False

    def snapshot(self) -> str:
        if self.proc is not None and self.proc.stdout is not None:
            # Non-blocking drain of currently buffered output
            while select.select([self.proc.stdout], [], [], 0.05)[0]:
                chunk = os.read(self.proc.stdout.fileno(), 65536)
                if not chunk:
                    break
                self._buf += chunk.decode("utf-8", "replace")
        return self._buf


def _find_visible_control(ui: DesktopUI, roles: set[int], labels: tuple[str, ...]) -> tuple[str, object] | None:
    """Single-pass non-blocking scan over the installed app's visible AT-SPI controls."""
    wanted = set(labels)
    found: dict[str, object] = {}
    deadline = time.monotonic() + 2.0
    for _identity, window in ui.windows(deadline):
        for node in ui.descendants(window, deadline):
            if node.getRole() in roles and ui.visible(node) and node.name in wanted:
                found.setdefault(node.name, node)
    for label in labels:
        if label in found:
            return label, found[label]
    return None


def _dismiss_onboarding(ui: DesktopUI) -> list[str]:
    """Step through first-run onboarding (including 'Files and chat' layout radio)."""
    clicked: list[str] = []
    btn_role = ui.api.ROLE_PUSH_BUTTON
    radio_role = getattr(ui.api, "ROLE_RADIO_BUTTON", None)
    layout_roles = {r for r in (radio_role, btn_role) if r is not None}
    layout_selected = False

    for _ in range(6):
        if _find_visible_control(ui, {btn_role}, _OPEN_FOLDER_LABELS) is not None:
            return clicked

        progressed = False
        if not layout_selected:
            layout_hit = _find_visible_control(ui, layout_roles, (_LAYOUT_CHOICE_LABEL,))
            if layout_hit is not None:
                _lbl, node = layout_hit
                action = node.queryAction()
                if action.nActions >= 1 and action.doAction(0) is True:
                    clicked.append(_LAYOUT_CHOICE_LABEL)
                    layout_selected = True
                    progressed = True
                    time.sleep(0.2)

        btn_hit = _find_visible_control(ui, {btn_role}, _ONBOARDING_PRIORITY_LABELS)
        if btn_hit is not None:
            lbl, _node = btn_hit
            ui.click(lbl)
            clicked.append(lbl)
            progressed = True
            time.sleep(0.5)

        if not progressed:
            break
    return clicked


def _visible_push_buttons(ui: DesktopUI) -> list[tuple[str, object]]:
    """Return visible push-button (name, node) pairs in a single non-blocking pass."""
    btn_role = ui.api.ROLE_PUSH_BUTTON
    buttons: list[tuple[str, object]] = []
    seen: set[str] = set()
    deadline = time.monotonic() + 2.0
    for _identity, window in ui.windows(deadline):
        for node in ui.descendants(window, deadline):
            if node.getRole() == btn_role and ui.visible(node):
                name = (getattr(node, "name", "") or "").strip()
                if name and name not in seen:
                    seen.add(name)
                    buttons.append((name, node))
    return buttons


def _navigate_to_home_for_open_folder(ui: DesktopUI) -> list[str]:
    """Navigate back to HomeView when the app opened into an existing focused project."""
    btn_role = ui.api.ROLE_PUSH_BUTTON
    if _find_visible_control(ui, {btn_role}, _OPEN_FOLDER_LABELS) is not None:
        return []
    actions: list[str] = []
    # Path 1: Direct Home / brand-identity or All projects navigation button.
    nav_hit = _find_visible_control(ui, {btn_role}, _HOME_NAV_LABELS)
    if nav_hit is not None:
        lbl, _node = nav_hit
        ui.click(lbl)
        actions.append(lbl)
        time.sleep(0.4)
        if _find_visible_control(ui, {btn_role}, _OPEN_FOLDER_LABELS) is not None:
            return actions
    # Path 2: Focused project switcher ("Switch project — <name>") -> "Manage all projects…".
    for name, _node in _visible_push_buttons(ui):
        if name.startswith(_PROJECT_SWITCHER_PREFIX):
            ui.click(name)
            actions.append(name)
            time.sleep(0.4)
            manage_hit = _find_visible_control(ui, {btn_role}, _MANAGE_ALL_PROJECTS_LABELS)
            if manage_hit is not None:
                mlbl, _mnode = manage_hit
                ui.click(mlbl)
                actions.append(mlbl)
                time.sleep(0.4)
            break
    return actions


def _click_open_folder(ui: DesktopUI) -> str:
    btn_role = ui.api.ROLE_PUSH_BUTTON
    deadline = time.monotonic() + 5.0
    while True:
        hit = _find_visible_control(ui, {btn_role}, _OPEN_FOLDER_LABELS)
        if hit is not None:
            lbl, _node = hit
            ui.click(lbl)
            return lbl
        if time.monotonic() >= deadline:
            break
        time.sleep(0.2)
    failure = CaseFailed("installed app did not expose an actionable 'Open a folder\u2026' button via AT-SPI")
    failure.observations = {"visible_push_buttons": [name for name, _ in _visible_push_buttons(ui)[:20]]}
    raise failure


def _atspi_node_actionable(node: object, pyatspi_mod: object) -> bool:
    if hasattr(node, "getState"):
        state = node.getState()
        for attr, expected in (
            ("STATE_DEFUNCT", False),
            ("STATE_SHOWING", True),
            ("STATE_SENSITIVE", True),
            ("STATE_ENABLED", True),
        ):
            flag = getattr(pyatspi_mod, attr, None)
            if flag is not None and bool(state.contains(flag)) != expected:
                return False
        return True
    return bool(getattr(node, "_visible", True))


def _click_portal_atspi_cancel() -> bool:
    """Invoke the verified accessible Cancel action on a mapped portal chooser dialog."""
    try:
        import pyatspi

        desktop = pyatspi.Registry.getDesktop(0)
        for i in range(desktop.childCount):
            app = desktop.getChildAtIndex(i)
            if app is None or "portal" not in (app.name or "").lower():
                continue
            stack = [app]
            seen = 0
            while stack and seen < 2000:
                cur = stack.pop()
                if cur is None:
                    continue
                seen += 1
                is_cancel = cur.getRole() == pyatspi.ROLE_PUSH_BUTTON and (cur.name or "").strip() in _PORTAL_CANCEL_LABELS
                if is_cancel and _atspi_node_actionable(cur, pyatspi):
                    action = cur.queryAction()
                    if getattr(action, "nActions", 1) >= 1 and action.doAction(0) is True:
                        return True
                for j in range(cur.childCount - 1, -1, -1):
                    stack.append(cur.getChildAtIndex(j))
    except Exception:
        return False
    return False


def _dismiss_portal_dialog(env: dict[str, str]) -> bool:
    """Cancel an actionable portal chooser dialog via its verified accessible Cancel action."""
    del env
    return _click_portal_atspi_cancel()


def _dismiss_portal_and_wait_for_cancel(
    monitor: _DbusPortalMonitor,
    env: dict[str, str],
    expected_count: int,
    *,
    request_path: str,
    timeout: float = 6.0,
) -> tuple[bool, int]:
    """Wait for an actionable portal Cancel action, deliver one dismissal, then wait only for exact Response."""
    dismissed = False
    deadline = time.monotonic() + timeout
    while True:
        if not dismissed and _dismiss_portal_dialog(env):
            dismissed = True
        time.sleep(0.25)
        count = _count_portal_cancel_responses(monitor.snapshot(), request_path=request_path)
        if count >= expected_count or time.monotonic() >= deadline:
            return dismissed, count


def _verify_app_alive_and_focused(app: InstalledApp) -> dict:
    if app.process.poll() is not None:
        raise CaseFailed(f"installed app exited unexpectedly (rc={app.process.returncode})")
    health = app.request("GET", "/health")
    if health["status"] != 200:
        raise CaseFailed(f"installed app engine /health returned {health['status']}")
    window = interactive_window(app)
    if not window.get("visible") or window.get("defunct"):
        raise CaseFailed(f"installed app window failed focus/visibility check: {window}")
    return {"health": health["status"], "interactive_window": window}


def _collect_atspi_nodes(root: object, *, limit: int = 2500) -> list:
    """Bounded depth-first collection of AT-SPI nodes rooted at root."""
    nodes: list = []
    stack = [root]
    while stack and len(nodes) < limit:
        cur = stack.pop()
        if cur is None:
            continue
        nodes.append(cur)
        try:
            for j in range(cur.childCount - 1, -1, -1):
                stack.append(cur.getChildAtIndex(j))
        except Exception:
            pass
    return nodes


def _click_atspi_extents(env: dict[str, str], node: object, pyatspi_mod: object) -> bool:
    """Click the center of an AT-SPI node's desktop bounding box if non-empty."""
    try:
        ext = node.queryComponent().getExtents(pyatspi_mod.DESKTOP_COORDS)
        if ext.width > 0 and ext.height > 0:
            subprocess.run(
                [
                    "xdotool",
                    "mousemove",
                    "--sync",
                    str(int(ext.x + ext.width / 2)),
                    str(int(ext.y + ext.height / 2)),
                    "click",
                    "1",
                ],
                env=env,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=5,
                check=False,
            )
            return True
    except Exception:
        pass
    return False


def _select_portal_folder_via_ui(env: dict[str, str], portal_wid: str, target_dir: Path) -> dict:
    """Select target_dir inside an active xdg-desktop-portal-gtk FileChooser dialog."""
    subprocess.run(
        ["xdotool", "windowactivate", "--sync", portal_wid],
        env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5, check=False,
    )
    time.sleep(0.3)
    clicked_btn = None
    try:
        import pyatspi

        desktop = pyatspi.Registry.getDesktop(0)
        portal_app = None
        for i in range(desktop.childCount):
            cand = desktop.getChildAtIndex(i)
            if cand is not None and "portal" in (cand.name or "").lower():
                portal_app = cand
                break
        if portal_app is not None:
            # First navigate to Home in the portal sidebar so a real folder row is selectable,
            # or pick target_dir.name directly if listed.
            nodes = _collect_atspi_nodes(portal_app)
            home_node = next((n for n in nodes if (getattr(n, "name", "") or "").strip() == "Home"), None)
            if home_node is not None and _click_atspi_extents(env, home_node, pyatspi):
                time.sleep(0.6)
            nodes2 = _collect_atspi_nodes(portal_app)
            folder_node = next(
                (n for n in nodes2 if target_dir.name == (getattr(n, "name", "") or "").strip()),
                None,
            )
            if folder_node is not None and _click_atspi_extents(env, folder_node, pyatspi):
                time.sleep(0.4)
            select_btn = next(
                (
                    n for n in nodes2
                    if n.getRole() == pyatspi.ROLE_PUSH_BUTTON
                    and (getattr(n, "name", "") or "").strip() in {"Open", "Select", "_Open", "_Select"}
                ),
                None,
            )
            if select_btn is not None:
                btn_label = (select_btn.name or "").strip()
                try:
                    if select_btn.queryAction().doAction(0):
                        clicked_btn = btn_label
                except Exception:
                    pass
                if clicked_btn is None and _click_atspi_extents(env, select_btn, pyatspi):
                    clicked_btn = btn_label
    except Exception:
        pass
    if clicked_btn is None:
        subprocess.run(
            ["xdotool", "key", "--clearmodifiers", "Return"],
            env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5, check=False,
        )
    return {"clicked_button": clicked_btn, "target_dir": str(target_dir)}


def _verify_small_screen_geometry_and_folder_return(binding: dict) -> dict:
    """Constrain X11 viewport to 800x600 and verify real portal folder selection return (Response uint32 0)."""
    import urllib.parse

    xrandr_bin = shutil.which("xrandr")
    xdotool_bin = shutil.which("xdotool")
    if (
        not xrandr_bin
        or not xdotool_bin
        or not os.environ.get("DISPLAY")
        or os.environ.get("XDG_SESSION_TYPE", "").lower() == "wayland"
    ):
        raise CaseUnavailable("small-screen-viewport-and-folder-return-fixture-not-configured-in-session")

    app = InstalledApp(binding)
    orig_mode: str | None = None
    mode_changed = False
    target_dir: Path | None = None
    env: dict[str, str] = dict(os.environ)
    primary_exc: BaseException | None = None
    try:
        with app:
            session = app.observations.get("session", {})
            env.update(session_environment(session))
            session_type = (session.get("Type") or env.get("XDG_SESSION_TYPE") or "").lower()
            if session_type == "wayland" or not env.get("DISPLAY"):
                raise CaseUnavailable("small-screen-viewport-and-folder-return-fixture-not-configured-in-session")
            _check_portal_available(env)

            xr_cur = subprocess.run(
                [xrandr_bin, "--current"],
                env=env, capture_output=True, text=True, timeout=5, check=False,
            )
            if xr_cur.returncode != 0 or "800x600" not in xr_cur.stdout:
                raise CaseUnavailable("small-screen-viewport-and-folder-return-fixture-not-configured-in-session")
            m_orig = re.search(r"current\s+(\d+)\s+x\s+(\d+)", xr_cur.stdout)
            if not m_orig:
                raise CaseUnavailable("small-screen-viewport-current-mode-unreadable")
            orig_mode = f"{m_orig.group(1)}x{m_orig.group(2)}"

            xr_set = subprocess.run(
                [xrandr_bin, "-s", "800x600"],
                env=env, capture_output=True, text=True, timeout=5, check=False,
            )
            if xr_set.returncode != 0:
                raise CaseUnavailable("small-screen-viewport-and-folder-return-fixture-not-configured-in-session")
            mode_changed = True
            time.sleep(0.8)
            xr_after = subprocess.run(
                [xrandr_bin, "--current"],
                env=env, capture_output=True, text=True, timeout=5, check=False,
            )
            m_after = re.search(r"current\s+(\d+)\s+x\s+(\d+)", xr_after.stdout) if xr_after.returncode == 0 else None
            observed_viewport = f"{m_after.group(1)}x{m_after.group(2)}" if m_after else None
            if observed_viewport != "800x600":
                raise CaseFailed(f"small-screen viewport readback {observed_viewport!r} != '800x600'")

            target_dir = Path(tempfile.mkdtemp(prefix="pw-small-screen-pick-", dir=Path.home()))
            with _DbusPortalMonitor(env) as monitor, DesktopUI(app) as ui:
                _dismiss_onboarding(ui)
                _navigate_to_home_for_open_folder(ui)
                _click_open_folder(ui)

                portal_wid = None
                deadline = time.monotonic() + 8.0
                while time.monotonic() < deadline:
                    w_res = subprocess.run(
                        [xdotool_bin, "search", "--onlyvisible", "--class", "xdg-desktop-portal-gtk"],
                        env=env, capture_output=True, text=True, timeout=5, check=False,
                    )
                    wids = [w.strip() for w in w_res.stdout.splitlines() if w.strip()]
                    if wids:
                        portal_wid = wids[-1]
                        break
                    time.sleep(0.2)
                if not portal_wid:
                    raise CaseFailed("small-screen portal FileChooser window did not appear at 800x600")

                geom_res = subprocess.run(
                    [xdotool_bin, "getwindowgeometry", "--shell", portal_wid],
                    env=env, capture_output=True, text=True, timeout=5, check=False,
                )
                portal_geom = {
                    k: v for line in geom_res.stdout.splitlines() if "=" in line for k, v in [line.split("=", 1)]
                }
                select_obs = _select_portal_folder_via_ui(env, portal_wid, target_dir)

                returned_uris: list[str] = []
                resp_deadline = time.monotonic() + 8.0
                while time.monotonic() < resp_deadline:
                    snap = monitor.snapshot()
                    open_calls = _parse_open_file_calls(snap)
                    req_path = open_calls[-1]["request_path"] if open_calls else ""
                    returned_uris = _parse_accepted_folder_uris(snap, request_path=req_path)
                    if returned_uris:
                        break
                    time.sleep(0.2)
                if not returned_uris:
                    raise CaseFailed("small-screen portal folder selection did not emit Response uint32 0 with file:// URI")

                uri = returned_uris[0]
                selected = urllib.parse.urlsplit(uri)
                returned_path = urllib.parse.unquote(selected.path)
                if len(returned_uris) != 1 or selected.netloc not in {"", "localhost"} or Path(returned_path) != target_dir:
                    raise CaseFailed("small-screen folder picker returned a different folder from the selected fixture")
                after_select = _verify_app_alive_and_focused(app)
                pw = int(portal_geom["WIDTH"]) if portal_geom.get("WIDTH", "").isdecimal() else None
                ph = int(portal_geom["HEIGHT"]) if portal_geom.get("HEIGHT", "").isdecimal() else None
                small_screen_constrained = (
                    observed_viewport == "800x600"
                    and pw is not None and ph is not None
                    and pw <= 800 and ph <= 600
                )
                result_obs = {
                    "small_screen_constrained": small_screen_constrained,
                    "viewport": observed_viewport,
                    "portal_geometry": portal_geom,
                    "selection": select_obs,
                    "response_code": 0,
                    "returned_folder_uri": uri,
                    "returned_folder_path": returned_path,
                    "after_select": after_select,
                }
    except BaseException as exc:
        primary_exc = exc
        raise
    finally:
        app.stop()
        restore_ok = True
        restore_probe: dict | None = None
        if mode_changed and orig_mode and xrandr_bin and env.get("DISPLAY"):
            try:
                xr_restore = subprocess.run(
                    [xrandr_bin, "-s", orig_mode],
                    env=env, capture_output=True, text=True, timeout=5, check=False,
                )
                xr_verify = subprocess.run(
                    [xrandr_bin, "--current"],
                    env=env, capture_output=True, text=True, timeout=5, check=False,
                )
                m_rest = re.search(r"current\s+(\d+)\s+x\s+(\d+)", xr_verify.stdout) if xr_verify.returncode == 0 else None
                restored_mode = f"{m_rest.group(1)}x{m_rest.group(2)}" if m_rest else None
                restore_ok = xr_restore.returncode == 0 and restored_mode == orig_mode
                restore_probe = {
                    "target_mode": orig_mode,
                    "returncode": xr_restore.returncode,
                    "restored_mode": restored_mode,
                }
            except (OSError, subprocess.SubprocessError) as restore_err:
                restore_ok = False
                restore_probe = {"target_mode": orig_mode, "error": str(restore_err)}
        if target_dir is not None:
            try:
                target_dir.rmdir()
            except OSError:
                pass
        if primary_exc is not None and not restore_ok and isinstance(primary_exc, (CaseFailed, CaseUnavailable)):
            existing = getattr(primary_exc, "observations", None)
            if not isinstance(existing, dict):
                existing = {}
                primary_exc.observations = existing
            existing["restore_mode_probe"] = restore_probe
    if not restore_ok:
        failure = CaseFailed("small-screen-viewport-mode-restore-failed")
        failure.observations = {**result_obs, "restore_mode_probe": restore_probe}
        raise failure
    result_obs["restore_mode_probe"] = restore_probe
    if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
        raise CaseFailed("small-screen installed app lost bounded process capture or hit output limit")
    return result_obs


def _verify_portal_loss_fail_closed(binding: dict) -> dict:
    from .portal.unavailable import open_folder_without_portal
    return open_folder_without_portal(binding)


def execute_small_screen_folder_picker(binding: dict, root: Path) -> dict:
    """Verify portal FileChooser.OpenFile, dismiss, focus restore, and small-screen folder selection."""
    observations: dict = {
        "sub_assertions": {
            "portal_open_file_and_cancel": "not_run",
            "small_screen_geometry_and_folder_return": "not_run",
        }
    }
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["initial"] = _verify_app_alive_and_focused(app)
            env = dict(os.environ)
            env.update(session_environment(app.observations.get("session", {})))
            _check_portal_available(env)

            with _DbusPortalMonitor(env) as monitor, DesktopUI(app) as ui:
                observations["onboarding_dismissed"] = _dismiss_onboarding(ui)
                observations["home_navigation"] = _navigate_to_home_for_open_folder(ui)
                observations["open_button_clicked"] = _click_open_folder(ui)

                calls: list[dict] = []
                deadline = time.monotonic() + 8.0
                while time.monotonic() < deadline:
                    calls = _parse_open_file_calls(monitor.snapshot())
                    if calls:
                        break
                    time.sleep(0.2)
                observations["portal_open_file_calls"] = calls
                if not calls:
                    raise CaseFailed("clicking 'Open a folder\u2026' emitted zero org.freedesktop.portal.FileChooser.OpenFile calls")

                first = calls[0]
                if not first["directory"] or not first["modal"] or not first["parent_window"]:
                    raise CaseFailed(f"portal OpenFile call omitted required directory/modal/parent_window fields: {first}")

                dismissed = _dismiss_portal_dialog(env)
                observations["portal_dismissed"] = dismissed
                if not dismissed:
                    raise CaseFailed("failed to dismiss active xdg-desktop-portal file chooser dialog")
                time.sleep(0.5)
                observations["after_close"] = _verify_app_alive_and_focused(app)
                observations["sub_assertions"]["portal_open_file_and_cancel"] = "passed"

        # Small-screen viewport + returned-path check (never credit partial pass as passed!)
        try:
            small_screen = _verify_small_screen_geometry_and_folder_return(binding)
            observations["small_screen_folder_return"] = small_screen
            if not small_screen.get("small_screen_constrained") or not small_screen.get("returned_folder_path"):
                observations["sub_assertions"]["small_screen_geometry_and_folder_return"] = "failed"
                raise CaseFailed(f"installed app failed small-screen folder return contract: {small_screen}")
            observations["sub_assertions"]["small_screen_geometry_and_folder_return"] = "passed"
            status = "passed"
        except CaseUnavailable as error:
            observations["sub_assertions"]["small_screen_geometry_and_folder_return"] = f"unverified: {error}"
            observations["reason"] = str(error)
            status = "unverified"
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations

    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(binding, "external-files", "small-screen-folder-picker", root, status, observations, app.streams())


def execute_portal_cancel_denial_and_loss(binding: dict, root: Path) -> dict:
    """Verify portal cancel (response=1) + clean reopen + unavailable-portal fail-closed behavior."""
    observations: dict = {
        "sub_assertions": {
            "cancel_and_reopen": "not_run",
            "portal_loss_fail_closed": "not_run",
        }
    }
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["initial"] = _verify_app_alive_and_focused(app)
            env = dict(os.environ)
            env.update(session_environment(app.observations.get("session", {})))
            _check_portal_available(env)

            with _DbusPortalMonitor(env) as monitor, DesktopUI(app) as ui:
                observations["onboarding_dismissed"] = _dismiss_onboarding(ui)
                observations["home_navigation"] = _navigate_to_home_for_open_folder(ui)

                # Step 1: Open -> Cancel (response=1) -> verify alive & focused
                pre_step1_snapshot = monitor.snapshot()
                _click_open_folder(ui)
                calls_1: list[dict] = []
                deadline = time.monotonic() + 8.0
                while time.monotonic() < deadline:
                    calls_1 = _parse_open_file_calls(monitor.snapshot())
                    if len(calls_1) >= 1 and calls_1[-1]["request_path"]:
                        break
                    time.sleep(0.2)
                if len(calls_1) < 1:
                    raise CaseFailed("first 'Open a folder\u2026' click emitted no portal OpenFile call")
                request_path_1 = calls_1[-1]["request_path"]
                if not request_path_1:
                    raise CaseUnavailable("portal-request-path-unattributed")

                expected_1 = _count_portal_cancel_responses(pre_step1_snapshot, request_path=request_path_1) + 1
                dismissed_1, cancel_count_1 = _dismiss_portal_and_wait_for_cancel(
                    monitor, env, expected_1, request_path=request_path_1
                )
                observations["cancel_response_observed"] = cancel_count_1 >= expected_1
                if not dismissed_1 and cancel_count_1 < expected_1:
                    raise CaseFailed("failed to dismiss first xdg-desktop-portal dialog")
                if cancel_count_1 < expected_1:
                    raise CaseFailed("portal cancel did not emit org.freedesktop.portal.Request.Response uint32 1")
                observations["after_first_cancel"] = _verify_app_alive_and_focused(app)

                # Step 2: Reopen -> verify second portal OpenFile call succeeds -> cancel (response=1) -> alive
                pre_step2_snapshot = monitor.snapshot()
                _click_open_folder(ui)
                calls_2: list[dict] = []
                deadline = time.monotonic() + 8.0
                while time.monotonic() < deadline:
                    calls_2 = _parse_open_file_calls(monitor.snapshot())
                    if len(calls_2) >= 2 and calls_2[-1]["request_path"]:
                        break
                    time.sleep(0.2)
                observations["portal_open_file_call_count"] = len(calls_2)
                if len(calls_2) < 2:
                    raise CaseFailed("reopening 'Open a folder\u2026' after cancel did not emit a second portal OpenFile call")
                request_path_2 = calls_2[-1]["request_path"]
                if not request_path_2:
                    raise CaseUnavailable("portal-request-path-unattributed")

                expected_2 = _count_portal_cancel_responses(pre_step2_snapshot, request_path=request_path_2) + 1
                dismissed_2, cancel_count_2 = _dismiss_portal_and_wait_for_cancel(
                    monitor, env, expected_2, request_path=request_path_2
                )
                observations["second_cancel_response_observed"] = cancel_count_2 >= expected_2
                if not dismissed_2 and cancel_count_2 < expected_2:
                    raise CaseFailed("failed to dismiss second xdg-desktop-portal dialog")
                if cancel_count_2 < expected_2:
                    raise CaseFailed("second portal cancel did not emit org.freedesktop.portal.Request.Response uint32 1")
                observations["after_second_cancel"] = _verify_app_alive_and_focused(app)
                observations["sub_assertions"]["cancel_and_reopen"] = "passed"

        # Step 3: Unavailable-portal fail-closed check (never credit partial pass as passed!)
        try:
            loss = _verify_portal_loss_fail_closed(binding)
            observations["portal_loss"] = loss
            if not loss.get("alive") or not loss.get("structured_error_surfaced"):
                observations["sub_assertions"]["portal_loss_fail_closed"] = "failed"
                raise CaseFailed(f"installed app failed unavailable-portal fail-closed contract: {loss}")
            observations["sub_assertions"]["portal_loss_fail_closed"] = "passed"
            status = "passed"
        except CaseUnavailable as error:
            observations["sub_assertions"]["portal_loss_fail_closed"] = f"unverified: {error}"
            observations["reason"] = str(error)
            status = "unverified"
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations

    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(binding, "external-files", "portal-cancel-denial-and-loss", root, status, observations, app.streams())


def execute_portal_file_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) == ("external-files", "small-screen-folder-picker"):
        return execute_small_screen_folder_picker(binding, root)
    if (capability, case) == ("external-files", "portal-cancel-denial-and-loss"):
        return execute_portal_cancel_denial_and_loss(binding, root)
    return retain(binding, capability, case, root, "unverified", {"reason": "unknown-portal-file-case"})
