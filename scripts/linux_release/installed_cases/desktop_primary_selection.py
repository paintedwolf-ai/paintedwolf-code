"""Real installed-product driver for clipboard/primary-selection (X11 PRIMARY middle-click paste)."""
from __future__ import annotations

import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .records import CaseFailed, CaseUnavailable, retain

_ONBOARDING_LAYOUT_LABELS = ("Files and chat", "Chat only")
_ONBOARDING_SKIP_LABELS = (
    "Skip",
    "Skip for now",
    "Continue without a local model",
    "Continue without configuring a model",
)
_ONBOARDING_ADVANCE_LABELS = ("Continue", "Get started")
_ATSPI_INTERFACE_UNAVAILABLE = (NotImplementedError, AttributeError)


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


def _set_x11_selection(selection: str, text: str, env: dict[str, str], xclip_bin: str) -> None:
    # Never pass stderr=subprocess.PIPE to xclip -i: its forked selection-owner daemon
    # inherits pipe FDs and would block communicate() until timeout on real X11.
    with tempfile.TemporaryFile() as stderr_file:
        proc = subprocess.Popen(
            [xclip_bin, "-selection", selection, "-i"],
            stdin=subprocess.PIPE,
            stdout=subprocess.DEVNULL,
            stderr=stderr_file,
            env=env,
        )
        assert proc.stdin is not None
        try:
            proc.stdin.write(text.encode("utf-8"))
            proc.stdin.close()
        except BrokenPipeError:
            pass
        try:
            rc = proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise CaseUnavailable(f"xclip-{selection}-write-timed-out") from None
        if rc != 0:
            stderr_file.seek(0)
            stderr = stderr_file.read(200)
            raise CaseUnavailable(f"xclip-{selection}-write-failed: rc={rc} stderr={stderr!r}")


