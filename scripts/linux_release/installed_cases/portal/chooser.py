"""Bind AT-SPI folder actions to the active chooser and the portal backend."""
from __future__ import annotations

import os
from pathlib import Path
import re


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


def active_dialog(api):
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
                    and mapped(frame, api, owner[0]) and frame.getState().contains(api.STATE_ACTIVE)):
                candidates.append((*owner, frame))
    return candidates[0] if len(candidates) == 1 else None


def selected(node, frame, api, pid: int) -> bool:
    # A GTK filename may be a label under a selectable list or table row.
    for _ in range(8):
        if node is None or node == frame or not mapped(node, api, pid):
            return False
        if node.getState().contains(api.STATE_SELECTED):
            return True
        node = node.parent
    return False
