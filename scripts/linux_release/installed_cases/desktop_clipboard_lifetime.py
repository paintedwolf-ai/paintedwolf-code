"""Real installed-product drivers for clipboard/no-clipboard-manager and clipboard/ownership-lifetime."""
from __future__ import annotations

import ctypes
import os
from pathlib import Path
import shutil
import signal
import subprocess
import time
import uuid

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .records import CaseFailed, CaseUnavailable, retain
from .x11.ownership import (
    activate_x11_window_with_reason,
    active_x11_window,
    x11_point_in_window,
)

CLIPBOARD_LIFETIME_CASES = frozenset({
    ("clipboard", "no-clipboard-manager"),
    ("clipboard", "ownership-lifetime"),
})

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


def _detect_clipboard_managers(display: str) -> list[int]:
    """The ICCCM clipboard manager owns CLIPBOARD_MANAGER on this X server."""
    try:
        x11 = ctypes.CDLL("libX11.so.6")
    except OSError as exc:
        raise CaseUnavailable("clipboard-manager-selection-library-unavailable") from exc
    x11.XOpenDisplay.argtypes = [ctypes.c_char_p]
    x11.XOpenDisplay.restype = ctypes.c_void_p
    x11.XInternAtom.argtypes = [ctypes.c_void_p, ctypes.c_char_p, ctypes.c_int]
    x11.XInternAtom.restype = ctypes.c_ulong
    x11.XGetSelectionOwner.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
    x11.XGetSelectionOwner.restype = ctypes.c_ulong
    x11.XCloseDisplay.argtypes = [ctypes.c_void_p]
    connection = x11.XOpenDisplay(display.encode())
    if not connection:
        raise CaseUnavailable("clipboard-manager-selection-display-unavailable")
    try:
        atom = x11.XInternAtom(connection, b"CLIPBOARD_MANAGER", 1)
        owner = x11.XGetSelectionOwner(connection, atom) if atom else 0
        return [owner] if owner else []
    finally:
        x11.XCloseDisplay(connection)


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


