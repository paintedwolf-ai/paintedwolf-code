"""Installed Linux desktop Orca screen-reader and reduced-motion accessibility drivers."""
from __future__ import annotations

from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time

from .desktop_ui import DesktopUI
from .records import CaseFailed, CaseUnavailable

_DECORATION_NAMES = frozenset({"Close", "Close window", "Minimize", "Maximize", "Restore"})


def wait_for_portal_boolean(session: dict, namespace: str, key: str, expected: bool, reason: str) -> str:
    from . import desktop_a11y as a11y

    literal = "true" if expected else "false"
    forms = {f"(<{literal}>,)", f"(<<{literal}>>,)"}
    deadline = time.monotonic() + 5
    while True:
        observed = a11y._portal_read(session, namespace, key)
        if observed.strip() in forms:
            return observed
        if time.monotonic() >= deadline:
            error = CaseFailed(reason)
            error.observations = {"setting": key, "expected": expected, "portal_read": observed,
                                  "gsettings_read": a11y._gsettings_get(session, namespace, key)}
            raise error
        time.sleep(0.1)


def _collect_focusable_controls(ui: DesktopUI, *, limit: int = 8) -> list[tuple[str, str, object]]:
    """Return distinct visible named focusable app controls from the live installed app."""
    roles = {
        ui.api.ROLE_PUSH_BUTTON,
        ui.api.ROLE_ENTRY,
        ui.api.ROLE_PASSWORD_TEXT,
        getattr(ui.api, "ROLE_COMBO_BOX", -1),
    }
    state_focusable = getattr(ui.api, "STATE_FOCUSABLE", None)
    seen: set[str] = set()
    targets: list[tuple[str, str, object]] = []
    for _identity, window in ui.windows():
        for node in ui.descendants(window):
            if not ui.visible(node) or node.getRole() not in roles:
                continue
            name = (getattr(node, "name", "") or "").strip()
            if not name or name in _DECORATION_NAMES or name in seen:
                continue
            if state_focusable is not None and not node.getState().contains(state_focusable):
                continue
            seen.add(name)
            role_name = str(getattr(node, "getRoleName", lambda: str(node.getRole()))())
            targets.append((name, role_name, node))
            if len(targets) >= limit:
                return targets
    return targets


def _speech_lines_in(text: str) -> list[str]:
    return [line.strip() for line in text.splitlines() if "SPEECH OUTPUT" in line]


