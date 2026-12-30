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


if __name__ == "__main__":
    unittest.main()
