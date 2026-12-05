"""Real installed-product clipboard driver using X11 CLIPBOARD + AT-SPI composer observation."""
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


def _clipboard_env(app: InstalledApp) -> dict[str, str]:
    env = dict(os.environ)
    env.update(session_environment(app.observations.get("session", {})))
    env["LC_ALL"] = "C"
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
            pid = int(entry.name)
            ppid = int(fields[1])
            children.setdefault(ppid, []).append(pid)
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


def _find_x11_window_id(
    env: dict[str, str], xdotool_bin: str, pids: list[int]
) -> str | None:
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


def _send_paste_keystroke(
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
            # Bare Xvfb without an EWMH WM lacks _NET_ACTIVE_WINDOW; fall back to windowfocus.
            subprocess.run(
                [xdotool_bin, "windowfocus", "--sync", target_wid],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                env=env,
                timeout=5,
                check=False,
            )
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


def _find_installed_composer(ui: DesktopUI, timeout: float = 20.0):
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
                for node in ui.descendants(window, scan_deadline):
                    if not ui.visible(node):
                        continue
                    if _is_editable_text_node(ui, node):
                        candidates.append((identity, node))
                    elif int(node.getRole()) in nav_roles:
                        name = (node.name or "").strip()
                        if name and name not in buttons:
                            buttons[name] = node
            if candidates:
                # Prefer a non-search composer entry if multiple editable nodes exist.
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


def _read_atspi_text(node) -> str:
    text_iface = node.queryText()
    length = text_iface.characterCount
    if type(length) is not int or length < 0:
        raise CaseFailed("installed app composer returned invalid AT-SPI text length")
    if length == 0:
        return ""
    return text_iface.getText(0, min(length, 65536))


def _focus_composer(node) -> bool:
    component = node.queryComponent()
    return bool(component.grabFocus())


def execute_text_and_image_clipboard(binding: dict, root: Path) -> dict:
    """Exercise X11 CLIPBOARD paste into the real installed app's composer via AT-SPI.

    Per Decisions 080/083:
    - Never uses host-to-host xclip -> xclip proxies; requires the running installed
      app's composer AT-SPI queryText() to contain the pasted unique marker.
    - Fails closed (CaseFailed) if the running app's composer does not receive the
      pasted text marker.
    - Separates text_clipboard_paste from image_clipboard_paste in sub_assertions
      and returns 'unverified' (never 'passed') until image-clipboard paste is also
      genuinely observed in the installed app.
    """
    xclip_bin = shutil.which("xclip")
    xdotool_bin = shutil.which("xdotool")
    if not xclip_bin or not xdotool_bin:
        return retain(
            binding,
            "clipboard",
            "text-and-image-clipboard",
            root,
            "unverified",
            {
                "reason": "installed-desktop-clipboard-tools-unavailable",
                "xclip_present": bool(xclip_bin),
                "xdotool_present": bool(xdotool_bin),
            },
        )

    marker = f"pw-clipboard-marker-{secrets.token_hex(8)}"
    observations: dict = {
        "marker_length": len(marker),
        "sub_assertions": {
            "text_clipboard_paste": "not_run",
            "image_clipboard_paste": "unverified",
        },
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
            with DesktopUI(app) as ui:
                observations["onboarding_dismissed"] = _dismiss_onboarding_if_present(ui)
                identity, composer = _find_installed_composer(ui)
                observations["composer"] = {
                    "pid": identity.get("pid"),
                    "role": int(composer.getRole()),
                    "name": composer.name or "",
                }
                focused = _focus_composer(composer)
                observations["composer_focused"] = focused
                if not focused:
                    raise CaseFailed("installed app composer refused AT-SPI grabFocus()")

                _set_x11_clipboard(marker, env, xclip_bin)
                candidate_pids = [
                    pid
                    for pid in (
                        identity.get("pid"),
                        getattr(app.process, "pid", None),
                    )
                    if isinstance(pid, int) and pid > 0
                ]
                target_wid = _send_paste_keystroke(
                    env,
                    xdotool_bin,
                    window_id=identity.get("window_id"),
                    pids=candidate_pids,
                )
                observations["paste_target_window_id"] = target_wid

                deadline = time.monotonic() + 5.0
                observed_text = ""
                matched = False
                while time.monotonic() < deadline:
                    observed_text = _read_atspi_text(composer)
                    if marker in observed_text:
                        matched = True
                        break
                    time.sleep(0.1)

                observations["composer_text_length"] = len(observed_text)
                observations["marker_observed_in_composer_atspi"] = matched
                if not matched:
                    observations["sub_assertions"]["text_clipboard_paste"] = "failed"
                    raise CaseFailed(
                        "installed app composer did not receive pasted X11 CLIPBOARD text marker via AT-SPI"
                    )
                observations["sub_assertions"]["text_clipboard_paste"] = "passed"

        # Text clipboard paste into the real installed app passed, but image-clipboard
        # paste observation into the running app is not yet wired without a private API
        # or attachment AT-SPI witness. Per Decision 080/083, never credit a partial pass.
        observations["reason"] = "image-clipboard-paste-unverified-after-text-paste-passed"
        observations["sub_assertions"]["image_clipboard_paste"] = (
            "unverified: installed-app-image-clipboard-attachment-observation-not-yet-wired"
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
        "clipboard",
        "text-and-image-clipboard",
        root,
        status,
        observations,
        app.streams(),
    )
