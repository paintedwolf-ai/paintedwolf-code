"""Installed Linux desktop accessibility verification drivers (AT-SPI, scaling, Orca, reduced motion)."""
from __future__ import annotations

import math
import os
from pathlib import Path
import pwd
import re
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp, graphical_session, session_environment
from .desktop_ui import DesktopUI, interactive_window
from .products import require_owned_guest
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
    """Parse pyatspi attribute mappings, 'key:value' lists, or semicolon-delimited strings."""
    if isinstance(raw, dict):
        return {str(k).strip(): str(v).strip() for k, v in raw.items() if str(k).strip()}
    parsed: dict[str, str] = {}
    if not raw:
        return parsed
    items = raw.split(";") if isinstance(raw, str) else raw
    for item in items:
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


def _session_uid(session: dict) -> int:
    """Resolve the session's numeric UID, failing closed on invalid values."""
    uid_raw = session.get("User")
    if uid_raw is None:
        return os.getuid()
    if isinstance(uid_raw, bool):
        raise CaseUnavailable(f"graphical-session-account-unresolvable:{uid_raw}")
    if isinstance(uid_raw, int) and uid_raw >= 0:
        return uid_raw
    if isinstance(uid_raw, str) and uid_raw.isdigit():
        return int(uid_raw)
    raise CaseUnavailable(f"graphical-session-account-unresolvable:{uid_raw}")


def _account_home(session: dict) -> Path:
    """Resolve the session user's passwd home, failing closed rather than inheriting runner HOME."""
    uid = _session_uid(session)
    try:
        pw_dir = pwd.getpwuid(uid).pw_dir
    except KeyError as exc:
        raise CaseUnavailable(f"graphical-session-account-unresolvable:{uid}") from exc
    home = Path(pw_dir)
    if not pw_dir or not home.is_absolute():
        raise CaseUnavailable(f"graphical-session-account-unresolvable:{uid}")
    return home


def _require_disposable_rehearsal_session(session: dict, binding: dict | None) -> tuple[int, Path]:
    """Require an owned disposable rehearsal guest and the active nonroot session owner."""
    if not isinstance(binding, dict):
        raise ValueError("dconf session recovery requires an owned disposable guest binding")
    require_owned_guest(binding)
    uid = _session_uid(session)
    current_uid = os.getuid()
    if current_uid == 0 or uid == 0 or uid != current_uid:
        raise ValueError(
            f"dconf session recovery requires the active nonroot session owner (session_uid={uid}, process_uid={current_uid})"
        )
    return uid, _account_home(session)


def _session_command_env(session: dict) -> dict[str, str]:
    env = dict(session_environment(session))
    home = _account_home(session)
    env["HOME"] = str(home)
    env["XDG_CONFIG_HOME"] = str(home / ".config")
    return env


