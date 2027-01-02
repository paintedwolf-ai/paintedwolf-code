"""Behavioral guards for Linux release campaign monitors, timeouts, contrast, browser capture, and reconnect."""
from __future__ import annotations

import hashlib
import json
from contextlib import contextmanager
import os
from pathlib import Path
import sqlite3
import struct
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch
import zlib

from linux_release.campaign import execution, monitors, plasma, runtime as installed_runtime
from linux_release.installed_cases import (
    browser_capture,
    conversation_gui,
    conversation_reconnect as reconnect,
    desktop,
    desktop_a11y as a11y,
    native_workflows,
    profile_observer,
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
                patch.object(plasma, "observe", return_value=observed):
            result = monitors.prepare(BINDING, session, [100])
            self.assertFalse(result["changed"])
            self.assertEqual(result["after"], observed)
            with self.assertRaisesRegex(CaseUnavailable, "plasma-monitor-reconfiguration-unavailable"):
                monitors.prepare(BINDING, session, [150])

    def test_timeout_after_partial_retain_preserves_files_and_diagnostic_catches_budget_exceeded(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "campaign-out"
            partial_path = out / "evidence" / "files" / "edit-search-review" / "partial.txt"
            row = {
                "id": "row-files",
                "environment": "ubuntu-24-04",
                "installation": "deb",
                "architecture": "amd64",
                "capability": "files",
                "tier": "tier1",
                "cases": ["edit-search-review"],
            }
            variant = {
                "id": "var-1",
                "display": {"protocol": "wayland"},
                "scales_percent": [100],
                "release": {"os_ids": ["ubuntu"], "version_id": "24.04"},
            }
            catalog = {
                "environments": [{"id": "ubuntu-24-04"}],
                "recorded_environment_facts": ["os"],
            }
            artifact = {"id": "native-deb-amd64.deb", "installation": "deb", "architecture": "amd64"}

            def fake_execute_case(_binding, capability, case, retained):
                case_dir = retained / capability / case
                case_dir.mkdir(parents=True, exist_ok=True)
                (case_dir / "partial.txt").write_text("partial-output\n", encoding="utf-8")
                raise execution.CaseTimeBudgetExceeded(900)

            with patch.object(execution.evidence, "artifacts", return_value={"native-deb-amd64.deb": artifact}), \
                    patch.object(execution, "expand", return_value=[row]), \
                    patch.object(execution, "requirements", return_value=[variant]), \
                    patch.object(execution, "current_tree", return_value="1" * 40), \
                    patch.object(execution, "require_owned_guest", return_value={"owned": True}), \
                    patch("linux_release.installed_cases.native_workflows.prepare_install", return_value=None), \
                    patch.object(execution, "bind", return_value=dict(BINDING)), \
                    patch.object(execution, "collect", return_value=({"os": "ubuntu"}, {"session": {"Type": "wayland"}})), \
                    patch.object(execution, "prepare_monitors", return_value={"changed": False}), \
                    patch.object(execution, "observe", return_value={"format_version": 1}), \
                    patch.object(execution, "observed", return_value={"variant": "var-1"}), \
                    patch.object(execution, "registry", return_value={}), \
                    patch.object(execution, "execute_case", side_effect=fake_execute_case):
                report = execution.execute(
                    catalog=catalog,
                    final={"artifacts": [artifact]},
                    source="0" * 40,
                    artifact_id="native-deb-amd64.deb",
                    file_root=Path(tmp),
                    install_root=Path("/opt/painted-wolf-code"),
                    environment_id="ubuntu-24-04",
                    output=out,
                    driver_tree="1" * 40,
                    execution_nonce="a" * 32,
                    variant_id="var-1",
                    snapshot={"kind": "dpkg", "value": "0" * 64},
                )
            self.assertEqual(report["results"][0]["status"], "failed")
            self.assertEqual(partial_path.read_text(encoding="utf-8"), "partial-output\n")
            failure_doc = json.loads((partial_path.parent / "driver-failure.json").read_text(encoding="utf-8"))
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
        # Header-only PNG without compressed pixel data must be rejected by observed_raster.
        header_only = b"\x89PNG\r\n\x1a\n\0\0\0\x0dIHDR" + struct.pack("!II", *browser_capture.RASTER_SIZE) + bytes(9)
        fake_turn = SimpleNamespace(app=MagicMock())
        with self.assertRaises(CaseFailed):
            browser_capture.observed_raster(SimpleNamespace(images=[header_only]), fake_turn, timeout=0.05)
        valid_raster = browser_capture.observed_raster(
            SimpleNamespace(images=[_valid_png(browser_capture.RASTER_SIZE)]), fake_turn, timeout=0.2
        )
        self.assertEqual(valid_raster["width"], browser_capture.RASTER_SIZE[0])

        # Swapped download results (call WITH download_dir denied, call WITHOUT download_dir saved) must fail.
        captured_calls = []

        def fake_visual_gui(calls):
            captured_calls.extend(calls)
            prov = MagicMock()
            prov.__enter__.return_value = prov
            prov.__exit__.return_value = False
            prov.errors = []
            prov.images = [_valid_png(browser_capture.RASTER_SIZE)]
            return prov

        def make_fake_turn(app, _provider, project, **_kw):
            payload = (project / "fixture.txt").read_bytes()
            digest = hashlib.sha256(payload).hexdigest()
            saved = project / "chosen-downloads" / "qualification-attachment.txt"
            saved.write_bytes(payload)

            @contextmanager
            def fake_database(_app):
                conn = sqlite3.connect(":memory:")
                try:
                    conn.execute("CREATE TABLE messages (session_id TEXT, role TEXT, tool_calls_json TEXT, tool_result_json TEXT)")
                    tool_calls = json.dumps([
                        {"id": "call-without-dir", "name": "capture_page", "args": json.dumps(captured_calls[0]["arguments"])},
                        {"id": "call-with-dir", "name": "capture_page", "args": json.dumps(captured_calls[1]["arguments"])},
                    ])
                    conn.execute(
                        "INSERT INTO messages (session_id, role, tool_calls_json, tool_result_json) VALUES (?, 'assistant', ?, NULL)",
                        ("00000000-0000-4000-8000-000000000001", tool_calls),
                    )
                    yield conn
                finally:
                    conn.close()

            db_patch = patch.object(profile_observer, "_database", side_effect=fake_database)
            db_patch.start()
            self.addCleanup(db_patch.stop)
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
            turn = MagicMock()
            turn.__enter__.return_value = turn
            turn.__exit__.return_value = False
            turn.session_id = "00000000-0000-4000-8000-000000000001"
            turn.observations = {}
            turn.app = app
            turn.wait.return_value = [
                row("call-with-dir", [{"state": "denied"}]),
                row("call-without-dir", [{"state": "completed", "path": str(saved), "bytes": len(payload), "sha256": digest}]),
            ]
            return turn

        app = MagicMock()
        app.__enter__.return_value = app
        app.__exit__.return_value = False
        app.observations = {}
        app.streams.return_value = {}
        with patch.object(browser_capture.VisualProvider, "gui", side_effect=fake_visual_gui), \
                patch.object(browser_capture, "InstalledApp", return_value=app), \
                patch.object(browser_capture, "interactive_window", return_value={"visible": True}), \
                patch.object(browser_capture, "GuiToolTurn", side_effect=make_fake_turn), \
                patch.object(browser_capture, "stray_copies", return_value=[]):
            with self.assertRaisesRegex(CaseFailed, "did not match"):
                browser_capture.capture_and_download(BINDING)

    def test_restart_reads_streams_after_stop(self):
        order: list[str] = []

        def make_app(
            tag: str,
            rev: int,
            pid: int,
            *,
            capture_complete: bool = True,
            output_limit: bool = False,
        ):
            app = MagicMock()
            app.__enter__.return_value = app
            app.__exit__.return_value = False
            buf = {"stderr": bytearray(b"early-")}
            app.observations = {"engine_identity": {"pid": pid}}
            app.request.return_value = {"status": 200, "body": {"store_revision": rev}}

            def _stop():
                order.append(f"{tag}:stop")
                buf["stderr"].extend(b"late")
                app.observations["capture_complete"] = capture_complete
                app.observations["output_limit"] = output_limit

            app.stop.side_effect = _stop
            app.streams.side_effect = lambda: (
                order.append(f"{tag}:streams"),
                {"stderr": bytes(buf["stderr"])},
            )[1]
            return app

        def run_pair(a1, a2):
            provider = MagicMock()
            provider.__enter__.return_value = provider
            turn = MagicMock()
            turn.__enter__.return_value = turn
            turn.__exit__.return_value = False
            turn.observations = {"project_id": "proj-1"}
            turn.session_id = "sess-1"
            turn.wait.return_value = [{"tool": "command", "outcome": "completed", "message_id": "m1", "tool_call_id": "c1"}]
            with patch.object(conversation_gui, "InstalledApp", side_effect=[a1, a2]), \
                    patch.object(conversation_gui, "ReconnectProvider", return_value=provider), \
                    patch.object(conversation_gui, "desktop_performance_capture"), \
                    patch.object(conversation_gui, "reconnect_during_turn", return_value={"live_stream_reopened_before_completion": True}), \
                    patch.object(conversation_gui, "interactive_window", return_value={"visible": True}), \
                    patch.object(conversation_gui, "GuiToolTurn", return_value=turn), \
                    patch.object(conversation_gui, "invocations", return_value=turn.wait.return_value), \
                    patch.object(conversation_gui, "project_for_owned_root", return_value={"project_id": "proj-1"}), \
                    patch.object(conversation_gui.profile_observer, "wait_session_idle", return_value=(True, "idle")), \
                    patch.object(conversation_gui.profile_observer, "sessions_for_project", return_value=[{"id": "sess-1", "status": "idle"}]):
                return conversation_gui.restart_and_reconnect_protected_gui({})

        status, _, streams = run_pair(make_app("a1", 4, 1001), make_app("a2", 5, 1002))
        self.assertEqual(status, "passed")
        self.assertEqual(order, ["a1:stop", "a1:streams", "a2:stop", "a2:streams"])
        self.assertEqual(streams["first-stderr"], b"early-late")
        self.assertEqual(streams["second-stderr"], b"early-late")

        for a1_kw, a2_kw in (
            ({"capture_complete": False}, {}),
            ({"output_limit": True}, {}),
            ({}, {"capture_complete": False}),
            ({}, {"output_limit": True}),
        ):
            with self.subTest(a1=a1_kw, a2=a2_kw):
                bad_status, bad_obs, _ = run_pair(
                    make_app("a1", 4, 1001, **a1_kw),
                    make_app("a2", 5, 1002, **a2_kw),
                )
                self.assertEqual(bad_status, "failed")
                self.assertEqual(bad_obs["reason"], "protected-gui-restart-capture-incomplete")

    def test_reconnect_requires_second_marker_once_and_in_order(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        ui.__exit__.return_value = False
        ui.api = SimpleNamespace(ROLE_FRAME=1)
        frame = MagicMock()
        frame.getRole.return_value = 1
        ui.windows.return_value = [("owned", frame)]
        ui.visible.return_value = True

        def node_with(text: str, name: str = ""):
            n = MagicMock()
            n.name = name
            n.queryText.return_value.getText.return_value = text
            return n

        transcript = node_with("", name="Conversation")
        provider = MagicMock()
        provider.before = "First marker abc"
        provider.after = " Second marker abc"
        provider.first_flushed.wait.return_value = True
        provider.second_flushed.wait.return_value = True
        turn = MagicMock()
        turn.observations = {"project_id": "proj-1"}
        turn.session_id = "sess-1"
        turn.project = Path("/tmp/proj-1")
        other = MagicMock()
        other.observations = {"project_id": "proj-2"}
        other.open_project.return_value = other

        def run_with_tree(transcript_nodes, *, frame_siblings=()):
            def _descendants(root, _deadline):
                if root is frame:
                    return [*frame_siblings, transcript, *transcript_nodes]
                if root is transcript:
                    return list(transcript_nodes)
                return []

            ui.descendants.side_effect = _descendants
            with patch.object(reconnect, "DesktopUI", return_value=ui), \
                    patch.object(reconnect, "current_project"), \
                    patch.object(reconnect, "sessions_for_project", return_value=[{"id": "sess-1", "status": "busy"}]), \
                    patch.object(reconnect, "GuiToolTurn", return_value=other), \
                    patch.object(reconnect, "wait_closed_stream", return_value={"closed": True}):
                return reconnect.reconnect_during_turn(turn, provider, Path("/tmp/proj-2"), 1.0)

        # In order and once inside Conversation -> succeeds, even if a sibling outside echoes the second marker.
        res = run_with_tree(
            [node_with("First marker abc"), node_with("Second marker abc")],
            frame_siblings=[node_with("", name="Second marker abc")],
        )
        self.assertTrue(res["live_stream_reopened_before_completion"])

        # First marker only in a visible sibling outside Conversation -> fails (does not satisfy transcript).
        with patch.object(reconnect.time, "monotonic", side_effect=[0.0, 0.5, 20.0]), \
                patch.object(reconnect.time, "sleep"):
            with self.assertRaisesRegex(CaseFailed, "both markers once and in order"):
                run_with_tree(
                    [node_with("Second marker abc")],
                    frame_siblings=[node_with("", name="First marker abc")],
                )

        # Out of order inside Conversation -> CaseFailed.
        with self.assertRaisesRegex(CaseFailed, "out of order"):
            run_with_tree([node_with("Second marker abc"), node_with("First marker abc")])

        # Duplicated second marker inside Conversation -> CaseFailed.
        with self.assertRaisesRegex(CaseFailed, "duplicated"):
            run_with_tree([node_with("First marker abc"), node_with("Second marker abc"), node_with("Second marker abc")])

    def _run_diagnostic_with_case_driver(self, tmp: str, execute_case_fn):
        inputs = Path(tmp).resolve() / "inputs"
        (inputs / "packages").mkdir(parents=True)
        artifact = {
            "id": "native-rpm-amd64.rpm",
            "installation": "rpm",
            "architecture": "amd64",
            "source_commit": "b" * 40,
            "identity": {"kind": "file", "sha256": "f" * 64},
        }
        selected = {
            "format_version": 1,
            "partial": True,
            "qualification_authority": False,
            "publication_authority": False,
            "source": {"source_commit": "b" * 40, "source_tree": "c" * 40},
            "provenance": {"run_id": 11, "artifact_id": 12, "controller_commit": "d" * 40},
        }
        (inputs / "candidate-selection.json").write_text(json.dumps(selected), encoding="utf-8")
        (inputs / "final-artifacts.json").write_text(
            json.dumps({"format_version": 1, "source_commit": "b" * 40, "artifacts": [artifact]}),
            encoding="utf-8",
        )
        controls = {inputs, inputs / "packages", inputs / "candidate-selection.json", inputs / "final-artifacts.json"}
        for control in controls:
            control.chmod(0o755 if control.is_dir() else 0o644)
        original_lstat = Path.lstat

        def staged_owner(path, *args, **kwargs):
            info = original_lstat(path, *args, **kwargs)
            if path in controls:
                values = list(info)
                values[4] = 0
                return os.stat_result(values)
            return info

        output = inputs.parent / "diagnostic"
        args = [
            "--candidate-inputs", str(inputs),
            "--artifact-id", "native-rpm-amd64.rpm",
            "--candidate-run-id", "11",
            "--candidate-artifact-id", "12",
            "--candidate-controller-commit", "d" * 40,
            "--source-commit", "b" * 40,
            "--source-tree", "c" * 40,
            "--driver-tree", "a" * 40,
            "--execution-nonce", "e" * 32,
            "--output", str(output),
        ]
        with patch.object(execution, "current_tree", return_value="a" * 40), \
                patch.object(Path, "lstat", staged_owner), \
                patch.object(native_workflows, "prepare_install", return_value={"status": "passed"}), \
                patch.object(installed_runtime, "bind", return_value={"artifact": artifact}), \
                patch.object(desktop, "prepare_first_launch", return_value={"status": "passed"}), \
                patch.object(execution, "execute_case", side_effect=execute_case_fn):
            rc = desktop.diagnostic_main(args)
        return rc, output

    def test_contrast_mixed_failure_and_unmeasured_stays_failed(self):
        # 1 failing pair + 1 unmeasured text must stay failed (NOT unverified) with unmeasured_count beside it.
        mixed = {
            "text_samples": [
                {"text": "LowContrast", "default_attributes": {"fg-color": "120,120,120", "bg-color": "100,100,100", "size": "12pt"}},
                {"text": "Unmeasured", "default_attributes": {"fg-color": "240,240,240", "size": "12pt"}},
            ]
        }
        with patch.object(a11y, "_collect_surface_metrics", return_value=mixed):
            summary = contrast.measure_surface_contrast(MagicMock(), {}, screenshot_bytes=b"")
        self.assertEqual(summary["aa_fail_count"], 1)
        self.assertEqual(summary["unmeasured_count"], 1)

    def test_contrast_default_failure_survives_unavailable_high_contrast(self):
        hc = {"val": "false"}
        app = MagicMock()
        app.observations = {"session": {}}
        app.__enter__.return_value = app
        app.__exit__.return_value = False
        default_fail = {"aa_fail_count": 1, "median_contrast": 2.1, "unmeasured_count": 0}
        recoveries: list[dict] = []

        def fake_set(_session, _schema, _key, value, **_kw):
            hc["val"] = value

        with patch.object(a11y, "_gsettings_get", side_effect=lambda *_: hc["val"]), \
                patch.object(a11y, "_gsettings_set", side_effect=fake_set), \
                patch.object(a11y, "InstalledApp", return_value=app), \
                patch.object(a11y, "interactive_window", return_value={"visible": True}), \
                patch.object(a11y, "DesktopUI", return_value=MagicMock()), \
                patch("linux_release.installed_cases.desktop_a11y_media.wait_for_portal_boolean", return_value={"observed": True}), \
                patch.object(
                    contrast,
                    "measure_surface_contrast",
                    side_effect=[default_fail, CaseUnavailable("contrast-background-measurement-unavailable")],
                ):
            with self.assertRaisesRegex(CaseFailed, "default-contrast-wcag-threshold-not-met") as ctx:
                contrast._run_contrast_phase({}, {}, recoveries)
        self.assertEqual(hc["val"], "false")
        self.assertEqual(ctx.exception.observations["default_contrast"]["aa_fail_count"], 1)
        self.assertIn("high_contrast_unavailable", ctx.exception.observations)

    def test_contrast_restore_readback_mismatch_fails(self):
        # Restore call succeeds without raising, but read-back still differs -> CaseFailed.
        hc = {"val": "false"}
        set_calls = []

        def fake_get(_session, _schema, _key):
            return hc["val"]

        def fake_set(_session, _schema, _key, value, **_kw):
            set_calls.append(value)
            if len(set_calls) <= 2:
                hc["val"] = value
            # Third call (restore) succeeds without raising, but leaves hc["val"] stuck at "true".

        app = MagicMock()
        app.observations = {"session": {}}
        app.__enter__.return_value = app
        app.__exit__.return_value = False
        passing = {"aa_fail_count": 0, "median_contrast": 12.0}
        with patch.object(a11y, "_gsettings_get", side_effect=fake_get), \
                patch.object(a11y, "_gsettings_set", side_effect=fake_set), \
                patch.object(a11y, "InstalledApp", return_value=app), \
                patch.object(a11y, "interactive_window", return_value={"visible": True}), \
                patch.object(a11y, "DesktopUI"), \
                patch.object(contrast, "measure_surface_contrast", return_value=passing), \
                patch("linux_release.installed_cases.desktop_a11y_media.wait_for_portal_boolean", return_value=True):
            with self.assertRaisesRegex(CaseFailed, "contrast-setting-restore-failed") as err:
                contrast._run_contrast_phase(BINDING, {}, [])
        restore_obs = err.exception.observations["contrast_restore_failed"]
        self.assertEqual(restore_obs["expected"], "false")
        self.assertEqual(restore_obs["observed"], "true")

    def test_partial_files_preserved_on_case_unavailable(self):
        # execution.execute CaseUnavailable after partial files preserves partial files and status=unverified.
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "campaign-out"
            partial_path = out / "evidence" / "files" / "edit-search-review" / "partial.txt"
            row = {
                "id": "row-files",
                "environment": "ubuntu-24-04",
                "installation": "deb",
                "architecture": "amd64",
                "capability": "files",
                "tier": "tier1",
                "cases": ["edit-search-review"],
            }
            variant = {
                "id": "var-1",
                "display": {"protocol": "wayland"},
                "scales_percent": [100],
                "release": {"os_ids": ["ubuntu"], "version_id": "24.04"},
            }
            catalog = {"environments": [{"id": "ubuntu-24-04"}], "recorded_environment_facts": ["os"]}
            artifact = {"id": "native-deb-amd64.deb", "installation": "deb", "architecture": "amd64"}

            def fake_unavail(_binding, capability, case, retained):
                case_dir = retained / capability / case
                case_dir.mkdir(parents=True, exist_ok=True)
                (case_dir / "partial.txt").write_text("partial-unavail\n", encoding="utf-8")
                raise CaseUnavailable("missing-session-observer")

            with patch.object(execution.evidence, "artifacts", return_value={"native-deb-amd64.deb": artifact}), \
                    patch.object(execution, "expand", return_value=[row]), \
                    patch.object(execution, "requirements", return_value=[variant]), \
                    patch.object(execution, "current_tree", return_value="1" * 40), \
                    patch.object(execution, "require_owned_guest", return_value={"owned": True}), \
                    patch("linux_release.installed_cases.native_workflows.prepare_install", return_value=None), \
                    patch.object(execution, "bind", return_value=dict(BINDING)), \
                    patch.object(execution, "collect", return_value=({"os": "ubuntu"}, {"session": {"Type": "wayland"}})), \
                    patch.object(execution, "prepare_monitors", return_value={"changed": False}), \
                    patch.object(execution, "observe", return_value={"format_version": 1}), \
                    patch.object(execution, "observed", return_value={"variant": "var-1"}), \
                    patch.object(execution, "registry", return_value={}), \
                    patch.object(execution, "execute_case", side_effect=fake_unavail):
                report = execution.execute(
                    catalog=catalog,
                    final={"artifacts": [artifact]},
                    source="0" * 40,
                    artifact_id="native-deb-amd64.deb",
                    file_root=Path(tmp),
                    install_root=Path("/opt/painted-wolf-code"),
                    environment_id="ubuntu-24-04",
                    output=out,
                    driver_tree="1" * 40,
                    execution_nonce="a" * 32,
                    variant_id="var-1",
                    snapshot={"kind": "dpkg", "value": "0" * 64},
                )
            self.assertEqual(report["results"][0]["status"], "unverified")
            self.assertEqual(partial_path.read_text(encoding="utf-8"), "partial-unavail\n")

    def test_diagnostic_main_preserves_partial_files_on_general_error(self):
        # desktop.diagnostic_main general handler after partial files writes diagnostic.json with status=unverified.
        with tempfile.TemporaryDirectory() as tmp:
            def fake_diag_unavail(_binding, capability, case, retained):
                if capability == "vault":
                    case_dir = retained / capability / case
                    case_dir.mkdir(parents=True, exist_ok=True)
                    (case_dir / "partial.txt").write_text("diag-partial\n", encoding="utf-8")
                    raise CaseUnavailable("diagnostic-observer-missing")
                return {"id": case, "status": "passed", "evidence": []}

            rc, output = self._run_diagnostic_with_case_driver(tmp, fake_diag_unavail)
            self.assertNotEqual(rc, 0)
            self.assertEqual(
                (output / "evidence" / "vault" / "wrong-launcher-and-memory" / "partial.txt").read_text(encoding="utf-8"),
                "diag-partial\n",
            )
            diag = json.loads((output / "diagnostic.json").read_text(encoding="utf-8"))
            self.assertEqual(diag["status"], "unverified")
            self.assertEqual(diag["cases"][0]["status"], "unverified")

    def test_retain_preserving_partial_writes_streams_without_overwriting_existing_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            retained = Path(tmp) / "evidence"
            case_dir = retained / "files" / "edit-search-review"
            case_dir.mkdir(parents=True)
            (case_dir / "partial.txt").write_text("partial-before\n", encoding="utf-8")
            (case_dir / "stdout.bin").write_bytes(b"existing-stdout\n")

            res = execution.retain_preserving_partial(
                BINDING,
                "files",
                "edit-search-review",
                retained,
                "unverified",
                {"reason": "observer-missing"},
                streams={"stderr": b"stream-stderr\n", "stdout": b"new-stdout\n"},
            )
            self.assertEqual(res["status"], "unverified")
            self.assertEqual((case_dir / "partial.txt").read_text(encoding="utf-8"), "partial-before\n")
            self.assertEqual((case_dir / "stdout.bin").read_bytes(), b"existing-stdout\n")
            self.assertEqual((case_dir / "stderr.bin").read_bytes(), b"stream-stderr\n")
            self.assertEqual((case_dir / "stdout-unverified.bin").read_bytes(), b"new-stdout\n")
            evidence_by_path = {entry["path"]: entry["sha256"] for entry in res["evidence"]}
            self.assertEqual(
                evidence_by_path.get("files/edit-search-review/stderr.bin"),
                hashlib.sha256(b"stream-stderr\n").hexdigest(),
            )
            self.assertEqual(
                evidence_by_path.get("files/edit-search-review/stdout-unverified.bin"),
                hashlib.sha256(b"new-stdout\n").hexdigest(),
            )

    def test_diagnostic_main_records_timeout_after_partial_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            def fake_diag_timeout(_binding, capability, case, retained):
                if capability == "vault":
                    case_dir = retained / capability / case
                    case_dir.mkdir(parents=True, exist_ok=True)
                    (case_dir / "partial.txt").write_text("diag-timeout-partial\n", encoding="utf-8")
                    raise execution.CaseTimeBudgetExceeded(900)
                return {"id": case, "status": "passed", "evidence": []}

            rc, output = self._run_diagnostic_with_case_driver(tmp, fake_diag_timeout)
            self.assertEqual(rc, 1)
            case_dir = output / "evidence" / "vault" / "wrong-launcher-and-memory"
            self.assertEqual((case_dir / "partial.txt").read_text(encoding="utf-8"), "diag-timeout-partial\n")
            failure_doc = json.loads((case_dir / "driver-failure.json").read_text(encoding="utf-8"))
            self.assertEqual(failure_doc["reason"], "case-time-budget-exceeded")
            diag = json.loads((output / "diagnostic.json").read_text(encoding="utf-8"))
            self.assertEqual(diag["status"], "failed")
            self.assertEqual(diag["cases"][0]["status"], "failed")

    def test_time_budget_exceeded_not_swallowed_by_except_exception(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "campaign-out"
            row = {
                "id": "row-files",
                "environment": "ubuntu-24-04",
                "installation": "deb",
                "architecture": "amd64",
                "capability": "files",
                "tier": "tier1",
                "cases": ["edit-search-review"],
            }
            variant = {
                "id": "var-1",
                "display": {"protocol": "wayland"},
                "scales_percent": [100],
                "release": {"os_ids": ["ubuntu"], "version_id": "24.04"},
            }
            catalog = {"environments": [{"id": "ubuntu-24-04"}], "recorded_environment_facts": ["os"]}
            artifact = {"id": "native-deb-amd64.deb", "installation": "deb", "architecture": "amd64"}

            def swallowing_driver(_binding, _capability, case, _retained):
                try:
                    raise execution.CaseTimeBudgetExceeded(900)
                except Exception:
                    return {"id": case, "status": "passed", "evidence": []}

            with patch.object(execution.evidence, "artifacts", return_value={"native-deb-amd64.deb": artifact}), \
                    patch.object(execution, "expand", return_value=[row]), \
                    patch.object(execution, "requirements", return_value=[variant]), \
                    patch.object(execution, "current_tree", return_value="1" * 40), \
                    patch.object(execution, "require_owned_guest", return_value={"owned": True}), \
                    patch("linux_release.installed_cases.native_workflows.prepare_install", return_value=None), \
                    patch.object(execution, "bind", return_value=dict(BINDING)), \
                    patch.object(execution, "collect", return_value=({"os": "ubuntu"}, {"session": {"Type": "wayland"}})), \
                    patch.object(execution, "prepare_monitors", return_value={"changed": False}), \
                    patch.object(execution, "observe", return_value={"format_version": 1}), \
                    patch.object(execution, "observed", return_value={"variant": "var-1"}), \
                    patch.object(execution, "registry", return_value={}), \
                    patch.object(execution, "execute_case", side_effect=swallowing_driver):
                report = execution.execute(
                    catalog=catalog,
                    final={"artifacts": [artifact]},
                    source="0" * 40,
                    artifact_id="native-deb-amd64.deb",
                    file_root=Path(tmp),
                    install_root=Path("/opt/painted-wolf-code"),
                    environment_id="ubuntu-24-04",
                    output=out,
                    driver_tree="1" * 40,
                    execution_nonce="a" * 32,
                    variant_id="var-1",
                    snapshot={"kind": "dpkg", "value": "0" * 64},
                )
            self.assertEqual(report["results"][0]["status"], "failed")
            self.assertEqual(report["results"][0]["cases"][0]["status"], "failed")

    def test_browser_capture_rejects_short_png_pixel_data(self):
        width, height = browser_capture.RASTER_SIZE

        def chunk(tag: bytes, data: bytes) -> bytes:
            return struct.pack("!I", len(data)) + tag + data + struct.pack("!I", zlib.crc32(tag + data) & 0xFFFFFFFF)

        ihdr = struct.pack("!IIBBBBB", width, height, 8, 2, 0, 0, 0)
        # Only `height` bytes (640) instead of height * (1 + width * 3) bytes.
        short_png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(b"\x00" * height)) + chunk(b"IEND", b"")
        fake_turn = SimpleNamespace(app=MagicMock())
        with self.assertRaises(CaseFailed):
            browser_capture.observed_raster(SimpleNamespace(images=[short_png]), fake_turn, timeout=0.05)
