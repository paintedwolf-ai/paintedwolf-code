"""Installed Linux desktop accessibility verification drivers (AT-SPI, scaling, Orca, reduced motion)."""
from __future__ import annotations

from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window
from .records import CaseFailed, CaseUnavailable, retain

CASES = (
    "atspi-text-attributes",
    "overflow-and-large-text",
    "orca-navigation",
    "reduced-motion",
)

REQUIRED_TEXT_ATTRS = frozenset({"family-name", "size", "fg-color", "weight"})
_SIZE_PATTERN = re.compile(r"^\s*([0-9]+(?:\.[0-9]+)?)\s*(?:pt|px)?\s*$")


def parse_atspi_attributes(raw) -> dict[str, str]:
    """Parse pyatspi attribute mappings or 'key:value' string lists into a clean dict."""
    if isinstance(raw, dict):
        return {str(k).strip(): str(v).strip() for k, v in raw.items() if str(k).strip()}
    parsed: dict[str, str] = {}
    if not raw:
        return parsed
    for item in raw:
        if not isinstance(item, str) or ":" not in item:
            continue
        key, value = item.split(":", 1)
        key = key.strip()
        if key:
            parsed[key] = value.strip()
    return parsed


def parse_pt_size(value: str | None) -> float | None:
    if not isinstance(value, str):
        return None
    match = _SIZE_PATTERN.match(value)
    return float(match.group(1)) if match else None


def _node_extents(node, api) -> dict[str, int] | None:
    try:
        coord = getattr(api, "XY_SCREEN", 0)
        rect = node.queryComponent().getExtents(coord)
        return {"x": int(rect.x), "y": int(rect.y), "w": int(rect.width), "h": int(rect.height)}
    except Exception:
        return None


def _in_bounds(extents: dict[str, int], frame: dict[str, int] | None) -> bool:
    if extents["w"] <= 0 or extents["h"] <= 0:
        return False
    if frame is None or frame["w"] <= 0 or frame["h"] <= 0:
        return True
    return (
        extents["x"] >= frame["x"] - 2
        and extents["y"] >= frame["y"] - 2
        and extents["x"] + extents["w"] <= frame["x"] + frame["w"] + 2
        and extents["y"] + extents["h"] <= frame["y"] + frame["h"] + 2
    )


def _collect_surface_metrics(ui: DesktopUI, *, max_text: int = 16, max_controls: int = 24) -> dict:
    frame_extents: dict[str, int] | None = None
    text_samples: list[dict] = []
    controls: dict[str, dict] = {}
    navigable_count = 0
    for _identity, window in ui.windows():
        if frame_extents is None and window.getRole() == ui.api.ROLE_FRAME:
            frame_extents = _node_extents(window, ui.api)
        for node in ui.descendants(window):
            if not ui.visible(node):
                continue
            role = node.getRole()
            if role in {ui.api.ROLE_PUSH_BUTTON, ui.api.ROLE_ENTRY, ui.api.ROLE_PASSWORD_TEXT}:
                navigable_count += 1
                name = getattr(node, "name", "") or ""
                if name and len(controls) < max_controls and name not in controls:
                    ext = _node_extents(node, ui.api)
                    if ext is not None:
                        controls[name] = {**ext, "in_bounds": _in_bounds(ext, frame_extents)}
            if len(text_samples) < max_text:
                try:
                    text_iface = node.queryText()
                    count = int(text_iface.characterCount)
                except Exception:
                    continue
                if count <= 0:
                    continue
                try:
                    snippet = str(text_iface.getText(0, min(count, 80))).strip()
                    attrs = parse_atspi_attributes(text_iface.getDefaultAttributes())
                except Exception:
                    continue
                if not snippet:
                    continue
                role_name = getattr(node, "getRoleName", lambda: str(role))()
                text_samples.append({
                    "role": str(role_name),
                    "text": snippet,
                    "chars": count,
                    "extents": _node_extents(node, ui.api),
                    "default_attributes": attrs,
                })
    return {
        "frame_extents": frame_extents,
        "text_samples": text_samples,
        "controls": controls,
        "navigable_controls_count": navigable_count,
    }


