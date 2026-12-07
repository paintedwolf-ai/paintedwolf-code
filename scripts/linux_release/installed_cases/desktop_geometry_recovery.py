"""Installed desktop driver for windowing/geometry-recovery.

Exercises the real installed application's main-window geometry persistence and
monitor-clamped recovery (`lycaon-den/src-tauri/src/windows/window_geometry.rs`):
1. Launch 1: move & resize the owned X11 window, confirm `window-geometry.json` persists.
2. Launch 2: restart on the same profile and verify the window recovers its size & position.
3. Launch 3: persist off-screen coordinates (simulating a disconnected secondary monitor)
   and verify the restarted window is clamped back inside the active monitor bounds.
"""
from __future__ import annotations

import json
from pathlib import Path
import shutil
import subprocess
import time

from .app import InstalledApp, session_environment
from .desktop_ui import interactive_window
from .products import require_owned_guest
from .records import CaseFailed, CaseUnavailable, retain
from .x11.ownership import (
    decode_stdout,
    descendant_pids,
    dismiss_gnome_shell_overview,
    find_x11_window_ids,
    x11_window_ownership_status,
)

GEOMETRY_FILE_NAME = "window-geometry.json"
WIDTH_TOLERANCE_PX = 48
HEIGHT_TOLERANCE_PX = 72
MIN_WINDOW_WIDTH = 720
MIN_WINDOW_HEIGHT = 480


def _config_dir() -> Path:
    return Path.home() / ".config/paintedwolf"


def _read_geometry_file(path: Path) -> dict | None:
    if not path.is_file() or path.is_symlink() or path.stat().st_size > 16384:
        return None
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    if not isinstance(data, dict) or data.get("version") != 1:
        return None
    for key in ("x", "y", "width", "height"):
        if not isinstance(data.get(key), (int, float)):
            return None
    return data


