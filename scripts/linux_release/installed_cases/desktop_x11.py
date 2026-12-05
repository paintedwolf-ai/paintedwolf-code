"""Native X11 and D-Bus desktop interaction drivers (Slice H)."""
from __future__ import annotations

import hashlib
from pathlib import Path
import re
import shutil
import subprocess
import time

from .app import InstalledApp, process_identity, session_environment
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

# Valid minimal 1x1 transparent PNG used for X11 image/png clipboard round-trip verification.
_FIXTURE_PNG = (
    b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01"
    b"\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc`\x00\x01"
    b"\x00\x00\x05\x00\x01\r\n-\xb4\x00\x00\x00\x00IEND\xaeB`\x82"
)

_SUBPROCESS_TIMEOUT = 15

X11_CASES = {
    ("clipboard", "text-and-image-clipboard"),
    ("clipboard", "primary-selection"),
    ("windowing", "geometry-recovery"),
    ("input", "app-menu-and-shortcuts"),
    ("notifications", "delivery-and-replacement"),
}


def _require_tool(name: str, env: dict[str, str], reason: str) -> str:
    resolved = shutil.which(name, path=env.get("PATH", "/usr/bin:/bin"))
    if not resolved:
        raise CaseUnavailable(reason)
    return resolved


def _require_x11_env(app: InstalledApp) -> dict[str, str]:
    session = app.observations.get("session", {})
    env = session_environment(session)
    if not env.get("DISPLAY"):
        raise CaseUnavailable("x11-display-unavailable-for-native-driver")
    return env


def _run_tool(command: list[str], env: dict[str, str], *, input_bytes: bytes | None = None) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(
            command,
            input=input_bytes,
            capture_output=True,
            timeout=_SUBPROCESS_TIMEOUT,
            check=False,
            env=env,
        )
    except (OSError, subprocess.SubprocessError) as error:
        raise CaseUnavailable(f"native-desktop-tool-execution-unavailable: {command[0]}") from error


def _verify_app_alive_and_healthy(app: InstalledApp) -> dict:
    expected = app.observations.get("launch_identity")
    if isinstance(expected, dict) and type(expected.get("pid")) is int:
        try:
            actual = process_identity(expected["pid"])
        except (FileNotFoundError, ProcessLookupError):
            raise CaseFailed("installed desktop process exited during native interaction") from None
        if actual != expected:
            raise CaseFailed("installed desktop process identity changed during native interaction")
    interactive = interactive_window(app)
    health = app.request("GET", "/health")
    if health.get("status") != 200:
        raise CaseFailed("installed application engine became unhealthy during native interaction")
    return {"interactive": interactive, "engine_health": health["status"]}


def _xclip_roundtrip(xclip: str, env: dict[str, str], selection: str, target: str, payload: bytes) -> dict:
    """Write payload to an X11 selection and read it back via xclip without leaking holder processes."""
    writer = subprocess.Popen(
        [xclip, "-selection", selection, "-t", target, "-in", "-loops", "2"],
        stdin=subprocess.PIPE,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        env=env,
    )
    try:
        assert writer.stdin is not None
        writer.stdin.write(payload)
        writer.stdin.close()
        time.sleep(0.05)
        targets_proc = _run_tool([xclip, "-selection", selection, "-t", "TARGETS", "-out"], env)
        if targets_proc.returncode != 0:
            raise CaseFailed(f"x11 {selection} TARGETS query failed (rc={targets_proc.returncode})")
        targets = [line.strip() for line in targets_proc.stdout.decode("utf-8", errors="replace").splitlines() if line.strip()]
        read_proc = _run_tool([xclip, "-selection", selection, "-t", target, "-out"], env)
        if read_proc.returncode != 0:
            raise CaseFailed(f"x11 {selection} read for {target} failed (rc={read_proc.returncode})")
        if read_proc.stdout != payload:
            raise CaseFailed(f"x11 {selection} round-trip mismatch for {target}")
        return {
            "selection": selection,
            "target": target,
            "bytes": len(payload),
            "sha256": hashlib.sha256(payload).hexdigest(),
            "targets_advertised": target in targets,
        }
    finally:
        if writer.poll() is None:
            writer.terminate()
            try:
                writer.wait(timeout=2)
            except subprocess.TimeoutExpired:
                writer.kill()
                writer.wait(timeout=2)