def _run_session_command(session: dict, argv: list[str], *, timeout: float = 10.0) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(
            argv,
            env=session_environment(session),
            capture_output=True,
            text=True,
            timeout=timeout,
            check=False,
        )
    except FileNotFoundError:
        raise CaseUnavailable(f"required-tool-unavailable:{argv[0]}") from None
    except subprocess.TimeoutExpired:
        raise CaseUnavailable(f"required-tool-timeout:{argv[0]}") from None


def _gsettings_get(session: dict, schema: str, key: str) -> str:
    if shutil.which("gsettings") is None:
        raise CaseUnavailable("gsettings-unavailable")
    res = _run_session_command(session, ["gsettings", "get", schema, key])
    if res.returncode != 0:
        raise CaseUnavailable(f"gsettings-schema-unavailable:{schema}/{key}")
    return res.stdout.strip()


def _gsettings_set(session: dict, schema: str, key: str, value: str) -> None:
    res = _run_session_command(session, ["gsettings", "set", schema, key, value])
    if res.returncode != 0:
        raise CaseUnavailable(f"gsettings-write-unavailable:{schema}/{key}")


def _portal_read(session: dict, namespace: str, key: str) -> str:
    if shutil.which("gdbus") is None:
        raise CaseUnavailable("gdbus-portal-probe-unavailable")
    res = _run_session_command(
        session,
        [
            "gdbus", "call", "--session",
            "--dest", "org.freedesktop.portal.Desktop",
            "--object-path", "/org/freedesktop/portal/desktop",
            "--method", "org.freedesktop.portal.Settings.Read",
            namespace, key,
        ],
    )
    if res.returncode != 0 or not res.stdout.strip():
        raise CaseUnavailable(f"xdg-portal-settings-unavailable:{namespace}/{key}")
    return res.stdout.strip()


def _run_atspi_text_attributes(binding: dict) -> tuple[dict, dict[str, bytes]]:
    app = InstalledApp(binding)
    try:
        with app:
            witness = interactive_window(app)
            with DesktopUI(app) as ui:
                metrics = _collect_surface_metrics(ui)
    finally:
        app.stop()
    samples = metrics["text_samples"]
    rich = [s for s in samples if REQUIRED_TEXT_ATTRS.issubset(s["default_attributes"].keys())]
    if not samples:
        raise CaseFailed("atspi-text-attributes-no-visible-text-nodes")
    if not rich:
        failure = CaseFailed("atspi-text-attributes-missing-required-keys")
        failure.observations = {
            "required_keys": sorted(REQUIRED_TEXT_ATTRS),
            "sample_count": len(samples),
            "representative_samples": samples[:4],
        }
        raise failure
    observations = {
        "interactive_window": witness,
        "sample_count": len(samples),
        "rich_sample_count": len(rich),
        "verified_attribute_keys": sorted(REQUIRED_TEXT_ATTRS),
        "representative_samples": rich[:6],
        "desktop": app.observations,
    }
    return observations, app.streams()


def _measure_at_scale(binding: dict) -> tuple[dict, dict, dict[str, bytes]]:
    app = InstalledApp(binding)
    try:
        with app:
            witness = interactive_window(app)
            with DesktopUI(app) as ui:
                metrics = _collect_surface_metrics(ui)
    finally:
        app.stop()
    return witness, metrics, app.streams()


