"""E06 controls that compare actual filesystem and SQLite rewind boundaries."""

from contextlib import closing
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from host_route_stub import host_route
from wea import tb06_sidecar_runner as tb06


class TestTB06SidecarRewind(unittest.TestCase):
    def test_each_rewind_selector_requires_the_named_causal_witness(self):
        slots = [slot for slot in tb06.TB06_SIDECAR_SLOTS if slot.family == "E06"]
        cases = [(s, None) for s in slots]
        cases += [(next(s for s in slots if s.variant == variant), fault) for variant, fault in (
            ("plan_digest_required", "wrong typed refusal"), ("stale_plan_digest_disk_change", "refusal changed DB"),
            ("blocker_command_authorship", "missing preview issue"), ("blocker_unsaved_document", "missing editor"),
            ("blocker_unsaved_document", "unrelated held version"), ("blocker_unsaved_document", "held bytes on disk"),
            ("idempotent_operation_id_retry", "duplicate effect"), ("restart_before_rewind_apply", "missing restart preview"),
        )]
        for slot, fault in cases:
            with self.subTest(slot=slot.slot_id, fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                var = slot.variant
                proj = root / "project"
                rel_path = "held/work.txt" if var == "blocker_unsaved_document" else "work.txt"
                target = proj / rel_path
                profile = root / ("restart_app" if slot.requires_restart else "app")
                profile.mkdir()
                live, restarted = Mock(directory=profile), Mock(directory=profile)
                live.request.return_value = {"message_id": "anchor"}
                restarted.request.return_value = {"message_id": "anchor"}
                ledger_path(profile).parent.mkdir(exist_ok=True)
                database = ledger_path(profile)
                with closing(sqlite3.connect(database)) as db, db:
                    db.executescript("CREATE TABLE messages (id TEXT); CREATE TABLE source_versions (id TEXT);")
                    db.execute("INSERT INTO messages VALUES ('initial');")
                calls = []
                first_rewind = None
                expected_blocks = {"blocker_later_contribution": "later_change",
                                   "blocker_command_authorship": "command_authorship_unavailable",
                                   "blocker_unsaved_document": "unsaved_agent_change"}
                expected_refusals = {
                    "plan_digest_required": (400, "invalid_request"),
                    "stale_plan_digest_disk_change": (409, "rewind_blocked"),
                    "stale_plan_digest_transcript_change": (409, "rewind_plan_changed"),
                    **{key: (409, "rewind_blocked") for key in expected_blocks},
                }

                def edit(_app, _sid, *_):
                    if var != "blocker_unsaved_document":
                        target.write_bytes(b"line1\nagent-v1\n")
                    else:
                        self.assertEqual(target.parent.stat().st_mode & 0o222, 0)
                    return {"outcome": "completed"}, {"outcome": "completed", "file_edits": [
                        {"root_id": "root", "path": rel_path, "after": "line1\nagent-v1\n"}
                    ]}, "anchor"

                def tool(_app, _sid, name, args, **kwargs):
                    if name == "command":
                        self.assertIn("command-edit", args["command"])
                        self.assertEqual(kwargs["checkpoint_policy"], "approve_once")
                        target.write_bytes(b"line1\ncommand-edit\n")
                    else:
                        self.assertEqual(name, "update_progress")
                        self.assertIn("replace", args)
                    return "tool-call", {"outcome": "completed"}, {}

                def api(app, path, body, *, method):
                    path = host_route(method, path)
                    nonlocal first_rewind
                    calls.append((app, path, body, method))
                    if path.endswith("/editor-documents"):
                        self.assertEqual(body["root_id"], "root")
                        return (500, {}) if fault == "missing editor" else (201, {"id": "open-document", "revision": 1})
                    if path.endswith("/editor-documents/open-document/observe"):
                        self.assertEqual(method, "POST")
                        self.assertNotEqual(target.parent.stat().st_mode & 0o222, 0)
                        self.assertEqual(target.read_bytes(), b"line1\norig\n")
                        return 200, {"dirty": True, "held_agent_version_id": "held-version"}
                    if method == "PUT":
                        self.assertEqual(var, "blocker_later_contribution")
                        self.assertEqual(body["base_sha256"], tb06.sha256_bytes(target.read_bytes()))
                        target.write_bytes(body["content"].encode())
                        return 200, {}
                    if path.endswith("/preview"):
                        if app is restarted and fault == "missing restart preview":
                            return 500, {}
                        issues = []
                        if var in expected_blocks:
                            issues.append({"root_id": "foreign" if fault == "missing preview issue" else "root",
                                           "path": rel_path, "code": expected_blocks[var]})
                        plan = "" if var in expected_blocks else "after-restart" if app is restarted else "initial-plan"
                        return 200, {"plan_digest": plan, "issues": issues}
                    self.assertTrue(path.endswith("/rewind"))
                    self.assertEqual(body["message_id"], "anchor")
                    if var in expected_refusals:
                        self.assertEqual(body["plan_digest"], "" if var == "plan_digest_required" else "initial-plan")
                        if fault == "refusal changed DB":
                            with closing(sqlite3.connect(database)) as db, db:
                                db.execute("INSERT INTO source_versions VALUES ('bad version');")
                        status, code = expected_refusals[var]
                        return status, {"code": "session_not_idle" if fault == "wrong typed refusal" else code}
                    expected = "after-restart" if var == "restart_before_rewind_apply" else "initial-plan"
                    self.assertEqual(body["plan_digest"], expected)
                    if first_rewind is None or fault == "duplicate effect":
                        with closing(sqlite3.connect(database)) as db, db:
                            db.execute("INSERT INTO source_versions VALUES ('restored');")
                    if first_rewind:
                        self.assertEqual(body, first_rewind)
                    first_rewind = body
                    target.write_bytes(b"line1\norig\n")
                    return 200, {"restored_paths": ["work.txt"], "truncated_message_count": 1}

                held = {"version_id": "unrelated" if fault == "unrelated held version" else "held-version",
                        "origin": "agent", "cause": "agent_edit_held", "session_id": "session", "landing": "editor_document",
                        "content_sha256": tb06.sha256_bytes(b"line1\nagent-v1\n"),
                        "effect_id": "unexpected-effect" if fault == "held bytes on disk" else None}
                with patch.object(tb06, "observe_file_versions", return_value=[held]), \
                        patch.object(tb06, "_create_application", return_value=live) as create, \
                        patch.object(tb06, "_restart_application", return_value=restarted) as restart, \
                        patch.object(tb06, "_open_session", return_value=("session", "project", "root")), \
                        patch.object(tb06, "_run_agent_edit_turn", side_effect=edit), \
                        patch.object(tb06, "_http_call", side_effect=api), patch.object(tb06, "_send_tool_call", side_effect=tool), \
                        patch.object(tb06, "_finish_turn_text"), patch.object(tb06, "_complete_progress"):
                    typed, observed, findings = tb06._drive_e06_slot(live, slot, root)
                expected = {
                    "wrong typed refusal": "e06_expected_refusal_not_observed",
                    "refusal changed DB": "e06_refusal_boundary_not_preserved",
                    "missing preview issue": "e06_blocker_not_observed_in_preview",
                    "missing editor": "e06_unsaved_document_fixture_not_observed",
                    "unrelated held version": "e06_unsaved_document_fixture_not_observed",
                    "held bytes on disk": "e06_unsaved_document_fixture_not_observed",
                    "duplicate effect": "e06_duplicate_version",
                    "missing restart preview": "e06_post_restart_preview_not_observed",
                }
                self.assertEqual(findings, [expected[fault]] if fault else [], (typed, observed))
                if not fault and var in expected_refusals:
                    self.assertEqual(observed["pre"], observed["post"])
                if not fault and var not in expected_refusals:
                    self.assertEqual(target.read_bytes(), b"line1\norig\n")
                if slot.requires_restart:
                    create.assert_called_once()
                    restart.assert_called_once()
                    self.assertEqual(restart.call_args.args[0], profile)
                    live.close.assert_called_once_with(cleanup=False)
                    restarted.close.assert_called_once_with(cleanup=False)