def _run_orca_navigation(binding: dict) -> tuple[dict, dict[str, bytes]]:
    from . import desktop_a11y as a11y

    orca_bin = shutil.which("orca")
    if orca_bin is None:
        raise CaseUnavailable("orca-screen-reader-unavailable")
    app = a11y.InstalledApp(binding)
    orca_proc: subprocess.Popen | None = None
    navigation_steps: list[dict] = []
    orca_alive_before_shutdown = False
    with tempfile.TemporaryDirectory(prefix="pw-orca-") as tmpdir:
        debug_file = Path(tmpdir) / "orca.debug"
        try:
            with app:
                session = app.observations["session"]
                version_res = a11y._run_session_command(session, [orca_bin, "--version"], timeout=10.0)
                orca_version = (version_res.stdout or version_res.stderr).strip() or "unknown"
                witness = a11y.interactive_window(app)
                orca_proc = subprocess.Popen(
                    [orca_bin, "--replace", f"--debug-file={debug_file}"],
                    env=a11y.session_environment(session),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
                # Give Orca time to attach to AT-SPI before issuing focus navigation.
                init_deadline = time.monotonic() + 5.0
                while time.monotonic() < init_deadline:
                    if orca_proc.poll() is not None:
                        break
                    if debug_file.is_file() and "SPEECH OUTPUT" in debug_file.read_text(encoding="utf-8", errors="replace"):
                        break
                    time.sleep(0.2)
                if orca_proc.poll() is not None:
                    failure = CaseFailed("orca-exited-during-navigation")
                    failure.observations = {"orca_exit_code": orca_proc.returncode}
                    raise failure

                with DesktopUI(app) as ui:
                    initial_targets = _collect_focusable_controls(ui, limit=4)
                    if len(initial_targets) < 2:
                        failure = CaseFailed("orca-navigation-insufficient-focusable-controls")
                        failure.observations = {"focusable_controls_found": len(initial_targets)}
                        raise failure
                    chosen_names = [t[0] for t in initial_targets[:2]]
                    state_focused = getattr(ui.api, "STATE_FOCUSED", None)
                    for target_name in chosen_names:
                        fresh = next(
                            ((n, rn, nd) for n, rn, nd in _collect_focusable_controls(ui, limit=12) if n == target_name),
                            None,
                        )
                        if fresh is None:
                            failure = CaseFailed("orca-navigation-focus-did-not-move")
                            failure.observations = {"target_control": target_name, "missing_on_refetch": True}
                            raise failure
                        name, role_name, node = fresh
                        log_offset = debug_file.stat().st_size if debug_file.is_file() else 0
                        try:
                            grabbed = bool(node.queryComponent().grabFocus())
                        except Exception:
                            raise CaseUnavailable("atspi-focus-navigation-unavailable") from None
                        if not grabbed:
                            failure = CaseFailed("orca-navigation-focus-did-not-move")
                            failure.observations = {"target_control": name, "grab_focus": False}
                            raise failure
                        focused = False
                        focus_deadline = time.monotonic() + 3.0
                        while time.monotonic() < focus_deadline:
                            if state_focused is None or node.getState().contains(state_focused):
                                focused = True
                                break
                            time.sleep(0.1)
                        if not focused:
                            failure = CaseFailed("orca-navigation-focus-did-not-move")
                            failure.observations = {"target_control": name, "focused": False}
                            raise failure
                        speech_deadline = time.monotonic() + 3.0
                        while time.monotonic() < speech_deadline:
                            if _new_speech_for_control(debug_file, log_offset, name) is not None:
                                break
                            time.sleep(0.1)
                        navigation_steps.append({
                            "control": name,
                            "role": role_name,
                            "focused": True,
                            "log_start_offset": log_offset,
                        })

                orca_alive_before_shutdown = orca_proc.poll() is None
        finally:
            if orca_proc is not None:
                orca_proc.terminate()
                try:
                    orca_proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    orca_proc.kill()
                    orca_proc.wait(timeout=5)
            app.stop()

        raw_log = debug_file.read_bytes() if debug_file.is_file() else b""
        log_text = raw_log.decode("utf-8", errors="replace")

    if not orca_alive_before_shutdown:
        failure = CaseFailed("orca-exited-during-navigation")
        failure.observations = {"orca_exit_code": orca_proc.returncode if orca_proc else None}
        raise failure

    _correlate_navigation_speech(raw_log, navigation_steps)

    observations = {
        "orca_version": orca_version,
        "orca_alive": True,
        "orca_log_bytes": len(log_text.encode("utf-8")),
        "navigation_steps": navigation_steps,
        "interactive_window": witness,
        "desktop": app.observations,
    }
    return observations, app.streams()


def _new_speech_for_control(debug_file: Path, start_offset: int, control_name: str) -> str | None:
    """Return the first SPEECH OUTPUT line written after start_offset mentioning control_name."""
    if not debug_file.is_file():
        return None
    tail = debug_file.read_bytes()[start_offset:].decode("utf-8", errors="replace")
    needle = control_name.lower()
    for line in _speech_lines_in(tail):
        if needle in line.lower():
            return line
    return None


def _correlate_navigation_speech(raw_log: bytes, navigation_steps: list[dict]) -> None:
    """Correlate each navigated control against SPEECH OUTPUT written strictly after its focus move."""
    byte_cursor = 0
    for step in navigation_steps:
        start = max(byte_cursor, int(step.get("log_start_offset", 0)))
        segment_bytes = raw_log[start:]
        needle = step["control"].lower()
        correlated = None
        rel_bytes = 0
        for raw_line in segment_bytes.splitlines(keepends=True):
            rel_bytes += len(raw_line)
            stripped = raw_line.decode("utf-8", errors="replace").strip()
            if "SPEECH OUTPUT" in stripped and needle in stripped.lower():
                correlated = stripped
                byte_cursor = start + rel_bytes
                break
        if correlated is None:
            failure = CaseFailed("orca-navigation-missing-correlated-speech")
            failure.observations = {
                "target_control": step["control"],
                "role": step["role"],
                "focused": step["focused"],
                "navigation_steps": navigation_steps,
                "speech_lines_count": len(_speech_lines_in(segment_bytes.decode("utf-8", errors="replace"))),
            }
            raise failure
        step["speech_output"] = correlated[:240]


_GDK_SCREENSHOT_SCRIPT = (
    "import gi, sys; gi.require_version('Gdk', '3.0'); from gi.repository import Gdk; "
    "Gdk.init([]); w = Gdk.get_default_root_window(); "
    "assert w is not None, 'no default root window'; "
    "pb = Gdk.pixbuf_get_from_window(w, 0, 0, w.get_width(), w.get_height()); "
    "assert pb is not None, 'pixbuf capture failed'; pb.savev(sys.argv[1], 'png', [], [])"
)


def _screenshot_command(session: dict, output_path: Path) -> list[str] | None:
    """Select an available display screenshot tool matching the active session."""
    if session.get("WAYLAND_DISPLAY") and shutil.which("grim"):
        return ["grim", str(output_path)]
    if shutil.which("import"):
        return ["import", "-window", "root", str(output_path)]
    if shutil.which("scrot"):
        return ["scrot", "-o", str(output_path)]
    if shutil.which("gnome-screenshot"):
        return ["gnome-screenshot", "-f", str(output_path)]
    if session.get("DISPLAY") or session.get("Display") or session.get("Type") == "x11":
        py = "/usr/bin/python3" if Path("/usr/bin/python3").is_file() else sys.executable
        return [py, "-c", _GDK_SCREENSHOT_SCRIPT, str(output_path)]
    return None


def count_changed_pixels(frame_a: bytes, frame_b: bytes) -> int:
    """Return pixel diff count between two captured PNG frames (0 if identical)."""
    if frame_a == frame_b:
        return 0
    try:
        from io import BytesIO
        from PIL import Image
        img_a = Image.open(BytesIO(frame_a)).convert("RGB")
        img_b = Image.open(BytesIO(frame_b)).convert("RGB")
        if img_a.size != img_b.size:
            return max(img_a.size[0] * img_a.size[1], img_b.size[0] * img_b.size[1])
        return sum(1 for pa, pb in zip(img_a.getdata(), img_b.getdata()) if pa != pb)
    except Exception:
        return sum(1 for ba, bb in zip(frame_a, frame_b) if ba != bb) + abs(len(frame_a) - len(frame_b))


def _capture_frame_diffs(session: dict, *, region=None, frames: int = 4, interval: float = 0.35) -> list[dict]:
    """Capture consecutive root frames and compute pairwise changed-pixel counts."""
    from . import desktop_a11y as a11y

    from .accessibility.activity import crop_frame

    captured = []
    with tempfile.TemporaryDirectory(prefix="pw-rm-frames-") as tmpdir:
        for idx in range(frames):
            out_path = Path(tmpdir) / f"frame-{idx}.png"
            cmd = _screenshot_command(session, out_path)
            if cmd is None:
                raise CaseUnavailable("reduced-motion-screenshot-tool-unavailable")
            res = a11y._run_session_command(session, cmd, timeout=10.0)
            if res.returncode != 0 or not out_path.is_file():
                raise CaseUnavailable("reduced-motion-screenshot-capture-failed")
            data = out_path.read_bytes()
            captured.append(crop_frame(data, region) if region is not None else data)
            if idx + 1 < frames:
                time.sleep(interval)
    diffs: list[dict] = []
    for prev, curr in zip(captured, captured[1:]):
        changed = (sum(left != right for left, right in zip(prev, curr))
                   if region is not None else count_changed_pixels(prev, curr))
        diffs.append({"identical_bytes": prev == curr, "changed_pixels": changed})
    return diffs


def _run_reduced_motion(binding: dict) -> tuple[dict, dict[str, bytes]]:
    from . import desktop_a11y as a11y

    a11y.require_owned_guest(binding)
    session = a11y.graphical_session()
    original_anim = a11y._gsettings_get(session, "org.gnome.desktop.interface", "enable-animations")
    animator = binding.get("reduced_motion_animator")
    recoveries: list[dict] = []

    def set_animations(value: str) -> None:
        recovery: dict = {}
        a11y._gsettings_set(
            session,
            "org.gnome.desktop.interface",
            "enable-animations",
            value,
            binding=binding,
            recovery_out=recovery,
        )
        if recovery:
            recoveries.append({"value": value, **recovery})

    primary_exc: BaseException | None = None
    restore_ok = True
    restore_probe: dict | None = None
    try:
        set_animations("true")
        portal_default = wait_for_portal_boolean(
            session, "org.gnome.desktop.interface", "enable-animations", True,
            "portal-did-not-reflect-default-motion-toggle",
        )
        set_animations("false")
        portal_reduced = wait_for_portal_boolean(
            session, "org.gnome.desktop.interface", "enable-animations", False,
            "portal-did-not-reflect-reduced-motion-toggle",
        )

        # Require an active repeatable animated-surface hook AND screenshot tool;
        # portal toggle + static launch alone must NEVER claim passed.
        if not callable(animator):
            app = a11y.InstalledApp(binding)
            try:
                with app:
                    witness = a11y.interactive_window(app)
            finally:
                app.stop()
            refusal = CaseUnavailable("installed-app-reduced-motion-animation-observation-not-yet-wired")
            refusal.observations = {
                "portal_default": portal_default,
                "portal_reduced_motion": portal_reduced,
                "interactive_window": witness,
                "desktop": app.observations,
                **({"dconf_env_recoveries": recoveries} if recoveries else {}),
            }
            raise refusal

        # Phase 1: enable-animations=true -> verify baseline animation actually moves frames.
        set_animations("true")
        app_on = a11y.InstalledApp(binding)
        try:
            with app_on:
                witness_on = a11y.interactive_window(app_on)
                with animator(app_on) as region:
                    anim_on_diffs = a11y._capture_frame_diffs(app_on.observations.get("session", session), region=region)
        finally:
            app_on.stop()

        if not any(d["changed_pixels"] > 0 for d in anim_on_diffs):
            failure = CaseFailed("reduced-motion-baseline-animation-not-observed")
            failure.observations = {
                "portal_default": portal_default,
                "anim_on_diffs": anim_on_diffs,
                **({"dconf_env_recoveries": recoveries} if recoveries else {}),
            }
            raise failure

        # Phase 2: enable-animations=false -> verify steady-state frames stop animating.
        set_animations("false")
        app_off = a11y.InstalledApp(binding)
        try:
            with app_off:
                witness_off = a11y.interactive_window(app_off)
                with animator(app_off) as region:
                    anim_off_diffs = a11y._capture_frame_diffs(app_off.observations.get("session", session), region=region)
                streams = app_off.streams()
        finally:
            app_off.stop()
    except BaseException as exc:
        primary_exc = exc
        raise
    finally:
        try:
            set_animations(original_anim)
            restore_probe = {"target": original_anim, "restored": True}
        except (CaseUnavailable, CaseFailed, OSError, subprocess.SubprocessError) as restore_err:
            restore_ok = False
            restore_probe = {"target": original_anim, "restored": False, "error": str(restore_err)}
        if primary_exc is not None and not restore_ok and isinstance(primary_exc, (CaseFailed, CaseUnavailable)):
            existing = getattr(primary_exc, "observations", None)
            if not isinstance(existing, dict):
                existing = {}
                primary_exc.observations = existing
            existing["restore_animations_probe"] = restore_probe

    steady_off = anim_off_diffs if region is not None or len(anim_off_diffs) < 3 else anim_off_diffs[1:-1]
    if any(d["changed_pixels"] > 0 for d in steady_off):
        failure = CaseFailed("installed-app-continued-animating-under-reduced-motion")
        failure.observations = {
            "portal_default": portal_default,
            "portal_reduced_motion": portal_reduced,
            "anim_on_diffs": anim_on_diffs,
            "anim_off_diffs": anim_off_diffs,
            "restore_animations_probe": restore_probe,
            **({"dconf_env_recoveries": recoveries} if recoveries else {}),
        }
        raise failure

    if not restore_ok:
        failure = CaseFailed("reduced-motion-animations-restore-failed")
        failure.observations = {
            "portal_default": portal_default,
            "portal_reduced_motion": portal_reduced,
            "anim_on_diffs": anim_on_diffs,
            "anim_off_diffs": anim_off_diffs,
            "restore_animations_probe": restore_probe,
            **({"dconf_env_recoveries": recoveries} if recoveries else {}),
        }
        raise failure

    observations = {
        "portal_default": portal_default,
        "portal_reduced_motion": portal_reduced,
        "anim_on_diffs": anim_on_diffs,
        "anim_off_diffs": anim_off_diffs,
        "witness_on": witness_on,
        "witness_off": witness_off,
        "desktop": app_off.observations,
        "restore_animations_probe": restore_probe,
        **({"dconf_env_recoveries": recoveries} if recoveries else {}),
    }
    return observations, streams