def _run_overflow_and_large_text(binding: dict) -> tuple[dict, dict[str, bytes]]:
    probe_app = InstalledApp(binding)
    session = probe_app.observations.get("session", {})
    original_scale = _gsettings_get(session, "org.gnome.desktop.interface", "text-scaling-factor")
    try:
        _gsettings_set(session, "org.gnome.desktop.interface", "text-scaling-factor", "1.0")
        default_witness, default_metrics, _ = _measure_at_scale(binding)
        _gsettings_set(session, "org.gnome.desktop.interface", "text-scaling-factor", "1.5")
        large_witness, large_metrics, streams = _measure_at_scale(binding)
    finally:
        try:
            _gsettings_set(session, "org.gnome.desktop.interface", "text-scaling-factor", original_scale)
        except CaseUnavailable:
            pass

    default_controls = default_metrics["controls"]
    large_controls = large_metrics["controls"]
    if not default_controls or not large_controls:
        raise CaseFailed("large-text-no-measurable-controls")

    out_of_bounds = [
        name for name, ext in large_controls.items() if not ext.get("in_bounds", False)
    ]
    if out_of_bounds:
        failure = CaseFailed("large-text-control-overflowed-window-bounds")
        failure.observations = {"out_of_bounds_controls": out_of_bounds, "large_controls": large_controls}
        raise failure

    default_by_text = {s["text"]: s for s in default_metrics["text_samples"]}
    text_grew = any(
        (parse_pt_size(s["default_attributes"].get("size")) or 0.0)
        > (parse_pt_size(default_by_text[s["text"]]["default_attributes"].get("size")) or 0.0)
        for s in large_metrics["text_samples"]
        if s["text"] in default_by_text
    )
    control_grew = any(
        large_controls[name]["h"] > default_controls[name]["h"]
        or large_controls[name]["w"] > default_controls[name]["w"]
        for name in large_controls
        if name in default_controls
    )
    if not text_grew and not control_grew:
        failure = CaseFailed("large-text-scaling-had-no-measurable-effect")
        failure.observations = {
            "default_controls": default_controls,
            "large_controls": large_controls,
        }
        raise failure

    observations = {
        "default_witness": default_witness,
        "large_witness": large_witness,
        "default_controls": default_controls,
        "large_controls": large_controls,
        "text_scaled": text_grew,
        "controls_scaled": control_grew,
        "all_controls_in_bounds": True,
    }
    return observations, streams


