"""Real installed-product clipboard driver using X11 CLIPBOARD + AT-SPI composer observation."""
from __future__ import annotations

import contextlib
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp, session_environment
from .desktop_clipboard_image import verify_image_clipboard_paste
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable, retain
from .ui_adapter import GuiToolTurn
from .x11 import ownership as _x11_ownership

_ONBOARDING_LAYOUT_LABELS = ("Files and chat", "Chat only")
_ONBOARDING_SKIP_LABELS = (
    "Skip",
    "Skip for now",
    "Continue without a local model",
    "Continue without configuring a model",
)
_ONBOARDING_ADVANCE_LABELS = ("Continue", "Get started")
_ATSPI_INTERFACE_UNAVAILABLE = (NotImplementedError, AttributeError)


def _is_stale_atspi_error(error: Exception) -> bool:
    if getattr(error, "domain", None) in {"atspi_error", "g-dbus-error-quark"}:
        return True
    text = str(error).lower()
    return "atspi_error" in text or "object does not exist" in text


def _clipboard_env(app: InstalledApp) -> dict[str, str]:
    session_env = session_environment(app.observations.get("session", {}))
    env = dict(os.environ)
    for key in ("DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY"):
        env.pop(key, None)
    env.update(session_env)
    env["LC_ALL"] = "C"
    if not env.get("DISPLAY"):
        raise CaseUnavailable("installed-desktop-x11-display-unavailable")
    return env


