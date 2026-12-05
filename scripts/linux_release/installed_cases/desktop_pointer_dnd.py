"""Real installed-product driver for input/pointer-and-drag-drop (Decisions 080/081/083)."""
from __future__ import annotations

import os
from pathlib import Path
import secrets
import shutil
import subprocess
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .records import CaseFailed, CaseUnavailable, retain

CAPABILITY = "input"
CASE = "pointer-and-drag-drop"

_ONBOARDING_LAYOUT_LABELS = ("Files and chat", "Chat only")
_ONBOARDING_SKIP_LABELS = (
    "Skip",
    "Skip for now",
    "Continue without a local model",
    "Continue without configuring a model",
)
_ONBOARDING_ADVANCE_LABELS = ("Continue", "Get started")


def _descendant_pids(root_pids: list[int], proc_root: Path = Path("/proc")) -> list[int]:
    children: dict[int, list[int]] = {}
    try:
        entries = list(proc_root.iterdir())
    except OSError:
        entries = []
    for entry in entries:
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / "stat").read_text(encoding="utf-8", errors="replace")
            rparen = stat.rfind(")")
            if rparen < 0:
                continue
            fields = stat[rparen + 2 :].split()
            if len(fields) < 2:
                continue
            children.setdefault(int(fields[1]), []).append(int(entry.name))
        except (OSError, ValueError):
            continue
    ordered: list[int] = []
    seen: set[int] = set()
    queue = [pid for pid in root_pids if isinstance(pid, int) and pid > 0]
    while queue:
        pid = queue.pop(0)
        if pid in seen:
            continue
        seen.add(pid)
        ordered.append(pid)
        for child in sorted(children.get(pid, ())):
            if child not in seen:
                queue.append(child)
    return ordered


def _find_x11_window_id(env: dict[str, str], xdotool_bin: str, pids: list[int]) -> str | None:
    for pid in _descendant_pids(pids):
        result = subprocess.run(
            [xdotool_bin, "search", "--onlyvisible", "--pid", str(pid)],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=env,
            timeout=5,
            check=False,
        )
        if result.returncode == 0:
            for line in result.stdout.decode("utf-8", errors="replace").splitlines():
                wid = line.strip()
                if wid:
                    return wid
    return None


