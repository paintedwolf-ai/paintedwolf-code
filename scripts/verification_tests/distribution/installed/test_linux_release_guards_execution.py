"""Behavioral guards for Linux release campaign monitors, timeouts, contrast, browser capture, and reconnect."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import struct
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch
import zlib

from linux_release.campaign import execution, monitors, variants
from linux_release.installed_cases import (
    browser_capture,
    conversation_gui,
    conversation_reconnect as reconnect,
    desktop,
    desktop_a11y as a11y,
)
from linux_release.installed_cases.accessibility import contrast
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "native-deb-amd64.deb", "architecture": "amd64", "installation": "deb"},
    "install_root": "/opt/painted-wolf-code",
}


def _valid_png(size: tuple[int, int]) -> bytes:
    width, height = size

    def chunk(tag: bytes, data: bytes) -> bytes:
        return struct.pack("!I", len(data)) + tag + data + struct.pack("!I", zlib.crc32(tag + data) & 0xFFFFFFFF)

    ihdr = struct.pack("!IIBBBBB", width, height, 8, 2, 0, 0, 0)
    raw = b"\x00" * (height * (1 + width * 3))
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b"")


class LinuxReleaseGuardsTests(unittest.TestCase):
    def test_prepare_monitors_observes_matching_plasma_layout_without_mutter_and_refuses_mismatch(self):
        session = {"Desktop": "KDE", "Type": "wayland", "Active": "yes", "Remote": "no", "User": "1000"}
        observed = {"scales_percent": [100], "state": {"outputs": []}}
        with patch.object(monitors, "require_owned_guest"), \
                patch.object(monitors, "gnome_monitors", side_effect=AssertionError("must not call Mutter for Plasma")), \
                patch.object(variants, "observe_monitors", return_value=observed) as obs, \
                patch.object(monitors, "observe_monitors", return_value=observed):
            result = monitors.prepare(BINDING, session, [100])
            self.assertFalse(result["changed"])
            self.assertEqual(result["after"], observed)
            with self.assertRaisesRegex(CaseUnavailable, "plasma-monitor-reconfiguration-unavailable"):
                monitors.prepare(BINDING, session, [150])
            self.assertEqual(obs.call_count, 0)

    def test_timeout_after_partial_retain_preserves_files_and_diagnostic_catches_budget_exceeded(self):
        with tempfile.TemporaryDirectory() as tmp:
            retained = Path(tmp) / "evidence"
            case_dir = retained / "files" / "edit-search-review"
            case_dir.mkdir(parents=True)
            partial = case_dir / "partial.txt"
            partial.write_text("partial-output\n", encoding="utf-8")

            res = execution.retain_case_timeout(
                BINDING, "files", "edit-search-review", retained, execution.CaseTimeBudgetExceeded(900)
            )
            self.assertEqual(res["status"], "failed")
            self.assertEqual(partial.read_text(encoding="utf-8"), "partial-output\n")
            failure_doc = json.loads((case_dir / "driver-failure.json").read_text(encoding="utf-8"))
            self.assertEqual(failure_doc["reason"], "case-time-budget-exceeded")
            self.assertEqual(failure_doc["budget_seconds"], 900)

    def test_contrast_restore_failure_reports_and_partial_measurement_is_unverified(self):
        # 1 measured pair out of 2 visible text nodes must NOT count as verified.
        samples = {
            "text_samples": [
                {"text": "Measured", "default_attributes": {"fg-color": "240,240,240", "bg-color": "16,16,16", "size": "12pt"}},
                {"text": "Unmeasured", "default_attributes": {"fg-color": "240,240,240", "size": "12pt"}},
            ]
        }
        with patch.object(a11y, "_collect_surface_metrics", return_value=samples):
            with self.assertRaisesRegex(CaseUnavailable, "contrast-background-measurement-unavailable") as err:
                contrast.measure_surface_contrast(MagicMock(), {}, screenshot_bytes=b"")
        self.assertEqual(err.exception.observations["measured_count"], 1)
        self.assertEqual(err.exception.observations["text_sample_count"], 2)

        # Failed restore when contrast phase passed must fail the case.
        hc = {"val": "false"}
        set_calls = []

        def fake_get(_session, _schema, _key):
            return hc["val"]

        def fake_set(_session, _schema, _key, value, **_kw):
            set_calls.append(value)
            if len(set_calls) <= 2:
                hc["val"] = value
            else:
                raise CaseUnavailable("dconf-restore-failed")

        app = MagicMock()
        app.observations = {"session": {}}
        app.__enter__.return_value = app
        app.__exit__.return_value = False
        measured = {"aa_fail_count": 0, "median_contrast": 12.0}
        with patch.object(a11y, "_gsettings_get", side_effect=fake_get), \
                patch.object(a11y, "_gsettings_set", side_effect=fake_set), \
                patch.object(a11y, "InstalledApp", return_value=app), \
                patch.object(a11y, "interactive_window", return_value={"visible": True}), \
                patch.object(a11y, "DesktopUI"), \
                patch.object(contrast, "measure_surface_contrast", return_value=measured), \
                patch("linux_release.installed_cases.desktop_a11y_media.wait_for_portal_boolean", return_value=True):
            with self.assertRaisesRegex(CaseFailed, "contrast-setting-restore-failed"):
                contrast._run_contrast_phase(BINDING, {}, [])

    def test_browser_capture_binds_call_arguments_and_rejects_header_only_png(self):
        with tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp, "chosen")
            dest.mkdir()
            payload = b"payload\n"
            digest = hashlib.sha256(payload).hexdigest()
            saved = dest / "qualification-attachment.txt"
            saved.write_bytes(payload)
            row = lambda cid, dl: {
                "tool": "capture_page",
                "tool_call_id": cid,
                "outcome": "completed",
                "content": json.dumps({
                    "capture": "screenshot",
                    "mime": "image/png",
                    "width": browser_capture.WIDTH,
                    "height": browser_capture.HEIGHT,
                    "snapshot": {"text": browser_capture.MARKER},
                    "downloads": dl,
                }),
            }
            swapped = [
                row("call-with-dir", [{"state": "denied"}]),
                row("call-without-dir", [{"state": "completed", "path": str(saved), "bytes": len(payload), "sha256": digest}]),
            ]
            with self.assertRaisesRegex(CaseFailed, "did not match"):
                browser_capture.capture_result(
                    swapped, dest, digest, len(payload),
                    without_destination_ids={"call-without-dir"},
                    chosen_destination_ids={"call-with-dir"},
                )

        header_only = b"\x89PNG\r\n\x1a\n\0\0\0\x0dIHDR" + struct.pack("!II", *browser_capture.RASTER_SIZE) + bytes(9)
        self.assertFalse(browser_capture._valid_png_raster(header_only, browser_capture.RASTER_SIZE))
        self.assertTrue(browser_capture._valid_png_raster(_valid_png(browser_capture.RASTER_SIZE), browser_capture.RASTER_SIZE))

    def test_restart_reads_streams_after_stop(self):
        order: list[str] = []

        def make_app(tag: str, rev: int, pid: int):
            app = MagicMock()
            app.__enter__.return_value = app
            app.__exit__.return_value = False
            app.observations = {"engine_identity": {"pid": pid}}
            app.request.return_value = {"status": 200, "body": {"store_revision": rev}}
            app.stop.side_effect = lambda: order.append(f"{tag}:stop")
            app.streams.side_effect = lambda: (order.append(f"{tag}:streams"), {"stdout": b"ok"})[1]
            return app

        provider = MagicMock()
        provider.__enter__.return_value = provider
        turn = MagicMock()
        turn.__enter__.return_value = turn
        turn.__exit__.return_value = False
        turn.observations = {"project_id": "proj-1"}
        turn.session_id = "sess-1"
        turn.wait.return_value = [{"tool": "command", "outcome": "completed", "message_id": "m1", "tool_call_id": "c1"}]

        with patch.object(conversation_gui, "InstalledApp", side_effect=[make_app("a1", 4, 1001), make_app("a2", 5, 1002)]), \
                patch.object(conversation_gui, "ReconnectProvider", return_value=provider), \
                patch.object(conversation_gui, "desktop_performance_capture"), \
                patch.object(conversation_gui, "reconnect_during_turn", return_value={"live_stream_reopened_before_completion": True}), \
                patch.object(conversation_gui, "interactive_window", return_value={"visible": True}), \
                patch.object(conversation_gui, "GuiToolTurn", return_value=turn), \
                patch.object(conversation_gui, "invocations", return_value=turn.wait.return_value), \
                patch.object(conversation_gui, "project_for_owned_root", return_value={"project_id": "proj-1"}), \
                patch.object(conversation_gui.profile_observer, "wait_session_idle", return_value=(True, "idle")), \
                patch.object(conversation_gui.profile_observer, "sessions_for_project", return_value=[{"id": "sess-1", "status": "idle"}]):
            status, _, _ = conversation_gui.restart_and_reconnect_protected_gui({})
        self.assertEqual(status, "passed")
        self.assertEqual(order, ["a1:stop", "a1:streams", "a2:stop", "a2:streams"])

    def test_reconnect_requires_second_marker_once_and_in_order(self):
        ui = MagicMock()
        ui.api = SimpleNamespace(ROLE_FRAME=1)
        frame = MagicMock()
        frame.getRole.return_value = 1
        ui.windows.return_value = [("owned", frame)]
        ui.visible.return_value = True

        def node_with(text: str):
            n = MagicMock()
            n.name = ""
            n.queryText.return_value.getText.return_value = text
            return n

        ui.descendants.return_value = [node_with("First marker abc"), node_with("Second marker abc")]
        got = reconnect.wait_visible_markers(ui, "First marker abc", " Second marker abc", timeout=1)
        self.assertEqual(got, {"first_marker_count": 1, "second_marker_count": 1, "ordered": True})

        # Out of order -> CaseFailed
        ui.descendants.return_value = [node_with("Second marker abc"), node_with("First marker abc")]
        with self.assertRaisesRegex(CaseFailed, "out of order"):
            reconnect.wait_visible_markers(ui, "First marker abc", " Second marker abc", timeout=1)

        # Duplicated second marker -> CaseFailed
        ui.descendants.return_value = [node_with("First marker abc"), node_with("Second marker abc"), node_with("Second marker abc")]
        with self.assertRaisesRegex(CaseFailed, "duplicated"):
            reconnect.wait_visible_markers(ui, "First marker abc", " Second marker abc", timeout=1)
