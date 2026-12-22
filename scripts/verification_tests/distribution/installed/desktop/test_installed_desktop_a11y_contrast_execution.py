from __future__ import annotations

from contextlib import nullcontext
from io import BytesIO
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import (
    desktop,
    desktop_a11y as a11y,
    desktop_a11y_media as media,
    ui_adapter,
)
from linux_release.installed_cases.accessibility import contrast
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "native-deb-amd64.deb", "architecture": "amd64", "installation": "deb"},
    "install_root": "/opt/painted-wolf-code",
}


def _solid_png(rgb: tuple[int, int, int], size: tuple[int, int] = (40, 20)) -> bytes | None:
    try:
        from PIL import Image
    except ImportError:
        return None
    buf = BytesIO()
    Image.new("RGB", size, rgb).save(buf, format="PNG")
    return buf.getvalue()


def _fake_app(session: dict | None = None):
    app = MagicMock()
    app.observations = {"capture_complete": True, "session": session or {"Type": "x11", "Display": ":0"}}
    app.__enter__.return_value = app
    app.__exit__.return_value = False
    app.streams.return_value = {"stdout": b"", "stderr": b""}
    return app


def _read_execution(root: Path, case: str) -> dict:
    return json.loads((root / "accessibility" / case / "execution.json").read_text())