def _run_session_command(session: dict, argv: list[str], *, timeout: float = 10.0) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(
            argv,
            env=_session_command_env(session),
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


_DCONF_DB_ERROR_MARKERS = (
    "cannot open dconf database",
    "failed to commit changes to dconf",
)
_DCONF_ERROR_PATH_PATTERN = re.compile(
    r"""(?:open|create)\s+(?:file|directory)\s+["'](/[^"']+)["']""",
    re.IGNORECASE,
)


def _dconf_error_in(text: str | None) -> bool:
    lower = (text or "").lower()
    return any(marker in lower for marker in _DCONF_DB_ERROR_MARKERS)


def _stale_dconf_activation_path(text: str | None, home: Path) -> str | None:
    """Return the foreign dconf path when stderr indicates a stale activation HOME, else None."""
    if not _dconf_error_in(text):
        return None
    match = _DCONF_ERROR_PATH_PATTERN.search(text or "")
    if not match:
        return None
    reported_raw = match.group(1)
    reported = Path(reported_raw)
    if not reported.is_absolute() or "dconf" not in reported.parts:
        return None
    try:
        resolved_reported = reported.resolve(strict=False)
        resolved_home = home.resolve(strict=False)
    except OSError:
        resolved_reported = reported
        resolved_home = home
    if resolved_reported == resolved_home or resolved_home in resolved_reported.parents:
        return None
    return reported_raw


def _ensure_dconf_session_environment(
    session: dict,
    *,
    binding: dict | None = None,
    restart_service: bool = False,
) -> dict:
    """Propagate the disposable rehearsal account's HOME/XDG_CONFIG_HOME to D-Bus/systemd and optionally restart dconf-service."""
    uid, home = _require_disposable_rehearsal_session(session, binding)
    xdg_config = home / ".config"
    try:
        (xdg_config / "dconf").mkdir(parents=True, exist_ok=True)
    except OSError:
        pass

    actions: dict[str, object] = {
        "uid": uid,
        "home": str(home),
        "xdg_config_home": str(xdg_config),
    }
    kv = [f"HOME={home}", f"XDG_CONFIG_HOME={xdg_config}"]

    dbus_update = shutil.which("dbus-update-activation-environment")
    if dbus_update is not None:
        res = _run_session_command(session, [dbus_update, "--systemd", *kv])
        if res.returncode != 0:
            res = _run_session_command(session, [dbus_update, *kv])
        actions["dbus_update_rc"] = res.returncode

    systemctl = shutil.which("systemctl")
    if systemctl is not None:
        res = _run_session_command(session, [systemctl, "--user", "set-environment", *kv])
        actions["systemctl_set_env_rc"] = res.returncode

    if restart_service:
        restarted = False
        if systemctl is not None:
            res = _run_session_command(session, [systemctl, "--user", "restart", "dconf.service"])
            actions["systemctl_restart_dconf_rc"] = res.returncode
            restarted = res.returncode == 0
        if not restarted:
            pkill = shutil.which("pkill")
            if pkill is not None:
                res = _run_session_command(session, [pkill, "-u", str(uid), "-x", "dconf-service"])
                actions["pkill_dconf_rc"] = res.returncode
    return actions


def _gsettings_set(
    session: dict,
    schema: str,
    key: str,
    value: str,
    *,
    binding: dict | None = None,
    recovery_out: dict | None = None,
) -> str:
    res = _run_session_command(session, ["gsettings", "set", schema, key, value])
    stderr = (res.stderr or "").strip()
    recovery: dict | None = None
    if _dconf_error_in(stderr):
        stale_path = _stale_dconf_activation_path(stderr, _account_home(session))
        if stale_path is not None:
            actions = _ensure_dconf_session_environment(session, binding=binding, restart_service=True)
            res = _run_session_command(session, ["gsettings", "set", schema, key, value])
            stderr = (res.stderr or "").strip()
            recovered = res.returncode == 0 and not _dconf_error_in(stderr)
            recovery = {
                **actions,
                "attempted": True,
                "stale_path": stale_path,
                "recovered": recovered,
                "retry_returncode": res.returncode,
                "retry_stderr": stderr,
            }
            if recovery_out is not None:
                recovery_out.update(recovery)
    if res.returncode != 0:
        exc = CaseUnavailable(f"gsettings-write-unavailable:{schema}/{key}")
        if recovery is not None:
            exc.observations = {"dconf_env_recovery": recovery}
        raise exc
    return stderr


def _dconf_write(
    session: dict,
    path: str,
    value: str,
    *,
    binding: dict | None = None,
) -> dict:
    if shutil.which("dconf") is None:
        return {"attempted": False, "available": False}
    res = _run_session_command(session, ["dconf", "write", path, value])
    stderr = (res.stderr or "").strip()
    recovered = False
    recovery: dict | None = None
    if res.returncode != 0 and _dconf_error_in(stderr):
        stale_path = _stale_dconf_activation_path(stderr, _account_home(session))
        if stale_path is not None:
            actions = _ensure_dconf_session_environment(session, binding=binding, restart_service=True)
            res = _run_session_command(session, ["dconf", "write", path, value])
            stderr = (res.stderr or "").strip()
            recovered = res.returncode == 0 and not _dconf_error_in(stderr)
            recovery = {
                **actions,
                "attempted": True,
                "stale_path": stale_path,
                "recovered": recovered,
                "retry_returncode": res.returncode,
                "retry_stderr": stderr,
            }
    result: dict[str, object] = {
        "attempted": True,
        "available": True,
        "returncode": res.returncode,
        "stderr": stderr,
        "dconf_env_recovered": recovered,
    }
    if recovery is not None:
        result["dconf_env_recovery"] = recovery
    return result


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


_PORTAL_FLOAT_PATTERN = re.compile(r"([0-9]+(?:\.[0-9]+)?)")
_SCALE_PROPAGATION_TIMEOUT_S = 5.0
_SCALE_SETTLE_TIMEOUT_S = 3.0


def _parse_scale_value(raw: str | None) -> float | None:
    if not isinstance(raw, str):
        return None
    match = _PORTAL_FLOAT_PATTERN.search(raw)
    if not match:
        return None
    try:
        return float(match.group(1))
    except ValueError:
        return None


def _wait_for_text_scale_propagation(
    session: dict,
    expected: float,
    *,
    timeout: float = _SCALE_PROPAGATION_TIMEOUT_S,
) -> dict:
    """Confirm gsettings and org.freedesktop.portal.Settings reflect the target text-scaling-factor."""
    deadline = time.monotonic() + max(0.0, timeout)
    last_gsettings: str | None = None
    last_portal: str | None = None
    portal_available = True
    while True:
        try:
            last_gsettings = _gsettings_get(session, "org.gnome.desktop.interface", "text-scaling-factor")
        except CaseUnavailable:
            last_gsettings = None
        gsettings_val = _parse_scale_value(last_gsettings)
        gsettings_ok = gsettings_val is not None and abs(gsettings_val - expected) < 1e-3

        portal_ok = False
        if portal_available:
            try:
                last_portal = _portal_read(session, "org.gnome.desktop.interface", "text-scaling-factor")
            except CaseUnavailable:
                portal_available = False
                last_portal = None
            else:
                portal_val = _parse_scale_value(last_portal)
                portal_ok = portal_val is not None and abs(portal_val - expected) < 1e-3

        if gsettings_ok and (portal_ok or not portal_available):
            return {
                "expected": expected,
                "gsettings": last_gsettings,
                "gsettings_matched": gsettings_ok,
                "portal_read": last_portal,
                "portal_available": portal_available,
                "portal_matched": portal_ok,
            }
        if time.monotonic() >= deadline:
            return {
                "expected": expected,
                "gsettings": last_gsettings,
                "gsettings_matched": gsettings_ok,
                "portal_read": last_portal,
                "portal_available": portal_available,
                "portal_matched": portal_ok,
            }
        time.sleep(0.1)


def _scale_probe_matched(probe: dict) -> bool:
    if not probe.get("gsettings_matched"):
        return False
    if probe.get("portal_available") and not probe.get("portal_matched"):
        return False
    return True


def _set_and_verify_text_scale(
    session: dict,
    value: str,
    expected: float,
    *,
    binding: dict | None = None,
) -> dict:
    recovery: dict = {}
    gsettings_stderr = _gsettings_set(
        session,
        "org.gnome.desktop.interface",
        "text-scaling-factor",
        value,
        binding=binding,
        recovery_out=recovery,
    )
    probe = _wait_for_text_scale_propagation(session, expected)
    probe["gsettings_set_stderr"] = gsettings_stderr
    if recovery:
        probe["dconf_env_recovery"] = recovery
    if not _scale_probe_matched(probe):
        dconf_res = _dconf_write(
            session,
            "/org/gnome/desktop/interface/text-scaling-factor",
            value,
            binding=binding,
        )
        if dconf_res.get("attempted") and dconf_res.get("returncode") == 0:
            probe = _wait_for_text_scale_propagation(session, expected, timeout=min(_SCALE_PROPAGATION_TIMEOUT_S, 2.0))
            probe["gsettings_set_stderr"] = gsettings_stderr
            if recovery:
                probe["dconf_env_recovery"] = recovery
        probe["dconf_fallback"] = dconf_res
    return probe


def _restore_text_scale(
    session: dict,
    original_scale: str,
    expected: float,
    *,
    binding: dict | None = None,
) -> tuple[bool, dict]:
    probe: dict = {
        "expected": expected,
        "gsettings_matched": False,
        "portal_available": False,
        "portal_matched": False,
    }
    recovery: dict = {}
    try:
        gsettings_stderr = _gsettings_set(
            session,
            "org.gnome.desktop.interface",
            "text-scaling-factor",
            original_scale,
            binding=binding,
            recovery_out=recovery,
        )
        probe = _wait_for_text_scale_propagation(session, expected)
        probe["gsettings_set_stderr"] = gsettings_stderr
    except CaseUnavailable as exc:
        probe["primary_error"] = str(exc)
    if recovery:
        probe["dconf_env_recovery"] = recovery
    if not _scale_probe_matched(probe):
        try:
            dconf_res = _dconf_write(
                session,
                "/org/gnome/desktop/interface/text-scaling-factor",
                original_scale,
                binding=binding,
            )
        except CaseUnavailable as exc:
            dconf_res = {"attempted": True, "available": False, "error": str(exc)}
        if dconf_res.get("attempted") and dconf_res.get("returncode") == 0:
            try:
                probe = _wait_for_text_scale_propagation(session, expected, timeout=min(_SCALE_PROPAGATION_TIMEOUT_S, 2.0))
                if recovery:
                    probe["dconf_env_recovery"] = recovery
            except CaseUnavailable as exc:
                probe["readback_error"] = str(exc)
        probe["dconf_fallback"] = dconf_res
    return _scale_probe_matched(probe), probe


def _scaling_growth(default_metrics: dict, large_metrics: dict) -> tuple[bool, bool]:
    default_controls = default_metrics["controls"]
    large_controls = large_metrics["controls"]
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
    return text_grew, control_grew


def _measure_at_scale(
    binding: dict,
    *,
    baseline_metrics: dict | None = None,
    settle_timeout: float = _SCALE_SETTLE_TIMEOUT_S,
) -> tuple[dict, dict, dict[str, bytes]]:
    app = InstalledApp(binding)
    try:
        with app:
            witness = interactive_window(app)
            with DesktopUI(app) as ui:
                metrics = _collect_surface_metrics(ui)
                if baseline_metrics is not None and settle_timeout > 0:
                    deadline = time.monotonic() + settle_timeout
                    while not any(_scaling_growth(baseline_metrics, metrics)) and time.monotonic() < deadline:
                        time.sleep(0.2)
                        metrics = _collect_surface_metrics(ui)
    finally:
        app.stop()
    return witness, metrics, app.streams()


def _run_overflow_and_large_text(binding: dict) -> tuple[dict, dict[str, bytes]]:
    require_owned_guest(binding)
    session = graphical_session()
    original_scale = _gsettings_get(session, "org.gnome.desktop.interface", "text-scaling-factor")
    try:
        original_scale_value = float(original_scale)
    except ValueError as exc:
        raise CaseUnavailable(f"gsettings-invalid-text-scale:{original_scale}") from exc
    if not math.isfinite(original_scale_value) or original_scale_value <= 0:
        raise CaseUnavailable(f"gsettings-invalid-text-scale:{original_scale}")
    primary_exc: BaseException | None = None
    restore_ok = True
    restore_probe: dict | None = None
    try:
        default_scale_probe = _set_and_verify_text_scale(session, "1.0", 1.0, binding=binding)
        if not _scale_probe_matched(default_scale_probe):
            unavailable = CaseUnavailable("desktop-settings-did-not-persist-text-scale")
            unavailable.observations = {
                "default_scale_probe": default_scale_probe,
            }
            raise unavailable
        default_witness, default_metrics, _ = _measure_at_scale(binding)
        large_scale_probe = _set_and_verify_text_scale(session, "1.5", 1.5, binding=binding)
        if not _scale_probe_matched(large_scale_probe):
            unavailable = CaseUnavailable("desktop-settings-did-not-persist-text-scale")
            unavailable.observations = {
                "default_scale_probe": default_scale_probe,
                "large_scale_probe": large_scale_probe,
            }
            raise unavailable
        large_witness, large_metrics, streams = _measure_at_scale(
            binding,
            baseline_metrics=default_metrics,
        )
    except BaseException as exc:
        primary_exc = exc
        raise
    finally:
        restore_ok, restore_probe = _restore_text_scale(
            session,
            original_scale,
            original_scale_value,
            binding=binding,
        )
        if primary_exc is not None and not restore_ok and isinstance(primary_exc, (CaseFailed, CaseUnavailable)):
            existing = dict(getattr(primary_exc, "observations", None) or {})
            existing["restore_scale_probe"] = restore_probe
            primary_exc.observations = existing

    default_controls = default_metrics["controls"]
    large_controls = large_metrics["controls"]
    if not default_controls or not large_controls:
        failure = CaseFailed("large-text-no-measurable-controls")
        failure.streams = streams
        raise failure

    out_of_bounds = [
        name for name, ext in large_controls.items() if not ext.get("in_bounds", False)
    ]
    if out_of_bounds:
        failure = CaseFailed("large-text-control-overflowed-window-bounds")
        failure.observations = {
            "out_of_bounds_controls": out_of_bounds,
            "large_controls": large_controls,
            "default_scale_probe": default_scale_probe,
            "large_scale_probe": large_scale_probe,
            "restore_scale_probe": restore_probe,
        }
        failure.streams = streams
        raise failure

    text_grew, control_grew = _scaling_growth(default_metrics, large_metrics)
    if not text_grew and not control_grew:
        failure = CaseFailed("large-text-scaling-had-no-measurable-effect")
        failure.observations = {
            "default_scale_probe": default_scale_probe,
            "large_scale_probe": large_scale_probe,
            "restore_scale_probe": restore_probe,
            "default_controls": default_controls,
            "large_controls": large_controls,
            "default_text_sizes": {
                s["text"][:40]: s["default_attributes"].get("size")
                for s in default_metrics["text_samples"][:4]
            },
            "large_text_sizes": {
                s["text"][:40]: s["default_attributes"].get("size")
                for s in large_metrics["text_samples"][:4]
            },
        }
        failure.streams = streams
        raise failure

    if not restore_ok:
        failure = CaseFailed("large-text-scale-restore-failed")
        failure.observations = {
            "default_witness": default_witness,
            "large_witness": large_witness,
            "default_scale_probe": default_scale_probe,
            "large_scale_probe": large_scale_probe,
            "restore_scale_probe": restore_probe,
        }
        failure.streams = streams
        raise failure

    observations = {
        "default_witness": default_witness,
        "large_witness": large_witness,
        "default_scale_probe": default_scale_probe,
        "large_scale_probe": large_scale_probe,
        "restore_scale_probe": restore_probe,
        "default_controls": default_controls,
        "large_controls": large_controls,
        "text_scaled": text_grew,
        "controls_scaled": control_grew,
        "all_controls_in_bounds": True,
    }
    return observations, streams


_DECORATION_NAMES = frozenset({"Close", "Close window", "Minimize", "Maximize", "Restore"})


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
    orca_bin = shutil.which("orca")
    if orca_bin is None:
        raise CaseUnavailable("orca-screen-reader-unavailable")
    app = InstalledApp(binding)
    orca_proc: subprocess.Popen | None = None
    navigation_steps: list[dict] = []
    orca_alive_before_shutdown = False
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
                        time.sleep(1.5)
                        navigation_steps.append({"control": name, "role": role_name, "focused": True})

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

        log_text = debug_file.read_text(encoding="utf-8", errors="replace") if debug_file.is_file() else ""

    if not orca_alive_before_shutdown:
        failure = CaseFailed("orca-exited-during-navigation")
        failure.observations = {"orca_exit_code": orca_proc.returncode if orca_proc else None}
        raise failure

    # Correlate each navigated control in strict monotonic order in Orca's flushed SPEECH OUTPUT.
    all_speech = _speech_lines_in(log_text)
    cursor = 0
    for step in navigation_steps:
        needle = step["control"].lower()
        correlated = None
        for idx in range(cursor, len(all_speech)):
            if needle in all_speech[idx].lower():
                correlated = all_speech[idx]
                cursor = idx + 1
                break
        if correlated is None:
            failure = CaseFailed("orca-navigation-missing-correlated-speech")
            failure.observations = {
                "target_control": step["control"],
                "role": step["role"],
                "focused": step["focused"],
                "navigation_steps": navigation_steps,
                "speech_lines_count": len(all_speech),
            }
            raise failure
        step["speech_output"] = correlated[:240]

    observations = {
        "orca_version": orca_version,
        "orca_alive": True,
        "orca_log_bytes": len(log_text.encode("utf-8")),
        "navigation_steps": navigation_steps,
        "interactive_window": witness,
        "desktop": app.observations,
    }
    return observations, app.streams()


def _screenshot_command(session: dict, output_path: Path) -> list[str] | None:
    """Select an available display screenshot tool matching the active session."""
    if session.get("WAYLAND_DISPLAY") and shutil.which("grim"):
        return ["grim", str(output_path)]
    if shutil.which("import"):
        return ["import", "-window", "root", str(output_path)]
    if shutil.which("scrot"):
        return ["scrot", "-o", str(output_path)]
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


def _capture_frame_diffs(session: dict, *, frames: int = 4, interval: float = 0.35) -> list[dict]:
    """Capture consecutive root frames and compute pairwise changed-pixel counts."""
    captured: list[bytes] = []
    with tempfile.TemporaryDirectory(prefix="pw-rm-frames-") as tmpdir:
        for idx in range(frames):
            out_path = Path(tmpdir) / f"frame-{idx}.png"
            cmd = _screenshot_command(session, out_path)
            if cmd is None:
                raise CaseUnavailable("reduced-motion-screenshot-tool-unavailable")
            res = _run_session_command(session, cmd, timeout=10.0)
            if res.returncode != 0 or not out_path.is_file():
                raise CaseUnavailable("reduced-motion-screenshot-capture-failed")
            captured.append(out_path.read_bytes())
            if idx + 1 < frames:
                time.sleep(interval)
    diffs: list[dict] = []
    for prev, curr in zip(captured, captured[1:]):
        changed = count_changed_pixels(prev, curr)
        diffs.append({"identical_bytes": prev == curr, "changed_pixels": changed})
    return diffs


def _run_reduced_motion(binding: dict) -> tuple[dict, dict[str, bytes]]:
    require_owned_guest(binding)
    session = graphical_session()
    original_anim = _gsettings_get(session, "org.gnome.desktop.interface", "enable-animations")
    animator = binding.get("reduced_motion_animator")
    recoveries: list[dict] = []

    def set_animations(value: str) -> None:
        recovery: dict = {}
        _gsettings_set(
            session,
            "org.gnome.desktop.interface",
            "enable-animations",
            value,
            binding=binding,
            recovery_out=recovery,
        )
        if recovery:
            recoveries.append({"value": value, **recovery})

    try:
        set_animations("true")
        portal_default = _portal_read(session, "org.gnome.desktop.interface", "enable-animations")
        set_animations("false")
        portal_reduced = _portal_read(session, "org.gnome.desktop.interface", "enable-animations")
        if "false" not in portal_reduced.lower():
            failure = CaseFailed("portal-did-not-reflect-reduced-motion-toggle")
            failure.observations = {
                "portal_default": portal_default,
                "portal_reduced_motion": portal_reduced,
                **({"dconf_env_recoveries": recoveries} if recoveries else {}),
            }
            raise failure

        # Require an active repeatable animated-surface hook AND screenshot tool;
        # portal toggle + static launch alone must NEVER claim passed.
        if not callable(animator):
            app = InstalledApp(binding)
            try:
                with app:
                    witness = interactive_window(app)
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
        app_on = InstalledApp(binding)
        try:
            with app_on:
                witness_on = interactive_window(app_on)
                with animator(app_on):
                    anim_on_diffs = _capture_frame_diffs(app_on.observations.get("session", session))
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
        app_off = InstalledApp(binding)
        try:
            with app_off:
                witness_off = interactive_window(app_off)
                with animator(app_off):
                    anim_off_diffs = _capture_frame_diffs(app_off.observations.get("session", session))
                streams = app_off.streams()
        finally:
            app_off.stop()
    finally:
        try:
            set_animations(original_anim)
        except CaseUnavailable:
            pass

    steady_off = anim_off_diffs[1:-1] if len(anim_off_diffs) >= 3 else anim_off_diffs
    if any(d["changed_pixels"] > 0 for d in steady_off):
        failure = CaseFailed("installed-app-continued-animating-under-reduced-motion")
        failure.observations = {
            "portal_default": portal_default,
            "portal_reduced_motion": portal_reduced,
            "anim_on_diffs": anim_on_diffs,
            "anim_off_diffs": anim_off_diffs,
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
        **({"dconf_env_recoveries": recoveries} if recoveries else {}),
    }
    return observations, streams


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
        streams = getattr(error, "streams", None)
        status = "unverified"
    except (CaseFailed, OSError, ValueError, TypeError) as error:
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": getattr(error, "observations", {}),
        }
        streams = getattr(error, "streams", None)
        status = "failed"
    return retain(binding, capability, case, root, status, observations, streams)