def _read_x11_selection(selection: str, env: dict[str, str], xclip_bin: str) -> str:
    result = subprocess.run(
        [xclip_bin, "-selection", selection, "-o"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if result.returncode != 0:
        raise CaseFailed(
            f"xclip-{selection}-read-failed: rc={result.returncode} stderr={result.stderr[:200]!r}"
        )
    return result.stdout.decode("utf-8", errors="replace")


_APP_X11_CLASS_TOKENS = ("painted-wolf-code", "paintedwolf-code", "painted wolf code")


def _find_x11_window_ids(env: dict[str, str], xdotool_bin: str, pids: list[int]) -> list[str]:
    found: list[str] = []
    seen: set[int] = set()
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
                wid_int = _normalize_x11_window_id(wid)
                if wid and wid_int is not None and wid_int not in seen:
                    seen.add(wid_int)
                    found.append(wid)
    if not found:
        for flag, pattern in (("--class", "painted-wolf-code"), ("--name", "Painted Wolf Code")):
            result = subprocess.run(
                [xdotool_bin, "search", "--onlyvisible", flag, pattern],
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
                    wid_int = _normalize_x11_window_id(wid)
                    if wid and wid_int is not None and wid_int not in seen:
                        seen.add(wid_int)
                        found.append(wid)
    return found


def _find_x11_window_id(env: dict[str, str], xdotool_bin: str, pids: list[int]) -> str | None:
    wids = _find_x11_window_ids(env, xdotool_bin, pids)
    return wids[0] if wids else None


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


def _active_x11_window_ids(env: dict[str, str], xdotool_bin: str) -> list[int]:
    active: list[int] = []
    for query in ("getactivewindow", "getwindowfocus"):
        res = subprocess.run(
            [xdotool_bin, query],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )
        if res.returncode == 0:
            wid = _normalize_x11_window_id(res.stdout.decode("utf-8", errors="replace"))
            if wid is not None and wid not in active:
                active.append(wid)
    return active


def _active_x11_window_id(env: dict[str, str], xdotool_bin: str) -> int | None:
    active = _active_x11_window_ids(env, xdotool_bin)
    return active[0] if active else None


def _x11_window_pid(env: dict[str, str], xdotool_bin: str, wid: int) -> int | None:
    res = subprocess.run(
        [xdotool_bin, "getwindowpid", str(wid)],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        env=env,
        timeout=5,
        check=False,
    )
    if res.returncode != 0:
        return None
    token = res.stdout.decode("utf-8", errors="replace").strip().splitlines()
    if not token:
        return None
    try:
        pid = int(token[0].strip())
    except ValueError:
        return None
    return pid if pid > 0 else None


def _x11_window_matches_app_class(env: dict[str, str], xdotool_bin: str, wid: int) -> bool:
    queries: list[list[str]] = [[xdotool_bin, "getwindowclassname", str(wid)]]
    xprop_bin = shutil.which("xprop")
    if xprop_bin:
        queries.insert(0, [xprop_bin, "-id", str(wid), "WM_CLASS"])
    for cmd in queries:
        res = subprocess.run(
            cmd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=env,
            timeout=5,
            check=False,
        )
        if res.returncode != 0:
            continue
        text = res.stdout.decode("utf-8", errors="replace").lower()
        if any(token in text for token in _APP_X11_CLASS_TOKENS):
            return True
    return False


def _match_owned_active_x11_window(
    env: dict[str, str],
    xdotool_bin: str,
    target_wid_int: int,
    *,
    allowed_wids: set[int] | None = None,
    owned_pids: set[int] | None = None,
) -> int | None:
    for query in ("getactivewindow", "getwindowfocus"):
        res = subprocess.run(
            [xdotool_bin, query],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )
        if res.returncode != 0:
            continue
        wid = _normalize_x11_window_id(res.stdout.decode("utf-8", errors="replace"))
        if wid is None:
            continue
        if wid == target_wid_int or (allowed_wids and wid in allowed_wids):
            return wid
        if owned_pids:
            pid = _x11_window_pid(env, xdotool_bin, wid)
            if pid is not None and pid in owned_pids:
                return wid
            if _x11_window_matches_app_class(env, xdotool_bin, wid):
                return wid
        # Authoritative active/focused X11 window is foreign or unapproved:
        # never fall through to getwindowfocus after getactivewindow reported a window.
        return None
    return None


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
        raise CaseUnavailable("installed-app-composer-geometry-outside-window")


def _require_active_x11_window(
    env: dict[str, str],
    xdotool_bin: str,
    target_wid: str,
    *,
    allowed_wids: set[int] | None = None,
    owned_pids: set[int] | None = None,
) -> int:
    target_wid_int = _normalize_x11_window_id(target_wid)
    if target_wid_int is None:
        raise CaseUnavailable("installed-app-x11-window-not-active")
    matched = _match_owned_active_x11_window(
        env, xdotool_bin, target_wid_int, allowed_wids=allowed_wids, owned_pids=owned_pids
    )
    if matched is None:
        raise CaseUnavailable("installed-app-x11-window-not-active")
    return matched


def _activate_x11_window(
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
) -> str:
    candidate_wids: list[str] = []
    # When window_id is explicitly pinned, require that exact window rather than
    # accepting an arbitrary sibling window of the same PID.
    owned_pids: set[int] | None = None
    if window_id:
        candidate_wids = [window_id]
    elif pids:
        owned_pids = set(_descendant_pids(pids))
        candidate_wids = _find_x11_window_ids(env, xdotool_bin, pids)
    if not candidate_wids:
        raise CaseUnavailable("installed-app-x11-window-unavailable")
    allowed_wids = {
        wid_int
        for wid_int in (_normalize_x11_window_id(w) for w in candidate_wids)
        if wid_int is not None
    }
    if not allowed_wids:
        raise CaseUnavailable("installed-app-x11-window-unavailable")

    last_activation_error: CaseUnavailable | None = None
    for target_wid in candidate_wids:
        target_wid_int = _normalize_x11_window_id(target_wid)
        if target_wid_int is None:
            continue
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
            foc = subprocess.run(
                [xdotool_bin, "windowfocus", "--sync", target_wid],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                env=env,
                timeout=5,
                check=False,
            )
            if foc.returncode != 0:
                last_activation_error = CaseUnavailable(
                    f"installed-app-x11-window-activation-failed: activate_rc={act.returncode} focus_rc={foc.returncode}"
                )
                continue
        matched = _match_owned_active_x11_window(
            env, xdotool_bin, target_wid_int, allowed_wids=allowed_wids, owned_pids=owned_pids
        )
        if matched is not None:
            return target_wid if matched == target_wid_int else str(matched)
    if last_activation_error is not None:
        raise last_activation_error
    raise CaseUnavailable("installed-app-x11-window-not-active")


def _middle_click_point(
    x: int,
    y: int,
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
    focus_callback=None,
    geometry_callback=None,
    before_middle_click=None,
    focus_state_callback=None,
) -> str:
    target_wid = _activate_x11_window(env, xdotool_bin, window_id=window_id, pids=pids)
    refocused: bool | None = None
    if focus_callback is not None:
        refocused = focus_callback()
        if refocused is False:
            raise CaseFailed("installed app composer refused AT-SPI grabFocus() before middle-click")
    if geometry_callback is not None:
        x, y = geometry_callback()
    _verify_point_in_x11_window(env, xdotool_bin, target_wid, (x, y))
    # Focus the composer at (x, y) via left-click before asserting PRIMARY and
    # middle-clicking so GTK/WebKitGTK has active caret focus inside the entry.
    click_res = subprocess.run(
        [xdotool_bin, "mousemove", str(x), str(y), "click", "1"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if click_res.returncode != 0 and refocused is not True:
        raise CaseUnavailable(
            f"xdotool-composer-click-failed: rc={click_res.returncode} stderr={click_res.stderr[:200]!r}"
        )
    if before_middle_click is not None:
        before_middle_click()
    _require_active_x11_window(env, xdotool_bin, target_wid)
    if focus_state_callback is not None and focus_state_callback() is False:
        raise CaseFailed("installed app composer is not focused before primary middle-click")
    result = subprocess.run(
        [xdotool_bin, "mousemove", str(x), str(y), "click", "2"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
    if result.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-middle-click-failed: rc={result.returncode} stderr={result.stderr[:200]!r}"
        )
    return target_wid


def _composer_has_atspi_focus(ui: DesktopUI | None, composer) -> bool | None:
    if ui is None:
        return None
    state_focused = getattr(ui.api, "STATE_FOCUSED", None)
    if state_focused is None:
        return None
    try:
        state = composer.getState()
        if state is None:
            return None
        return bool(state.contains(state_focused))
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return None
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI getState() failed unexpectedly: {type(error).__name__}: {error}"
        ) from None


def _readback_primary_via_app_copy(
    composer,
    env: dict[str, str],
    xclip_bin: str,
    xdotool_bin: str,
    primary_marker: str,
    clip_marker: str,
    *,
    ui: DesktopUI | None = None,
    window_id: str | None = None,
    pids: list[int] | None = None,
) -> tuple[str, bool]:
    # Caller has already verified CLIPBOARD == clip_marker (which differs from
    # primary_marker). Sending Ctrl+A + Ctrl+C can only replace CLIPBOARD with
    # primary_marker if the installed app genuinely pasted PRIMARY into its composer.
    target_wid = _activate_x11_window(env, xdotool_bin, window_id=window_id, pids=pids)
    focused = _focus_composer(composer)
    if focused is False:
        raise CaseFailed("installed app composer refused AT-SPI grabFocus() during copy readback")
    fresh_point: tuple[int, int] | None = None
    if ui is not None:
        fresh_point = _composer_center(ui, composer)
        _verify_point_in_x11_window(env, xdotool_bin, target_wid, fresh_point)
    if focused is not True:
        if fresh_point is None:
            raise CaseUnavailable("installed-app-composer-component-unavailable")
        cx, cy = fresh_point
        click_res = subprocess.run(
            [xdotool_bin, "mousemove", str(cx), str(cy), "click", "1"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=5,
            check=False,
        )
        if click_res.returncode != 0:
            raise CaseUnavailable(
                f"xdotool-composer-click-failed: rc={click_res.returncode} stderr={click_res.stderr[:200]!r}"
            )
    for key_combo in ("ctrl+a", "ctrl+c"):
        _require_active_x11_window(env, xdotool_bin, target_wid)
        if _composer_has_atspi_focus(ui, composer) is False:
            return "", False
        res = subprocess.run(
            [xdotool_bin, "key", "--clearmodifiers", key_combo],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
        if res.returncode != 0:
            return "", False
    deadline = time.monotonic() + 2.0
    readback = ""
    while time.monotonic() < deadline:
        try:
            readback = _read_x11_selection("clipboard", env, xclip_bin)
        except CaseFailed:
            return "", False
        if primary_marker in readback:
            return readback, True
        time.sleep(0.1)
    return ("" if readback == clip_marker else readback), False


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


def _find_installed_composer(ui: DesktopUI, timeout: float = 20.0):
    deadline = time.monotonic() + timeout
    editable_roles = {
        int(ui.api.ROLE_ENTRY),
        int(ui.api.ROLE_TEXT),
        int(ui.api.ROLE_DOCUMENT_TEXT),
        int(ui.api.ROLE_PARAGRAPH),
    }
    nav_roles = {
        int(getattr(ui.api, "ROLE_PUSH_BUTTON", 43)),
        int(getattr(ui.api, "ROLE_PAGE_TAB", 37)),
        int(getattr(ui.api, "ROLE_LIST_ITEM", 33)),
    }
    settings_clicked = False
    last_clicked: tuple[str, float] | None = None
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        now = time.monotonic()
        scan_deadline = min(deadline, now + 5.0)
        try:
            candidates = []
            buttons: dict[str, object] = {}
            for identity, window in ui.windows(scan_deadline):
                for node in ui.descendants(window, scan_deadline):
                    if not ui.visible(node):
                        continue
                    role = int(node.getRole())
                    if role in editable_roles and node.getState().contains(ui.api.STATE_EDITABLE):
                        candidates.append((identity, node))
                    elif role in nav_roles:
                        name = (node.name or "").strip()
                        if name and name not in buttons:
                            buttons[name] = node
            if candidates:
                for identity, node in candidates:
                    name = (node.name or "").lower()
                    if "search" not in name and "filter" not in name:
                        return identity, node
                return candidates[0]
            # If on the settled welcome shell with no open project, navigate to Add AI provider form
            # (never toggle-closing Settings when AI providers / Add AI provider is already visible).
            nav_target = None
            for lbl in ("Add AI provider", "AI providers"):
                if lbl in buttons:
                    nav_target = (lbl, buttons[lbl])
                    break
            if nav_target is None and not settings_clicked and "Settings" in buttons:
                nav_target = ("Settings", buttons["Settings"])
                settings_clicked = True
            if nav_target is not None:
                lbl, node = nav_target
                if last_clicked is None or last_clicked[0] != lbl or (now - last_clicked[1]) >= 1.0:
                    try:
                        action = node.queryAction()
                        if action.nActions > 0 and action.doAction(0) is True:
                            last_clicked = (lbl, now)
                    except Exception:
                        pass
        except CaseUnavailable:
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-app-composer-inventory-unavailable") from None
        time.sleep(0.15)
    raise CaseUnavailable("installed-app-composer-control-not-found")


def _focus_composer(node) -> bool | None:
    try:
        component = node.queryComponent()
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return None
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI queryComponent() failed unexpectedly: {type(error).__name__}: {error}"
        ) from None
    if component is None:
        return None
    try:
        return bool(component.grabFocus())
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return None
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI grabFocus() failed unexpectedly: {type(error).__name__}: {error}"
        ) from None


def _composer_center(ui: DesktopUI, composer) -> tuple[int, int]:
    try:
        comp = composer.queryComponent()
        if comp is None:
            raise CaseUnavailable("installed-app-composer-component-unavailable")
        coord_type = getattr(ui.api, "DESKTOP_COORDS", 0)
        ext = comp.getExtents(coord_type)
    except _ATSPI_INTERFACE_UNAVAILABLE:
        raise CaseUnavailable("installed-app-composer-component-unavailable") from None
    except CaseUnavailable:
        raise
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI getExtents() failed unexpectedly: {type(error).__name__}: {error}"
        ) from None
    if ext.width <= 0 or ext.height <= 0:
        raise CaseFailed(f"installed app composer reported non-positive AT-SPI extents: {ext.width}x{ext.height}")
    return int(ext.x + ext.width // 2), int(ext.y + ext.height // 2)


def _read_atspi_text(node) -> str:
    try:
        text_iface = node.queryText()
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return ""
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI queryText() failed unexpectedly: {type(error).__name__}: {error}"
        ) from None
    if text_iface is None:
        return ""
    try:
        length = text_iface.characterCount
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return ""
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI characterCount failed unexpectedly: {type(error).__name__}: {error}"
        ) from None
    if type(length) is not int or length < 0:
        raise CaseFailed("installed app composer returned invalid AT-SPI text length")
    if length == 0:
        return ""
    try:
        return text_iface.getText(0, min(length, 65536))
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return ""
    except Exception as error:
        raise CaseFailed(
            f"installed app composer AT-SPI getText() failed unexpectedly: {type(error).__name__}: {error}"
        ) from None


def execute_primary_selection(binding: dict, root: Path) -> dict:
    """Exercise X11 PRIMARY middle-click paste into the real installed app without clobbering CLIPBOARD."""
    xclip_bin = shutil.which("xclip")
    xdotool_bin = shutil.which("xdotool")
    if not xclip_bin or not xdotool_bin:
        return retain(
            binding,
            "clipboard",
            "primary-selection",
            root,
            "unverified",
            {
                "reason": "installed-desktop-primary-selection-tools-unavailable",
                "xclip_present": bool(xclip_bin),
                "xdotool_present": bool(xdotool_bin),
            },
        )

    clip_marker = f"pw-clipboard-keep-{secrets.token_hex(6)}"
    primary_marker = f"pw-primary-paste-{secrets.token_hex(6)}"
    observations: dict = {
        "clip_marker_length": len(clip_marker),
        "primary_marker_length": len(primary_marker),
    }
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            health = app.request("GET", "/health")
            observations["engine_health"] = health["status"]
            if health["status"] != 200:
                raise CaseFailed(f"installed app engine /health returned {health['status']}")

            session_env = session_environment(app.observations.get("session", {}))
            env = dict(os.environ)
            for key in ("DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY"):
                env.pop(key, None)
            env.update(session_env)
            env["LC_ALL"] = "C"
            if not env.get("DISPLAY"):
                raise CaseUnavailable("installed-desktop-x11-display-unavailable")

            with DesktopUI(app) as ui:
                observations["onboarding_dismissed"] = _dismiss_onboarding_if_present(ui)
                identity, composer = _find_installed_composer(ui)
                observations["composer"] = {
                    "pid": identity.get("pid"),
                    "role": int(composer.getRole()),
                    "name": composer.name or "",
                }
                focused = _focus_composer(composer)
                observations["composer_focused"] = bool(focused)
                if focused is False:
                    raise CaseFailed("installed app composer refused AT-SPI grabFocus()")
                if focused is None:
                    observations["composer_component_unavailable"] = True
                cx, cy = _composer_center(ui, composer)
                observations["composer_center"] = {"x": cx, "y": cy}

                _set_x11_selection("clipboard", clip_marker, env, xclip_bin)
                _set_x11_selection("primary", primary_marker, env, xclip_bin)

                candidate_pids = [
                    pid
                    for pid in (identity.get("pid"), getattr(app.process, "pid", None))
                    if isinstance(pid, int) and pid > 0
                ]
                target_wid = _middle_click_point(
                    cx,
                    cy,
                    env,
                    xdotool_bin,
                    window_id=identity.get("window_id"),
                    pids=candidate_pids,
                    focus_callback=lambda: _focus_composer(composer),
                    geometry_callback=lambda: _composer_center(ui, composer),
                    before_middle_click=lambda: _set_x11_selection("primary", primary_marker, env, xclip_bin),
                    focus_state_callback=lambda: _composer_has_atspi_focus(ui, composer),
                )
                observations["target_window_id"] = target_wid

                observed_text = ""
                primary_matched = False
                observation_channel = "none"
                deadline = time.monotonic() + 2.0
                while time.monotonic() < deadline:
                    observed_text = _read_atspi_text(composer)
                    if primary_marker in observed_text:
                        primary_matched = True
                        observation_channel = "atspi_text"
                        break
                    time.sleep(0.1)

                # Always verify X11 CLIPBOARD was not clobbered by middle-click BEFORE
                # any optional app-copy readback.
                clipboard_after = _read_x11_selection("clipboard", env, xclip_bin)
                observations["clipboard_preserved"] = clipboard_after == clip_marker
                if not observations["clipboard_preserved"]:
                    raise CaseFailed("X11 CLIPBOARD marker was clobbered during PRIMARY selection paste")

                if not primary_matched:
                    readback_text, readback_matched = _readback_primary_via_app_copy(
                        composer,
                        env,
                        xclip_bin,
                        xdotool_bin,
                        primary_marker,
                        clip_marker,
                        ui=ui,
                        window_id=target_wid,
                        pids=candidate_pids,
                    )
                    if readback_matched:
                        observed_text = readback_text
                        primary_matched = True
                        observation_channel = "app_copy_readback"

                observations["composer_text_length"] = len(observed_text)
                observations["primary_marker_observed"] = primary_matched
                observations["observation_channel"] = observation_channel
                observations["clipboard_marker_leaked_into_composer"] = clip_marker in observed_text
                if not primary_matched:
                    raise CaseFailed("installed app composer did not paste X11 PRIMARY selection on middle-click")
                if clip_marker in observed_text:
                    raise CaseFailed("middle-click pasted CLIPBOARD marker instead of isolated PRIMARY selection")

            post_health = app.request("GET", "/health")
            observations["engine_health_after"] = post_health["status"]
            if post_health["status"] != 200:
                raise CaseFailed(f"installed app engine unhealthy after primary-selection paste: {post_health['status']}")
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
        "clipboard",
        "primary-selection",
        root,
        status,
        observations,
        app.streams(),
    )
