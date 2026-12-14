"""Native Den keyboard-navigation smoke driver for Linux (Xvfb+xdotool+pyatspi) and macOS (Tauri+osascript)."""
from __future__ import annotations

import hashlib
import os
import pathlib
import platform
import shutil
import subprocess
import tempfile
import time
from typing import Any

from wait_watch.observers import DenObserver


def accessibility_denied(err_text: str) -> bool:
    return any(tok in err_text for tok in ("-1719", "-25211", "TCC_ACCESSIBILITY_DENIED", "not allowed assistive access"))


def _file_sha256(path: pathlib.Path) -> str:
    if not path.is_file():
        return ""
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def _run_linux_smoke(out_dir: pathlib.Path, *, window_title: str = "Painted Wolf Code") -> dict[str, Any]:
    """Drive one keyboard navigation in the real Linux Den window under Xvfb + xdotool + pyatspi."""
    display = os.environ.get("DISPLAY", "")
    if not display:
        return DenObserver(
            status="blocked",
            surface="linux-xvfb-gtk",
            os_name="Linux",
            blocked_reason="DISPLAY is not set; run inside the Ubuntu Noble desktop guest under Xvfb",
            os_error="missing DISPLAY",
        ).snapshot()

    xdotool = shutil.which("xdotool")
    if not xdotool:
        return DenObserver(
            status="blocked",
            surface="linux-xvfb-gtk",
            os_name="Linux",
            blocked_reason="xdotool is not installed in this environment",
            os_error="command not found: xdotool",
        ).snapshot()

    try:
        import pyatspi  # type: ignore[import-not-found]
    except Exception as exc:
        return DenObserver(
            status="blocked",
            surface="linux-xvfb-gtk",
            os_name="Linux",
            blocked_reason="pyatspi AT-SPI bindings are unavailable",
            os_error=str(exc),
        ).snapshot()

    win_proc = subprocess.run(
        [xdotool, "search", "--onlyvisible", "--name", f"^{window_title}"],
        capture_output=True,
        text=True,
        check=False,
    )
    window_id = (win_proc.stdout.strip().splitlines() or [""])[0]
    if win_proc.returncode != 0 or not (window_id.isascii() and window_id.isdecimal()):
        return DenObserver(
            status="blocked",
            surface="linux-xvfb-gtk",
            os_name="Linux",
            blocked_reason=f"no visible native window matching ^{window_title}",
            os_error=(win_proc.stderr or win_proc.stdout or "xdotool search returned no window").strip(),
        ).snapshot()

    def _snapshot_atspi() -> list[list[str]]:
        rows: list[list[str]] = []

        def walk(node: Any, depth: int = 0) -> None:
            if depth > 18:
                return
            try:
                name = getattr(node, "name", "") or ""
                if name:
                    rows.append([node.getRoleName(), name])
                for child in node:
                    walk(child, depth + 1)
            except Exception:
                return

        desktop = pyatspi.Registry.getDesktop(0)
        for app in desktop:
            if getattr(app, "name", "") == "dev.paintedwolf.code":
                walk(app)
        return rows

    before_tree = _snapshot_atspi()
    actions = [{"kind": "keyboard", "key": "Tab", "ts_ns": time.time_ns()}]
    for command in (["windowfocus", "--sync", window_id], ["key", "--window", window_id, "Tab"]):
        navigation = subprocess.run([xdotool, *command], capture_output=True, text=True, check=False)
        if navigation.returncode != 0:
            return DenObserver(
                status="blocked",
                surface="linux-xvfb-gtk",
                os_name="Linux",
                window_id=window_id,
                blocked_reason="native Den keyboard navigation failed",
                os_error=(navigation.stderr or f"xdotool {command[0]} exited {navigation.returncode}").strip(),
            ).snapshot()
    time.sleep(0.3)
    after_tree = _snapshot_atspi()
    if not before_tree or not after_tree:
        return DenObserver(
            status="blocked",
            surface="linux-xvfb-gtk",
            os_name="Linux",
            window_id=window_id,
            before_tree=before_tree,
            after_tree=after_tree,
            blocked_reason="native Den accessibility tree was not visible before and after navigation",
        ).snapshot()

    screenshot_path = out_dir / "native-den-linux.png"
    screenshot_sha = ""
    xwd = shutil.which("xwd")
    convert = shutil.which("convert")
    if xwd and convert:
        with tempfile.TemporaryDirectory(dir=out_dir) as scratch, tempfile.TemporaryFile() as capture:
            dump = subprocess.run([xwd, "-silent", "-id", window_id], stdout=capture, check=False)
            if dump.returncode == 0:
                capture.seek(0)
                rendered = pathlib.Path(scratch) / screenshot_path.name
                image = subprocess.run([convert, "xwd:-", str(rendered)], stdin=capture, check=False)
                if image.returncode == 0 and rendered.is_file() and rendered.stat().st_size:
                    rendered.replace(screenshot_path)
                    screenshot_sha = _file_sha256(screenshot_path)

    pid_proc = subprocess.run([xdotool, "getwindowpid", window_id], capture_output=True, text=True, check=False)
    exe_sha = ""
    if pid_proc.returncode == 0 and pid_proc.stdout.strip().isdigit():
        exe_path = pathlib.Path(f"/proc/{pid_proc.stdout.strip()}/exe")
        if exe_path.exists():
            exe_sha = _file_sha256(exe_path.resolve())

    return DenObserver(
        status="passed",
        surface="linux-xvfb-gtk",
        os_name="Linux",
        window_id=window_id,
        executable_sha256=exe_sha,
        before_tree=before_tree,
        actions=actions,
        after_tree=after_tree,
        screenshot_path=str(screenshot_path) if screenshot_sha else "",
        screenshot_sha256=screenshot_sha,
    ).snapshot()


