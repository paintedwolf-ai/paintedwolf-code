"""Operate only the native GTK/AT-SPI window on an isolated Xvfb display."""
from __future__ import annotations

import os
from pathlib import Path
import signal
import subprocess

from .native_desktop import _command, _json, _wait


def _stop(process: subprocess.Popen) -> None:
    if process.poll() is None:
        os.killpg(process.pid, signal.SIGTERM)
        try:
            process.wait(timeout=8)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait(timeout=5)


def boot(binary: Path, root: Path, connection: dict):
    if not os.environ.get("DISPLAY") or not os.environ.get("DBUS_SESSION_BUS_ADDRESS"):
        raise RuntimeError("Run the Linux native spec inside its Xvfb and D-Bus session.")
    child_env = {
        **os.environ, **connection,
        "NO_AT_BRIDGE": "0",
        "GTK_MODULES": "gail:atk-bridge",
        "LIBGL_ALWAYS_SOFTWARE": "1",
        "WEBKIT_DISABLE_DMABUF_RENDERER": "1",
        "XDG_CONFIG_HOME": str(root / "desktop-config"),
        "XDG_DATA_HOME": str(root / "desktop-data"),
        "XDG_CACHE_HOME": str(root / "desktop-cache"),
    }
    with (root / "desktop.log").open("w") as log:
        process = subprocess.Popen(
            [str(binary)], cwd=root, env=child_env, stdout=log, stderr=subprocess.STDOUT,
            start_new_session=True,
        )
    try:
        def find_window():
            if process.poll() is not None:
                raise RuntimeError(f"The pinned Den desktop exited with {process.returncode}.")
            try:
                candidates = _command("xdotool", "search", "--onlyvisible", "--pid", str(process.pid))
            except subprocess.CalledProcessError as error:
                if error.returncode == 1:
                    return None
                raise
            owned = [
                window for window in candidates.splitlines()
                if _command("xdotool", "getwindowname", window) == "Painted Wolf Code"
                and _command("xdotool", "getwindowpid", window) == str(process.pid)
            ]
            if len(owned) > 1:
                raise RuntimeError("The fixture Den process owns multiple matching windows.")
            return owned[0] if owned else None

        window = _wait(find_window, "owned native Den window")
        return LinuxWindow(process.pid, window), lambda: _stop(process)
    except BaseException:
        _stop(process)
        raise


class LinuxWindow:
    def __init__(self, pid: int, window: str):
        self.pid = pid
        self.window = window

    def visible_nodes(self):
        import pyatspi

        desktop = pyatspi.Registry.getDesktop(0)
        apps = [node for node in desktop if node.get_process_id() == self.pid]
        if len(apps) != 1:
            return []
        visible = []
        stack = [(apps[0], 0)]
        remaining = 3000
        while stack and remaining:
            node, depth = stack.pop()
            remaining -= 1
            if node.getState().contains(pyatspi.STATE_SHOWING):
                role = node.getRoleName()
                label = node.name or ""
                try:
                    body = node.queryText().getText(0, -1)
                except NotImplementedError:
                    body = ""
                visible.append((node, {"role": role, "name": label, "text": body}))
            if depth < 30:
                stack.extend((node[index], depth + 1) for index in reversed(range(node.childCount)))
        if stack:
            raise RuntimeError("The native accessibility tree exceeded the inspection bound.")
        return visible

    def observe(self, directory: Path, ready) -> dict:
        directory.mkdir()
        return self._capture(directory, None, ready)

    def _capture(self, directory: Path, activated: str | None, ready) -> dict:
        def read():
            nodes = self.visible_nodes()
            return nodes if ready([row for _, row in nodes]) else None

        pairs = _wait(read, "settled native presentation")
        _command("xwd", "-silent", "-id", self.window, "-out", str(directory / "native-den-linux.xwd"))
        _command("convert", str(directory / "native-den-linux.xwd"), str(directory / "native-den-linux.png"))
        data = {
            "pid": self.pid,
            "window": self.window,
            "display": os.environ["DISPLAY"],
            "activated": activated,
            "nodes": [row for _, row in pairs],
        }
        _json(directory / "native-linux-state.json", data)
        return data

    def drive(self, directory: Path, name: str | None = None) -> dict:
        directory.mkdir()
        if _command("xdotool", "getwindowpid", self.window) != str(self.pid):
            raise RuntimeError("The selected Xvfb window no longer belongs to the fixture app.")
        _command("xdotool", "windowfocus", "--sync", self.window)
        if _command("xdotool", "getwindowfocus") != self.window:
            raise RuntimeError("The owned native window did not gain focus.")
        if name:
            def match_control():
                matches = [
                    node for node, info in self.visible_nodes()
                    if info["name"] == name and info["role"] in ("push button", "link", "radio button")
                ]
                return matches[0] if len(matches) == 1 else None

            target = _wait(match_control, f"unique native control {name!r}")
            if not target.queryComponent().grabFocus():
                raise RuntimeError(f"Could not focus the native control {name!r}")
            _command("xdotool", "key", "Return")
        return self._capture(directory, name, bool)
