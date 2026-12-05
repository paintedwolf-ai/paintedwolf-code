"""Native X11 installed desktop drivers with real installed-product outcomes."""
from __future__ import annotations

from pathlib import Path
import re
import shutil
import subprocess

from .app import InstalledApp, process_identity, session_environment
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

_SUBPROCESS_TIMEOUT = 15
_GEOMETRY_TOLERANCE_PX = 64

X11_CASES = {
    ("windowing", "geometry-recovery"),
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


def _run_tool(command: list[str], env: dict[str, str]) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(
            command,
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


def _descendant_pids(root_pid: int) -> list[int]:
    """Return [root_pid, ...descendants] in BFS order by reading /proc/<pid>/stat."""
    children_by_parent: dict[int, list[int]] = {}
    proc_root = Path("/proc")
    if proc_root.is_dir():
        for entry in proc_root.iterdir():
            if not entry.name.isdigit():
                continue
            pid = int(entry.name)
            try:
                ident = process_identity(pid)
            except (OSError, ValueError):
                continue
            children_by_parent.setdefault(ident["parent_pid"], []).append(pid)
    ordered: list[int] = []
    queue = [root_pid]
    seen = {root_pid}
    while queue and len(ordered) < 256:
        current = queue.pop(0)
        ordered.append(current)
        for child in sorted(children_by_parent.get(current, ())):
            if child not in seen:
                seen.add(child)
                queue.append(child)
    return ordered


def _find_app_window_id(xdotool: str, env: dict[str, str], app: InstalledApp) -> str:
    launch = app.observations.get("launch_identity") or {}
    root_pid = launch.get("pid")
    if type(root_pid) is not int or root_pid <= 1:
        raise CaseUnavailable("installed-desktop-pid-unavailable-for-x11-window-lookup")
    # pw-launch spawns sealed descendants (pw-launch -> pw-launch-entry -> painted-wolf-code);
    # search all live process-tree PIDs rooted at launch_identity["pid"].
    for candidate_pid in _descendant_pids(root_pid):
        proc = _run_tool([xdotool, "search", "--onlyvisible", "--pid", str(candidate_pid)], env)
        window_ids = [
            line.strip()
            for line in proc.stdout.decode("utf-8", errors="replace").splitlines()
            if re.fullmatch(r"[0-9]+", line.strip())
        ]
        if proc.returncode == 0 and window_ids:
            return window_ids[0]
    raise CaseUnavailable("installed-desktop-x11-window-not-found")


def _parse_geometry(raw: str) -> dict[str, int]:
    values: dict[str, int] = {}
    for line in raw.splitlines():
        match = re.fullmatch(r"(WINDOW|X|Y|WIDTH|HEIGHT|SCREEN)=([0-9-]+)", line.strip())
        if match:
            values[match.group(1)] = int(match.group(2))
    if not {"X", "Y", "WIDTH", "HEIGHT"} <= values.keys():
        raise CaseFailed("x11 getwindowgeometry returned incomplete geometry fields")
    return {key.lower(): values[key] for key in ("X", "Y", "WIDTH", "HEIGHT")}


def _dimensions_match(actual: dict[str, int], expected_w: int, expected_h: int) -> bool:
    return (
        abs(actual["width"] - expected_w) <= _GEOMETRY_TOLERANCE_PX
        and abs(actual["height"] - expected_h) <= _GEOMETRY_TOLERANCE_PX
    )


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
            # Pick target dimensions distinctly separated from initial (> tolerance) so restoration is unambiguous.
            target_width = 960 if abs(initial["width"] - 960) > _GEOMETRY_TOLERANCE_PX * 2 else 1120
            target_height = 680 if abs(initial["height"] - 680) > _GEOMETRY_TOLERANCE_PX * 2 else 820
            move_proc = _run_tool([xdotool, "windowmove", "--sync", wid, "80", "60"], env)
            size_proc = _run_tool([xdotool, "windowsize", "--sync", wid, str(target_width), str(target_height)], env)
            if move_proc.returncode != 0 or size_proc.returncode != 0:
                raise CaseFailed("x11 windowmove/windowsize failed")
            resized_proc = _run_tool([xdotool, "getwindowgeometry", "--shell", wid], env)
            if resized_proc.returncode != 0:
                raise CaseFailed("x11 post-resize getwindowgeometry failed")
            resized = _parse_geometry(resized_proc.stdout.decode("utf-8", errors="replace"))
            if not _dimensions_match(resized, target_width, target_height):
                raise CaseFailed(
                    f"installed window ignored resize (expected ~{target_width}x{target_height}, got {resized['width']}x{resized['height']})"
                )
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
            if not _dimensions_match(restarted, resized["width"], resized["height"]):
                raise CaseFailed(
                    f"restarted installed window did not restore resized geometry "
                    f"(expected ~{resized['width']}x{resized['height']}, got {restarted['width']}x{restarted['height']})"
                )
    finally:
        second_app.stop()
    if not second_app.observations.get("capture_complete") or second_app.observations.get("output_limit"):
        raise CaseFailed("restarted desktop session capture was incomplete during geometry recovery")

    return (
        {
            "driver": "x11-window-geometry-recovery",
            "before": before_state,
            "initial_geometry": initial,
            "target_geometry": {"width": target_width, "height": target_height},
            "resized_geometry": resized,
            "restarted_geometry": restarted,
            "restored_within_tolerance_px": _GEOMETRY_TOLERANCE_PX,
            "after": after_state,
            "first_desktop": first_app.observations,
            "second_desktop": second_app.observations,
        },
        second_app.streams(),
    )


def execute_x11_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) not in X11_CASES:
        return retain(binding, capability, case, root, "unverified",
                      {"reason": "native-desktop-interaction-driver-required"})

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