class InstalledDesktopA11yContrastTests(unittest.TestCase):
    def setUp(self):
        recovery = patch.object(a11y, "_ensure_dconf_session_environment", return_value={"uid": 1000})
        self.portal_session = recovery.start()
        self.addCleanup(recovery.stop)

    def test_motion_failure_retains_measured_contrast_subcase(self):
        measured = {"high_contrast": {"min_contrast": 9.1}}
        with patch.object(a11y, "require_owned_guest"), patch.object(a11y, "graphical_session", return_value={"User": "1000"}), \
                patch.object(contrast, "_run_contrast_phase", return_value=measured), \
                patch.object(media, "_run_reduced_motion", side_effect=CaseFailed("motion baseline unavailable")):
            with self.assertRaises(CaseFailed) as captured:
                contrast._run_contrast_and_reduced_motion(BINDING)
        self.portal_session.assert_called_once_with({"User": "1000"}, binding=BINDING, restart_service=True, restart_portal=True)
        self.assertEqual(captured.exception.observations["contrast"], measured)
        self.assertFalse(captured.exception.observations["sub_assertions"]["reduced_motion_comparison_verified"])

    def test_color_parsing_and_wcag_contrast_math(self):
        self.assertEqual(contrast.parse_rgb_color("255,255,255"), (255, 255, 255))
        self.assertEqual(contrast.parse_rgb_color("65535, 32768, 0"), (255, 128, 0))
        self.assertEqual(contrast.parse_rgb_color("rgb(16, 32, 48)"), (16, 32, 48))
        self.assertEqual(contrast.parse_rgb_color("#102030"), (16, 32, 48))
        self.assertIsNone(contrast.parse_rgb_color(""))
        self.assertIsNone(contrast.parse_rgb_color("not-a-color"))
        self.assertIsNone(contrast.parse_rgb_color("70000,0,0"))

        self.assertAlmostEqual(contrast.wcag_contrast_ratio((255, 255, 255), (0, 0, 0)), 21.0, places=2)
        self.assertAlmostEqual(contrast.wcag_contrast_ratio((120, 120, 120), (120, 120, 120)), 1.0, places=2)
        self.assertTrue(contrast._is_large_text({"size": "18pt", "weight": "400"}))
        self.assertTrue(contrast._is_large_text({"size": "14pt", "weight": "700"}))
        self.assertTrue(contrast._is_large_text({"size": "14pt", "weight": "bold"}))
        self.assertFalse(contrast._is_large_text({"size": "12pt", "weight": "400"}))
        self.assertFalse(contrast._is_large_text({}))

    def test_measure_surface_contrast_uses_paired_fg_and_actual_bg_and_refuses_fg_only(self):
        samples_with_bg = {
            "text_samples": [
                {
                    "text": "Painted Wolf Code",
                    "extents": {"x": 2, "y": 2, "w": 30, "h": 14},
                    "default_attributes": {"fg-color": "240,240,240", "bg-color": "16,16,16", "size": "12pt", "weight": "400"},
                }
            ]
        }
        png = _solid_png((20, 20, 20))
        with patch.object(a11y, "_collect_surface_metrics", return_value=samples_with_bg):
            measured = contrast.measure_surface_contrast(MagicMock(), {}, screenshot_bytes=png or b"")
        self.assertEqual(measured["measured_count"], 1)
        self.assertGreater(measured["median_contrast"], 12.0)
        self.assertEqual(measured["aa_fail_count"], 0)
        expected_src = "rendered_screenshot" if png else "atspi_bg_color"
        self.assertEqual(measured["background_sources"], [expected_src])

        # Negative control: foreground-only (no screenshot and no bg-color) MUST fail closed
        fg_only = {
            "text_samples": [
                {
                    "text": "Foreground only",
                    "extents": {"x": 0, "y": 0, "w": 20, "h": 10},
                    "default_attributes": {"fg-color": "240,240,240", "size": "12pt"},
                }
            ]
        }
        with patch.object(a11y, "_collect_surface_metrics", return_value=fg_only), \
                patch.object(contrast, "_capture_single_frame", return_value=None):
            with self.assertRaisesRegex(CaseUnavailable, "contrast-background-measurement-unavailable"):
                contrast.measure_surface_contrast(MagicMock(), {})

        # Negative control: no visible text nodes fails
        with patch.object(a11y, "_collect_surface_metrics", return_value={"text_samples": []}):
            with self.assertRaisesRegex(CaseFailed, "contrast-no-visible-text-nodes"):
                contrast.measure_surface_contrast(MagicMock(), {})

    def test_contrast_thresholds_use_unrounded_ratios(self):
        samples = {"text_samples": [
            {"text": "Ordinary text", "default_attributes": {"fg-color": "7,7,7", "bg-color": "119,119,119", "size": "12pt"}},
            {"text": "Large text", "default_attributes": {"fg-color": "0,0,0", "bg-color": "89,89,89", "size": "18pt"}},
        ]}
        with patch.object(a11y, "_collect_surface_metrics", return_value=samples):
            measured = contrast.measure_surface_contrast(MagicMock(), {}, screenshot_bytes=b"")
        self.assertEqual(measured["aa_fail_count"], 2)
        for sample, cutoff in zip(measured["samples"], (4.5, 3.0), strict=True):
            self.assertEqual(sample["wcag_aa_required"], cutoff)
            self.assertEqual(round(sample["contrast_ratio"], 2), cutoff)
            self.assertLess(sample["contrast_ratio"], cutoff)
            self.assertFalse(sample["wcag_aa_pass"])
    def test_contrast_excludes_embedded_object_streams_and_uses_unrounded_limits(self):
        colors = {"fg-color": "110,108,103", "bg-color": "255,255,255", "size": "12pt"}
        metrics = {"text_samples": [
            {"text": "\ufffcDialog group\ufffc", "default_attributes": colors},
            {"text": "How do you want to work?", "default_attributes": colors},
        ]}
        with (
            patch.object(a11y, "_collect_surface_metrics", return_value=metrics),
            patch.object(contrast, "wcag_contrast_ratio", return_value=4.499),
        ):
            result = contrast.measure_surface_contrast(MagicMock(), {}, screenshot_bytes=b"")
        self.assertEqual(result["measured_count"], 1)
        self.assertEqual(result["aa_fail_count"], 1)
        self.assertEqual(result["samples"][0]["text"], "How do you want to work?")
        self.assertEqual(result["samples"][0]["contrast_ratio"], 4.499)

    def test_contrast_and_reduced_motion_passes_end_to_end_and_restores_settings(self):
        hc_state = {"value": "false"}
        anim_state = {"value": "true"}
        set_calls: list[tuple[str, str, str]] = []

        def fake_get(_session, schema, key):
            return hc_state["value"] if key == "high-contrast" else anim_state["value"]

        def fake_set(_session, schema, key, value, **_kw):
            set_calls.append((schema, key, value))
            if key == "high-contrast":
                hc_state["value"] = value
            else:
                anim_state["value"] = value

        def fake_portal(_session, _schema, key):
            val = hc_state["value"] if key == "high-contrast" else anim_state["value"]
            return f"(<{val}>,)"

        default_m = {
            "text_sample_count": 2, "measured_count": 2, "background_sources": ["rendered_screenshot"],
            "min_contrast": 6.2, "median_contrast": 7.1, "max_contrast": 8.0,
            "aa_pass_count": 2, "aa_fail_count": 0, "samples": [],
        }
        hc_m = {
            "text_sample_count": 2, "measured_count": 2, "background_sources": ["rendered_screenshot"],
            "min_contrast": 11.4, "median_contrast": 14.2, "max_contrast": 17.0,
            "aa_pass_count": 2, "aa_fail_count": 0, "samples": [],
        }
        frame_calls = [
            [{"identical_bytes": False, "changed_pixels": 420}, {"identical_bytes": False, "changed_pixels": 310}, {"identical_bytes": False, "changed_pixels": 290}],
            [{"identical_bytes": False, "changed_pixels": 50}, {"identical_bytes": True, "changed_pixels": 0}, {"identical_bytes": True, "changed_pixels": 0}],
        ]
        binding_with_anim = {**BINDING, "reduced_motion_animator": lambda _app: nullcontext()}

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with patch.object(a11y, "require_owned_guest"), \
                    patch.object(a11y, "graphical_session", return_value={"Type": "x11", "Display": ":0"}), \
                    patch.object(a11y, "_gsettings_get", side_effect=fake_get), \
                    patch.object(a11y, "_gsettings_set", side_effect=fake_set), \
                    patch.object(a11y, "_portal_read", side_effect=fake_portal), \
                    patch.object(a11y, "InstalledApp", side_effect=lambda _b: _fake_app()), \
                    patch.object(a11y, "DesktopUI", return_value=nullcontext(MagicMock())), \
                    patch.object(a11y, "interactive_window", return_value={"visible": True}), \
                    patch.object(contrast, "measure_surface_contrast", side_effect=[default_m, hc_m]), \
                    patch.object(a11y, "_capture_frame_diffs", side_effect=frame_calls):
                res = desktop.execute(binding_with_anim, "accessibility", "contrast-and-reduced-motion", root)
            self.assertEqual(res["status"], "passed")
            obs = _read_execution(root, "contrast-and-reduced-motion")["observations"]
            self.assertTrue(obs["sub_assertions"]["contrast_fg_bg_verified"])
            self.assertTrue(obs["sub_assertions"]["reduced_motion_comparison_verified"])
            self.assertEqual(obs["contrast"]["high_contrast"]["median_contrast"], 14.2)
            self.assertEqual(obs["reduced_motion"]["interaction_source"], "binding_animator")
            self.assertEqual(hc_state["value"], "false")
            self.assertEqual(anim_state["value"], "true")

    def test_motion_requires_both_live_surfaces_and_restores_the_original_preference(self):
        binding = {**BINDING, "reduced_motion_animator": lambda _app: nullcontext()}
        for missing, changed, restored in ((True, False, "false"), (False, True, "false"), (False, False, "true")):
            events = []
            app_on, app_off = _fake_app(), _fake_app()
            if changed:
                app_off.observations["capture_complete"] = False
            with (
                self.subTest(missing=missing, incomplete=changed, restored=restored),
                patch.object(a11y, "require_owned_guest"),
                patch.object(a11y, "graphical_session", return_value={"Type": "x11"}),
                patch.object(a11y, "_gsettings_get", side_effect=["false", restored]),
                patch.object(a11y, "_gsettings_set", side_effect=lambda *a, **kw: events.append(a[-1])),
                patch.object(a11y, "_portal_read", side_effect=["(<true>,)", "(<false>,)", "(<false>,)"]),
                patch.object(a11y, "InstalledApp", side_effect=[app_on, app_off]),
                patch.object(a11y, "interactive_window", side_effect=lambda _: events.append("surface")),
                patch.object(a11y, "_capture_frame_diffs",
                             side_effect=[[{"changed_pixels": 2}], [] if missing else [{"changed_pixels": 0}]]),
            ):
                with self.assertRaises(CaseFailed):
                    media._run_reduced_motion(binding)
                self.assertEqual(events, ["true", "surface", "false", "surface", "false"])

    def test_contrast_negative_controls_fail_closed(self):
        hc_state = {"value": "false"}
        low_hc = {
            "text_sample_count": 3, "measured_count": 3, "background_sources": ["atspi_bg_color"],
            "min_contrast": 3.6, "median_contrast": 7.0, "max_contrast": 12.0,
            "aa_pass_count": 2, "aa_fail_count": 1, "samples": [],
        }
        ok_def = {
            "text_sample_count": 1, "measured_count": 1, "background_sources": ["atspi_bg_color"],
            "min_contrast": 6.0, "median_contrast": 6.0, "max_contrast": 6.0,
            "aa_pass_count": 1, "aa_fail_count": 0, "samples": [],
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with patch.object(a11y, "require_owned_guest"), \
                    patch.object(a11y, "graphical_session", return_value={"Type": "x11"}), \
                    patch.object(a11y, "_gsettings_get", return_value="false"), \
                    patch.object(a11y, "_gsettings_set", side_effect=lambda _s, _sc, _k, v, **_kw: hc_state.update(value=v)), \
                    patch.object(a11y, "_portal_read", side_effect=lambda _s, _sc, _k: f"(<{hc_state['value']}>,)"), \
                    patch.object(a11y, "InstalledApp", side_effect=lambda _b: _fake_app()), \
                    patch.object(a11y, "DesktopUI", return_value=nullcontext(MagicMock())), \
                    patch.object(a11y, "interactive_window", return_value={"visible": True}), \
                    patch.object(contrast, "measure_surface_contrast", side_effect=[ok_def, low_hc]):
                res = a11y.execute(BINDING, "accessibility", "contrast-and-reduced-motion", root)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(_read_execution(root, "contrast-and-reduced-motion")["observations"]["reason"], "high-contrast-wcag-threshold-not-met")

        # Stale portal that ignores high-contrast toggle fails closed
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with patch.object(a11y, "require_owned_guest"), \
                    patch.object(a11y, "graphical_session", return_value={"Type": "x11"}), \
                    patch.object(a11y, "_gsettings_get", return_value="false"), \
                    patch.object(a11y, "_gsettings_set"), \
                    patch.object(a11y, "_portal_read", return_value="(<false>,)"), \
                    patch.object(a11y, "InstalledApp", side_effect=lambda _b: _fake_app()), \
                    patch.object(a11y, "DesktopUI", return_value=nullcontext(MagicMock())), \
                    patch.object(a11y, "interactive_window", return_value={"visible": True}), \
                    patch.object(contrast, "measure_surface_contrast", return_value=ok_def):
                res = a11y.execute(BINDING, "accessibility", "contrast-and-reduced-motion", root)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(_read_execution(root, "contrast-and-reduced-motion")["observations"]["reason"], "portal-did-not-reflect-high-contrast-toggle")

    def test_portal_boolean_waits_for_the_requested_typed_value(self):
        from linux_release.installed_cases import desktop_a11y_media as media

        with patch.object(a11y, "_portal_read", side_effect=["(<<false>>,)", "('true',)", "(<<true>>,)"]), \
                patch.object(media.time, "sleep") as sleep:
            observed = media.wait_for_portal_boolean({}, "namespace", "high-contrast", True, "stale")
        self.assertEqual(observed, "(<<true>>,)")
        self.assertEqual(sleep.call_count, 2)

    def test_repeatable_turn_animator_submits_and_waits_cleanly(self):
        fake_provider = MagicMock()
        fake_provider.__enter__.return_value = fake_provider
        fake_provider.__exit__.return_value = False
        fake_turn = MagicMock()
        fake_turn.__enter__.return_value = fake_turn
        fake_turn.__exit__.return_value = False
        with patch("linux_release.installed_cases.accessibility.activity.HeldGuiCompletion.gui", return_value=fake_provider) as gui_mock, \
                patch.object(ui_adapter, "GuiToolTurn", return_value=fake_turn), \
                patch("linux_release.installed_cases.accessibility.activity.settled_spinner", return_value=nullcontext((10, 20, 29, 36))):
            with contrast._repeatable_turn_animator(MagicMock()) as entered:
                self.assertEqual(entered, (10, 20, 29, 36))
                fake_turn.submit.assert_called_once()
        gui_mock.assert_called_once()
        fake_turn.wait.assert_called_once_with(timeout=30.0)

    def test_screenshot_command_falls_back_to_gdk_pixbuf_on_x11_without_cli_tools(self):
        with patch("linux_release.installed_cases.desktop_a11y_media.shutil.which", return_value=None):
            cmd = media._screenshot_command({"Type": "x11", "Display": ":0"}, Path("/tmp/out.png"))
        self.assertIsNotNone(cmd)
        self.assertIn("Gdk", cmd[2])
        self.assertEqual(cmd[-1], "/tmp/out.png")
        with patch("linux_release.installed_cases.desktop_a11y_media.shutil.which", return_value=None):
            self.assertIsNone(media._screenshot_command({"Type": "wayland"}, Path("/tmp/out.png")))


if __name__ == "__main__":
    unittest.main()