def _find_app_window_id(xdotool: str, env: dict[str, str], app: InstalledApp) -> str:
    launch = app.observations.get("launch_identity") or {}
    pid = launch.get("pid")
    if type(pid) is not int or pid <= 1:
        raise CaseUnavailable("installed-desktop-pid-unavailable-for-x11-window-lookup")
    proc = _run_tool([xdotool, "search", "--onlyvisible", "--pid", str(pid)], env)
    window_ids = [line.strip() for line in proc.stdout.decode("utf-8", errors="replace").splitlines() if re.fullmatch(r"[0-9]+", line.strip())]
    if proc.returncode != 0 or not window_ids:
        raise CaseUnavailable("installed-desktop-x11-window-not-found")
    return window_ids[0]


def _parse_geometry(raw: str) -> dict[str, int]:
    values: dict[str, int] = {}
    for line in raw.splitlines():
        match = re.fullmatch(r"(WINDOW|X|Y|WIDTH|HEIGHT|SCREEN)=([0-9-]+)", line.strip())
        if match:
            values[match.group(1)] = int(match.group(2))
    required = {"X", "Y", "WIDTH", "HEIGHT"}
    if not required <= values.keys():
        raise CaseFailed("x11 getwindowgeometry returned incomplete geometry fields")
    return {key.lower(): values[key] for key in ("X", "Y", "WIDTH", "HEIGHT")}


def _drive_text_and_image_clipboard(app: InstalledApp) -> dict:
    env = _require_x11_env(app)
    xclip = _require_tool("xclip", env, "x11-clipboard-tool-unavailable")
    before = _verify_app_alive_and_healthy(app)
    text_payload = b"painted-wolf-slice-h-clipboard-token"
    text_result = _xclip_roundtrip(xclip, env, "clipboard", "text/plain;charset=utf-8", text_payload)
    image_result = _xclip_roundtrip(xclip, env, "clipboard", "image/png", _FIXTURE_PNG)
    after = _verify_app_alive_and_healthy(app)
    return {
        "driver": "x11-clipboard-text-and-image",
        "before": before,
        "text_roundtrip": text_result,
        "image_roundtrip": image_result,
        "after": after,
    }


def _drive_primary_selection(app: InstalledApp) -> dict:
    env = _require_x11_env(app)
    xclip = _require_tool("xclip", env, "x11-clipboard-tool-unavailable")
    before = _verify_app_alive_and_healthy(app)
    clipboard_token = b"painted-wolf-clipboard-isolated-token"
    primary_token = b"painted-wolf-primary-selection-token"
    clip_writer = subprocess.Popen(
        [xclip, "-selection", "clipboard", "-t", "text/plain;charset=utf-8", "-in", "-loops", "2"],
        stdin=subprocess.PIPE,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        env=env,
    )
    prim_writer = subprocess.Popen(
        [xclip, "-selection", "primary", "-t", "text/plain;charset=utf-8", "-in", "-loops", "2"],
        stdin=subprocess.PIPE,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        env=env,
    )
    try:
        assert clip_writer.stdin is not None and prim_writer.stdin is not None
        clip_writer.stdin.write(clipboard_token)
        clip_writer.stdin.close()
        prim_writer.stdin.write(primary_token)
        prim_writer.stdin.close()
        time.sleep(0.05)
        prim_read = _run_tool([xclip, "-selection", "primary", "-t", "text/plain;charset=utf-8", "-out"], env)
        clip_read = _run_tool([xclip, "-selection", "clipboard", "-t", "text/plain;charset=utf-8", "-out"], env)
        if prim_read.returncode != 0 or prim_read.stdout != primary_token:
            raise CaseFailed("x11 PRIMARY selection round-trip failed")
        if clip_read.returncode != 0 or clip_read.stdout != clipboard_token:
            raise CaseFailed("x11 CLIPBOARD selection was altered by PRIMARY selection update")
    finally:
        for proc in (clip_writer, prim_writer):
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=2)
    after = _verify_app_alive_and_healthy(app)
    return {
        "driver": "x11-primary-selection",
        "before": before,
        "primary_bytes": len(primary_token),
        "clipboard_preserved": True,
        "after": after,
    }


