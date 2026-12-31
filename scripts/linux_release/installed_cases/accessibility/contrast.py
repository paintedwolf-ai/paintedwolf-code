"""Installed Linux desktop contrast (fg+bg WCAG) and reduced-motion comparison driver."""
from __future__ import annotations

from collections import Counter
import contextlib
from io import BytesIO
from pathlib import Path
import re
import statistics
import tempfile

from ..records import CaseFailed, CaseUnavailable

_RGB_TRIPLET_RE = re.compile(r"^\s*(?:rgb\s*\(\s*)?(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*\)?\s*$", re.IGNORECASE)
_HEX_COLOR_RE = re.compile(r"^\s*#([0-9a-fA-F]{6})\s*$")
_WEIGHT_INT_RE = re.compile(r"(\d+)")


def parse_rgb_color(raw: str | None) -> tuple[int, int, int] | None:
    """Parse AT-SPI 8-bit/16-bit 'r,g,b', 'rgb(r,g,b)', or '#rrggbb' into 8-bit RGB."""
    if not isinstance(raw, str) or not raw.strip():
        return None
    hex_match = _HEX_COLOR_RE.match(raw)
    if hex_match:
        h = hex_match.group(1)
        return (int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16))
    triplet = _RGB_TRIPLET_RE.match(raw)
    if not triplet:
        return None
    vals = [int(triplet.group(i)) for i in (1, 2, 3)]
    if any(v < 0 or v > 65535 for v in vals):
        return None
    if max(vals) > 255:
        vals = [round(v * 255 / 65535) for v in vals]
    return (vals[0], vals[1], vals[2])


def relative_luminance(rgb: tuple[int, int, int]) -> float:
    """Compute WCAG 2.1 relative luminance for an 8-bit sRGB color."""
    channels = []
    for c in rgb:
        s = c / 255.0
        channels.append(s / 12.92 if s <= 0.03928 else ((s + 0.055) / 1.055) ** 2.4)
    return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2]


def wcag_contrast_ratio(fg: tuple[int, int, int], bg: tuple[int, int, int]) -> float:
    """Compute WCAG 2.1 contrast ratio in [1.0, 21.0]."""
    l1 = relative_luminance(fg)
    l2 = relative_luminance(bg)
    lighter, darker = max(l1, l2), min(l1, l2)
    return (lighter + 0.05) / (darker + 0.05)


def _is_large_text(attrs: dict[str, str]) -> bool:
    from .. import desktop_a11y as a11y

    size = a11y.parse_pt_size(attrs.get("size"))
    if size is None:
        return False
    if size >= 18.0:
        return True
    weight_raw = (attrs.get("weight") or "").strip().lower()
    if weight_raw == "bold":
        return size >= 14.0
    m = _WEIGHT_INT_RE.search(weight_raw)
    return size >= 14.0 and m is not None and int(m.group(1)) >= 700


def _decode_png_rgb_grid(png_bytes: bytes):
    """Return (width, height, get_rgb(x, y)) from PNG bytes via PIL or GdkPixbuf."""
    try:
        from PIL import Image
        img = Image.open(BytesIO(png_bytes)).convert("RGB")
        return img.size[0], img.size[1], img.getpixel
    except Exception:
        pass
    try:
        import gi
        gi.require_version("GdkPixbuf", "2.0")
        from gi.repository import GdkPixbuf
        loader = GdkPixbuf.PixbufLoader.new_with_type("png")
        loader.write(png_bytes)
        loader.close()
        pb = loader.get_pixbuf()
        if pb is None:
            return None
        w, h, stride, nch = pb.get_width(), pb.get_height(), pb.get_rowstride(), pb.get_n_channels()
        pixels = pb.get_pixels()
        if nch < 3:
            return None

        def _get_pixel(pt: tuple[int, int]) -> tuple[int, int, int]:
            off = pt[1] * stride + pt[0] * nch
            return (pixels[off], pixels[off + 1], pixels[off + 2])

        return w, h, _get_pixel
    except Exception:
        return None


