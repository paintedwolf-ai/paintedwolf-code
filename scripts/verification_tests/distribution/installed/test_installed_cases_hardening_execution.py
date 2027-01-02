"""Tests for installed-case observation reliability, local_port review decoding, and verdict checks."""
from __future__ import annotations

from contextlib import ExitStack, nullcontext
import copy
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
    browser_network,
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

REPO_ROOT = Path(__file__).resolve().parents[4]
LOCAL_PORT_SUBJECTS = json.loads(
    (REPO_ROOT / "lycaon/internal/hitl/testdata/local_port_approval_subject.json").read_text(encoding="utf-8")
)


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
        # Include an invalid UTF-8 byte before later speech so raw byte-offset correlation is tested directly.
        pre_speech = b"SPEECH OUTPUT: 'Send button'\n\xff\n"
        post_speech = b"SPEECH OUTPUT: 'Chats button'\nSPEECH OUTPUT: 'Settings button'\n"
        raw = pre_speech + post_speech
        # Offset placed after pre_speech: 'Send' was only spoken BEFORE the move and must fail.
        steps = [
            {"control": "Send", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
            {"control": "Settings", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
        ]
        with self.assertRaises(CaseFailed):
            desktop_a11y_media._correlate_navigation_speech(raw, steps)

        # When spoken after offset (and following invalid UTF-8 bytes), correlation succeeds without cursor drift.
        ok_steps = [
            {"control": "Chats", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
            {"control": "Settings", "role": "push button", "focused": True, "log_start_offset": len(pre_speech)},
        ]
        desktop_a11y_media._correlate_navigation_speech(raw, ok_steps)
        self.assertIn("Chats", ok_steps[0]["speech_output"])
        self.assertIn("Settings", ok_steps[1]["speech_output"])

    def test_remove_provider_via_ui_false_fails_conversation(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"private_api_available": False, "engine_identity": {"pid": 200}}
        fake_app.streams.return_value = {}

        with tempfile.TemporaryDirectory() as tmp:
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(conversation, "InstalledApp", return_value=fake_app))
                stack.enter_context(mock.patch.object(conversation, "ProviderFixture"))
                stack.enter_context(mock.patch.object(conversation, "interactive_window", return_value={"visible": True}))
                stack.enter_context(mock.patch.object(conversation, "add_keyless_provider_via_ui", return_value=("lbl", {}, {})))
                stack.enter_context(mock.patch.object(conversation, "remove_provider_via_ui", return_value=False))
                stack.enter_context(mock.patch.object(
                    conversation, "first_credential_turn",
                    return_value={"model_selection": {"default_selection_observed": True}},
                ))
                stack.enter_context(mock.patch.object(conversation, "reconnect_credential_turn", return_value=({}, {})))
                stack.enter_context(mock.patch.object(
                    conversation, "retain",
                    side_effect=lambda _b, _c, _k, _r, status, obs, *_: {"status": status, "observations": obs},
                ))
                with self.assertRaises(CaseFailed):
                    conversation.execute({}, "conversation", "provider-onboarding", Path(tmp))

    def test_remove_provider_via_ui_false_fails_onboarding(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"private_api_available": False, "engine_identity": {"pid": 200}}
        fake_app.streams.return_value = {}

        fake_provider = mock.MagicMock()
        fake_provider.__enter__.return_value = fake_provider
        fake_provider.__exit__.return_value = False
        fake_provider.observations = []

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

    def test_reconnect_credential_turn_reads_streams_after_exit_and_checks_capture(self):
        first = {"engine_pid": 100, "provider_id": "p1", "provider_label": "lbl",
                 "turn": {"session_id": "s1", "project_id": "proj1"}}
        fake_provider = mock.MagicMock()

        def run_with_flags(*, capture_complete: bool, output_limit: bool):
            buf = bytearray(b"before-")
            fake_app = mock.MagicMock()
            fake_app.observations = {"private_api_available": False, "engine_identity": {"pid": 200}}
            fake_app.__enter__.return_value = fake_app

            def _exit(*_args):
                buf.extend(b"during-stop")
                fake_app.observations["capture_complete"] = capture_complete
                fake_app.observations["output_limit"] = output_limit
                return False

            fake_app.__exit__.side_effect = _exit
            fake_app.streams.side_effect = lambda: {"stderr": bytes(buf)}
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(onboarding, "InstalledApp", return_value=fake_app))
                stack.enter_context(mock.patch.object(onboarding, "interactive_window", return_value={"visible": True}))
                stack.enter_context(mock.patch.object(onboarding, "default_model_policy",
                                                      return_value={"provider_id": "p1", "model": onboarding.MODEL}))
                stack.enter_context(mock.patch.object(onboarding, "credential_turn",
                                                      return_value={"session_id": "s2", "project_id": "proj2"}))
                stack.enter_context(mock.patch.object(onboarding, "remove_provider_via_ui", return_value=True))
                return onboarding.reconnect_credential_turn({}, fake_provider, first)

        _, streams = run_with_flags(capture_complete=True, output_limit=False)
        self.assertEqual(streams["stderr"], b"before-during-stop")
        with self.assertRaises(CaseFailed):
            run_with_flags(capture_complete=False, output_limit=False)
        with self.assertRaises(CaseFailed):
            run_with_flags(capture_complete=True, output_limit=True)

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

    def test_performance_restart_judges_readable_startup_without_declared_waits(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {"engine_identity": {"pid": 123}, "capture_complete": True, "output_limit": False}
        fake_app.streams.return_value = {}
        readable_no_waits = {"counters": {"startup_tasks": {"task": 2}}, "gauges": {}}

        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(performance, "SAMPLES", 1))
            stack.enter_context(mock.patch.object(performance, "InstalledApp", return_value=fake_app))
            stack.enter_context(mock.patch("linux_release.installed_cases.desktop_ui.interactive_window",
                                           return_value={"visible": True}))
            stack.enter_context(mock.patch.object(performance, "process_identity", return_value={"pid": 123}))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "enable_snapshot", return_value={}))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "disable_snapshot"))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "forget_snapshot"))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "started_read",
                                                  return_value=readable_no_waits))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "waits_read", return_value=False))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "judge_startup",
                                                  return_value=[{"analog": "startup.task-ran-twice"}]))
            stack.enter_context(mock.patch.object(performance.work_snapshot, "wait_evidence", return_value={}))
            obs, _ = performance.start_samples({})
        self.assertEqual(obs["failures"], [{"analog": "startup.task-ran-twice", "sample_index": 0}])
        self.assertIn("restart-analogs-unread", obs["remaining_requirements"])

    def test_local_port_shared_reader_accepts_hitl_local_port_and_rejects_listen_only(self):
        # Loaded directly from Go hitl.LocalPort.TargetDetails() golden fixture.
        connect_subject = LOCAL_PORT_SUBJECTS["connect"]
        listen_subject = LOCAL_PORT_SUBJECTS["listen_only"]
        any_port_subject = LOCAL_PORT_SUBJECTS["any_port"]
        remote = SimpleNamespace(origin="http://127.0.0.1:54321", port=54321)
        cmd = "git ls-remote http://127.0.0.1:54321/r.git"

        with sqlite3.connect(":memory:") as cn:
            cn.execute("CREATE TABLE checkpoints(id,session_id,status,kind,tool_name,payload_json,args_json)")
            plan = {"subject": connect_subject, "presentation": {"tool": "command", "command": cmd}}
            payload = {"tool_call_id": "call_1", "approval_plan": plan}
            cn.execute("INSERT INTO checkpoints VALUES('cp1','sess','pending','tool_approval','local_port',?,?)",
                       (json.dumps(payload), json.dumps({"command": cmd})))
            with mock.patch.object(git_review, "_database", return_value=nullcontext(cn)):
                row = git_review.pending_review(SimpleNamespace(app=None, session_id="sess"), "call_1")

        # Exercise functions present on both main and PR head (choose_review + browser_network.approval_selection).
        with mock.patch.object(git_review, "DesktopUI"):
            chosen = git_review.choose_review(None, row, remote, cmd, "allow")
        self.assertEqual(chosen["kind"], "local_port")
        self.assertEqual(chosen["action"], "Allow for this chat")

        with mock.patch.object(git_review, "DesktopUI"):
            for bad_subject in (listen_subject, any_port_subject):
                bad_row = (*row[:6], json.dumps(bad_subject["targets"]))
                with self.assertRaises(CaseFailed):
                    git_review.choose_review(None, bad_row, remote, cmd, "allow")

        args = {"url": "http://127.0.0.1:54321/qualification", "capability_request": {"loopback_connect": {"ports": [54321]}}}
        calls = [{"id": "call_1", "name": "page_open", "args": args}]
        cp = {
            "id": "22222222-2222-4222-8222-222222222222",
            "session_id": "11111111-1111-4111-8111-111111111111",
            "kind": "tool_approval",
            "status": "pending",
            "tool_approval": {
                "tool_call_id": "call_1",
                "plan": {
                    "stage": "pre_spawn",
                    "subject": connect_subject,
                    "options": [{"id": "once-opt", "kind": "current_action", "rung": "once", "decision_action": "approve"}],
                },
            },
        }
        self.assertEqual(
            browser_network.approval_selection(cp, "11111111-1111-4111-8111-111111111111", calls, args),
            ("22222222-2222-4222-8222-222222222222", "once-opt"),
        )
        for bad_subject in (listen_subject, any_port_subject):
            bad_cp = copy.deepcopy(cp)
            bad_cp["tool_approval"]["plan"]["subject"] = bad_subject
            with self.assertRaises(ValueError):
                browser_network.approval_selection(bad_cp, "11111111-1111-4111-8111-111111111111", calls, args)
        wrong_port_cp = copy.deepcopy(cp)
        wrong_port_cp["tool_approval"]["plan"]["subject"]["targets"][0]["details"]["port"] = 12345
        with self.assertRaises(ValueError):
            browser_network.approval_selection(wrong_port_cp, "11111111-1111-4111-8111-111111111111", calls, args)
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

    def test_tree_resources_counts_unreadable_live_process_and_ignores_ended_or_zombie(self):
        live_stat = "101 (child) S " + " ".join(["0"] * 22)
        live_no_rss_status = "Name:\tchild\nState:\tS (sleeping)\nvoluntary_ctxt_switches:\t5\nnonvoluntary_ctxt_switches:\t1\n"
        zombie_stat = "102 (zomb) Z " + " ".join(["0"] * 22)
        zombie_status = "Name:\tzomb\nState:\tZ (zombie)\n"
        engine_stat = "100 (eng) S " + " ".join(["0"] * 22)
        engine_status = "Name:\teng\nState:\tS (sleeping)\nVmRSS:\t4096 kB\nvoluntary_ctxt_switches:\t2\nnonvoluntary_ctxt_switches:\t0\n"
        original_read_text = Path.read_text

        def fake_read_text(self, *args, **kwargs):
            p = str(self)
            if p == "/proc/100/stat":
                return engine_stat
            if p == "/proc/100/status":
                return engine_status
            if p == "/proc/101/stat":
                return live_stat
            if p == "/proc/101/status":
                return live_no_rss_status
            if p == "/proc/102/stat":
                return zombie_stat
            if p == "/proc/102/status":
                return zombie_status
            if p.startswith("/proc/103/"):
                raise FileNotFoundError(p)
            return original_read_text(self, *args, **kwargs)

        engine_res = {"rss_bytes": 4096 * 1024, "cpu_ticks": 0, "context_switches": 2}
        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(performance, "resources", return_value=engine_res))
            stack.enter_context(mock.patch.object(performance, "_descendant_pids", return_value=[100, 101, 102, 103]))
            stack.enter_context(mock.patch.object(Path, "read_text", fake_read_text))
            got = performance.tree_resources(100, {"pid": 100})
        # Live pid 101 with missing VmRSS is counted as unreadable; zombie 102 and ended 103 are NOT gaps.
        self.assertEqual(got["desktop_tree_unreadable_process_count"], 1)
        self.assertEqual(got["desktop_tree_process_count"], 1)

        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(performance, "resources", return_value=engine_res))
            stack.enter_context(mock.patch.object(performance, "_descendant_pids", return_value=[100, 102, 103]))
            stack.enter_context(mock.patch.object(Path, "read_text", fake_read_text))
            clean = performance.tree_resources(100, {"pid": 100})
        self.assertEqual(clean["desktop_tree_unreadable_process_count"], 0)

        self.assertEqual(
            performance._evaluate_status({
                "failures": [],
                "gpu_probe": {"graphical_session_active": True, "hardware_gpu_required": False},
                "remaining_requirements": ["desktop-tree-process-metrics-unread"],
            }),
            "unverified",
        )

    def test_engine_work_between_detects_disappeared_counter(self):
        before = {"sequence": 1, "counters": {"api_requests": {"search": 2}}}
        after = {"sequence": 2, "counters": {"api_requests": {}}}
        with self.assertRaises(ValueError):
            engine_work.between(before, after)

    def _run_visual_gui_roundtrip(self, bad_results):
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

        with tempfile.TemporaryDirectory() as tmp:
            fake_turn = mock.MagicMock()
            fake_turn.__enter__.return_value = fake_turn
            fake_turn.__exit__.return_value = False
            fake_turn.workspace = Path(tmp)
            fake_turn.wait.return_value = bad_results
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(documents, "InstalledApp", return_value=fake_app))
                stack.enter_context(mock.patch.object(documents, "VisualProvider", return_value=fake_provider))
                stack.enter_context(mock.patch.object(
                    documents, "read_pixels",
                    return_value=({"public_heading_read": True, "fixture_canary_read": False}, {"stdout": b"", "stderr": b""}),
                ))
                stack.enter_context(mock.patch("linux_release.installed_cases.ui_adapter.GuiToolTurn", return_value=fake_turn))
                with self.assertRaises(ValueError):
                    documents.visual_roundtrip({}, False)

    def test_documents_visual_roundtrip_gui_mode_rejects_failed_outcome(self):
        self._run_visual_gui_roundtrip([{"tool": "view_image", "outcome": "failed"}])

    def test_documents_visual_roundtrip_gui_mode_rejects_multiple_rows(self):
        self._run_visual_gui_roundtrip([
            {"tool": "view_image", "outcome": "completed"},
            {"tool": "view_image", "outcome": "completed"},
        ])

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
                # Step 6 (inherited env precedence): succeeds so unpatched main returns wrong "passed".
                {"exit_code": 0, "stdout": "http://127.0.0.1:1004", "stderr": ""},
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

    def test_low_disk_rejects_vanished_database_and_failed_unmount(self):
        from linux_release.installed_cases import desktop_low_disk

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tmpfs = root / "tmpfs"
            tmpfs.mkdir()
            db_a = tmpfs / "a.db"
            db_b = tmpfs / "b.db"
            db_a.write_bytes(b"a")
            db_b.write_bytes(b"b")
            ballast = tmpfs / "ballast"
            ballast.write_bytes(b"x")

            def make_app():
                app = mock.MagicMock()
                app.__enter__.return_value = app
                app.__exit__.return_value = False
                app.observations = {"capture_complete": True, "output_limit": False, "exit_code": 0}
                app.request.return_value = {"status": 200, "body": {"store_revision": 1}}
                app.streams.return_value = {}
                return app

            def run_case(*, post_dbs, unmount_rc):
                with ExitStack() as stack:
                    stack.enter_context(mock.patch.object(desktop_low_disk.tempfile, "mkdtemp", return_value=str(tmpfs)))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "_mount_bounded_tmpfs", return_value=(False, ["mount"])))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "_unmount_bounded_tmpfs", return_value={"returncode": unmount_rc}))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "InstalledApp", side_effect=[make_app(), make_app(), make_app()]))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "interactive_window", return_value={"visible": True}))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "_find_sqlite_databases", side_effect=[[db_a, db_b], post_dbs]))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "_check_sqlite_integrity",
                                                          side_effect=lambda dbs: [{"path": str(p), "ok": True} for p in dbs]))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "_fill_to_enospc",
                                                          return_value={"enospc_hit": True, "free_bytes_after_fill": 0, "ballast_path": str(ballast)}))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "_free_bytes", return_value=1024))
                    stack.enter_context(mock.patch.object(desktop_low_disk, "retain",
                                                          side_effect=lambda _b, _c, _k, _r, status, obs, *_: {"status": status, "observations": obs}))
                    return desktop_low_disk.execute_low_and_full_disk({}, root)

            vanished = run_case(post_dbs=[db_a], unmount_rc=0)
            self.assertEqual(vanished["status"], "failed")
            self.assertEqual(vanished["observations"].get("missing_post_enospc_databases"), ["b.db"])

            unmount_fail = run_case(post_dbs=[db_a, db_b], unmount_rc=1)
            self.assertEqual(unmount_fail["status"], "failed")
            self.assertTrue(unmount_fail["observations"].get("tmpfs_unmount_failed"))

    def test_extended_notifications_requires_click_and_counts_only_post_click_events(self):
        from linux_release.installed_cases import desktop_notifications_extended as ne

        class _FakeBus:
            def __init__(self, events):
                self.bus_address = "unix:path=/tmp/fake"
                self.at_spi_bus_address = "unix:path=/tmp/atspi"
                self._events = list(events)

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def events(self):
                return list(self._events)

        def run_missing_actions(*, events, trigger_result):
            fake_app = mock.MagicMock()
            fake_app.__enter__.return_value = fake_app
            fake_app.__exit__.return_value = False
            fake_app.observations = {"capture_complete": True, "output_limit": False}
            fake_app.streams.return_value = {}
            with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
                stack.enter_context(mock.patch.object(ne, "_IsolatedNotificationsBus", return_value=_FakeBus(events)))
                stack.enter_context(mock.patch.object(ne, "InstalledApp", return_value=fake_app))
                stack.enter_context(mock.patch.object(ne, "_assert_app_healthy", return_value={"health": 200}))
                stack.enter_context(mock.patch.object(ne, "_open_notifications_settings_and_trigger", return_value=trigger_result))
                stack.enter_context(mock.patch.object(ne, "_wait_for_notify_count", side_effect=lambda bus, _m, timeout=5.0: [ev for ev in bus.events() if ev.get("method") == "Notify"]))
                stack.enter_context(mock.patch.object(ne, "retain", side_effect=lambda _b, _c, _k, _r, status, obs, *_: {"status": status, "observations": obs}))
                return ne.execute_extended_notification_case({}, "notifications", "missing-actions", Path(tmp))

        # Pre-existing notification before click must not satisfy the post-click wait.
        stale = run_missing_actions(
            events=[{"method": "Notify", "actions": []}],
            trigger_result={"clicked_send_test": True},
        )
        self.assertEqual(stale["status"], "unverified")

        # Failed button press must not pass even if notifications exist.
        not_clicked = run_missing_actions(
            events=[{"method": "Notify", "actions": []}],
            trigger_result={"clicked_send_test": False},
        )
        self.assertEqual(not_clicked["status"], "unverified")

    def test_reflink_restart_requires_project_on_volume_to_survive_restart(self):
        from linux_release.installed_cases import desktop_reflink_storage as drs

        def make_app(rev):
            app = mock.MagicMock()
            app.__enter__.return_value = app
            app.__exit__.return_value = False
            app.observations = {"capture_complete": True, "output_limit": False}
            app.request.return_value = {"status": 200, "body": {"store_revision": rev}}
            app.streams.return_value = {}
            return app

        with tempfile.TemporaryDirectory() as tmp:
            vol = Path(tmp)
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(drs, "InstalledApp", side_effect=[make_app(1), make_app(2)]))
                stack.enter_context(mock.patch.object(drs, "interactive_window", return_value={"visible": True}))
                stack.enter_context(mock.patch.object(drs, "run", return_value={"exit_code": 0, "timed_out": False, "output_limit": False}))
                stack.enter_context(mock.patch.object(drs, "project_for_owned_root",
                                                      side_effect=[{"project_id": "proj-vol"}, None]))
                stack.enter_context(mock.patch.object(drs, "_check_store_db_integrity", return_value={"ok": True}))
                stack.enter_context(mock.patch.object(drs, "_mount_fstype", return_value="ext4"))
                with self.assertRaisesRegex(CaseFailed, "volume-project-lost-after-restart"):
                    drs._exercise_installed_app_restart_and_store({}, vol, "ext4", {})

    def test_native_rollback_observes_absence_on_failed_remove_and_flags_remaining_files(self):
        from linux_release.installed_cases import native_workflows as nw

        def run_rollback(*, rollback_rc: int, leave_profile: bool):
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve()
                fake_home = root / "home"
                fake_home.mkdir()
                pkg = root / "pkg.deb"
                pkg.write_bytes(b"pkg")
                sha = __import__("hashlib").sha256(b"pkg").hexdigest()
                final = {
                    "format_version": 1,
                    "source_commit": "a" * 40,
                    "artifacts": [{
                        "id": "native-deb-amd64",
                        "installation": "deb",
                        "architecture": "amd64",
                        "source_commit": "a" * 40,
                        "identity": {"kind": "file", "sha256": sha},
                    }],
                }
                case_inputs = {"native_packages": {"installation": {"operation": "fresh-install", "expected_absent": True}}}
                snap_dir = "/var/tmp/paintedwolf-native-0123456789"
                profile = fake_home / ".config/paintedwolf"
                fake_stat = SimpleNamespace(st_mode=0o040700, st_uid=0, st_dev=1, st_ino=42)
                orig_lstat = Path.lstat

                def fake_lstat(path_self, *args, **kwargs):
                    if str(path_self) == snap_dir:
                        return fake_stat
                    return orig_lstat(path_self, *args, **kwargs)

                def fake_command(args):
                    if args[:2] == ["dpkg-query", "--show"] and args[-1] == "dpkg":
                        return 0, b"dpkg\n", b""
                    if args[:2] == ["dpkg-query", "--show"] and args[-1] == nw.PACKAGE:
                        return 1, b"", b""
                    if args == ["owner-cmd"]:
                        return 0, (nw.PACKAGE + "\n").encode(), b""
                    if "mktemp" in args:
                        return 0, (snap_dir + "\n").encode(), b""
                    if "sha256sum" in args:
                        return 0, f"{sha}  {args[-1]}\n".encode(), b""
                    if "apt-get" in args:
                        if leave_profile:
                            profile.mkdir(parents=True, exist_ok=True)
                        return 1, b"", b"install failed"
                    if "dpkg" in args and "--purge" in args:
                        return rollback_rc, b"", b""
                    return 0, b"", b""

                with ExitStack() as stack:
                    stack.enter_context(mock.patch.object(nw.platform, "system", return_value="Linux"))
                    stack.enter_context(mock.patch.object(nw.platform, "machine", return_value="x86_64"))
                    stack.enter_context(mock.patch.object(nw, "require_owned_guest"))
                    stack.enter_context(mock.patch.object(nw, "native_lock", return_value=nullcontext()))
                    stack.enter_context(mock.patch.object(nw, "current_package", return_value=pkg))
                    stack.enter_context(mock.patch.object(nw, "inspect", return_value={}))
                    stack.enter_context(mock.patch.object(nw, "owner_commands", return_value=(None, ["owner-cmd"])))
                    stack.enter_context(mock.patch.object(nw, "command", side_effect=fake_command))
                    stack.enter_context(mock.patch.object(nw.Path, "home", return_value=fake_home))
                    stack.enter_context(mock.patch.object(nw.Path, "lstat", fake_lstat))
                    stack.enter_context(mock.patch.object(nw, "retain", side_effect=lambda _b, _c, _k, _r, status, obs, *_: {"status": status, "evidence": [], "observations": obs}))
                    return nw.prepare_install(final, "a" * 40, "native-deb-amd64", root, root, case_inputs, root / "out")

        # Rollback fails (rc=1): absence-after-rollback must STILL run.
        res_fail = run_rollback(rollback_rc=1, leave_profile=False)
        self.assertIn("absence-after-rollback", res_fail["observations"])
        self.assertEqual(res_fail["observations"]["rollback_exit_code"], 1)
        self.assertFalse(res_fail["observations"]["restored_absence"])
        self.assertTrue(res_fail["observations"]["recovery_required"])

        # Rollback succeeds (rc=0) but profile directory remains: restored_absence must be False.
        res_left = run_rollback(rollback_rc=0, leave_profile=True)
        self.assertIn("absence-after-rollback", res_left["observations"])
        self.assertFalse(res_left["observations"]["profile_absent_after_rollback"])
        self.assertFalse(res_left["observations"]["restored_absence"])
        self.assertTrue(res_left["observations"]["recovery_required"])


if __name__ == "__main__":
    unittest.main()