def _drive_geometry_recovery(binding: dict) -> tuple[dict, dict[str, bytes]]:
    first_app = InstalledApp(binding)
    try:
        with first_app:
            env = _require_x11_env(first_app)
            xdotool = _require_tool("xdotool", env, "x11-window-tool-unavailable")
            before_state = _verify_app_alive_and_healthy(first_app)
            wid = _find_app_window_id(xdotool, env, first_app)
            initial_proc = _run_tool([xdotool, "getwindowgeometry", "--shell", wid], env)
            if initial_proc.returncode != 0:
                raise CaseFailed("x11 initial getwindowgeometry failed")
            initial = _parse_geometry(initial_proc.stdout.decode("utf-8", errors="replace"))
            target_width = 960 if initial["width"] != 960 else 1024
            target_height = 680 if initial["height"] != 680 else 720
            move_proc = _run_tool([xdotool, "windowmove", "--sync", wid, "80", "60"], env)
            size_proc = _run_tool([xdotool, "windowsize", "--sync", wid, str(target_width), str(target_height)], env)
            if move_proc.returncode != 0 or size_proc.returncode != 0:
                raise CaseFailed("x11 windowmove/windowsize failed")
            resized_proc = _run_tool([xdotool, "getwindowgeometry", "--shell", wid], env)
            if resized_proc.returncode != 0:
                raise CaseFailed("x11 post-resize getwindowgeometry failed")
            resized = _parse_geometry(resized_proc.stdout.decode("utf-8", errors="replace"))
            if resized["width"] <= 0 or resized["height"] <= 0:
                raise CaseFailed("x11 resized window reported non-positive dimensions")
    finally:
        first_app.stop()
    if not first_app.observations.get("capture_complete") or first_app.observations.get("output_limit"):
        raise CaseFailed("first desktop session capture was incomplete during geometry recovery")

    second_app = InstalledApp(binding)
    try:
        with second_app:
            env2 = _require_x11_env(second_app)
            xdotool2 = _require_tool("xdotool", env2, "x11-window-tool-unavailable")
            after_state = _verify_app_alive_and_healthy(second_app)
            wid2 = _find_app_window_id(xdotool2, env2, second_app)
            restarted_proc = _run_tool([xdotool2, "getwindowgeometry", "--shell", wid2], env2)
            if restarted_proc.returncode != 0:
                raise CaseFailed("x11 restarted getwindowgeometry failed")
            restarted = _parse_geometry(restarted_proc.stdout.decode("utf-8", errors="replace"))
            if restarted["width"] <= 0 or restarted["height"] <= 0:
                raise CaseFailed("restarted installed window reported invalid geometry")
    finally:
        second_app.stop()
    if not second_app.observations.get("capture_complete") or second_app.observations.get("output_limit"):
        raise CaseFailed("restarted desktop session capture was incomplete during geometry recovery")

    return (
        {
            "driver": "x11-window-geometry-recovery",
            "before": before_state,
            "initial_geometry": initial,
            "resized_geometry": resized,
            "restarted_geometry": restarted,
            "after": after_state,
            "first_desktop": first_app.observations,
            "second_desktop": second_app.observations,
        },
        second_app.streams(),
    )


def _drive_app_menu_and_shortcuts(app: InstalledApp) -> dict:
    env = _require_x11_env(app)
    xdotool = _require_tool("xdotool", env, "x11-window-tool-unavailable")
    before = _verify_app_alive_and_healthy(app)
    wid = _find_app_window_id(xdotool, env, app)
    act = _run_tool([xdotool, "windowactivate", "--sync", wid], env)
    if act.returncode != 0:
        raise CaseFailed("x11 windowactivate failed before shortcut dispatch")
    active = _run_tool([xdotool, "getactivewindow"], env)
    active_wid = active.stdout.decode("utf-8", errors="replace").strip()
    if active.returncode != 0 or active_wid != wid:
        raise CaseFailed(f"x11 active window mismatch (expected {wid}, got {active_wid or 'none'})")
    sent: list[str] = []
    for chord in ("ctrl+k", "Escape"):
        key_proc = _run_tool([xdotool, "key", "--window", wid, chord], env)
        if key_proc.returncode != 0:
            raise CaseFailed(f"x11 shortcut dispatch failed for {chord}")
        sent.append(chord)
    after = _verify_app_alive_and_healthy(app)
    return {
        "driver": "x11-app-menu-and-shortcuts",
        "window_id": wid,
        "shortcuts_dispatched": sent,
        "before": before,
        "after": after,
    }