def _sample_box_background_rgb(png_bytes: bytes, extents: dict[str, int] | None) -> tuple[int, int, int] | None:
    """Extract modal perimeter pixel RGB around a text node's rendered screen box."""
    if not png_bytes or not isinstance(extents, dict):
        return None
    x, y, w, h = extents.get("x", 0), extents.get("y", 0), extents.get("w", 0), extents.get("h", 0)
    if w <= 0 or h <= 0:
        return None
    decoded = _decode_png_rgb_grid(png_bytes)
    if decoded is None:
        return None
    iw, ih, get_pixel = decoded
    left, top = max(0, x), max(0, y)
    right, bottom = min(iw - 1, x + w - 1), min(ih - 1, y + h - 1)
    if right <= left or bottom <= top:
        return None
    border: list[tuple[int, int, int]] = []
    step_x = max(1, (right - left) // 16)
    step_y = max(1, (bottom - top) // 8)
    for px in range(left, right + 1, step_x):
        border.append(get_pixel((px, top)))
        border.append(get_pixel((px, bottom)))
    for py in range(top, bottom + 1, step_y):
        border.append(get_pixel((left, py)))
        border.append(get_pixel((right, py)))
    if not border:
        return None
    return Counter(border).most_common(1)[0][0]


def _capture_single_frame(session: dict, *, diag_out: dict | None = None) -> bytes | None:
    """Capture a single root screenshot PNG for actual rendered background sampling."""
    from .. import desktop_a11y as a11y
    from .. import desktop_a11y_media as media

    with tempfile.TemporaryDirectory(prefix="pw-contrast-frame-") as tmpdir:
        out_path = Path(tmpdir) / "surface.png"
        cmd = media._screenshot_command(session, out_path)
        if cmd is None:
            if diag_out is not None:
                diag_out["screenshot_error"] = "no-screenshot-command"
            return None
        res = a11y._run_session_command(session, cmd, timeout=10.0)
        if res.returncode != 0 or not out_path.is_file():
            if diag_out is not None:
                diag_out["screenshot_rc"] = res.returncode
                diag_out["screenshot_stderr"] = (res.stderr or "")[-240:]
            return None
        return out_path.read_bytes()


def measure_surface_contrast(
    ui,
    session: dict,
    *,
    screenshot_bytes: bytes | None = None,
) -> dict:
    """Measure paired foreground + actual background WCAG contrast across visible text nodes."""
    from .. import desktop_a11y as a11y

    metrics = a11y._collect_surface_metrics(ui)
    # Embedded-object streams describe children, not one rendered text box.
    # The accessibility traversal samples their visible text children separately.
    text_samples = [sample for sample in metrics["text_samples"] if "\ufffc" not in sample["text"]]
    if not text_samples:
        raise CaseFailed("contrast-no-visible-text-nodes")
    diag: dict = {}
    frame = screenshot_bytes if screenshot_bytes is not None else _capture_single_frame(session, diag_out=diag)
    measured: list[dict] = []
    sources: set[str] = set()
    for sample in text_samples:
        attrs = sample.get("default_attributes") or {}
        fg_rgb = parse_rgb_color(attrs.get("fg-color"))
        if fg_rgb is None:
            continue
        bg_rgb = _sample_box_background_rgb(frame, sample.get("extents")) if frame else None
        bg_source = "rendered_screenshot" if bg_rgb is not None else ""
        if bg_rgb is None:
            bg_rgb = parse_rgb_color(attrs.get("bg-color"))
            if bg_rgb is not None:
                bg_source = "atspi_bg_color"
        if bg_rgb is None:
            continue
        ratio = wcag_contrast_ratio(fg_rgb, bg_rgb)
        large = _is_large_text(attrs)
        required = 3.0 if large else 4.5
        sources.add(bg_source)
        measured.append({
            "text": sample["text"][:40],
            "fg_rgb": list(fg_rgb),
            "bg_rgb": list(bg_rgb),
            "background_source": bg_source,
            "large_text": large,
            "wcag_aa_required": required,
            "contrast_ratio": ratio,
            "wcag_aa_pass": ratio >= required,
        })
    unmeasured_count = len(text_samples) - len(measured)
    aa_fail_count = sum(1 for m in measured if not m["wcag_aa_pass"])
    if unmeasured_count > 0 and aa_fail_count == 0:
        refusal = CaseUnavailable("contrast-background-measurement-unavailable")
        refusal.observations = {
            "text_sample_count": len(text_samples),
            "measured_count": len(measured),
            "unmeasured_count": unmeasured_count,
            "screenshot_captured": frame is not None,
            **diag,
        }
        raise refusal
    ratios = [m["contrast_ratio"] for m in measured]
    return {
        "text_sample_count": len(text_samples),
        "measured_count": len(measured),
        "unmeasured_count": unmeasured_count,
        "background_sources": sorted(sources),
        "min_contrast": min(ratios),
        "median_contrast": round(statistics.median(ratios), 2),
        "max_contrast": max(ratios),
        "aa_pass_count": sum(1 for m in measured if m["wcag_aa_pass"]),
        "aa_fail_count": aa_fail_count,
        "samples": measured[:8],
    }


def _set_high_contrast(session: dict, binding: dict, value: str, recoveries: list[dict]) -> None:
    from .. import desktop_a11y as a11y

    recovery: dict = {}
    a11y._gsettings_set(
        session, "org.gnome.desktop.a11y.interface", "high-contrast", value,
        binding=binding, recovery_out=recovery,
    )
    if recovery:
        recoveries.append({"setting": "high-contrast", "value": value, **recovery})


@contextlib.contextmanager
def _repeatable_turn_animator(app):
    """Trigger the same live running-tool spinner/pulse interaction for reduced-motion comparison."""
    from .activity import HeldGuiCompletion, settled_spinner
    from ..ui_adapter import GuiToolTurn

    with tempfile.TemporaryDirectory(prefix="pw-rm-project-") as tmpdir:
        project_dir = Path(tmpdir).resolve()
        with HeldGuiCompletion.gui([{"name": "command", "arguments": {"command": "pwd"}}]) as provider:
            with GuiToolTurn(app, provider, project_dir) as turn:
                turn.submit()
                try:
                    if not provider.received.wait(timeout=20):
                        raise CaseUnavailable("installed-activity-request-not-observed")
                    with settled_spinner(app) as bounds:
                        yield bounds
                finally:
                    provider.release.set()
                    try:
                        turn.wait(timeout=30.0)
                    except Exception:
                        pass


def _run_contrast_phase(binding: dict, session: dict, recoveries: list[dict]) -> dict:
    from .. import desktop_a11y as a11y

    from ..desktop_a11y_media import wait_for_portal_boolean

    original_hc = a11y._gsettings_get(session, "org.gnome.desktop.a11y.interface", "high-contrast")
    primary_error: BaseException | None = None
    try:
        _set_high_contrast(session, binding, "false", recoveries)
        portal_default = wait_for_portal_boolean(
            session, "org.gnome.desktop.a11y.interface", "high-contrast", False,
            "portal-did-not-reflect-default-contrast-toggle",
        )
        app_def = a11y.InstalledApp(binding)
        try:
            with app_def:
                witness_def = a11y.interactive_window(app_def)
                with a11y.DesktopUI(app_def) as ui:
                    default_contrast = measure_surface_contrast(ui, app_def.observations.get("session", session))
        finally:
            app_def.stop()

        _set_high_contrast(session, binding, "true", recoveries)
        high_contrast: dict | None = None
        portal_hc = None
        high_contrast_unavailable: dict | None = None
        try:
            portal_hc = wait_for_portal_boolean(
                session, "org.gnome.desktop.a11y.interface", "high-contrast", True,
                "portal-did-not-reflect-high-contrast-toggle",
            )

            app_hc = a11y.InstalledApp(binding)
            try:
                with app_hc:
                    witness_hc = a11y.interactive_window(app_hc)
                    with a11y.DesktopUI(app_hc) as ui:
                        high_contrast = measure_surface_contrast(ui, app_hc.observations.get("session", session))
            finally:
                app_hc.stop()
        except CaseUnavailable as error:
            if default_contrast["aa_fail_count"]:
                high_contrast_unavailable = {"reason": str(error), **getattr(error, "observations", {})}
            else:
                raise
    except BaseException as error:
        primary_error = error
        raise
    finally:
        restore_failure: dict | None = None
        try:
            _set_high_contrast(session, binding, original_hc, recoveries)
            restored_hc = a11y._gsettings_get(session, "org.gnome.desktop.a11y.interface", "high-contrast")
            if restored_hc != original_hc:
                restore_failure = {
                    "setting": "high-contrast",
                    "expected": original_hc,
                    "observed": restored_hc,
                }
        except CaseUnavailable as error:
            restore_failure = {
                "setting": "high-contrast",
                "expected": original_hc,
                "error": str(error),
            }
        if restore_failure is not None:
            if primary_error is not None:
                primary_error.observations = {
                    **getattr(primary_error, "observations", {}),
                    "contrast_restore_failed": restore_failure,
                }
            else:
                failure = CaseFailed("contrast-setting-restore-failed")
                failure.observations = {"contrast_restore_failed": restore_failure}
                raise failure

    if default_contrast["aa_fail_count"]:
        failure = CaseFailed("default-contrast-wcag-threshold-not-met")
        failure.observations = {
            "default_contrast": default_contrast,
            **({"high_contrast": high_contrast} if high_contrast is not None else {}),
            **({"high_contrast_unavailable": high_contrast_unavailable} if high_contrast_unavailable is not None else {}),
            **({"portal_high_contrast": portal_hc} if portal_hc is not None else {}),
        }
        raise failure
    if high_contrast is None:
        raise CaseUnavailable("high-contrast-measurement-unavailable")
    if high_contrast["aa_fail_count"]:
        failure = CaseFailed("high-contrast-wcag-threshold-not-met")
        failure.observations = {
            "default_contrast": default_contrast,
            "high_contrast": high_contrast,
            "portal_high_contrast": portal_hc,
        }
        raise failure
    if high_contrast["median_contrast"] + 0.1 < default_contrast["median_contrast"]:
        failure = CaseFailed("high-contrast-degraded-relative-to-default")
        failure.observations = {"default_contrast": default_contrast, "high_contrast": high_contrast}
        raise failure

    return {
        "portal_default": portal_default,
        "portal_high_contrast": portal_hc,
        "default": default_contrast,
        "high_contrast": high_contrast,
        "witness_default": witness_def,
        "witness_high_contrast": witness_hc,
    }


def _run_contrast_and_reduced_motion(binding: dict) -> tuple[dict, dict[str, bytes]]:
    """Verify paired fg+bg WCAG contrast (default vs high-contrast) and reduced-motion OFF vs ON."""
    from .. import desktop_a11y as a11y
    from .. import desktop_a11y_media as media

    a11y.require_owned_guest(binding)
    session = a11y.graphical_session()
    startup = a11y._ensure_dconf_session_environment(session, binding=binding, restart_portal=True)
    recoveries: list[dict] = [{"portal_session_start": startup}]
    try:
        contrast_obs = _run_contrast_phase(binding, session, recoveries)
    except (CaseFailed, CaseUnavailable) as error:
        error.observations = {**getattr(error, "observations", {}), "portal_session_start": startup}
        raise

    using_default_animator = not callable(binding.get("reduced_motion_animator"))
    motion_binding = (
        {**binding, "reduced_motion_animator": _repeatable_turn_animator}
        if using_default_animator
        else binding
    )
    try:
        motion_obs, streams = media._run_reduced_motion(motion_binding)
    except (CaseFailed, CaseUnavailable) as error:
        error.observations = {**getattr(error, "observations", {}), "contrast": contrast_obs,
                              "sub_assertions": {"contrast_fg_bg_verified": True, "reduced_motion_comparison_verified": False},
                              "dconf_env_recoveries": recoveries}
        raise
    observations = {
        "contrast": contrast_obs,
        "reduced_motion": {
            **motion_obs,
            "interaction_source": "gui_tool_turn_activity" if using_default_animator else "binding_animator",
        },
        "sub_assertions": {
            "contrast_fg_bg_verified": True,
            "reduced_motion_comparison_verified": True,
        },
        **({"dconf_env_recoveries": recoveries} if recoveries else {}),
    }
    return observations, streams