def _read_clipboard(env: dict[str, str], xclip_bin: str, *, timeout: float = 5.0) -> dict:
    started = time.monotonic()
    try:
        result = subprocess.run(
            [xclip_bin, "-selection", "clipboard", "-o"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=timeout,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise CaseFailed("xclip CLIPBOARD read hung waiting on selection owner") from None
    return {
        "returncode": result.returncode,
        "text": result.stdout.decode("utf-8", errors="replace"),
        "stderr": result.stderr.decode("utf-8", errors="replace").strip()[:200],
        "elapsed_seconds": round(max(time.monotonic() - started, 0.0), 4),
    }


def _write_clipboard(env: dict[str, str], xclip_bin: str, text: str, *, timeout: float = 5.0) -> int | None:
    """Write CLIPBOARD via xclip -i with stdout/stderr=DEVNULL so the background owner never deadlocks pipes."""
    proc = subprocess.Popen(
        [xclip_bin, "-selection", "clipboard", "-i"],
        stdin=subprocess.PIPE,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        env=env,
        start_new_session=True,
    )
    try:
        proc.communicate(text.encode("utf-8"), timeout=timeout)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.communicate()
        raise CaseFailed("xclip CLIPBOARD write hung during replacement ownership handoff") from None
    if proc.returncode != 0:
        raise CaseUnavailable(f"xclip-write-failed: rc={proc.returncode}")
    return getattr(proc, "pid", None) if isinstance(getattr(proc, "pid", None), int) else None


def _reap_clipboard_owner(pgid: int | None) -> None:
    if isinstance(pgid, int) and pgid > 0:
        try:
            os.killpg(pgid, signal.SIGTERM)
        except OSError:
            pass


def _find_visible_node(
    ui: DesktopUI,
    *,
    exact_name: str | None = None,
    roles: set[int] | None = None,
    timeout: float = 8.0,
):
    deadline = time.monotonic() + timeout
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        try:
            for identity, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if not ui.visible(node):
                        continue
                    if roles is not None and int(node.getRole()) not in roles:
                        continue
                    if exact_name is None or (node.name or "").strip() == exact_name:
                        return identity, node
        except CaseUnavailable:
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-clipboard-ui-inventory-unavailable") from None
        time.sleep(0.1)
    target = exact_name or "editable-entry"
    raise CaseUnavailable(f"installed-clipboard-control-not-found:{target}")


_ONBOARDING_BUTTONS = (
    "Skip",
    "Continue without a local model",
    "Continue without configuring a model",
    "Continue",
    "Get started",
)


def _activate_control(node) -> bool:
    try:
        action = node.queryAction()
        return action.nActions > 0 and action.doAction(0) is True
    except Exception:
        return False


def _find_or_open_editable_entry(ui: DesktopUI, *, timeout: float = 20.0):
    """Single-pass AT-SPI loop: dismiss onboarding and open an editable entry without toggle-closing Settings."""
    nav_roles = {
        int(ui.api.ROLE_PUSH_BUTTON),
        int(ui.api.ROLE_PAGE_TAB),
        int(ui.api.ROLE_LIST_ITEM),
    }
    radio_role = getattr(ui.api, "ROLE_RADIO_BUTTON", None)
    entry_roles = {
        int(ui.api.ROLE_ENTRY),
        int(ui.api.ROLE_TEXT),
        int(getattr(ui.api, "ROLE_DOCUMENT_TEXT", ui.api.ROLE_TEXT)),
        int(getattr(ui.api, "ROLE_PARAGRAPH", ui.api.ROLE_TEXT)),
    }
    editable_state = getattr(ui.api, "STATE_EDITABLE", None)
    deadline = time.monotonic() + timeout
    dismissed: list[str] = []
    navigated: list[str] = []
    settings_clicked = False
    radio_selected = False
    last_clicked: tuple[str, float] | None = None

    while ui.app.process.poll() is None and time.monotonic() < deadline:
        now = time.monotonic()
        scan_deadline = min(deadline, now + 5.0)
        buttons: dict[str, object] = {}
        radios: dict[str, object] = {}
        entries: list[tuple[dict, object]] = []
        try:
            for identity, window in ui.windows(scan_deadline):
                for node in ui.descendants(window, scan_deadline):
                    if not ui.visible(node):
                        continue
                    role = int(node.getRole())
                    name = (node.name or "").strip()
                    if role in entry_roles:
                        if editable_state is None or node.getState().contains(editable_state):
                            entries.append((identity, node))
                    if role in nav_roles and name and name not in buttons:
                        buttons[name] = node
                    elif radio_role is not None and role == int(radio_role) and name and name not in radios:
                        radios[name] = node
        except CaseUnavailable:
            pass
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-clipboard-ui-inventory-unavailable") from None

        if entries:
            for identity, node in entries:
                lname = (node.name or "").lower()
                if "search" not in lname and "filter" not in lname:
                    return identity, node, dismissed, navigated
            return entries[0][0], entries[0][1], dismissed, navigated

        target: tuple[str, object, list[str]] | None = None
        for lbl in _ONBOARDING_BUTTONS:
            if lbl in buttons:
                target = (lbl, buttons[lbl], dismissed)
                break
        if target is None and not radio_selected:
            for rname, rnode in radios.items():
                if "Files and chat" in rname:
                    target = ("Files and chat", rnode, dismissed)
                    radio_selected = True
                    break
        if target is None:
            for lbl in ("Add AI provider", "AI providers"):
                if lbl in buttons:
                    target = (lbl, buttons[lbl], navigated)
                    break
        if target is None and not settings_clicked and "Settings" in buttons:
            target = ("Settings", buttons["Settings"], navigated)
            settings_clicked = True

        if target is not None:
            lbl, node, bucket = target
            if last_clicked is None or last_clicked[0] != lbl or (now - last_clicked[1]) >= 1.0:
                if _activate_control(node):
                    bucket.append(lbl)
                    last_clicked = (lbl, now)
        time.sleep(0.15)
    raise CaseUnavailable("installed-clipboard-control-not-found:editable-entry")


def _require_owned_selection(entry, canary: str) -> None:
    deadline = time.monotonic() + 5
    while True:
        try:
            text = entry.queryText()
            if (text.characterCount == len(canary) and text.getNSelections() == 1
                    and tuple(text.getSelection(0)) == (0, len(canary))
                    and text.getText(0, len(canary)) == canary):
                return
        except Exception as error:
            raise CaseFailed("installed clipboard selection could not be observed") from error
        if time.monotonic() >= deadline:
            raise CaseFailed("installed clipboard entry did not select the exact fixture")
        time.sleep(0.05)


def _await_copy_handoff(env, xclip_bin, canary) -> int:
    # Dispatching Ctrl+C is asynchronous. A prior owner can still respond
    # until the installed app processes the copy. Never repeat the gesture.
    deadline = time.monotonic() + 5
    attempts = 0
    while True:
        attempts += 1
        receipt = _read_clipboard(env, xclip_bin, timeout=5.0)
        if receipt["returncode"] == 0 and receipt["text"] == canary:
            return attempts
        if time.monotonic() >= deadline:
            raise CaseFailed("installed app did not serve copied CLIPBOARD canary while running")
        time.sleep(0.05)


def _copy_canary_from_installed_app(
    app: InstalledApp,
    ui: DesktopUI,
    env: dict[str, str],
    xdotool_bin: str,
    canary: str,
) -> dict:
    identity, entry, dismissed, navigated = _find_or_open_editable_entry(ui, timeout=20.0)

    candidate_pids = [
        pid
        for pid in (identity.get("pid"), getattr(app.process, "pid", None))
        if isinstance(pid, int) and pid > 0
    ]
    act_diag: dict = {}
    wid, act_error = activate_x11_window_with_reason(
        env,
        xdotool_bin,
        window_id=identity.get("window_id"),
        pids=candidate_pids or None,
        diag=act_diag,
    )
    if not wid:
        raise CaseUnavailable(act_error or "x11-window-activation-failed")
    used_windowfocus_fallback = act_diag.get("windowfocus_rc") is not None

    try:
        entry.queryComponent().grabFocus()
    except Exception:
        pass
    try:
        ext = entry.queryComponent().getExtents(ui.api.DESKTOP_COORDS)
        if ext.width > 0 and ext.height > 0:
            cx = int(ext.x + ext.width // 2)
            cy = int(ext.y + ext.height // 2)
            if x11_point_in_window(env, xdotool_bin, wid, cx, cy) and active_x11_window(env, xdotool_bin) == wid:
                subprocess.run(
                    [xdotool_bin, "mousemove", str(cx), str(cy), "click", "1"],
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                    env=env,
                    timeout=5,
                    check=False,
                )
    except Exception:
        pass

    if active_x11_window(env, xdotool_bin) != wid:
        raise CaseUnavailable("x11-window-activation-failed")

    name, role = entry.name, entry.getRole()
    for cmd in (
        [xdotool_bin, "key", "--clearmodifiers", "ctrl+a"],
        [xdotool_bin, "type", "--clearmodifiers", "--delay", "10", canary],
        [xdotool_bin, "key", "--clearmodifiers", "ctrl+a"],
        [xdotool_bin, "key", "--clearmodifiers", "ctrl+c"],
    ):
        if cmd[-1] == "ctrl+c":
            _require_owned_selection(entry, canary)
        if not ui._wait_for_entry_focus(role, name, identity, require_showing=True, dialog_name=None, node=entry):
            raise CaseFailed("installed clipboard entry lost ownership or focus")
        if active_x11_window(env, xdotool_bin) != wid:
            raise CaseFailed("installed clipboard window lost focus before keyboard input")
        res = subprocess.run(
            cmd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
        if res.returncode != 0:
            raise CaseUnavailable(
                f"xdotool-clipboard-copy-failed: cmd={cmd[1]} rc={res.returncode} stderr={res.stderr[:200]!r}"
            )

    return {
        "dismissed_modals": dismissed,
        "navigated": navigated,
        "entry_name": (entry.name or "").strip(),
        "entry_role": int(entry.getRole()),
        "window_id": wid,
        "used_windowfocus_fallback": used_windowfocus_fallback,
    }


def _run_clipboard_case(binding: dict, case: str, root: Path, *, verify_replacement: bool) -> dict:
    xclip_bin = shutil.which("xclip")
    xdotool_bin = shutil.which("xdotool")
    if not xclip_bin or not xdotool_bin:
        missing = "xclip" if not xclip_bin else "xdotool"
        return retain(
            binding,
            "clipboard",
            case,
            root,
            "unverified",
            {"reason": f"{missing}-unavailable"},
        )

    canary = f"PW-CLIPBOARD-{uuid.uuid4().hex.upper()}"
    replacement = f"PW-REPLACEMENT-{uuid.uuid4().hex.upper()}"
    observations: dict = {
        "canary_length": len(canary),
    }
    app = InstalledApp(binding)
    status = "failed"
    env: dict[str, str] | None = None
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            health = app.request("GET", "/health")
            observations["engine_health"] = health["status"]
            if health["status"] != 200:
                raise CaseFailed(f"installed app engine /health returned {health['status']}")

            session = app.observations.get("session", {})
            if isinstance(session, dict) and session.get("Type") == "wayland":
                raise CaseUnavailable("x11-clipboard-driver-requires-x11-session")

            env = dict(os.environ)
            env.update(session_environment(session))
            env["LC_ALL"] = "C"
            managers = _detect_clipboard_managers(env["DISPLAY"])
            observations["clipboard_managers_detected"] = managers
            if case == "no-clipboard-manager" and managers:
                raise CaseUnavailable("clipboard-manager-present-in-session")

            with DesktopUI(app) as ui:
                observations["copy_interaction"] = _copy_canary_from_installed_app(
                    app, ui, env, xdotool_bin, canary
                )

            observations["copy_handoff_reads"] = _await_copy_handoff(env, xclip_bin, canary)
            reads_while_running: list[dict] = []
            for _ in range(2):
                read_obs = _read_clipboard(env, xclip_bin, timeout=5.0)
                reads_while_running.append({
                    "returncode": read_obs["returncode"],
                    "matched_canary": read_obs["text"] == canary,
                    "elapsed_seconds": read_obs["elapsed_seconds"],
                    "stderr": read_obs["stderr"],
                })
                if read_obs["returncode"] != 0 or read_obs["text"] != canary:
                    observations["reads_while_running"] = reads_while_running
                    raise CaseFailed(
                        f"installed app did not serve copied CLIPBOARD canary while running (rc={read_obs['returncode']})"
                    )
            observations["reads_while_running"] = reads_while_running

            post_health = app.request("GET", "/health")
            observations["engine_health_after_copy"] = post_health["status"]
            if post_health["status"] != 200:
                raise CaseFailed(f"installed app engine unhealthy after copy: {post_health['status']}")

            if app.process.poll() is not None:
                raise CaseFailed("clipboard owner exited before controlled shutdown")

        # stop_stack asks the process group to terminate. Neither a crash
        # nor a forced SIGKILL proves a successful clipboard handoff.
        assert env is not None
        code = app.observations.get("exit_code")
        if (type(code) is not int or code not in {0, -signal.SIGTERM}
                or app.observations.get("capture_complete") is not True or app.observations.get("output_limit")):
            raise CaseFailed("clipboard owner desktop did not shut down cleanly")
        post_exit = _read_clipboard(env, xclip_bin, timeout=5.0)
        observations["post_exit_read"] = {
            "returncode": post_exit["returncode"],
            "still_served_canary": post_exit["text"] == canary,
            "elapsed_seconds": post_exit["elapsed_seconds"],
            "stderr": post_exit["stderr"],
        }
        if case == "no-clipboard-manager" and post_exit["returncode"] == 0 and post_exit["text"] == canary:
            raise CaseUnavailable("hidden-clipboard-manager-persisted-selection-after-exit")

        if verify_replacement:
            owner_pgid = _write_clipboard(env, xclip_bin, replacement, timeout=5.0)
            try:
                after_replace = _read_clipboard(env, xclip_bin, timeout=5.0)
            finally:
                _reap_clipboard_owner(owner_pgid)
            observations["replacement_read"] = {
                "returncode": after_replace["returncode"],
                "matched_replacement": after_replace["text"] == replacement,
                "elapsed_seconds": after_replace["elapsed_seconds"],
                "stderr": after_replace["stderr"],
            }
            if after_replace["returncode"] != 0 or after_replace["text"] != replacement:
                raise CaseFailed("CLIPBOARD replacement ownership handoff did not serve replacement text")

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

    if status == "passed" and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(
        binding,
        "clipboard",
        case,
        root,
        status,
        observations,
        app.streams(),
    )


def execute_clipboard_lifetime_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) == ("clipboard", "no-clipboard-manager"):
        return _run_clipboard_case(binding, case, root, verify_replacement=False)
    if (capability, case) == ("clipboard", "ownership-lifetime"):
        return _run_clipboard_case(binding, case, root, verify_replacement=True)
    return retain(binding, capability, case, root, "unverified", {"reason": "unknown-clipboard-lifetime-case"})