def _drive_notifications_delivery_and_replacement(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    gdbus = _require_tool("gdbus", env, "dbus-notification-tool-unavailable")
    before = _verify_app_alive_and_healthy(app)

    info = _run_tool(
        [
            gdbus,
            "call",
            "--session",
            "--dest",
            "org.freedesktop.Notifications",
            "--object-path",
            "/org/freedesktop/Notifications",
            "--method",
            "org.freedesktop.Notifications.GetServerInformation",
        ],
        env,
    )
    if info.returncode != 0:
        raise CaseUnavailable("dbus-notification-service-unavailable")

    first = _run_tool(
        [
            gdbus,
            "call",
            "--session",
            "--dest",
            "org.freedesktop.Notifications",
            "--object-path",
            "/org/freedesktop/Notifications",
            "--method",
            "org.freedesktop.Notifications.Notify",
            "Painted Wolf Code",
            "0",
            "",
            "Slice H delivery probe",
            "Initial notification payload",
            "[]",
            "{}",
            "5000",
        ],
        env,
    )
    if first.returncode != 0:
        raise CaseFailed("dbus Notifications.Notify initial delivery failed")
    match = re.search(r"uint32\s+([0-9]+)", first.stdout.decode("utf-8", errors="replace"))
    if not match or int(match.group(1)) <= 0:
        raise CaseFailed("dbus Notifications.Notify returned invalid notification id")
    notification_id = int(match.group(1))

    replaced = _run_tool(
        [
            gdbus,
            "call",
            "--session",
            "--dest",
            "org.freedesktop.Notifications",
            "--object-path",
            "/org/freedesktop/Notifications",
            "--method",
            "org.freedesktop.Notifications.Notify",
            "Painted Wolf Code",
            str(notification_id),
            "",
            "Slice H replacement probe",
            "Replaced notification payload",
            "[]",
            "{}",
            "5000",
        ],
        env,
    )
    if replaced.returncode != 0:
        raise CaseFailed("dbus Notifications.Notify replacement failed")
    rep_match = re.search(r"uint32\s+([0-9]+)", replaced.stdout.decode("utf-8", errors="replace"))
    if not rep_match or int(rep_match.group(1)) != notification_id:
        raise CaseFailed("dbus Notifications.Notify did not preserve replaces_id on replacement")

    close = _run_tool(
        [
            gdbus,
            "call",
            "--session",
            "--dest",
            "org.freedesktop.Notifications",
            "--object-path",
            "/org/freedesktop/Notifications",
            "--method",
            "org.freedesktop.Notifications.CloseNotification",
            str(notification_id),
        ],
        env,
    )
    if close.returncode != 0:
        raise CaseFailed("dbus Notifications.CloseNotification failed")

    after = _verify_app_alive_and_healthy(app)
    return {
        "driver": "dbus-notifications-delivery-and-replacement",
        "server_info": info.stdout.decode("utf-8", errors="replace").strip(),
        "notification_id": notification_id,
        "replaced_in_place": True,
        "closed": True,
        "before": before,
        "after": after,
    }


def execute_x11_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    key = (capability, case)
    if key not in X11_CASES:
        return retain(binding, capability, case, root, "unverified",
                      {"reason": "native-desktop-interaction-driver-required"})

    if key == ("windowing", "geometry-recovery"):
        observations: dict = {}
        streams: dict[str, bytes] = {}
        status = "failed"
        try:
            observations, streams = _drive_geometry_recovery(binding)
            status = "passed"
        except (OSError, ValueError) as error:
            observations = {
                "error_type": type(error).__name__,
                "reason": str(error),
                "failure_observations": getattr(error, "observations", {}),
            }
            status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
        return retain(binding, capability, case, root, status, observations, streams)

    handlers = {
        ("clipboard", "text-and-image-clipboard"): _drive_text_and_image_clipboard,
        ("clipboard", "primary-selection"): _drive_primary_selection,
        ("input", "app-menu-and-shortcuts"): _drive_app_menu_and_shortcuts,
        ("notifications", "delivery-and-replacement"): _drive_notifications_delivery_and_replacement,
    }
    app = InstalledApp(binding)
    observations = {}
    status = "failed"
    try:
        with app:
            observations = handlers[key](app)
        status = "passed"
    except (OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations
    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
    return retain(binding, capability, case, root, status, observations, app.streams())
