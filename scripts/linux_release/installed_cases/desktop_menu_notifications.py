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

MENU_AND_NOTIFICATION_CASES = frozenset({
    ("input", "app-menu-and-shortcuts"),
    ("notifications", "delivery-and-replacement"),
})

_MENU_TRIGGER_NAMES = ("App menu", "Application menu", "Menu")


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


def _activate_x11_window(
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
    return target_wid


def _send_window_key(
    env: dict[str, str],
    xdotool_bin: str,
    keyspec: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
    activate: bool = True,
) -> str | None:
    target_wid = (
        _activate_x11_window(env, xdotool_bin, window_id=window_id, pids=pids)
        if activate
        else (window_id or (_find_x11_window_id(env, xdotool_bin, pids) if pids else None))
    )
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


def _click_x11_point(env: dict[str, str], xdotool_bin: str, point: tuple[int, int]) -> bool:
    cx, cy = point
    result = subprocess.run(
        [xdotool_bin, "mousemove", "--sync", str(cx), str(cy), "click", "1"],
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


def _active_x11_window_id(env: dict[str, str], xdotool_bin: str) -> str | None:
    result = subprocess.run(
        [xdotool_bin, "getactivewindow"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        env=env,
        timeout=5,
        check=False,
    )
    if result.returncode != 0:
        return None
    wid = result.stdout.decode("utf-8", errors="replace").strip()
    return wid or None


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

            env = dict(os.environ)
            env.update(session_environment(app.observations.get("session", {})))
            env["LC_ALL"] = "C"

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
                    opened_via_x11_click = _click_x11_point(env, xdotool_bin, menu_point)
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
