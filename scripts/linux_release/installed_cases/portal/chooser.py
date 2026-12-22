"""Bind AT-SPI folder actions to the active chooser and the portal backend."""
from __future__ import annotations

import os
from pathlib import Path
import re
import subprocess

from ..app import process_identity
from ..desktop_ui import DesktopUI


def backend(app):
    pid = app.get_process_id()
    if type(pid) is not int or pid <= 0:
        return None
    proc = Path("/proc") / str(pid)
    try:
        if proc.stat().st_uid != os.getuid():
            return None
        executable = (proc / "exe").readlink()
    except OSError:
        return None
    if executable == Path("/usr/libexec/xdg-desktop-portal-gtk"):
        return pid, False
    if (executable == Path("/usr/libexec/xdg-desktop-portal-gnome")
            and str(app.toolkitName).lower() == "gtk"
            and re.fullmatch(r"4\.\d+(?:\.\d+)?", str(app.toolkitVersion))):
        return pid, True
    return None


def mapped(node, api, pid: int) -> bool:
    state = node.getState()
    return (node.get_process_id() == pid and not state.contains(api.STATE_DEFUNCT)
            and state.contains(api.STATE_SHOWING) and state.contains(api.STATE_VISIBLE))


def actionable(node, api, pid: int, gtk4: bool) -> bool:
    # GTK4 clears SENSITIVE for disabled controls and omits ENABLED.
    state = node.getState()
    return (mapped(node, api, pid) and state.contains(api.STATE_SENSITIVE)
            and (gtk4 or state.contains(api.STATE_ENABLED)))


def _x11_focus(env, app, pid, frame):
    # GTK 4.14 sets STATE_ACTIVE on the application role only. Do not trust
    # a client-supplied PID or a matching window title on their own.
    if not env or env.get("XDG_SESSION_TYPE") != "x11" or env.get("WAYLAND_DISPLAY") or not env.get("DISPLAY"):
        return None
    try:
        identity = process_identity(pid)
        wid = DesktopUI._active_x11_window(env, "xdotool")
        if not wid or DesktopUI._x11_window_local_client_pid(env, wid) != pid:
            return None
        title = subprocess.run(["xdotool", "getwindowname", wid], env=env, capture_output=True,
                               check=True, timeout=3, encoding="utf-8").stdout.removesuffix("\n")
        if (not title.strip() or title != frame.name or backend(app) != (pid, True)
                or DesktopUI._active_x11_window(env, "xdotool") != wid
                or DesktopUI._x11_window_local_client_pid(env, wid) != pid
                or process_identity(pid) != identity):
            return None
        return wid, title, identity
    except (OSError, ValueError, subprocess.SubprocessError):
        return None


def active_dialog(api, env=None):
    desktop = api.Registry.getDesktop(0)
    candidates = []
    for i in range(desktop.childCount):
        try:
            app = desktop.getChildAtIndex(i)
            owner = backend(app) if app is not None else None
        except Exception:
            # A stale unrelated registry entry must not hide the chooser.
            continue
        if owner is None:
            continue
        for index in range(app.childCount):
            frame = app.getChildAtIndex(index)
            if (frame is not None and frame.getRole() in {api.ROLE_DIALOG, api.ROLE_FILE_CHOOSER, api.ROLE_FRAME}
                    and mapped(frame, api, owner[0])):
                active = frame.getState().contains(api.STATE_ACTIVE)
                if active or owner[1]:
                    candidates.append((*owner, frame, app, active))
    if len(candidates) != 1:
        return None
    pid, gtk4, frame, app, active = candidates[0]
    if active:
        return pid, gtk4, frame, None
    focus = _x11_focus(env, app, pid, frame)
    return (pid, gtk4, frame, focus) if focus else None


def selected(node, frame, api, pid: int) -> bool:
    # A GTK filename may be a label under a selectable list or table row.
    for _ in range(8):
        if node is None or node == frame or not mapped(node, api, pid):
            return False
        if node.getState().contains(api.STATE_SELECTED):
            return True
        node = node.parent
    return False
