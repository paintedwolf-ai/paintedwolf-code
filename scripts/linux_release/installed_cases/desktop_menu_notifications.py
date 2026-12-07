"""Real installed-product drivers for input/app-menu-and-shortcuts and notifications/delivery-and-replacement."""
from __future__ import annotations

import os
from pathlib import Path
import shutil
import subprocess
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .records import CaseFailed, CaseUnavailable, retain
from .x11 import ownership as _x11_ownership

MENU_AND_NOTIFICATION_CASES = frozenset({
    ("input", "app-menu-and-shortcuts"),
    ("notifications", "delivery-and-replacement"),
})

_MENU_TRIGGER_NAMES = ("App menu", "Application menu", "Menu")


def _descendant_pids(root_pids: list[int], proc_root: Path = Path("/proc")) -> list[int]:
    return _x11_ownership.descendant_pids(root_pids, proc_root=proc_root)


def _x11_window_local_client_pid(env: dict[str, str], wid: str) -> int | None:
    return _x11_ownership.x11_window_local_client_pid(env, wid, run=subprocess.run)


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


def _is_x11_session(session: dict | None, env: dict[str, str]) -> bool:
    """Return True only when the active graphical session is genuinely X11.

    Prevents a stale DISPLAY (e.g. XWayland or inherited host DISPLAY) from
    authorizing xdotool pointer or keyboard input on a Wayland session.
    """
    session_dict = session if isinstance(session, dict) else {}
    session_type = str(
        session_dict.get("Type") or session_dict.get("type") or env.get("XDG_SESSION_TYPE") or ""
    ).strip().lower()
    if session_type:
        return session_type == "x11" and bool(str(env.get("DISPLAY") or "").strip())
    if str(env.get("WAYLAND_DISPLAY") or "").strip():
        return False
    return bool(str(env.get("DISPLAY") or "").strip())


def _normalize_x11_window_id(raw: str | None) -> int | None:
    if not raw:
        return None
    stripped = raw.strip()
    if not stripped:
        return None
    token = stripped.splitlines()[0].strip()
    if not token:
        return None
    try:
        wid = int(token, 0)
    except ValueError:
        return None
    return wid if wid > 0 else None


def _active_x11_window_id(env: dict[str, str], xdotool_bin: str) -> str | None:
    for query in ("getactivewindow", "getwindowfocus"):
        result = subprocess.run(
            [xdotool_bin, query],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=env,
            timeout=5,
            check=False,
        )
        if result.returncode == 0:
            raw = result.stdout.decode("utf-8", errors="replace").strip()
            if _normalize_x11_window_id(raw) is not None:
                return raw.splitlines()[0].strip()
    return None


def _require_active_x11_window(env: dict[str, str], xdotool_bin: str, target_wid: str | None) -> None:
    target_wid_int = _normalize_x11_window_id(target_wid)
    active_wid_int = _normalize_x11_window_id(_active_x11_window_id(env, xdotool_bin))
    if target_wid_int is None or active_wid_int != target_wid_int:
        raise CaseUnavailable("installed-app-x11-window-not-active")


