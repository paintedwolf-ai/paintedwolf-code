"""E07 controls that read real presentation state independently from API responses."""

from contextlib import closing
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wea import tb06_sidecar_runner as tb06


class TestTB06SidecarMarks(unittest.TestCase):
    def test_file_marks_are_seen_withdrawn_and_isolated_from_worker_effects(self):
        slots = [slot for slot in tb06.TB06_SIDECAR_SLOTS if slot.family == "E07"]
        cases = [(s, None) for s in slots]
        cases += [(next(s for s in slots if s.variant == variant), fault) for variant, fault in (
            ("initial_marks_and_ai_counts", "empty baseline"), ("open_marked_file_comparison", "wrong range"),
            ("complete_presentation_clears_mark", "stale DB mark"),
            ("deterministic_reresolve_worker_isolated", "worker changed trunk"),
            ("deterministic_reresolve_worker_isolated", "walk added effect"),
        )]
        for slot, fault in cases:
            with self.subTest(slot=slot.slot_id, fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app = Mock(directory=root)
                project = root / "project"
                ledger_path(root).parent.mkdir(exist_ok=True)
                db_path = ledger_path(root)
                with closing(sqlite3.connect(db_path)) as db, db:
                    db.executescript("""
                        CREATE TABLE source_effects (
                            id TEXT, project_id TEXT, operation_id TEXT, file_id TEXT, walk_visible INTEGER, ordinal INTEGER
                        );
                        CREATE TABLE source_operations (
                            id TEXT, branch_id TEXT, origin TEXT, job_id TEXT, cause TEXT,
                            command_window_id TEXT, tool_name TEXT, session_id TEXT
                        );
                        CREATE TABLE source_versions (
                            id TEXT, file_id TEXT, project_id TEXT, root_id TEXT, path TEXT, state TEXT,
                            content_sha256 TEXT, seq INTEGER, operation_id TEXT,
                            landing TEXT NOT NULL DEFAULT 'working_file'
                        );
                        CREATE TABLE source_presentation_watermarks (project_id TEXT, file_id TEXT, through_ordinal INTEGER);
                        CREATE TABLE source_agent_presentations (project_id TEXT, file_id TEXT);
                        INSERT INTO source_operations VALUES ('trunk','', 'agent', '', '', NULL, 'command', 'session');
                        INSERT INTO source_effects VALUES ('effect','project','trunk','marked-file',1,4);
                        INSERT INTO source_agent_presentations VALUES ('project','marked-file');
                    """)
                is_presented = False
                walks = 0

                def api(_app, path, body=None, *, method=None):
                    nonlocal is_presented, walks
                    if "/source/comparison?" in path:
                        self.assertIn("file_id=marked-file", path)
                        return 200, {"in_range": fault != "wrong range"}
                    if "/source/walk?" in path:
                        walks += 1
                        if walks == 2 and fault == "walk added effect":
                            with closing(sqlite3.connect(db_path)) as db, db:
                                db.execute("INSERT INTO source_effects VALUES ('duplicate','project','trunk','marked-file',1,6)")
                        return 200, {"files": [] if is_presented or fault == "empty baseline" else [
                            {"file_id": "marked-file", "presentation_effect_id": "effect"},
                        ]}
                    if method == "POST":
                        self.assertEqual(body, {"file_id": "marked-file", "effect_id": "effect", "ordinal": 4})
                        is_presented = True
                        if fault != "stale DB mark":
                            with closing(sqlite3.connect(db_path)) as db, db:
                                db.execute("INSERT INTO source_presentation_watermarks VALUES ('project','marked-file',4)")
                                db.execute("DELETE FROM source_agent_presentations")
                        return 204, {}
                    self.assertEqual(method, "DELETE")
                    self.assertTrue(path.endswith("/seen/marked-file?through_ordinal=4"))
                    is_presented = False
                    with closing(sqlite3.connect(db_path)) as db, db:
                        db.execute("DELETE FROM source_presentation_watermarks")
                        db.execute("INSERT INTO source_agent_presentations VALUES ('project','marked-file')")
                    return 204, {}

                def edit(*_):
                    (project / "a.txt").write_bytes(b"one-ai\n")
                    return {"outcome": "completed"}, {"outcome": "completed"}, "anchor"

                def worker(*_, **kw):
                    self.assertEqual(kw["scope_paths"], ["b.txt"])
                    worker_hash = tb06.sha256_bytes(b"two-worker\n")
                    with closing(sqlite3.connect(db_path)) as db, db:
                        db.execute("INSERT INTO source_operations VALUES ('worker','job','agent','job','',NULL,'command','worker-session')")
                        db.execute("INSERT INTO source_effects VALUES ('worker-effect','project','worker','unpresented-worker',1,5)")
                        db.execute("""INSERT INTO source_versions
                                   (id, file_id, project_id, root_id, path, state, content_sha256, seq, operation_id)
                                   VALUES ('worker-version','unpresented-worker','project','root','b.txt','content',?,5,'worker')""",
                                   (worker_hash,))
                    if fault == "worker changed trunk":
                        (project / "b.txt").write_bytes(b"two-worker\n")
                    return {"job_id": "job", "result_handle": "worker-result"}

                with patch.object(tb06, "_open_session", return_value=("session", "project", "root")), \
                        patch.object(tb06, "_run_agent_edit_turn", side_effect=edit), patch.object(tb06, "_http_call", side_effect=api), \
                        patch.object(tb06, "_send_tool_call", return_value=("progress", {"outcome": "completed"}, {})), \
                        patch.object(tb06, "_run_write_worker_edit", side_effect=worker) as worker_run, \
                        patch.object(tb06, "_finish_session"):
                    typed, observation, findings = tb06._drive_e07_slot(app, slot, root)
                expected = {"empty baseline": "e07_marked_files_mismatch", "wrong range": "e07_comparison_not_in_range",
                            "stale DB mark": "e07_clear_did_not_remove_db_mark", "worker changed trunk": "e07_worker_isolation_not_observed",
                            "walk added effect": "e07_reresolve_mutated_source_effects"}
                if fault:
                    self.assertIn(expected[fault], findings, (typed, observation))
                else:
                    self.assertEqual(findings, [], (typed, observation))
                if slot.variant == "deterministic_reresolve_worker_isolated":
                    worker_run.assert_called_once()
                else:
                    worker_run.assert_not_called()
