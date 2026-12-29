"""Tests for installed-case observation reliability, local_port review decoding, and verdict checks."""
from __future__ import annotations

from contextlib import ExitStack, nullcontext
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

SCRIPTS_DIR = Path(__file__).resolve().parents[3]
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

from linux_release.installed_cases import (
    conversation,
    desktop_a11y_media,
    desktop_clipboard_image,
    desktop_clipboard_lifetime,
    desktop_flatpak,
    desktop_kconfig_proxy,
    desktop_portal_files,
    documents,
    engine_work,
    mcp_fixture,
    performance,
)
from linux_release.installed_cases.git_credentials import review as git_review
from linux_release.installed_cases.parallel import analogs
from linux_release.installed_cases.providers import onboarding
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class InstalledCasesHardeningTests(unittest.TestCase):
    def test_clipboard_image_poll_marks_unavailable_when_every_scan_fails(self):
        fake_ui = SimpleNamespace(app=SimpleNamespace(process=SimpleNamespace(poll=lambda: None)))
        with mock.patch.object(desktop_clipboard_image, "scan_image_attachment_controls", side_effect=RuntimeError("atspi busy")), \
                mock.patch.object(desktop_clipboard_image, "retry_inventory", return_value=True), \
                mock.patch.object(desktop_clipboard_image.time, "sleep"):
            with self.assertRaises(CaseUnavailable):
                desktop_clipboard_image._poll_image_attachment(fake_ui, want_present=False, timeout=0.01)

    def test_clipboard_lifetime_rejects_non_selection_xclip_failure(self):
        # Missing selection is accepted.
        desktop_clipboard_lifetime._verify_post_exit_clipboard(
            "no-clipboard-manager",
            {"returncode": 1, "text": "", "stderr": "Error: target STRING not available"},
            "canary",
        )
        # Arbitrary xclip failure (e.g. display error) must NOT pass as no clipboard content.
        with self.assertRaises(CaseUnavailable):
            desktop_clipboard_lifetime._verify_post_exit_clipboard(
                "no-clipboard-manager",
                {"returncode": 1, "text": "", "stderr": "Error: Can't open display: :99"},
                "canary",
            )

    def test_a11y_media_requires_new_speech_after_focus_move_offset(self):
        pre_speech = b"SPEECH OUTPUT: 'Send button'\nSPEECH OUTPUT: 'Settings button'\n"
        post_speech = b"SPEECH OUTPUT: 'Settings button'\n"
        raw = pre_speech + post_speech
        # Offset placed after pre_speech: 'Send' was only spoken BEFORE the move and must fail.
        steps = [
            {"control": "Send", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
            {"control": "Settings", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
        ]
        with self.assertRaises(CaseFailed):
            desktop_a11y_media._correlate_navigation_speech(raw, steps)

        # When both are spoken after their respective offsets, correlation succeeds.
        ok_steps = [
            {"control": "Settings", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
        ]
        desktop_a11y_media._correlate_navigation_speech(raw, ok_steps)
        self.assertIn("Settings", ok_steps[0]["speech_output"])

    def test_remove_provider_via_ui_false_fails_conversation_and_onboarding(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"private_api_available": False, "engine_identity": {"pid": 200}}
        fake_app.streams.return_value = {}

        fake_provider = mock.MagicMock()
        fake_provider.__enter__.return_value = fake_provider
        fake_provider.__exit__.return_value = False
        fake_provider.observations = []

        with tempfile.TemporaryDirectory() as tmp:
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(conversation, "InstalledApp", return_value=fake_app))
                stack.enter_context(mock.patch.object(conversation, "ProviderFixture"))
                stack.enter_context(mock.patch.object(conversation, "interactive_window", return_value={"visible": True}))
                stack.enter_context(mock.patch.object(conversation, "add_keyless_provider_via_ui", return_value=("lbl", {}, {})))
                stack.enter_context(mock.patch.object(conversation, "remove_provider_via_ui", return_value=False))
                stack.enter_context(mock.patch.object(conversation, "first_credential_turn", return_value={}))
                stack.enter_context(mock.patch.object(conversation, "retain",
                                                      side_effect=lambda _b, _c, _k, _r, status, obs, *_: {"status": status, "observations": obs}))
                with self.assertRaises(CaseFailed):
                    conversation.execute({}, "conversation", "provider-onboarding", Path(tmp))

        first = {"engine_pid": 100, "provider_id": "p1", "provider_label": "lbl",
                 "turn": {"session_id": "s1", "project_id": "proj1"}}
        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(onboarding, "InstalledApp", return_value=fake_app))
            stack.enter_context(mock.patch.object(onboarding, "interactive_window", return_value={"visible": True}))
            stack.enter_context(mock.patch.object(onboarding, "default_model_policy",
                                                  return_value={"provider_id": "p1", "model": onboarding.MODEL}))
            stack.enter_context(mock.patch.object(onboarding, "credential_turn",
                                                  return_value={"session_id": "s2", "project_id": "proj2"}))
            stack.enter_context(mock.patch.object(onboarding, "remove_provider_via_ui", return_value=False))
            with self.assertRaises(CaseFailed):
                onboarding.reconnect_credential_turn({}, fake_provider, first)

    def test_flatpak_failed_editor_stop_fails_and_still_unexports_document(self):
        fake_app = mock.MagicMock()
        fake_app.observations = {"session": {}}
        captured_project = []
        unexport_calls = []
        editor = {
            "desktop_id": "org.gnome.TextEditor.desktop",
            "app_id": "org.gnome.TextEditor",
            "preset": "gnome-text-editor",
            "display_name": "GNOME Text Editor",
            "linux_cli": "gnome-text-editor",
            "catalog_supported": True,
            "shadowed_by_native_cli": False,
        }

        def fake_trigger(_app, project_dir, _fixture_name, display_name, *, timeout=30.0):
            captured_project.append(project_dir)
            return {"project_id": "proj-1", "editor_menu_item": display_name, "used_direct_open_in": False, "actions": []}

        def fake_list_docs(_bin, _app_id, _env):
            if not captured_project:
                return {}
            return {"doc-1": str(captured_project[0] / "notes-flatpak.txt")}

        def fake_list_instances(_bin, app_id, _env):
            if not captured_project:
                return []
            return [{"instance_id": "inst-9", "pid": 4200, "child_pid": 4205, "application": app_id}]

        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(desktop_flatpak, "_select_external_editor_via_ui",
                                                  return_value={"selected_editor_label": "GNOME Text Editor", "actions": []}))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_trigger_open_fixture_in_editor_via_ui",
                                                  side_effect=fake_trigger))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_list_portal_documents", side_effect=fake_list_docs))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_list_flatpak_instances", side_effect=fake_list_instances))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_validate_exported_path",
                                                  side_effect=lambda _raw, orig, _uid: (orig, "doc-1")))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_inspect_flatpak_editor_atspi",
                                                  return_value={"title_matched": True, "marker_matched": True,
                                                                "observed_titles": [], "matched_app_names": []}))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_kill_flatpak_instance", return_value=1))
            stack.enter_context(mock.patch.object(desktop_flatpak, "_unexport_portal_document",
                                                  side_effect=lambda _b, doc_id, _e: (unexport_calls.append(doc_id) or 0)))
            with self.assertRaises(CaseFailed):
                desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                    fake_app, "/usr/bin/flatpak", editor, {}, 1000, timeout=2.0
                )
        self.assertEqual(unexport_calls, ["doc-1"])

    def test_performance_restart_judges_readable_starts_when_another_start_is_unreadable(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"engine_identity": {"pid": 123}, "capture_complete": True, "output_limit": False}
        fake_app.streams.return_value = {}
        readable = {"counters": {"bad": {"x": 99}}, "gauges": {"declared_waits": {}}}

        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(performance, "SAMPLES", 2))
            stack.enter_context(mock.patch.object(performance, "InstalledApp", return_value=fake_app))
            stack.enter_context(mock.patch("linux_release.installed_cases.desktop_ui.interactive_window",
                                           return_value={"visible": True}))
            stack.enter_context(mock.patch.object(performance, "process_identity", return_value={"pid": 123}))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "enable_snapshot", return_value={}))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "disable_snapshot"))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "forget_snapshot"))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "started_read",
                                                  side_effect=[CaseUnavailable("unread"), readable]))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "waits_read", return_value=True))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "judge_startup",
                                                  return_value=[{"analog": "startup.bad"}]))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "judge_waits", return_value=[]))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "judge_fixed_waits", return_value=[]))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "wait_evidence", return_value={}))
            facts, _ = performance.start_samples({})

        self.assertIn("restart-analogs-unread", facts["remaining_requirements"])
        self.assertTrue(any(f.get("analog") == "startup.bad" and f.get("sample_index") == 1 for f in facts["failures"]))

    def test_local_port_shared_reader_accepts_hitl_local_port_and_rejects_listen_only(self):
        # Exact shape produced by lycaon/internal/hitl/local_port.go LocalPort.TargetDetails().
        details = {"port": 54321, "connect": True, "listen": False}
        targets = [{"details": details}]
        with sqlite3.connect(":memory:") as cn:
            cn.execute("CREATE TABLE checkpoints(id,session_id,status,kind,tool_name,payload_json,args_json)")
            plan = {"subject": {"kind": "local_port", "targets": targets},
                    "presentation": {"tool": "command", "command": "git ls-remote http://127.0.0.1:54321/r.git"}}
            payload = {"tool_call_id": "call_1", "approval_plan": plan}
            cn.execute("INSERT INTO checkpoints VALUES('cp1','sess','pending','tool_approval','local_port',?,?)",
                       (json.dumps(payload), json.dumps({"command": plan["presentation"]["command"]})))
            with mock.patch.object(git_review, "_database", return_value=nullcontext(cn)):
                row = git_review.pending_review(SimpleNamespace(app=None, session_id="sess"), "call_1")
        self.assertTrue(git_review.is_local_port_subject(row[2]))
        self.assertEqual(git_review._extract_local_connect_ports(row[6]), [54321])
        self.assertIsNone(git_review._extract_local_connect_ports(
            json.dumps([{"details": {"port": 54321, "connect": False, "listen": True}}])
        ))
        self.assertIsNone(git_review._extract_local_connect_ports(
            json.dumps([{"details": {"any_port": True, "connect": True, "listen": False}}])
        ))
        self.assertFalse(git_review.is_local_port_subject("loopback_connect"))
        # Shared reader imported into mcp_fixture too.
        self.assertIs(mcp_fixture.is_local_port_subject, git_review.is_local_port_subject)

    def test_portal_small_screen_rejects_second_app_incomplete_capture(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"session": {}, "capture_complete": False, "output_limit": False}
        fake_monitor = mock.MagicMock()
        fake_monitor.__enter__.return_value = fake_monitor
        fake_monitor.__exit__.return_value = False
        fake_monitor.snapshot.return_value = ""
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.__exit__.return_value = False

        def fake_subproc(cmd, **_kwargs):
            if "--current" in cmd:
                return subprocess.CompletedProcess(cmd, 0, stdout="Screen 0: current 1280 x 800\n   800x600 60.0\n", stderr="")
            if "search" in cmd:
                return subprocess.CompletedProcess(cmd, 0, stdout="12345\n", stderr="")
            if "getwindowgeometry" in cmd:
                return subprocess.CompletedProcess(cmd, 0, stdout="WIDTH=600\nHEIGHT=400\n", stderr="")
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

        with tempfile.TemporaryDirectory() as tmp:
            target_dir = Path(tmp) / "picked"
            target_dir.mkdir()
            uri = target_dir.as_uri()
            with ExitStack() as stack:
                stack.enter_context(mock.patch.dict(os.environ, {"DISPLAY": ":0", "XDG_SESSION_TYPE": "x11"}, clear=False))
                stack.enter_context(mock.patch.object(desktop_portal_files.shutil, "which", return_value="/usr/bin/fake"))
                stack.enter_context(mock.patch.object(desktop_portal_files, "InstalledApp", return_value=fake_app))
                stack.enter_context(mock.patch.object(desktop_portal_files, "DesktopUI", return_value=fake_ui))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_DbusPortalMonitor", return_value=fake_monitor))
                stack.enter_context(mock.patch.object(desktop_portal_files, "session_environment", return_value={}))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_check_portal_available"))
                stack.enter_context(mock.patch.object(desktop_portal_files.subprocess, "run", side_effect=fake_subproc))
                stack.enter_context(mock.patch.object(desktop_portal_files.time, "sleep"))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_verify_app_alive_and_focused", return_value={}))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_dismiss_onboarding", return_value=[]))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_navigate_to_home_for_open_folder", return_value=[]))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_click_open_folder", return_value="Open"))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_select_portal_folder_via_ui", return_value={}))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_parse_open_file_calls",
                                                      return_value=[{"request_path": "/req/1"}]))
                stack.enter_context(mock.patch.object(desktop_portal_files, "_parse_accepted_folder_uris",
                                                      return_value=[uri]))
                stack.enter_context(mock.patch.object(desktop_portal_files.tempfile, "mkdtemp", return_value=str(target_dir)))
                with self.assertRaises(CaseFailed):
                    desktop_portal_files._verify_small_screen_geometry_and_folder_return({})

    def test_parallel_index_stores_rejects_unrelated_paths_with_same_shape(self):
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp)
            trees = config / "cache/sourcecatalog/tree-v1"
            trees.mkdir(parents=True)
            db_path = trees / "foreign.db"
            cn = sqlite3.connect(db_path)
            cn.executescript(
                "CREATE TABLE meta(id INTEGER PRIMARY KEY, revision INTEGER, validated INTEGER, complete INTEGER);"
                "CREATE TABLE nodes(path TEXT, name TEXT, indexed INTEGER, regular INTEGER);"
                "CREATE TABLE totals(id INTEGER PRIMARY KEY, files INTEGER);"
                "CREATE TABLE faults(path TEXT); CREATE TABLE frontier(id INTEGER PRIMARY KEY, path TEXT);"
            )
            cn.execute("INSERT INTO meta VALUES(1, 1, 0, 1)")
            cn.execute("INSERT INTO totals VALUES(1, 2000)")
            cn.executemany("INSERT INTO nodes VALUES(?, ?, 1, 1)", [(f"other_{d}/file_0.py", "file_0.py") for d in range(40)])
            cn.commit()
            cn.close()
            self.assertEqual(analogs.index_stores(config), [])

    def test_performance_read_pid_metrics_returns_none_when_vmrss_unreadable(self):
        stat_text = "123 (app) S " + " ".join(["0"] * 20)
        status_text = "Name:\tapp\nvoluntary_ctxt_switches:\t5\nnonvoluntary_ctxt_switches:\t1\n"
        original_read_text = Path.read_text

        def fake_read_text(self, *args, **kwargs):
            if str(self) == "/proc/999999/stat":
                return stat_text
            if str(self) == "/proc/999999/status":
                return status_text
            return original_read_text(self, *args, **kwargs)

        with mock.patch.object(Path, "read_text", fake_read_text):
            self.assertIsNone(performance._read_pid_metrics(999999))

    def test_engine_work_between_detects_disappeared_counter(self):
        before = {"sequence": 1, "counters": {"api_requests": {"search": 2}}}
        after = {"sequence": 2, "counters": {"api_requests": {}}}
        with self.assertRaises(ValueError):
            engine_work.between(before, after)

    def test_documents_visual_roundtrip_gui_mode_rejects_failed_or_repeated_calls(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"private_api_available": False, "capture_complete": True, "output_limit": False}
        fake_app.streams.return_value = {}

        fake_provider = mock.MagicMock()
        fake_provider.__enter__.return_value = fake_provider
        fake_provider.__exit__.return_value = False
        fake_provider.images = [b"img"]
        fake_provider.canary_in_text = False
        fake_provider.observations = []

        for bad_results in (
            [{"tool": "view_image", "outcome": "failed"}],
            [{"tool": "view_image", "outcome": "completed"}, {"tool": "view_image", "outcome": "completed"}],
        ):
            with tempfile.TemporaryDirectory() as tmp:
                fake_turn = mock.MagicMock()
                fake_turn.__enter__.return_value = fake_turn
                fake_turn.__exit__.return_value = False
                fake_turn.workspace = Path(tmp)
                fake_turn.wait.return_value = bad_results
                with ExitStack() as stack:
                    stack.enter_context(mock.patch.object(documents, "InstalledApp", return_value=fake_app))
                    stack.enter_context(mock.patch.object(documents, "VisualProvider", return_value=fake_provider))
                    stack.enter_context(mock.patch("linux_release.installed_cases.ui_adapter.GuiToolTurn", return_value=fake_turn))
                    with self.assertRaises(ValueError):
                        documents.visual_roundtrip({}, False)

    def test_kconfig_proxy_rejects_arbitrary_nonzero_exit_without_proxy_type_error(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            responses = [
                {"exit_code": 0, "stdout": "http://127.0.0.1:1003", "stderr": ""},
                {"exit_code": 0, "stdout": "http://127.0.0.1:1002", "stderr": ""},
                {"exit_code": 0, "stdout": "http://127.0.0.1:1001", "stderr": ""},
                {"exit_code": 0, "stdout": "http://127.0.0.1:1003", "stderr": ""},
                {"exit_code": 0, "stdout": "http://127.0.0.1:1001", "stderr": ""},
                {"exit_code": 0, "stdout": "direct", "stderr": ""},
                {"exit_code": 0, "stdout": "http://127.0.0.1:1001", "stderr": ""},
                # Step 5 (malformed policy): arbitrary CLI error, NOT a proxy-type refusal!
                {"exit_code": 2, "stdout": "", "stderr": "unknown flag: --bogus"},
            ]
            call_idx = {"i": 0}

            def fake_run(_bin, _url, _env):
                idx = call_idx["i"]
                call_idx["i"] += 1
                return responses[idx]

            fake_ports = [1001, 1002, 1003, 1004]
            fake_socks = [mock.MagicMock() for _ in fake_ports]
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(desktop_kconfig_proxy, "_installed_pw_binary", return_value="/bin/pw"))
                stack.enter_context(mock.patch.object(desktop_kconfig_proxy, "_bind_ephemeral_loopback_port",
                                                      side_effect=list(zip(fake_socks, fake_ports))))
                stack.enter_context(mock.patch.object(desktop_kconfig_proxy, "_run_pw_system_proxy", side_effect=fake_run))
                stack.enter_context(mock.patch.object(desktop_kconfig_proxy, "retain",
                                                      side_effect=lambda _b, _c, _k, _r, status, obs, *_: {"status": status, "observations": obs}))
                res = desktop_kconfig_proxy.execute_inherited_and_immutable_kconfig({}, root)
            self.assertEqual(res["status"], "failed")


if __name__ == "__main__":
    unittest.main()