def _focused_x11_window_id(env: dict[str, str], xdotool_bin: str) -> str | None:
    try:
        result = subprocess.run(
            [xdotool_bin, "getwindowfocus"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=env,
            timeout=5,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if result.returncode == 0:
        raw = result.stdout.decode("utf-8", errors="replace").strip()
        if _normalize_x11_window_id(raw) is not None:
            return raw.splitlines()[0].strip()
    return None


def _require_focused_x11_window(env: dict[str, str], xdotool_bin: str, target_wid: str | None) -> None:
    target_wid_int = _normalize_x11_window_id(target_wid)
    focused_wid_int = _normalize_x11_window_id(_focused_x11_window_id(env, xdotool_bin))
    if target_wid_int is None or focused_wid_int != target_wid_int:
        raise CaseUnavailable("installed-app-x11-window-not-focused")


def _require_owned_x11_window(
    env: dict[str, str],
    target_wid_int: int,
    *,
    pinned: bool,
    pids: list[int] | None = None,
) -> None:
    owned_pids = set(_descendant_pids(pids)) if pids else set()
    pinned_wids = {str(target_wid_int)} if pinned else set()
    status = _x11_ownership.x11_window_ownership_status(
        env,
        str(target_wid_int),
        pinned_wids,
        owned_pids,
        local_pid_fn=_x11_window_local_client_pid,
    )
    if status == "owned":
        return
    if status == "xres-unavailable":
        raise CaseUnavailable("installed-app-x11-xres-unavailable")
    raise CaseUnavailable("installed-app-x11-window-not-owned")


def _focus_x11_window(env: dict[str, str], xdotool_bin: str, target_wid: str) -> None:
    try:
        foc = subprocess.run(
            [xdotool_bin, "windowfocus", "--sync", target_wid],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise CaseUnavailable(f"installed-app-x11-window-focus-failed: {type(exc).__name__}") from None
    if foc.returncode != 0:
        raise CaseUnavailable(f"installed-app-x11-window-focus-failed: rc={foc.returncode}")


def _verify_point_in_x11_window(
    env: dict[str, str],
    xdotool_bin: str,
    window_id: str,
    point: tuple[int, int],
) -> None:
    geo = subprocess.run(
        [xdotool_bin, "getwindowgeometry", "--shell", window_id],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if geo.returncode != 0:
        raise CaseUnavailable(f"installed-app-x11-window-geometry-unavailable: rc={geo.returncode}")
    parsed: dict[str, int] = {}
    for line in geo.stdout.decode("utf-8", errors="replace").splitlines():
        if "=" not in line:
            continue
        key, value = line.split("=", 1)
        key = key.strip().upper()
        if key in {"X", "Y", "WIDTH", "HEIGHT"}:
            try:
                parsed[key] = int(value.strip())
            except ValueError:
                raise CaseUnavailable("installed-app-x11-window-geometry-invalid") from None
    if not {"X", "Y", "WIDTH", "HEIGHT"}.issubset(parsed):
        raise CaseUnavailable("installed-app-x11-window-geometry-invalid")
    win_x, win_y = parsed["X"], parsed["Y"]
    win_w, win_h = parsed["WIDTH"], parsed["HEIGHT"]
    if win_w <= 0 or win_h <= 0:
        raise CaseUnavailable("installed-app-x11-window-geometry-invalid")
    cx, cy = point
    if not (win_x <= cx < win_x + win_w and win_y <= cy < win_y + win_h):
        raise CaseUnavailable("installed-app-menu-geometry-outside-window")


def _activate_x11_window(
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
) -> str:
    target_wid = window_id
    if not target_wid and pids:
        target_wid = _find_x11_window_id(env, xdotool_bin, pids)
    target_wid_int = _normalize_x11_window_id(target_wid)
    if not target_wid or target_wid_int is None:
        raise CaseUnavailable("installed-app-x11-window-unavailable")
    _require_owned_x11_window(env, target_wid_int, pinned=bool(window_id), pids=pids)
    _x11_ownership.dismiss_gnome_shell_overview(env, run=subprocess.run)
    try:
        act = subprocess.run(
            [xdotool_bin, "windowactivate", "--sync", target_wid],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )
        act_rc = act.returncode
    except (OSError, subprocess.SubprocessError):
        act_rc = -1
    active_wid = _active_x11_window_id(env, xdotool_bin)
    focused_wid = _focused_x11_window_id(env, xdotool_bin)
    needs_focus_fallback = (
        act_rc != 0
        or _normalize_x11_window_id(active_wid) != target_wid_int
        or _normalize_x11_window_id(focused_wid) != target_wid_int
    )
    if needs_focus_fallback:
        try:
            _focus_x11_window(env, xdotool_bin, target_wid)
        except CaseUnavailable as exc:
            if act_rc != 0:
                raise CaseUnavailable(
                    f"installed-app-x11-window-activation-failed: activate_rc={act_rc} {exc}"
                ) from None
            raise
    _require_active_x11_window(env, xdotool_bin, target_wid)
    _require_focused_x11_window(env, xdotool_bin, target_wid)
    return target_wid


def _send_window_key(
    env: dict[str, str],
    xdotool_bin: str,
    keyspec: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
    activate: bool = True,
) -> str:
    target_wid = (
        _activate_x11_window(env, xdotool_bin, window_id=window_id, pids=pids)
        if activate
        else (window_id or (_find_x11_window_id(env, xdotool_bin, pids) if pids else None))
    )
    target_wid_int = _normalize_x11_window_id(target_wid)
    if not target_wid or target_wid_int is None:
        raise CaseUnavailable("installed-app-x11-window-unavailable")
    if not activate:
        _require_owned_x11_window(env, target_wid_int, pinned=bool(window_id), pids=pids)
    _require_active_x11_window(env, xdotool_bin, target_wid)
    _focus_x11_window(env, xdotool_bin, target_wid)
    _require_focused_x11_window(env, xdotool_bin, target_wid)
    result = subprocess.run(
        [xdotool_bin, "key", "--clearmodifiers", keyspec],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
    if result.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-key-failed: key={keyspec} rc={result.returncode} stderr={result.stderr[:200]!r}"
        )
    return target_wid


def _find_app_menu_control(ui: DesktopUI, timeout: float = 10.0):
    deadline = time.monotonic() + timeout
    trigger_roles = {
        int(ui.api.ROLE_COMBO_BOX),
        int(ui.api.ROLE_PUSH_BUTTON),
        int(ui.api.ROLE_MENU),
        int(ui.api.ROLE_TOGGLE_BUTTON),
    }
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        try:
            for identity, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if not ui.visible(node):
                        continue
                    if int(node.getRole()) in trigger_roles and (node.name or "").strip() in _MENU_TRIGGER_NAMES:
                        return identity, node
        except CaseUnavailable:
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-app-menu-inventory-unavailable") from None
        time.sleep(0.1)
    raise CaseUnavailable("installed-app-menu-control-not-found")


def _control_center(ui: DesktopUI, node) -> tuple[int, int] | None:
    coords = getattr(ui.api, "DESKTOP_COORDS", 0)
    try:
        ext = node.queryComponent().getExtents(coords)
    except Exception:
        return None
    if getattr(ext, "width", 0) <= 0 or getattr(ext, "height", 0) <= 0:
        return None
    return int(ext.x) + max(int(ext.width) // 2, 1), int(ext.y) + max(int(ext.height) // 2, 1)


def _click_x11_point(
    env: dict[str, str],
    xdotool_bin: str,
    point: tuple[int, int],
    *,
    window_id: str | None = None,
    session: dict | None = None,
) -> bool:
    if not _is_x11_session(session, env):
        return False
    if not window_id or _normalize_x11_window_id(window_id) is None:
        return False
    try:
        _require_active_x11_window(env, xdotool_bin, window_id)
        _verify_point_in_x11_window(env, xdotool_bin, window_id, point)
    except CaseUnavailable:
        return False
    cx, cy = point
    result = subprocess.run(
        [xdotool_bin, "mousemove", str(cx), str(cy), "click", "1"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    return result.returncode == 0


def _visible_menu_items(ui: DesktopUI, deadline: float) -> list[str]:
    menu_roles = {
        int(ui.api.ROLE_MENU_ITEM),
        int(ui.api.ROLE_CHECK_MENU_ITEM),
        int(ui.api.ROLE_RADIO_MENU_ITEM),
    }
    items: list[str] = []
    for _, window in ui.windows(deadline):
        for node in ui.descendants(window, deadline):
            if int(node.getRole()) in menu_roles and ui.visible(node):
                label = (node.name or "").strip()
                if label:
                    items.append(label)
    return items


def _focus_first_visible_menu_item(ui: DesktopUI, deadline: float) -> bool:
    """Best-effort AT-SPI focus on an open menu item so Escape reaches the menu DOM."""
    menu_roles = {
        int(ui.api.ROLE_MENU_ITEM),
        int(ui.api.ROLE_CHECK_MENU_ITEM),
        int(ui.api.ROLE_RADIO_MENU_ITEM),
    }
    for _, window in ui.windows(deadline):
        for node in ui.descendants(window, deadline):
            if int(node.getRole()) in menu_roles and ui.visible(node):
                try:
                    comp = node.queryComponent()
                    if comp is not None and comp.grabFocus():
                        return True
                except Exception:
                    return False
    return False


def _is_session_locked(env: dict[str, str], session: dict) -> bool:
    """Return True when systemd-logind or GNOME ScreenSaver reports a locked session."""
    session_id = str(session.get("id") or "").strip()
    loginctl_bin = shutil.which("loginctl")
    if session_id and loginctl_bin:
        res = subprocess.run(
            [loginctl_bin, "show-session", session_id, "-p", "LockedHint", "--value"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=env,
            timeout=5,
            check=False,
        )
        if res.returncode == 0 and res.stdout.decode("utf-8", errors="replace").strip().lower() == "yes":
            return True
    gdbus_bin = shutil.which("gdbus")
    if gdbus_bin:
        res = subprocess.run(
            [
                gdbus_bin,
                "call",
                "--session",
                "--dest",
                "org.gnome.ScreenSaver",
                "--object-path",
                "/org/gnome/ScreenSaver",
                "--method",
                "org.gnome.ScreenSaver.GetActive",
            ],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=env,
            timeout=5,
            check=False,
        )
        if res.returncode == 0 and "true" in res.stdout.decode("utf-8", errors="replace").lower():
            return True
    return False


def _check_notification_bus_owner(env: dict[str, str], gdbus_bin: str) -> bool:
    result = subprocess.run(
        [
            gdbus_bin,
            "call",
            "--session",
            "--dest",
            "org.freedesktop.DBus",
            "--object-path",
            "/org/freedesktop/DBus",
            "--method",
            "org.freedesktop.DBus.NameHasOwner",
            "org.freedesktop.Notifications",
        ],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if result.returncode != 0:
        return False
    return "true" in result.stdout.decode("utf-8", errors="replace").lower()


def execute_app_menu_and_shortcuts(binding: dict, root: Path) -> dict:
    """Exercise the real installed app's App menu open and Escape dismissal via AT-SPI."""
    xdotool_bin = shutil.which("xdotool")
    if not xdotool_bin:
        return retain(
            binding,
            "input",
            "app-menu-and-shortcuts",
            root,
            "unverified",
            {"reason": "xdotool-unavailable"},
        )

    observations: dict = {}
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
            session_env = session_environment(session)
            env = dict(os.environ)
            for key in ("DISPLAY", "WAYLAND_DISPLAY", "XDG_SESSION_TYPE", "XAUTHORITY"):
                env.pop(key, None)
            env.update(session_env)
            env["LC_ALL"] = "C"

            if not _is_x11_session(session, env):
                raise CaseUnavailable("x11-session-required-for-xdotool-input")

            with DesktopUI(app) as ui:
                identity, menu_control = _find_app_menu_control(ui)
                observations["menu_control"] = {
                    "pid": identity.get("pid"),
                    "role": int(menu_control.getRole()),
                    "name": (menu_control.name or "").strip(),
                }
                candidate_pids = [
                    pid
                    for pid in (identity.get("pid"), getattr(app.process, "pid", None))
                    if isinstance(pid, int) and pid > 0
                ]
                # Activate the X11 window BEFORE opening/focusing the menu so Mutter
                # focus-in does not clobber menu-item focus between grabFocus and Escape.
                target_wid = _activate_x11_window(
                    env,
                    xdotool_bin,
                    window_id=identity.get("window_id"),
                    pids=candidate_pids,
                )
                baseline_items = _visible_menu_items(ui, time.monotonic() + 3.0)
                observations["baseline_menu_items_count"] = len(baseline_items)

                # Click the App menu button via X11 pointer when extents are available so
                # Mutter/WebKitGTK receives real X11 keyboard focus for the subsequent Escape.
                menu_point = _control_center(ui, menu_control)
                opened_via_x11_click = False
                if menu_point is not None:
                    opened_via_x11_click = _click_x11_point(
                        env,
                        xdotool_bin,
                        menu_point,
                        window_id=target_wid,
                        session=session,
                    )
                observations["menu_opened_via_x11_click"] = opened_via_x11_click
                if not opened_via_x11_click:
                    action = menu_control.queryAction()
                    if action.nActions <= 0 or action.doAction(0) is not True:
                        raise CaseFailed("installed app menu control refused AT-SPI doAction(0)")

                opened_items: list[str] = []
                deadline = time.monotonic() + (2.0 if opened_via_x11_click else 5.0)
                while time.monotonic() < deadline:
                    current_items = _visible_menu_items(ui, time.monotonic() + 2.0)
                    if len(current_items) > len(baseline_items):
                        opened_items = current_items
                        break
                    time.sleep(0.1)
                if not opened_items and opened_via_x11_click:
                    action = menu_control.queryAction()
                    if action.nActions <= 0 or action.doAction(0) is not True:
                        raise CaseFailed("installed app menu control refused AT-SPI doAction(0)")
                    deadline = time.monotonic() + 5.0
                    while time.monotonic() < deadline:
                        current_items = _visible_menu_items(ui, time.monotonic() + 2.0)
                        if len(current_items) > len(baseline_items):
                            opened_items = current_items
                            break
                        time.sleep(0.1)
                observations["opened_menu_items"] = opened_items[:20]
                if not opened_items:
                    raise CaseFailed("installed app menu did not open visible menu items via AT-SPI")

                observations["menu_item_focused_via_atspi"] = _focus_first_visible_menu_item(
                    ui, time.monotonic() + 2.0
                )
                observations["dismiss_target_window_id"] = _send_window_key(
                    env,
                    xdotool_bin,
                    "Escape",
                    window_id=target_wid,
                    pids=candidate_pids,
                    activate=False,
                )
                escape_attempts = 1
                time.sleep(0.2)

                dismissed = False
                after_items: list[str] = []
                deadline = time.monotonic() + 5.0
                while time.monotonic() < deadline:
                    after_items = _visible_menu_items(ui, time.monotonic() + 2.0)
                    if len(after_items) <= len(baseline_items):
                        dismissed = True
                        observations["after_dismiss_menu_items_count"] = len(after_items)
                        break
                    if escape_attempts < 2:
                        # Retry once in case the first X11 Escape only woke an idle screensaver.
                        target_wid = _activate_x11_window(
                            env,
                            xdotool_bin,
                            window_id=observations["dismiss_target_window_id"] or target_wid,
                            pids=candidate_pids,
                        )
                        _focus_first_visible_menu_item(ui, time.monotonic() + 1.0)
                        _send_window_key(
                            env,
                            xdotool_bin,
                            "Escape",
                            window_id=target_wid,
                            pids=candidate_pids,
                            activate=False,
                        )
                        escape_attempts += 1
                    time.sleep(0.1)
                observations["escape_attempts"] = escape_attempts
                observations["menu_dismissed_by_escape"] = dismissed
                if not dismissed:
                    observations["after_dismiss_menu_items"] = after_items[:20]
                    observations["active_window_id_after_escape"] = _active_x11_window_id(env, xdotool_bin)
                    session_locked = _is_session_locked(env, app.observations.get("session", {}))
                    observations["session_locked"] = session_locked
                    if session_locked:
                        raise CaseUnavailable("desktop-session-locked-blocks-x11-keyboard-delivery")
                    raise CaseFailed("installed app menu did not dismiss after Escape shortcut")

            post_health = app.request("GET", "/health")
            observations["engine_health_after"] = post_health["status"]
            if post_health["status"] != 200:
                raise CaseFailed(f"installed app engine unhealthy after menu interaction: {post_health['status']}")
        status = "passed"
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

    if status != "failed" and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(
        binding,
        "input",
        "app-menu-and-shortcuts",
        root,
        status,
        observations,
        app.streams(),
    )


def execute_notification_delivery_and_replacement(binding: dict, root: Path) -> dict:
    """Observe org.freedesktop.Notifications alongside the real installed app.

    Per Decisions 080/083:
    - Never emits a test-originated gdbus Notify proxy.
    - Launches the real InstalledApp, checks /health == 200, probes session D-Bus
      ownership of org.freedesktop.Notifications, and honestly returns 'unverified'
      until a real installed-app notification trigger is wired (while failing closed
      on unhealthy app or incomplete capture).
    """
    observations: dict = {
        "sub_assertions": {
            "installed_app_launch_and_health": "not_run",
            "notification_bus_service_present": "unverified",
            "installed_app_notification_delivery_and_replacement": "unverified",
        }
    }
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            health = app.request("GET", "/health")
            observations["engine_health"] = health["status"]
            if health["status"] != 200:
                observations["sub_assertions"]["installed_app_launch_and_health"] = "failed"
                raise CaseFailed(f"installed app engine /health returned {health['status']}")
            observations["sub_assertions"]["installed_app_launch_and_health"] = "passed"

            env = dict(os.environ)
            env.update(session_environment(app.observations.get("session", {})))
            env["LC_ALL"] = "C"

            gdbus_bin = shutil.which("gdbus")
            has_owner = _check_notification_bus_owner(env, gdbus_bin) if gdbus_bin else False
            observations["notification_service_present"] = has_owner
            observations["sub_assertions"]["notification_bus_service_present"] = (
                "passed" if has_owner else "unverified: freedesktop-notifications-service-absent"
            )

        observations["reason"] = "installed-app-notification-trigger-not-yet-wired"
        observations["sub_assertions"]["installed_app_notification_delivery_and_replacement"] = (
            "unverified: installed-app-notification-trigger-not-yet-wired"
        )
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

    if status != "failed" and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(
        binding,
        "notifications",
        "delivery-and-replacement",
        root,
        status,
        observations,
        app.streams(),
    )


def execute_menu_or_notification_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) == ("input", "app-menu-and-shortcuts"):
        return execute_app_menu_and_shortcuts(binding, root)
    if (capability, case) == ("notifications", "delivery-and-replacement"):
        return execute_notification_delivery_and_replacement(binding, root)
    return retain(binding, capability, case, root, "unverified", {"reason": "unknown-menu-or-notification-case"})