def _display_geometry(env: dict[str, str], xdotool_bin: str) -> tuple[int, int]:
    res = subprocess.run(
        [xdotool_bin, "getdisplaygeometry"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if res.returncode != 0:
        raise CaseUnavailable(f"x11-display-geometry-unavailable: rc={res.returncode}")
    parts = decode_stdout(res).strip().split()
    if len(parts) != 2 or not all(part.isdigit() for part in parts):
        raise CaseUnavailable("x11-display-geometry-malformed")
    width, height = int(parts[0]), int(parts[1])
    if width < MIN_WINDOW_WIDTH or height < MIN_WINDOW_HEIGHT:
        raise CaseUnavailable(f"x11-display-too-small-for-geometry-recovery: {width}x{height}")
    return width, height


def _window_geometry(env: dict[str, str], xdotool_bin: str, window_id: str) -> dict[str, int]:
    res = subprocess.run(
        [xdotool_bin, "getwindowgeometry", "--shell", window_id],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if res.returncode != 0:
        raise CaseFailed(f"x11-window-geometry-unavailable: wid={window_id} rc={res.returncode}")
    geom: dict[str, str] = {}
    for line in decode_stdout(res).splitlines():
        key, sep, val = line.partition("=")
        if sep:
            geom[key.strip()] = val.strip()
    try:
        parsed = {
            "x": int(geom["X"]),
            "y": int(geom["Y"]),
            "width": int(geom["WIDTH"]),
            "height": int(geom["HEIGHT"]),
        }
    except (KeyError, ValueError) as exc:
        raise CaseFailed("x11-window-geometry-malformed") from exc
    if parsed["width"] <= 0 or parsed["height"] <= 0:
        raise CaseFailed(f"x11-window-geometry-nonpositive: {parsed}")
    return parsed


def _find_owned_window(
    app: InstalledApp,
    env: dict[str, str],
    xdotool_bin: str,
    *,
    timeout: float = 10.0,
) -> tuple[str, dict[str, int]]:
    root_pid = app.process.pid if app.process is not None else None
    pids = [root_pid] if isinstance(root_pid, int) and root_pid > 1 else []
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        candidates, pinned, owned_pids = find_x11_window_ids(
            env, xdotool_bin, pids=pids, descendants_fn=descendant_pids
        )
        for wid in candidates:
            if x11_window_ownership_status(env, wid, pinned, owned_pids) != "owned":
                continue
            try:
                geom = _window_geometry(env, xdotool_bin, wid)
            except CaseFailed:
                continue
            if geom["width"] >= 400 and geom["height"] >= 300:
                return wid, geom
        time.sleep(0.15)
    raise CaseFailed("installed-app-x11-window-not-found")


def _choose_target_geometry(
    initial: dict[str, int], screen_w: int, screen_h: int
) -> tuple[int, int, int, int]:
    tw = min(960, max(MIN_WINDOW_WIDTH + 40, screen_w - 220))
    th = min(640, max(MIN_WINDOW_HEIGHT + 40, screen_h - 180))
    if abs(tw - initial["width"]) < 60:
        alt_w = min(840, max(MIN_WINDOW_WIDTH + 20, screen_w - 300))
        if abs(alt_w - initial["width"]) >= 40:
            tw = alt_w
    if abs(th - initial["height"]) < 60:
        alt_h = min(560, max(MIN_WINDOW_HEIGHT + 20, screen_h - 240))
        if abs(alt_h - initial["height"]) >= 40:
            th = alt_h
    max_x = max(0, screen_w - tw - 20)
    max_y = max(0, screen_h - th - 20)
    tx = min(140, max_x)
    ty = min(110, max_y)
    if abs(tx - initial["x"]) < 40 and max_x >= 200:
        tx = min(220, max_x)
    if abs(ty - initial["y"]) < 40 and max_y >= 170:
        ty = min(180, max_y)
    return tx, ty, tw, th


def _move_and_resize(
    env: dict[str, str],
    xdotool_bin: str,
    window_id: str,
    tx: int,
    ty: int,
    tw: int,
    th: int,
) -> dict[str, int]:
    for args in (
        [xdotool_bin, "windowsize", "--sync", window_id, str(tw), str(th)],
        [xdotool_bin, "windowmove", "--sync", window_id, str(tx), str(ty)],
    ):
        res = subprocess.run(
            args,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
        if res.returncode != 0:
            raise CaseFailed(f"x11-window-manipulation-failed: {' '.join(args)} rc={res.returncode}")
    time.sleep(0.35)
    return _window_geometry(env, xdotool_bin, window_id)


def _geometry_revision(path: Path) -> tuple[int, int] | None:
    try:
        info = path.stat()
    except FileNotFoundError:
        return None
    return info.st_ino, info.st_mtime_ns


def _wait_for_persisted_geometry(path: Path, previous: tuple[int, int] | None, *, timeout: float = 4.0) -> dict:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if _geometry_revision(path) != previous:
            data = _read_geometry_file(path)
            if data is not None and data["width"] > 0 and data["height"] > 0:
                return data
        time.sleep(0.15)
    raise CaseFailed("window-geometry-file-did-not-update-after-move")


def _geometry_matches(actual: dict[str, int], expected: dict[str, int]) -> bool:
    # Both samples are X11 window rectangles under the same display configuration.
    return all(abs(actual[key] - expected[key]) <= 4 for key in ("x", "y", "width", "height"))


def _geometry_on_screen(actual: dict[str, int], screen_w: int, screen_h: int) -> bool:
    return (
        0 <= actual["x"] < screen_w
        and 0 <= actual["y"] < screen_h
        and actual["width"] >= MIN_WINDOW_WIDTH
        and actual["height"] >= MIN_WINDOW_HEIGHT
        and actual["x"] + actual["width"] <= screen_w + WIDTH_TOLERANCE_PX
        and actual["y"] + actual["height"] <= screen_h + HEIGHT_TOLERANCE_PX
    )


def execute_geometry_recovery(binding: dict, root: Path) -> dict:
    """Exercise move/resize geometry persistence and off-screen clamping recovery across restarts."""
    require_owned_guest(binding)
    xdotool_bin = shutil.which("xdotool")
    if not xdotool_bin:
        return retain(
            binding,
            "windowing",
            "geometry-recovery",
            root,
            "unverified",
            {"reason": "xdotool-unavailable"},
        )

    geom_path = _config_dir() / GEOMETRY_FILE_NAME
    prior_bytes = geom_path.read_bytes() if geom_path.is_file() and not geom_path.is_symlink() else None
    observations: dict = {}
    streams: dict[str, bytes] = {}
    status = "failed"

    try:
        geom_path.unlink(missing_ok=True)

        # Phase 1: Launch, move & resize, verify persisted window-geometry.json.
        with InstalledApp(binding) as app1:
            observations["launch1_window"] = interactive_window(app1)
            health1 = app1.request("GET", "/health")
            observations["launch1_health"] = health1.get("status")
            if health1.get("status") != 200:
                raise CaseFailed("geometry-recovery-launch1-engine-unhealthy")
            env = session_environment(app1.observations["session"])
            dismiss_gnome_shell_overview(env)
            screen_w, screen_h = _display_geometry(env, xdotool_bin)
            observations["display_geometry"] = {"width": screen_w, "height": screen_h}
            wid1, geom_initial = _find_owned_window(app1, env, xdotool_bin)
            observations["launch1_wid"] = wid1
            observations["geometry_initial"] = geom_initial
            tx, ty, tw, th = _choose_target_geometry(geom_initial, screen_w, screen_h)
            observations["geometry_target"] = {"x": tx, "y": ty, "width": tw, "height": th}
            previous = _geometry_revision(geom_path)
            geom_moved = _move_and_resize(env, xdotool_bin, wid1, tx, ty, tw, th)
            observations["geometry_moved"] = geom_moved
            if _geometry_matches(geom_moved, geom_initial) or not _geometry_matches(geom_moved, observations["geometry_target"]):
                raise CaseFailed("installed window did not take the requested X11 bounds")
            # The persisted GTK content dimensions exclude decorations and may be logical pixels.
            persisted = _wait_for_persisted_geometry(geom_path, previous)
            observations["persisted_after_move"] = persisted
        streams.update({f"launch1-{k}": v for k, v in app1.streams().items()})
        if not app1.observations.get("capture_complete") or app1.observations.get("output_limit"):
            raise CaseFailed("geometry-recovery-launch1-capture-incomplete")

        # Phase 2: Restart on the same profile and verify restored geometry.
        with InstalledApp(binding) as app2:
            observations["launch2_window"] = interactive_window(app2)
            health2 = app2.request("GET", "/health")
            observations["launch2_health"] = health2.get("status")
            if health2.get("status") != 200:
                raise CaseFailed("geometry-recovery-launch2-engine-unhealthy")
            env2 = session_environment(app2.observations["session"])
            dismiss_gnome_shell_overview(env2)
            wid2, geom_restored = _find_owned_window(app2, env2, xdotool_bin)
            observations["launch2_wid"] = wid2
            observations["geometry_restored"] = geom_restored
            restored_ok = _geometry_matches(geom_restored, geom_moved)
            observations["restored_matches_moved"] = restored_ok
        streams.update({f"launch2-{k}": v for k, v in app2.streams().items()})
        if not app2.observations.get("capture_complete") or app2.observations.get("output_limit"):
            raise CaseFailed("geometry-recovery-launch2-capture-incomplete")
        if not restored_ok:
            raise CaseFailed("window-geometry-not-restored-after-restart")

        # Phase 3: Persist off-screen coordinates (disconnected monitor) and verify on-screen clamping.
        offscreen = {"version": 1, "x": 9999.0, "y": 9999.0, "width": float(tw), "height": float(th)}
        geom_path.parent.mkdir(parents=True, exist_ok=True)
        geom_path.write_text(json.dumps(offscreen, indent=2) + "\n", encoding="utf-8")
        observations["offscreen_seeded"] = offscreen

        with InstalledApp(binding) as app3:
            observations["launch3_window"] = interactive_window(app3)
            health3 = app3.request("GET", "/health")
            observations["launch3_health"] = health3.get("status")
            if health3.get("status") != 200:
                raise CaseFailed("geometry-recovery-launch3-engine-unhealthy")
            env3 = session_environment(app3.observations["session"])
            dismiss_gnome_shell_overview(env3)
            wid3, geom_clamped = _find_owned_window(app3, env3, xdotool_bin)
            observations["launch3_wid"] = wid3
            observations["geometry_clamped"] = geom_clamped
            clamped_ok = _geometry_on_screen(geom_clamped, screen_w, screen_h)
            observations["clamped_on_screen"] = clamped_ok
        streams.update({f"launch3-{k}": v for k, v in app3.streams().items()})
        if not app3.observations.get("capture_complete") or app3.observations.get("output_limit"):
            raise CaseFailed("geometry-recovery-launch3-capture-incomplete")
        if not clamped_ok:
            raise CaseFailed("offscreen-window-geometry-not-clamped-on-restart")

        observations["sub_assertions"] = {
            "move_resize_persisted": {"status": "passed"},
            "restart_geometry_restored": {"status": "passed"},
            "offscreen_geometry_clamped": {"status": "passed"},
        }
        status = "passed"
    except CaseUnavailable as error:
        observations["reason"] = str(error)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"] = type(error).__name__
        observations["reason"] = str(error)
        status = "failed"
    finally:
        if prior_bytes is not None:
            geom_path.parent.mkdir(parents=True, exist_ok=True)
            geom_path.write_bytes(prior_bytes)
        else:
            geom_path.unlink(missing_ok=True)

    return retain(binding, "windowing", "geometry-recovery", root, status, observations, streams)