def _collect_focusable_controls(ui: DesktopUI, *, limit: int = 8) -> list[tuple[str, str, object]]:
    """Return distinct visible named focusable controls from the live installed app."""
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
            if not name or name in seen:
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
    orca_bin = shutil.which("orca")
    if orca_bin is None:
        raise CaseUnavailable("orca-screen-reader-unavailable")
    app = InstalledApp(binding)
    orca_proc: subprocess.Popen | None = None
    navigation_steps: list[dict] = []
    with tempfile.TemporaryDirectory(prefix="pw-orca-") as tmpdir:
        debug_file = Path(tmpdir) / "orca.debug"
        try:
            with app:
                session = app.observations["session"]
                version_res = _run_session_command(session, [orca_bin, "--version"], timeout=10.0)
                orca_version = (version_res.stdout or version_res.stderr).strip() or "unknown"
                witness = interactive_window(app)
                orca_proc = subprocess.Popen(
                    [orca_bin, "--replace", f"--debug-file={debug_file}"],
                    env=session_environment(session),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
                # Wait for Orca to initialize before issuing focus navigation.
                init_deadline = time.monotonic() + 8.0
                log_text = ""
                while time.monotonic() < init_deadline:
                    if orca_proc.poll() is not None:
                        break
                    if debug_file.is_file():
                        log_text = debug_file.read_text(encoding="utf-8", errors="replace")
                        if "SPEECH OUTPUT" in log_text:
                            break
                    time.sleep(0.2)
                if orca_proc.poll() is not None:
                    failure = CaseFailed("orca-exited-during-navigation")
                    failure.observations = {"orca_exit_code": orca_proc.returncode}
                    raise failure

                with DesktopUI(app) as ui:
                    targets = _collect_focusable_controls(ui, limit=4)
                    if len(targets) < 2:
                        failure = CaseFailed("orca-navigation-insufficient-focusable-controls")
                        failure.observations = {"focusable_controls_found": len(targets)}
                        raise failure
                    state_focused = getattr(ui.api, "STATE_FOCUSED", None)
                    for target_name, role_name, node in targets[:2]:
                        if debug_file.is_file():
                            before_len = len(debug_file.read_text(encoding="utf-8", errors="replace"))
                        else:
                            before_len = 0
                        try:
                            grabbed = bool(node.queryComponent().grabFocus())
                        except Exception:
                            raise CaseUnavailable("atspi-focus-navigation-unavailable") from None
                        if not grabbed:
                            failure = CaseFailed("orca-navigation-focus-did-not-move")
                            failure.observations = {"target_control": target_name, "grab_focus": False}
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
                            failure.observations = {"target_control": target_name, "focused": False}
                            raise failure

                        # Correlate Orca SPEECH OUTPUT emitted strictly AFTER this focus move.
                        correlated_line = None
                        speech_deadline = time.monotonic() + 4.0
                        needle = target_name.lower()
                        while time.monotonic() < speech_deadline:
                            if orca_proc.poll() is not None:
                                break
                            if debug_file.is_file():
                                current_log = debug_file.read_text(encoding="utf-8", errors="replace")
                                delta_lines = _speech_lines_in(current_log[before_len:])
                                for line in delta_lines:
                                    if needle in line.lower():
                                        correlated_line = line
                                        break
                                if correlated_line is not None:
                                    break
                            time.sleep(0.15)
                        if correlated_line is None:
                            failure = CaseFailed("orca-navigation-missing-correlated-speech")
                            failure.observations = {
                                "target_control": target_name,
                                "role": role_name,
                                "focused": True,
                                "completed_steps": navigation_steps,
                            }
                            raise failure
                        navigation_steps.append({
                            "control": target_name,
                            "role": role_name,
                            "focused": True,
                            "speech_output": correlated_line[:240],
                        })

                orca_alive = orca_proc.poll() is None
                if debug_file.is_file():
                    log_text = debug_file.read_text(encoding="utf-8", errors="replace")
        finally:
            if orca_proc is not None:
                orca_proc.terminate()
                try:
                    orca_proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    orca_proc.kill()
                    orca_proc.wait(timeout=5)
            app.stop()

    if not orca_alive:
        failure = CaseFailed("orca-exited-during-navigation")
        failure.observations = {"orca_exit_code": orca_proc.returncode if orca_proc else None}
        raise failure
    observations = {
        "orca_version": orca_version,
        "orca_alive": True,
        "orca_log_bytes": len(log_text.encode("utf-8")),
        "navigation_steps": navigation_steps,
        "interactive_window": witness,
        "desktop": app.observations,
    }
    return observations, app.streams()


def _run_reduced_motion(binding: dict) -> tuple[dict, dict[str, bytes]]:
    probe_app = InstalledApp(binding)
    session = probe_app.observations.get("session", {})
    original_anim = _gsettings_get(session, "org.gnome.desktop.interface", "enable-animations")
    try:
        _gsettings_set(session, "org.gnome.desktop.interface", "enable-animations", "true")
        portal_default = _portal_read(session, "org.gnome.desktop.interface", "enable-animations")
        _gsettings_set(session, "org.gnome.desktop.interface", "enable-animations", "false")
        portal_reduced = _portal_read(session, "org.gnome.desktop.interface", "enable-animations")
        if "false" not in portal_reduced.lower():
            failure = CaseFailed("portal-did-not-reflect-reduced-motion-toggle")
            failure.observations = {
                "portal_default": portal_default,
                "portal_reduced_motion": portal_reduced,
            }
            raise failure
        app = InstalledApp(binding)
        try:
            with app:
                witness = interactive_window(app)
        finally:
            app.stop()
    finally:
        try:
            _gsettings_set(session, "org.gnome.desktop.interface", "enable-animations", original_anim)
        except CaseUnavailable:
            pass

    # Portal toggle + interactive launch alone do not prove the installed app
    # honors prefers-reduced-motion on a repeatable animated interaction.
    # Keep unverified until an actual animated interaction is measured before/after.
    refusal = CaseUnavailable("installed-app-reduced-motion-animation-observation-not-yet-wired")
    refusal.observations = {
        "portal_default": portal_default,
        "portal_reduced_motion": portal_reduced,
        "interactive_window": witness,
        "desktop": app.observations,
    }
    raise refusal


_HANDLERS = {
    "atspi-text-attributes": _run_atspi_text_attributes,
    "overflow-and-large-text": _run_overflow_and_large_text,
    "orca-navigation": _run_orca_navigation,
    "reduced-motion": _run_reduced_motion,
}


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if capability != "accessibility" or case not in _HANDLERS:
        return retain(
            binding, capability, case, root, "unverified",
            {"reason": "native-desktop-interaction-driver-required"},
        )
    observations: dict = {}
    streams: dict[str, bytes] | None = None
    try:
        observations, streams = _HANDLERS[case](binding)
        status = "passed"
    except CaseUnavailable as error:
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": getattr(error, "observations", {}),
        }
        status = "unverified"
    except (CaseFailed, OSError, ValueError, TypeError) as error:
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": getattr(error, "observations", {}),
        }
        status = "failed"
    return retain(binding, capability, case, root, status, observations, streams)
