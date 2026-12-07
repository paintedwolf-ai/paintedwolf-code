"""Real installed-product IME and dead-key compose driver (input/ime-and-dead-keys).

Honest contract (Decisions 080/083/087/095):
- Requires an active session IME daemon (IBus or Fcitx5) and real key-event composition
  (never faking dead-key or IME behavior via wtype or direct Unicode string injection).
- Raises CaseUnavailable("ime-daemon-or-compose-unavailable") when no active IME daemon
  or dead-key compose driver is present so bare runners report status="unverified".
- When active, drives dead-key compose sequences (dead_acute+e -> é, dead_tilde+n -> ñ)
  and IME preedit/commit into a focused AT-SPI editable control of the installed app,
  verifying exact composed UTF-8 text and rejecting raw uncomposed fallbacks.
"""
from __future__ import annotations

import os
from pathlib import Path
import shutil
import subprocess
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window
from .records import CaseFailed, CaseUnavailable, retain

IME_DEAD_KEY_CASES = frozenset({
    ("input", "ime-and-dead-keys"),
})

_IME_DBUS_SERVICES = (
    ("ibus", "org.freedesktop.IBus"),
    ("fcitx5", "org.fcitx.Fcitx5"),
    ("ibus-portal", "org.freedesktop.portal.IBus"),
)
_IME_PROCESS_NAMES = (
    ("ibus", "ibus-daemon"),
    ("fcitx5", "fcitx5"),
)
_IME_ENV_VARS = ("GTK_IM_MODULE", "QT_IM_MODULE", "XMODIFIERS")

# (keysym_sequence, expected_composed_char, forbidden_raw_fallbacks)
_DEAD_KEY_PROBES = (
    (("dead_acute", "e"), "\u00e9", ("'e", "\u00b4e")),
    (("dead_tilde", "n"), "\u00f1", ("~n",)),
)