def _activate_window(env: dict[str, str], xdotool_bin: str, target_wid: str) -> None:
    act = subprocess.run(
        [xdotool_bin, "windowactivate", "--sync", target_wid],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if act.returncode != 0:
        subprocess.run(
            [xdotool_bin, "windowfocus", "--sync", target_wid],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )


def _pointer_click_and_type(
    x: int,
    y: int,
    marker: str,
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
) -> str | None:
    target_wid = window_id
    if not target_wid and pids:
        target_wid = _find_x11_window_id(env, xdotool_bin, pids)
    if target_wid:
        _activate_window(env, xdotool_bin, target_wid)
    click_res = subprocess.run(
        [xdotool_bin, "mousemove", str(x), str(y), "sleep", "0.05", "click", "1"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
    if click_res.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-pointer-click-failed: rc={click_res.returncode} "
            f"stderr={click_res.stderr[:200]!r}"
        )
    type_res = subprocess.run(
        [xdotool_bin, "type", "--clearmodifiers", "--delay", "10", marker],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=15,
        check=False,
    )
    if type_res.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-type-after-click-failed: rc={type_res.returncode} "
            f"stderr={type_res.stderr[:200]!r}"
        )
    return target_wid


def _pointer_drag_and_wheel(
    x1: int,
    x2: int,
    y: int,
    env: dict[str, str],
    xdotool_bin: str,
) -> None:
    drag_res = subprocess.run(
        [
            xdotool_bin,
            "mousemove", str(x1), str(y),
            "mousedown", "1",
            "sleep", "0.05",
            "mousemove", str(x2), str(y),
            "sleep", "0.05",
            "mouseup", "1",
            "click", "5",
            "click", "4",
        ],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
    if drag_res.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-drag-wheel-failed: rc={drag_res.returncode} "
            f"stderr={drag_res.stderr[:200]!r}"
        )


def _invoke_named_control(ui: DesktopUI, labels: tuple[str, ...], timeout: float = 2.0) -> str | None:
    deadline = time.monotonic() + timeout
    try:
        for _, window in ui.windows(deadline):
            for node in ui.descendants(window, deadline):
                if not ui.visible(node):
                    continue
                name = (node.name or "").strip()
                if not name:
                    continue
                for label in labels:
                    if name == label or name.startswith(label):
                        try:
                            action = node.queryAction()
                            if action.nActions > 0 and action.doAction(0) is True:
                                return label
                        except Exception:
                            pass
                        try:
                            ui.click(label)
                            return label
                        except CaseUnavailable:
                            continue
    except Exception:
        return None
    return None


def _dismiss_onboarding_if_present(ui: DesktopUI) -> list[str]:
    clicked: list[str] = []
    layout = _invoke_named_control(ui, _ONBOARDING_LAYOUT_LABELS, timeout=2.0)
    if layout:
        clicked.append(layout)
        time.sleep(0.3)
        cont = _invoke_named_control(ui, ("Continue",), timeout=3.0)
        if cont:
            clicked.append(cont)
            time.sleep(0.5)
    for step_labels in (_ONBOARDING_SKIP_LABELS, _ONBOARDING_ADVANCE_LABELS):
        chosen = _invoke_named_control(ui, step_labels, timeout=2.0)
        if chosen:
            clicked.append(chosen)
            time.sleep(0.4)
    return clicked


def _find_installed_composer(ui: DesktopUI, timeout: float = 10.0):
    deadline = time.monotonic() + timeout
    editable_roles = {
        int(ui.api.ROLE_ENTRY),
        int(ui.api.ROLE_TEXT),
        int(ui.api.ROLE_DOCUMENT_TEXT),
        int(ui.api.ROLE_PARAGRAPH),
    }
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        try:
            candidates = []
            for identity, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if not ui.visible(node):
                        continue
                    if not node.getState().contains(ui.api.STATE_EDITABLE):
                        continue
                    if int(node.getRole()) in editable_roles:
                        candidates.append((identity, node))
            if candidates:
                for identity, node in candidates:
                    name = (node.name or "").lower()
                    if "search" not in name and "filter" not in name:
                        return identity, node
                return candidates[0]
        except CaseUnavailable:
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-app-composer-inventory-unavailable") from None
        time.sleep(0.1)
    raise CaseUnavailable("installed-app-composer-control-not-found")


def _composer_bounds(ui: DesktopUI, composer) -> tuple[int, int, int, int]:
    comp = composer.queryComponent()
    coord_type = getattr(ui.api, "DESKTOP_COORDS", 0)
    ext = comp.getExtents(coord_type)
    if ext.width <= 0 or ext.height <= 0:
        raise CaseFailed(
            f"installed app composer reported non-positive extents: {ext.width}x{ext.height}"
        )
    return int(ext.x), int(ext.y), int(ext.width), int(ext.height)


def _read_atspi_text(node) -> str:
    text_iface = node.queryText()
    length = text_iface.characterCount
    if type(length) is not int or length < 0:
        raise CaseFailed("installed app composer returned invalid AT-SPI text length")
    if length == 0:
        return ""
    return text_iface.getText(0, min(length, 65536))


def execute_pointer_and_drag_drop(binding: dict, root: Path) -> dict:
    """Drive real X11 pointer click, drag, and wheel against the installed desktop app."""
    xdotool_bin = shutil.which("xdotool")
    if not xdotool_bin:
        return retain(
            binding,
            CAPABILITY,
            CASE,
            root,
            "unverified",
            {
                "reason": "installed-desktop-pointer-tools-unavailable",
                "xdotool_present": False,
            },
        )

    marker = f"pw-ptr-{secrets.token_hex(4)}"
    observations: dict = {"pointer_marker_length": len(marker)}
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            health = app.request("GET", "/health")
            observations["engine_health"] = health["status"]
            if health["status"] != 200:
                raise CaseFailed(f"installed app engine /health returned {health['status']}")

            session = app.observations.get("session", {})
            if isinstance(session, dict) and session.get("Type") == "wayland":
                raise CaseUnavailable("x11-pointer-driver-requires-x11-session")

            env = dict(os.environ)
            env.update(session_environment(session))
            env["LC_ALL"] = "C"

            with DesktopUI(app) as ui:
                observations["onboarding_dismissed"] = _dismiss_onboarding_if_present(ui)
                identity, composer = _find_installed_composer(ui)
                observations["composer"] = {
                    "pid": identity.get("pid"),
                    "role": int(composer.getRole()),
                    "name": composer.name or "",
                }
                x, y, width, height = _composer_bounds(ui, composer)
                cx, cy = x + width // 2, y + height // 2
                observations["composer_bounds"] = {
                    "x": x, "y": y, "width": width, "height": height,
                }

                candidate_pids = [
                    pid
                    for pid in (identity.get("pid"), getattr(app.process, "pid", None))
                    if isinstance(pid, int) and pid > 0
                ]
                observations["target_window_id"] = _pointer_click_and_type(
                    cx,
                    cy,
                    marker,
                    env,
                    xdotool_bin,
                    window_id=identity.get("window_id"),
                    pids=candidate_pids,
                )

                observed_text = ""
                marker_observed = False
                deadline = time.monotonic() + 5.0
                while time.monotonic() < deadline:
                    observed_text = _read_atspi_text(composer)
                    if marker in observed_text:
                        marker_observed = True
                        break
                    time.sleep(0.1)

                observations["composer_text_length"] = len(observed_text)
                observations["pointer_click_marker_observed"] = marker_observed
                if not marker_observed:
                    raise CaseFailed(
                        "installed app composer did not receive focus/input after X11 pointer click"
                    )

                drag_x1 = x + max(4, width // 4)
                drag_x2 = x + max(8, (width * 3) // 4)
                _pointer_drag_and_wheel(drag_x1, drag_x2, cy, env, xdotool_bin)
                observations["pointer_drag_and_wheel"] = {
                    "x1": drag_x1, "x2": drag_x2, "y": cy, "completed": True,
                }

            post_health = app.request("GET", "/health")
            observations["engine_health_after"] = post_health["status"]
            if post_health["status"] != 200:
                raise CaseFailed(
                    f"installed app engine unhealthy after pointer/drag: {post_health['status']}"
                )

            observations["sub_assertions"] = {
                "pointer_click_focus_and_input": {"status": "passed"},
                "pointer_drag_and_wheel_stability": {"status": "passed"},
                "external_xdnd_file_drop": {
                    "status": "unverified",
                    "reason": "xdnd-external-drop-source-protocol-client-required",
                },
            }
            raise CaseUnavailable("xdnd-external-drop-source-protocol-client-required")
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

    if status != "failed" and app.process is not None and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(
        binding,
        CAPABILITY,
        CASE,
        root,
        status,
        observations,
        app.streams(),
    )