def _run_macos_smoke(out_dir: pathlib.Path, *, app_name: str = "Painted Wolf Code") -> dict[str, Any]:
    """Drive one keyboard navigation in the real macOS Tauri/WKWebView window via osascript + screencapture."""
    osascript = shutil.which("osascript")
    if not osascript:
        return DenObserver(
            status="blocked",
            surface="macos-tauri-wkwebview",
            os_name="Darwin",
            blocked_reason="osascript not available",
            os_error="command not found: osascript",
        ).snapshot()

    # Probe macOS System Events / Accessibility access and verify the Painted Wolf Code window exists.
    probe_script = (
        'tell application "System Events"\n'
        '  set uiEnabled to UI elements enabled\n'
        f'  set appRunning to (exists process "{app_name}")\n'
        '  if not uiEnabled then error "TCC_ACCESSIBILITY_DENIED: Assistive access is not enabled"\n'
        f'  if not appRunning then error "WINDOW_NOT_RUNNING: process {app_name} is not running"\n'
        f'  tell process "{app_name}"\n'
        '    set frontmost to true\n'
        '    set winCount to count of windows\n'
        '    if winCount < 1 then error "WINDOW_NOT_VISIBLE: no open window"\n'
        '    set winName to name of window 1\n'
        '    key code 48\n'
        '    return winName\n'
        '  end tell\n'
        'end tell\n'
    )
    proc = subprocess.run(
        [osascript, "-e", probe_script],
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        err_text = (proc.stderr or proc.stdout or "").strip()
        if accessibility_denied(err_text):
            reason = "macOS Accessibility/TCC permission unavailable for System Events keyboard navigation"
        elif "WINDOW_NOT_RUNNING" in err_text or "WINDOW_NOT_VISIBLE" in err_text:
            reason = f"native Den window ({app_name}) is not running (launch via scripts/e2e-tauri-dev.sh)"
        else:
            reason = "macOS GUI/System Events automation unavailable in current session"
        return DenObserver(
            status="blocked",
            surface="macos-tauri-wkwebview",
            os_name="Darwin",
            blocked_reason=reason,
            os_error=err_text,
        ).snapshot()

    win_name = proc.stdout.strip()
    if not win_name:
        return DenObserver(
            status="blocked",
            surface="macos-tauri-wkwebview",
            os_name="Darwin",
            blocked_reason="native Den navigation returned no window name",
        ).snapshot()

    screenshot_path = out_dir / "native-den-macos.png"
    screenshot_sha = ""
    screencapture = shutil.which("screencapture")
    if screencapture:
        with tempfile.TemporaryDirectory(dir=out_dir) as scratch:
            rendered = pathlib.Path(scratch) / screenshot_path.name
            capture = subprocess.run([screencapture, "-x", str(rendered)], capture_output=True, check=False)
            if capture.returncode == 0 and rendered.is_file() and rendered.stat().st_size:
                rendered.replace(screenshot_path)
                screenshot_sha = _file_sha256(screenshot_path)

    return DenObserver(
        status="passed",
        surface="macos-tauri-wkwebview",
        os_name="Darwin",
        window_id=win_name,
        before_tree=[["window", win_name]],
        actions=[{"kind": "keyboard", "key": "Tab", "key_code": 48, "ts_ns": time.time_ns()}],
        after_tree=[["window", win_name]],
        screenshot_path=str(screenshot_path) if screenshot_sha else "",
        screenshot_sha256=screenshot_sha,
    ).snapshot()


def run_native_smoke(out_dir: pathlib.Path | str) -> dict[str, Any]:
    """Run the platform-appropriate native Den keyboard-navigation smoke check."""
    out_path = pathlib.Path(out_dir).resolve()
    out_path.mkdir(parents=True, exist_ok=True)
    sys_name = platform.system()
    if sys_name == "Linux":
        return _run_linux_smoke(out_path)
    if sys_name == "Darwin":
        return _run_macos_smoke(out_path)
    return DenObserver(
        status="blocked",
        surface=f"unsupported-{sys_name.lower()}",
        os_name=sys_name,
        blocked_reason=f"unsupported OS for native Den smoke: {sys_name}",
        os_error=f"platform={sys_name}",
    ).snapshot()