def _dbus_name_has_owner(env: dict[str, str], bus_name: str) -> bool:
    if not shutil.which("gdbus"):
        return False
    res = subprocess.run(
        [
            "gdbus", "call", "--session",
            "--dest", "org.freedesktop.DBus",
            "--object-path", "/org/freedesktop/DBus",
            "--method", "org.freedesktop.DBus.NameHasOwner",
            bus_name,
        ],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    stdout = (res.stdout or b"").decode("utf-8", "replace").lower()
    return res.returncode == 0 and "true" in stdout


def _detect_ime_daemon(env: dict[str, str]) -> dict:
    """Detect an active session IME daemon (IBus or Fcitx5) and configured IM environment."""
    configured_env = {k: env[k] for k in _IME_ENV_VARS if env.get(k)}

    for backend, bus_name in _IME_DBUS_SERVICES:
        if _dbus_name_has_owner(env, bus_name):
            return {
                "backend": backend,
                "detection": "dbus",
                "bus_name": bus_name,
                "configured_env": configured_env,
            }

    if shutil.which("pgrep"):
        for backend, proc_name in _IME_PROCESS_NAMES:
            res = subprocess.run(
                ["pgrep", "-x", proc_name],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=env,
                timeout=5,
                check=False,
            )
            if res.returncode == 0 and configured_env:
                return {
                    "backend": backend,
                    "detection": "process",
                    "process_name": proc_name,
                    "configured_env": configured_env,
                }

    raise CaseUnavailable("ime-daemon-or-compose-unavailable")


def _check_compose_driver(env: dict[str, str], session: dict) -> str:
    """Verify a real key-event compose driver exists (never faking via wtype Unicode injection)."""
    session_type = (session.get("Type") or env.get("XDG_SESSION_TYPE") or "").lower()
    if session_type == "wayland":
        # Decision 087: never use wtype Unicode injection to fake dead-key/IME composition.
        raise CaseUnavailable("ime-daemon-or-compose-unavailable")
    if env.get("DISPLAY") and shutil.which("xdotool"):
        return "xdotool-keysym"
    raise CaseUnavailable("ime-daemon-or-compose-unavailable")


def _send_keysyms(env: dict[str, str], driver: str, keysyms: tuple[str, ...]) -> None:
    """Send raw keysym events (never literal Unicode strings) through the active compose driver."""
    if driver != "xdotool-keysym":
        raise CaseUnavailable("ime-daemon-or-compose-unavailable")
    for keysym in keysyms:
        res = subprocess.run(
            ["xdotool", "key", "--clearmodifiers", keysym],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            timeout=5,
            check=False,
        )
        if res.returncode != 0:
            stderr = (res.stderr or b"").decode("utf-8", "replace").strip()
            raise CaseFailed(f"dead-key/IME keysym injection failed for {keysym!r}: {stderr}")
        time.sleep(0.05)


def _find_editable_entry(ui: DesktopUI):
    """Locate a visible editable text control owned by the installed application."""
    editable_roles = {
        role
        for role in (
            getattr(ui.api, "ROLE_ENTRY", None),
            getattr(ui.api, "ROLE_TEXT", None),
        )
        if role is not None
    }
    deadline = time.monotonic() + 5.0
    for _identity, window in ui.windows(deadline):
        for node in ui.descendants(window, deadline):
            if node.getRole() in editable_roles and ui.visible(node):
                try:
                    node.queryText()
                except Exception:
                    continue
                return node
    raise CaseFailed("installed app exposed no visible editable AT-SPI text entry for IME/dead-key verification")


def _focus_entry(node) -> None:
    try:
        comp = node.queryComponent()
        if comp.grabFocus() is True:
            return
    except Exception:
        pass
    try:
        action = node.queryAction()
        if action.nActions >= 1:
            action.doAction(0)
            return
    except Exception:
        pass


def _read_entry_text(node) -> str:
    try:
        text_iface = node.queryText()
        return str(text_iface.getText(0, -1))
    except Exception as error:
        raise CaseFailed(f"failed to read AT-SPI text from focused entry: {error}") from None


def _verify_app_alive_and_focused(app: InstalledApp) -> dict:
    if app.process.poll() is not None:
        raise CaseFailed(f"installed app exited unexpectedly (rc={app.process.returncode})")
    health = app.request("GET", "/health")
    if health["status"] != 200:
        raise CaseFailed(f"installed app engine /health returned {health['status']}")
    window = interactive_window(app)
    if not window.get("visible") or window.get("defunct"):
        raise CaseFailed(f"installed app window failed focus/visibility check: {window}")
    return {"health": health["status"], "interactive_window": window}


def _exercise_ime_preedit_and_commit(
    node,
    env: dict[str, str],
    driver: str,
    ime_info: dict,
) -> dict:
    """Exercise IME preedit + commit via Ctrl+Shift+u hex preedit sequence and verify UTF-8 commit.

    Both GTK/IBus and Fcitx5 support Ctrl+Shift+u <hex> Return as a real IME preedit/commit
    composition path (distinct from X11 Compose dead keys). If the session IME daemon does
    not commit the preedit sequence, fail closed on raw uncomposed text or raise CaseUnavailable
    if no preedit handler is active.
    """
    before = _read_entry_text(node)
    expected = "\u00e8"
    # Phase 1: send real IME preedit keys WITHOUT the commit key and observe uncommitted state.
    _send_keysyms(env, driver, ("ctrl+shift+u", "0", "0", "e", "8"))
    time.sleep(0.15)
    during_preedit = _read_entry_text(node)
    preedit_delta = during_preedit[len(before):] if during_preedit.startswith(before) else during_preedit

    # Phase 2: send the commit key and verify the composed UTF-8 character commits cleanly.
    _send_keysyms(env, driver, ("Return",))
    time.sleep(0.2)
    after_commit = _read_entry_text(node)
    delta = after_commit[len(before):] if after_commit.startswith(before) else after_commit

    if expected in preedit_delta or (expected in delta and during_preedit == after_commit):
        raise CaseFailed(
            f"IME preedit phase was not distinct from committed text: during_preedit={preedit_delta!r} after_commit={delta!r}"
        )
    if expected in delta:
        return {
            "backend": ime_info["backend"],
            "expected": expected,
            "during_preedit": preedit_delta,
            "after_commit": delta,
            "observed_delta": delta,
            "preedit_distinct_from_committed": True,
            "committed": True,
        }
    if any(raw in delta.lower() for raw in ("u00e8", "00e8")):
        raise CaseFailed(
            f"IME preedit fell back to raw uncomposed keystrokes {delta!r} instead of {expected!r}"
        )
    raise CaseUnavailable("ime-preedit-commit-not-active-in-session")


def execute_ime_and_dead_keys(binding: dict, root: Path) -> dict:
    """Verify real dead-key composition and IME preedit/commit in the installed application."""
    observations: dict = {
        "sub_assertions": {
            "dead_key_compose": "not_run",
            "ime_preedit_and_commit": "not_run",
        }
    }
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["initial"] = _verify_app_alive_and_focused(app)
            session = app.observations.get("session", {})
            env = dict(os.environ)
            env.update(session_environment(session))

            ime_info = _detect_ime_daemon(env)
            observations["ime_daemon"] = ime_info
            driver = _check_compose_driver(env, session)
            observations["compose_driver"] = driver

            with DesktopUI(app) as ui:
                entry = _find_editable_entry(ui)
                _focus_entry(entry)
                before_dead = _read_entry_text(entry)

                dead_results: list[dict] = []
                for keysyms, expected_char, forbidden_raw in _DEAD_KEY_PROBES:
                    _send_keysyms(env, driver, keysyms)
                    time.sleep(0.15)
                    current = _read_entry_text(entry)
                    delta = current[len(before_dead):] if current.startswith(before_dead) else current
                    if expected_char not in delta:
                        if any(raw in delta for raw in forbidden_raw):
                            raise CaseFailed(
                                f"dead-key sequence {keysyms!r} produced raw uncomposed text {delta!r} instead of {expected_char!r}"
                            )
                        raise CaseFailed(
                            f"dead-key sequence {keysyms!r} did not compose {expected_char!r}; observed {delta!r}"
                        )
                    dead_results.append({
                        "keysyms": list(keysyms),
                        "expected": expected_char,
                        "composed": True,
                    })
                    before_dead = current

                observations["dead_key_probes"] = dead_results
                observations["sub_assertions"]["dead_key_compose"] = "passed"

                try:
                    preedit = _exercise_ime_preedit_and_commit(entry, env, driver, ime_info)
                    observations["ime_preedit"] = preedit
                    observations["sub_assertions"]["ime_preedit_and_commit"] = "passed"
                    observations["after_input"] = _verify_app_alive_and_focused(app)
                    status = "passed"
                except CaseUnavailable as error:
                    observations["sub_assertions"]["ime_preedit_and_commit"] = f"unverified: {error}"
                    observations["reason"] = str(error)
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

    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(binding, "input", "ime-and-dead-keys", root, status, observations, app.streams())


def execute_ime_dead_keys_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) == ("input", "ime-and-dead-keys"):
        return execute_ime_and_dead_keys(binding, root)
    return retain(binding, capability, case, root, "unverified", {"reason": "unknown-ime-dead-keys-case"})