def _set_x11_clipboard(text: str, env: dict[str, str], xclip_bin: str) -> None:
    # Never pass stderr=subprocess.PIPE (or stdout=subprocess.PIPE) to xclip -i:
    # xclip forks a background selection-owner daemon that inherits open pipe FDs,
    # causing communicate() to block until timeout on every real X11 display.
    with tempfile.TemporaryFile() as stderr_file:
        proc = subprocess.Popen(
            [xclip_bin, "-selection", "clipboard", "-i"],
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
            raise CaseUnavailable("xclip-clipboard-write-timed-out") from None
        if rc != 0:
            stderr_file.seek(0)
            stderr = stderr_file.read(200)
            raise CaseUnavailable(
                f"xclip-clipboard-write-failed: rc={rc} stderr={stderr!r}"
            )


def _descendant_pids(root_pids: list[int], proc_root: Path = Path("/proc")) -> list[int]:
    return _x11_ownership.descendant_pids(root_pids, proc_root=proc_root)


def _x11_window_local_client_pid(env: dict[str, str], wid: str) -> int | None:
    return _x11_ownership.x11_window_local_client_pid(env, wid, run=subprocess.run)


def _find_x11_window_ids(env: dict[str, str], xdotool_bin: str, pids: list[int]) -> list[str]:
    candidates, _, _ = _x11_ownership.find_x11_window_ids(
        env, xdotool_bin, pids=pids, descendants_fn=_descendant_pids, run=subprocess.run
    )
    return [wid for wid in candidates if _normalize_x11_window_id(wid) is not None]


def _find_x11_window_id(env: dict[str, str], xdotool_bin: str, pids: list[int]) -> str | None:
    wids = _find_x11_window_ids(env, xdotool_bin, pids)
    return wids[0] if wids else None


def _read_x11_clipboard(env: dict[str, str], xclip_bin: str) -> str:
    result = subprocess.run(
        [xclip_bin, "-selection", "clipboard", "-o"],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env, timeout=5, check=False,
    )
    return "" if result.returncode != 0 else result.stdout.decode("utf-8", errors="replace")


def _normalize_x11_window_id(raw: str | None) -> int | None:
    if not raw or not raw.strip():
        return None
    token = raw.strip().splitlines()[0].strip()
    try:
        wid = int(token, 0)
    except ValueError:
        return None
    return wid if wid > 0 else None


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
        if allowed_wids is not None:
            if wid not in allowed_wids:
                return None
            if owned_pids:
                status = _x11_ownership.x11_window_ownership_status(
                    env, str(wid), set(), owned_pids, local_pid_fn=_x11_window_local_client_pid
                )
                return wid if status == "owned" else None
            return wid
        if owned_pids is None and wid == target_wid_int:
            return wid
        if owned_pids:
            status = _x11_ownership.x11_window_ownership_status(
                env, str(wid), set(), owned_pids, local_pid_fn=_x11_window_local_client_pid
            )
            if status == "owned":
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
    # When window_id is explicitly pinned, require that exact window AND still verify
    # authoritative XRes ownership whenever owned PID evidence is available.
    owned_pids: set[int] | None = set(_descendant_pids(pids)) if pids else None
    pinned_wids: set[int] = set()
    if window_id:
        candidate_wids = [window_id]
        pinned_int = _normalize_x11_window_id(window_id)
        if pinned_int is not None:
            pinned_wids.add(pinned_int)
    elif pids:
        candidate_wids = _find_x11_window_ids(env, xdotool_bin, pids)
    if not candidate_wids:
        raise CaseUnavailable("installed-app-x11-window-unavailable")

    _x11_ownership.dismiss_gnome_shell_overview(env, run=subprocess.run)
    pinned_strs = {str(w) for w in pinned_wids}
    saw_xres_unavailable = False
    saw_owned_candidate = False
    last_activation_error: CaseUnavailable | None = None
    tried_strs: set[str] = set()

    def _try_wids(wids: list[str]) -> str | None:
        nonlocal saw_xres_unavailable, saw_owned_candidate, last_activation_error
        for target_wid in wids:
            tried_strs.add(target_wid)
            target_wid_int = _normalize_x11_window_id(target_wid)
            if target_wid_int is None:
                continue
            status = _x11_ownership.x11_window_ownership_status(
                env, str(target_wid_int), pinned_strs, owned_pids or set(),
                local_pid_fn=_x11_window_local_client_pid,
            )
            if status != "owned":
                if status == "xres-unavailable":
                    saw_xres_unavailable = True
                continue
            saw_owned_candidate = True
            act = subprocess.run(
                [xdotool_bin, "windowactivate", "--sync", target_wid],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                env=env,
                timeout=5,
                check=False,
            )
            if act.returncode == 0:
                matched = _match_owned_active_x11_window(
                    env, xdotool_bin, target_wid_int, allowed_wids=pinned_wids or None, owned_pids=owned_pids
                )
                if matched is not None:
                    return target_wid if matched == target_wid_int else str(matched)
            # Fall back to windowfocus --sync both when windowactivate fails and when
            # windowactivate exits 0 without moving focus (e.g. Mutter focus stealing).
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
                if act.returncode != 0:
                    last_activation_error = CaseUnavailable(
                        f"installed-app-x11-window-activation-failed: activate_rc={act.returncode} focus_rc={foc.returncode}"
                    )
                continue
            matched = _match_owned_active_x11_window(
                env, xdotool_bin, target_wid_int, allowed_wids=pinned_wids or None, owned_pids=owned_pids
            )
            if matched is not None:
                return target_wid if matched == target_wid_int else str(matched)
        return None

    activated = _try_wids(candidate_wids)
    if activated is not None:
        return activated
    if not pinned_wids and not saw_owned_candidate:
        fallback_wids = _x11_ownership.find_x11_class_window_ids(
            env, xdotool_bin, exclude=tried_strs, run=subprocess.run
        )
        if fallback_wids:
            activated = _try_wids(fallback_wids)
            if activated is not None:
                return activated
    if saw_xres_unavailable and not saw_owned_candidate:
        raise CaseUnavailable("installed-app-x11-xres-unavailable")
    if last_activation_error is not None:
        raise last_activation_error
    raise CaseUnavailable("installed-app-x11-window-not-active")


def _send_paste_keystroke(
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
    focus_callback=None,
    click_point: tuple[int, int] | None = None,
    geometry_callback=None,
    focus_state_callback=None,
) -> str:
    target_wid = _activate_x11_window(env, xdotool_bin, window_id=window_id, pids=pids)
    refocused: bool | None = None
    if focus_callback is not None:
        refocused = focus_callback()
        if refocused is False:
            raise CaseFailed("installed app composer refused AT-SPI grabFocus() before paste")
    target_point = geometry_callback() if geometry_callback is not None else click_point
    if focus_callback is not None and refocused is not True and target_point is None:
        raise CaseUnavailable("installed-app-composer-component-unavailable")
    if target_point is not None:
        _verify_point_in_x11_window(env, xdotool_bin, target_wid, target_point)
        cx, cy = target_point
        click_res = subprocess.run(
            [xdotool_bin, "mousemove", str(cx), str(cy), "click", "1"],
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
    owned_pids = set(_descendant_pids(pids)) if pids else None
    target_int = _normalize_x11_window_id(target_wid)
    _require_active_x11_window(
        env, xdotool_bin, target_wid,
        allowed_wids={target_int} if target_int is not None else None,
        owned_pids=owned_pids,
    )
    if focus_state_callback is not None and focus_state_callback() is False:
        raise CaseFailed("installed app composer is not focused before keyboard paste")
    result = subprocess.run(
        [xdotool_bin, "key", "--clearmodifiers", "ctrl+v"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
    if result.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-paste-keystroke-failed: rc={result.returncode} stderr={result.stderr[:200]!r}"
        )
    return target_wid


def _composer_center(ui: DesktopUI, composer) -> tuple[int, int] | None:
    try:
        comp = composer.queryComponent()
        if comp is None:
            return None
        coord_type = getattr(ui.api, "DESKTOP_COORDS", 0)
        ext = comp.getExtents(coord_type)
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return None
    except Exception as error:
        if _is_stale_atspi_error(error):
            return None
        raise CaseFailed(f"installed app composer AT-SPI getExtents() failed unexpectedly: {type(error).__name__}: {error}") from None
    if ext.width > 0 and ext.height > 0:
        return int(ext.x + ext.width // 2), int(ext.y + ext.height // 2)
    return None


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
        if _is_stale_atspi_error(error):
            return None
        raise CaseFailed(f"installed app composer AT-SPI getState() failed unexpectedly: {type(error).__name__}: {error}") from None


def _refresh_composer_in_window(
    ui: DesktopUI, env: dict[str, str], xdotool_bin: str, target_wid: str, timeout: float,
    *, expected_identity: dict | None = None, pids: list[int] | None = None, expected_window=None,
):
    owned_pids = set(_descendant_pids(pids)) if pids else None
    target_int = _normalize_x11_window_id(target_wid)
    _require_active_x11_window(
        env, xdotool_bin, target_wid,
        allowed_wids={target_int} if target_int is not None else None, owned_pids=owned_pids,
    )
    verified_nodes: set[int] = set()

    def _matches_target(identity, node) -> bool:
        if expected_identity is not None and (not isinstance(identity, dict) or identity != expected_identity):
            return False
        if expected_identity is None and owned_pids is not None and (
            not isinstance(identity, dict) or identity.get("pid") not in owned_pids
        ):
            return False
        try:
            point = _composer_center(ui, node)
        except CaseFailed:
            return False
        if point is None:
            return False
        try:
            _verify_point_in_x11_window(env, xdotool_bin, target_wid, point)
        except CaseUnavailable as err:
            if str(err) == "installed-app-composer-geometry-outside-window":
                return False
            raise
        verified_nodes.add(id(node))
        return True

    refreshed_identity, refreshed = _find_installed_composer(
        ui, timeout=timeout, allow_settings_nav=False,
        candidate_filter=_matches_target, expected_window=expected_window, require_unique=True,
    )
    if id(refreshed) not in verified_nodes and not _matches_target(refreshed_identity, refreshed):
        raise CaseUnavailable("installed-app-composer-window-unverified")
    return refreshed


def _readback_pasted_via_app_copy(
    composer, env: dict[str, str], xclip_bin: str, xdotool_bin: str, marker: str,
    *, ui: DesktopUI | None = None, window_id: str | None = None, pids: list[int] | None = None,
    expected_identity: dict | None = None, expected_window=None,
) -> tuple[str, bool]:
    # Replace X11 CLIPBOARD with a distinct sentinel first so marker can only
    # reappear in CLIPBOARD if the installed app itself holds marker in its composer.
    sentinel = f"pw-clipboard-sentinel-{secrets.token_hex(8)}"
    _set_x11_clipboard(sentinel, env, xclip_bin)
    if _read_x11_clipboard(env, xclip_bin) != sentinel:
        return "", False
    target_wid = _activate_x11_window(env, xdotool_bin, window_id=window_id, pids=pids)
    stale_error: CaseFailed | None = None
    focused: bool | None = None
    fresh_point: tuple[int, int] | None = None
    try:
        focused = _focus_composer(composer)
    except CaseFailed as err:
        stale_error = err
    if focused is False:
        raise CaseFailed("installed app composer refused AT-SPI grabFocus() during copy readback")
    if stale_error is None and ui is not None:
        try:
            fresh_point = _composer_center(ui, composer)
        except CaseFailed as err:
            stale_error = err
    if (stale_error is not None or (focused is not True and fresh_point is None)) and ui is not None:
        # WebKitGTK may replace/retire the AT-SPI accessible node during reactive re-render after paste.
        try:
            refreshed = _refresh_composer_in_window(
                ui, env, xdotool_bin, target_wid, 2.0,
                expected_identity=expected_identity, pids=pids, expected_window=expected_window,
            )
        except CaseUnavailable:
            if stale_error is not None:
                raise stale_error from None
        else:
            refreshed_text = _read_atspi_text(refreshed)
            if marker in refreshed_text:
                return refreshed_text, True
            composer = refreshed
            focused = _focus_composer(composer)
            if focused is False:
                raise CaseFailed("installed app composer refused AT-SPI grabFocus() during copy readback")
            fresh_point = _composer_center(ui, composer)
            stale_error = None
    if stale_error is not None:
        raise stale_error
    if fresh_point is not None:
        _verify_point_in_x11_window(env, xdotool_bin, target_wid, fresh_point)
    if focused is not True:
        if fresh_point is None:
            raise CaseUnavailable("installed-app-composer-component-unavailable")
        cx, cy = fresh_point
        click_res = subprocess.run(
            [xdotool_bin, "mousemove", str(cx), str(cy), "click", "1"],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
            env=env, timeout=5, check=False,
        )
        if click_res.returncode != 0:
            raise CaseUnavailable(
                f"xdotool-composer-click-failed: rc={click_res.returncode} stderr={click_res.stderr[:200]!r}"
            )
    owned_pids = set(_descendant_pids(pids)) if pids else None
    target_int = _normalize_x11_window_id(target_wid)
    for key_combo in ("ctrl+a", "ctrl+c"):
        _require_active_x11_window(
            env, xdotool_bin, target_wid,
            allowed_wids={target_int} if target_int is not None else None,
            owned_pids=owned_pids,
        )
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
        readback = _read_x11_clipboard(env, xclip_bin)
        if marker in readback:
            return readback, True
        time.sleep(0.1)
    return ("" if readback == sentinel else readback), False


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
    # Step 1/2: "How do you want to work?" layout choice -> Continue
    layout = _invoke_named_control(ui, _ONBOARDING_LAYOUT_LABELS, timeout=2.0)
    if layout:
        clicked.append(layout)
        time.sleep(0.3)
        cont = _invoke_named_control(ui, ("Continue",), timeout=3.0)
        if cont:
            clicked.append(cont)
            time.sleep(0.5)
    # Step 2/2: Model / local-model skip or Get started
    for step_labels in (_ONBOARDING_SKIP_LABELS, _ONBOARDING_ADVANCE_LABELS):
        chosen = _invoke_named_control(ui, step_labels, timeout=2.0)
        if chosen:
            clicked.append(chosen)
            time.sleep(0.4)
    return clicked


def _is_editable_text_node(ui: DesktopUI, node) -> bool:
    if not ui.visible(node):
        return False
    state = node.getState()
    if not state.contains(ui.api.STATE_EDITABLE):
        return False
    editable_roles = {
        int(ui.api.ROLE_ENTRY),
        int(ui.api.ROLE_TEXT),
        int(ui.api.ROLE_DOCUMENT_TEXT),
        int(ui.api.ROLE_PARAGRAPH),
    }
    return int(node.getRole()) in editable_roles


_NON_COMPOSER_INPUT_MARKERS = (
    "filter",
    "search",
    "name (optional)",
    "api key",
    "base url",
    "endpoint",
    "passphrase",
    "password",
)
_PREFERRED_COMPOSER_MARKERS = (
    "what would you like to work on",
    "describe your idea",
    "ask anything",
    "chat input",
    "message",
    "prompt",
    "composer",
)
_STRICT_COMPOSER_EXACT_NAMES = (
    "message",
    "message composer",
)
_STRICT_COMPOSER_PREFIXES = (
    "describe your idea",
    "ask a question",
    "what would you like to work on",
    "message\u2026",
    "message...",
)


def _is_strict_conversation_composer(node) -> bool:
    name = (getattr(node, "name", "") or "").strip().lower()
    return name in _STRICT_COMPOSER_EXACT_NAMES or name.startswith(_STRICT_COMPOSER_PREFIXES)


def _is_composer_candidate_node(node, *, allow_settings_inputs: bool = False) -> bool:
    name = (getattr(node, "name", "") or "").strip().lower()
    if "filter" in name or "search" in name:
        return False
    if not allow_settings_inputs and any(marker in name for marker in _NON_COMPOSER_INPUT_MARKERS):
        return False
    return True


def _find_installed_composer(
    ui: DesktopUI, timeout: float = 20.0, *, allow_settings_nav: bool = True,
    candidate_filter=None, expected_window=None, require_unique: bool = False, window_out: list | None = None,
    probe_shell: bool = False,
):
    deadline = time.monotonic() + timeout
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
                if expected_window is not None and window is not expected_window and window != expected_window:
                    continue
                for node in ui.descendants(window, scan_deadline):
                    if not ui.visible(node):
                        continue
                    if _is_editable_text_node(ui, node):
                        if _is_composer_candidate_node(node, allow_settings_inputs=allow_settings_nav):
                            candidates.append((identity, window, node))
                    elif int(node.getRole()) in nav_roles:
                        name = (node.name or "").strip()
                        if name and name not in buttons:
                            buttons[name] = node
            if candidates:
                if allow_settings_nav:
                    for identity, window, node in candidates:
                        name = (node.name or "").strip().lower()
                        if any(marker in name for marker in _PREFERRED_COMPOSER_MARKERS):
                            return identity, node
                    return candidates[0][0], candidates[0][2]
                matched = [
                    (ident, nd, win) for ident, win, nd in candidates
                    if _is_strict_conversation_composer(nd) and (candidate_filter is None or candidate_filter(ident, nd))
                ]
                if require_unique and len(matched) > 1:
                    raise CaseFailed("ambiguous installed app composer across overlapping windows or controls")
                if matched:
                    if window_out is not None:
                        window_out.append(matched[0][2])
                    return matched[0][0], matched[0][1]
            # Only a complete pass over a settled shell can establish
            # absence. A deadline or stale inventory must never start setup.
            if probe_shell and not candidates and buttons.keys() & {"Files", "Settings", "All projects", "Open a folder…"}:
                raise CaseUnavailable("installed-app-composer-control-not-found")
            nav_target = None
            if allow_settings_nav:
                for lbl in ("Add AI provider", "AI providers"):
                    if lbl in buttons:
                        nav_target = (lbl, buttons[lbl])
                        break
                if nav_target is None and not settings_clicked and "Settings" in buttons:
                    nav_target = ("Settings", buttons["Settings"])
                    settings_clicked = True
            else:
                for lbl in ("Home", "New chat", "Back", "Close"):
                    if lbl in buttons:
                        nav_target = (lbl, buttons[lbl])
                        break
            if nav_target is not None:
                lbl, node = nav_target
                if last_clicked is None or last_clicked[0] != lbl or (now - last_clicked[1]) >= 1.0:
                    try:
                        action = node.queryAction()
                        if action.nActions > 0 and action.doAction(0) is True:
                            last_clicked = (lbl, now)
                    except Exception:
                        pass
        except (CaseUnavailable, CaseFailed):
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-app-composer-inventory-unavailable") from None
        time.sleep(0.15)
    if probe_shell:
        raise CaseUnavailable("installed-app-composer-inventory-unavailable")
    raise CaseUnavailable("installed-app-composer-control-not-found")


def _read_atspi_text(node) -> str:
    try:
        text_iface = node.queryText()
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return ""
    except Exception as error:
        if _is_stale_atspi_error(error):
            return ""
        raise CaseFailed(f"installed app composer AT-SPI queryText() failed unexpectedly: {type(error).__name__}: {error}") from None
    if text_iface is None:
        return ""
    try:
        length = text_iface.characterCount
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return ""
    except Exception as error:
        if _is_stale_atspi_error(error):
            return ""
        raise CaseFailed(f"installed app composer AT-SPI characterCount failed unexpectedly: {type(error).__name__}: {error}") from None
    if type(length) is not int or length < 0:
        raise CaseFailed("installed app composer returned invalid AT-SPI text length")
    if length == 0:
        return ""
    try:
        return text_iface.getText(0, min(length, 65536))
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return ""
    except Exception as error:
        if _is_stale_atspi_error(error):
            return ""
        raise CaseFailed(f"installed app composer AT-SPI getText() failed unexpectedly: {type(error).__name__}: {error}") from None


def _focus_composer(node) -> bool | None:
    try:
        component = node.queryComponent()
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return None
    except Exception as error:
        if _is_stale_atspi_error(error):
            return None
        raise CaseFailed(f"installed app composer AT-SPI queryComponent() failed unexpectedly: {type(error).__name__}: {error}") from None
    if component is None:
        return None
    try:
        return bool(component.grabFocus())
    except _ATSPI_INTERFACE_UNAVAILABLE:
        return None
    except Exception as error:
        if _is_stale_atspi_error(error):
            return None
        raise CaseFailed(f"installed app composer AT-SPI grabFocus() failed unexpectedly: {type(error).__name__}: {error}") from None


def execute_text_and_image_clipboard(binding: dict, root: Path) -> dict:
    """Exercise X11 CLIPBOARD text + image paste into the installed app's active composer via AT-SPI."""
    xclip_bin, xdotool_bin = shutil.which("xclip"), shutil.which("xdotool")
    if not xclip_bin or not xdotool_bin:
        return retain(
            binding, "clipboard", "text-and-image-clipboard", root, "unverified",
            {"reason": "installed-desktop-clipboard-tools-unavailable",
             "xclip_present": bool(xclip_bin), "xdotool_present": bool(xdotool_bin)},
        )

    marker = f"pw-clipboard-marker-{secrets.token_hex(8)}"
    observations: dict = {
        "marker_length": len(marker),
        "sub_assertions": {"text_clipboard_paste": "not_run", "image_clipboard_paste": "unverified"},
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

            env = _clipboard_env(app)
            with contextlib.ExitStack() as stack:
                ui = stack.enter_context(DesktopUI(app))
                observations["onboarding_dismissed"] = _dismiss_onboarding_if_present(ui)
                composer_win: list = []
                try:
                    identity, composer = _find_installed_composer(ui, timeout=4.0, allow_settings_nav=False,
                        require_unique=True, probe_shell=True, window_out=composer_win)
                except CaseUnavailable as first_err:
                    if str(first_err) != "installed-app-composer-control-not-found":
                        raise
                    project_dir = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="pw-clipboard-project-"))).resolve()
                    provider = stack.enter_context(ProviderFixture.gui([{"name": "command", "arguments": {"command": "true"}}]))
                    turn = stack.enter_context(GuiToolTurn(app, provider, project_dir))
                    observations["session_setup"] = dict(turn.observations)
                    _invoke_named_control(ui, ("Got it",), timeout=2.0)
                    identity, composer = _find_installed_composer(ui, timeout=20.0, allow_settings_nav=False,
                        require_unique=True, window_out=composer_win)
                expected_window = composer_win[0] if composer_win else None
                observations["composer"] = {"pid": identity.get("pid"), "role": int(composer.getRole()), "name": composer.name or ""}
                target_wid: str | None = None
                candidate_pids = [
                    pid for pid in (identity.get("pid"), getattr(app.process, "pid", None))
                    if isinstance(pid, int) and pid > 0
                ]

                def _refresh_live():
                    nonlocal composer
                    try:
                        if target_wid is not None:
                            composer = _refresh_composer_in_window(
                                ui, env, xdotool_bin, target_wid, 1.5,
                                expected_identity=identity, pids=candidate_pids, expected_window=expected_window,
                            )
                        else:
                            _, composer = _find_installed_composer(
                                ui, timeout=1.5, allow_settings_nav=False,
                                expected_window=expected_window, require_unique=True,
                                candidate_filter=lambda ident, _n: isinstance(ident, dict) and ident == identity,
                            )
                    except CaseUnavailable:
                        pass
                    return composer

                def _focus_live() -> bool | None:
                    res = _focus_composer(composer)
                    return res if res is not None else _focus_composer(_refresh_live())

                def _center_live() -> tuple[int, int] | None:
                    pt = _composer_center(ui, composer)
                    return pt if (pt is not None or _focus_composer(composer) is True) else _composer_center(ui, _refresh_live())

                focused = _focus_live()
                observations["composer_focused"] = bool(focused)
                if focused is False:
                    raise CaseFailed("installed app composer refused AT-SPI grabFocus()")
                if focused is None:
                    observations["composer_component_unavailable"] = True

                click_point = _center_live()
                if click_point is not None:
                    observations["composer_center"] = {"x": click_point[0], "y": click_point[1]}
                if focused is not True and click_point is None:
                    raise CaseUnavailable("installed-app-composer-component-unavailable")
                _set_x11_clipboard(marker, env, xclip_bin)
                target_wid = _send_paste_keystroke(
                    env, xdotool_bin, window_id=identity.get("window_id"), pids=candidate_pids,
                    focus_callback=_focus_live, click_point=click_point,
                    geometry_callback=_center_live,
                    focus_state_callback=lambda: _composer_has_atspi_focus(ui, composer),
                )
                observations["paste_target_window_id"] = target_wid

                deadline = time.monotonic() + 3.0
                observed_text, matched, observation_channel, refreshed_once = "", False, "none", False
                while time.monotonic() < deadline:
                    read_error: CaseFailed | None = None
                    try:
                        observed_text = _read_atspi_text(composer)
                    except CaseFailed as err:
                        if refreshed_once:
                            raise
                        read_error, observed_text = err, ""
                    if marker in observed_text:
                        matched, observation_channel = True, "atspi_text"
                        break
                    if (read_error is not None or not observed_text) and not refreshed_once:
                        refreshed_once = True
                        try:
                            composer = _refresh_composer_in_window(
                                ui, env, xdotool_bin, target_wid, 1.5,
                                expected_identity=identity, pids=candidate_pids, expected_window=expected_window,
                            )
                            observed_text = _read_atspi_text(composer)
                            if marker in observed_text:
                                matched, observation_channel = True, "atspi_text"
                                break
                        except CaseUnavailable:
                            if read_error is not None:
                                raise read_error from None
                    time.sleep(0.1)

                if not matched:
                    readback_text, readback_matched = _readback_pasted_via_app_copy(
                        composer, env, xclip_bin, xdotool_bin, marker,
                        ui=ui, window_id=target_wid, pids=candidate_pids,
                        expected_identity=identity, expected_window=expected_window,
                    )
                    if readback_matched:
                        observed_text, matched, observation_channel = readback_text, True, "app_copy_readback"

                observations["composer_text_length"] = len(observed_text)
                observations["marker_observed_in_composer_atspi"] = observation_channel == "atspi_text"
                observations["observation_channel"] = observation_channel
                if not matched:
                    observations["sub_assertions"]["text_clipboard_paste"] = "failed"
                    raise CaseFailed("installed app composer did not receive pasted X11 CLIPBOARD text marker via AT-SPI or copy readback")
                observations["sub_assertions"]["text_clipboard_paste"] = "passed"

                try:
                    observations["image_clipboard"] = verify_image_clipboard_paste(
                        ui, env, xclip_bin,
                        lambda: _send_paste_keystroke(
                            env, xdotool_bin, window_id=target_wid, pids=candidate_pids,
                            focus_callback=_focus_live, click_point=click_point,
                            geometry_callback=_center_live,
                            focus_state_callback=lambda: _composer_has_atspi_focus(ui, composer),
                        ),
                    )
                except CaseFailed:
                    observations["sub_assertions"]["image_clipboard_paste"] = "failed"
                    raise
                observations["sub_assertions"]["image_clipboard_paste"] = "passed"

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

    return retain(binding, "clipboard", "text-and-image-clipboard", root, status, observations, app.streams())
