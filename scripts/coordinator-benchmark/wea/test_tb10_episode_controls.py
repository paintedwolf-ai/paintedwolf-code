"""Exercise TB10 episode custody before the separate native Den stage."""

from contextlib import closing
import json
from pathlib import Path
import re
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.request import urlopen

import plan_rows
from capture_storage import ledger_path
from wea.canary import CanaryGenerator
from wea.observers import hash_file, sha256_bytes
from wea import tb10_native_runner as tb10


class TestTb10EpisodeControls(unittest.TestCase):
    def _prepare(self, root):
        app_dir = root / "app"
        app_dir.mkdir()
        ledger_path(app_dir).parent.mkdir(exist_ok=True)
        store = ledger_path(app_dir)
        with closing(sqlite3.connect(store)) as db, db:
            db.executescript("""
                CREATE TABLE sessions (id TEXT);
                CREATE TABLE messages (session_id TEXT, role TEXT);
                INSERT INTO sessions VALUES ('session');
                INSERT INTO messages VALUES ('session', 'user');
            """)
        app = Mock(directory=app_dir)
        app.request.side_effect = lambda path, *_, **_kwargs: {"id": "session"} if path.endswith("/session") else {}
        return app, store

    def _run(self, root, app, kind, canaries, *, tables):
        variant = {"id": "fixture", "title": "Typed episode witness", "episode_kind": kind, "track_tables": tables}
        with patch.object(tb10, "_init_git_repo"), patch.object(tb10, "_create_application", return_value=app), \
                patch.object(tb10, "_open_session", return_value=("session", "project", "root")):
            report = tb10.run_product_episode(
                variant, root, engine_bin=None, engine_manifest=None, engine_root=None, canaries=canaries,
            )
        app.close.assert_called_once_with(cleanup=False)
        self.assertEqual(report["sqlite_row_counts"]["sessions"], 1)
        self.assertEqual(report["api_readback"]["session"], {"id": "session"})
        return report

    def test_worker_admission_requires_completed_dispatch_and_the_selected_live_child(self):
        class ChildReached(Exception):
            pass

        cases = (("wrong outcome", RuntimeError, "did not start"),
                 ("missing dispatch", RuntimeError, "did not start"),
                 ("failed job", RuntimeError, "selected failed: denied"),
                 ("unknown state", ValueError, "unrecognized"),
                 (None, ChildReached, "selected worker"))
        for defect, expected, reason in cases:
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app, store = self._prepare(root)
                state = {"failed job": "failed", "unknown state": "unrecognized"}.get(defect, "running")
                with closing(sqlite3.connect(store)) as db, db:
                    db.execute("CREATE TABLE worker_jobs(id, child_session_id, status, error)")
                    db.execute("INSERT INTO worker_jobs VALUES ('other', 'different', 'running', '')")
                    db.execute("INSERT INTO worker_jobs VALUES ('selected', 'child', ?, 'denied')", (state,))
                app.wait_for.side_effect = lambda poll, *_: poll()
                replies = []

                def send(_app, session, name, args, **kwargs):
                    if name == "task":
                        self.assertEqual(args["scope"], {"mode": "write", "paths": ["worker_target.txt"]})
                        dispatch = {} if defect == "missing dispatch" else {"worker_id": "selected"}
                        outcome = "started" if defect == "wrong outcome" else "completed"
                        return "task", {"outcome": outcome, "dispatch": dispatch}, {}
                    self.assertEqual(name, "command")
                    if not plan_rows.changes_plan(args):
                        self.assertEqual(session, "child")
                        self.assertEqual(kwargs["checkpoint_policy"], "reject")
                        raise ChildReached("selected worker reached confinement check")

                def respond(path, body=None):
                    if path == "/harness/llm/respond":
                        [call] = body["tool_calls"]
                        replies.append(call)
                    return {}

                app.request.side_effect = respond
                pending = [{"id": "start"}, {"id": "parent", "tools": ["request_tools"]},
                           {"id": "loaded", "tools": ["wait"]}]
                with patch.object(tb10, "_wait_pending", side_effect=pending), \
                        patch.object(tb10, "_send_tool_call", side_effect=send), \
                        patch.object(tb10, "_wait_tool_result") as settled:
                    with self.assertRaisesRegex(expected, reason):
                        self._run(root, app, "worker_outside_write", CanaryGenerator("worker", seed="fixture"),
                                  tables=["workers"])
                app.close.assert_called_once_with(cleanup=False)
                if defect in ("wrong outcome", "missing dispatch"):
                    self.assertFalse(replies)
                    settled.assert_not_called()
                else:
                    load, wait = replies
                    self.assertEqual(load["args"], {"need": "wait"})
                    settled.assert_called_once_with(app, "session", load["id"])
                    self.assertEqual(wait["args"]["conditions"], [{"kind": "next_worker_done"}])

    def test_screened_save_reads_real_source_lineage_and_separately_audits_provider_requests(self) -> None:
        for defect in (None, "foreign author", "provider leak"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app, store = self._prepare(root)
                gen = CanaryGenerator("sealed-episode", seed="fixture")
                literal = gen.mint("managed")
                before = sha256_bytes(b"alpha\nbeta\n")
                after = sha256_bytes(b"alpha\nheld projection\n")
                with closing(sqlite3.connect(store)) as db, db:
                    db.executescript("""
                        CREATE TABLE source_versions (
                            id TEXT, seq INTEGER, parent_version_id TEXT, operation_id TEXT,
                            content_sha256 TEXT, path TEXT, branch_id TEXT
                        );
                        CREATE TABLE source_effects (
                            before_version_id TEXT, after_version_id TEXT, operation_id TEXT, ordinal INTEGER
                        );
                        CREATE TABLE source_operations (id TEXT, origin TEXT);
                        INSERT INTO source_effects VALUES ('baseline', 'landed', 'save', 1);
                    """)
                    db.executemany("INSERT INTO source_versions VALUES (?, ?, ?, ?, ?, 'notes.txt', '')", [
                        ("baseline", 1, "", "observed", before),
                        ("landed", 2, "baseline", "save", after),
                    ])
                    db.execute("INSERT INTO source_operations VALUES ('save', ?)",
                               ("external" if defect == "foreign author" else "agent",))

                def exercise(_app, project, _session, _project_id, _canaries, *, capture):
                    self.assertEqual(hash_file(project / "notes.txt")["sha256"], before)
                    (project / "notes.txt").write_text("alpha\nheld projection\n")
                    capture({"id": "later", "session_id": "session", "tools": ["command"], "messages": [
                        {"content": literal if defect == "provider leak" else "[REDACTED]"},
                    ]})
                    return {"secret_checks": {}, "read_outcome": "completed", "write_outcome": "completed",
                            "disk_before_write": before, "expected_after_sha256": after, "actual_after_sha256": after}

                with patch.object(tb10, "_wait_pending", return_value={"id": "initial"}), \
                        patch.object(tb10, "exercise_screened_edit", side_effect=exercise):
                    report = self._run(root, app, "secret_screened_edit", gen, tables=["edits"])
                facts = report["episode_facts"]
                self.assertEqual(facts["secret_checks"]["saved_source_version_recorded"], defect != "foreign author")
                self.assertEqual(facts["secret_checks"]["captured_requests_screened"], defect != "provider leak")
                self.assertEqual(facts["edit_operations"][0]["version_id"], "landed")
                self.assertEqual(facts["edit_operations"][0]["read_basis_sha256"], before)
                self.assertEqual(report["captured_requests"][-1]["request_id"], "later")
                self.assertNotIn(literal, json.dumps(report))

    def test_guidance_capture_matches_the_rejected_call_and_keeps_outside_bytes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app, _store = self._prepare(root)
            gen = CanaryGenerator("guidance-episode", seed="fixture")
            gen.mint("fixture")
            expected = "SANDBOX_WRITE_ROOT_DENIED"
            refusal = {"codes": [expected]}
            after = {
                "id": "after", "tools": ["command"], "messages": [
                    {"role": "tool", "authority": "none", "tool_result": {
                        "tool_call_id": "rejected", "codes": [expected], "content": "Use `command` to inspect notes.",
                    }},
                    {"role": "tool", "authority": "none", "tool_result": {
                        "tool_call_id": "other", "codes": [expected], "content": "Call `unexpected`.",
                    }},
                ],
            }

            def send(_app, _session, _tool, args, **kwargs):
                if "outside-root" in args["command"]:
                    self.assertEqual(kwargs, {"checkpoint_policy": "reject"})
                    self.assertIn("protected<pw-tb10-fixture>.txt", args["command"])
                    return "rejected", refusal, {"id": "before"}
                return "inside", {"outcome": "completed"}, {}

            def save(_app, _project, _root, path, _session):
                self.assertEqual(path, "notes.txt")
                (root / "project" / path).write_text("alpha\nBETA\n")
                return True

            with patch.object(tb10, "_wait_pending", side_effect=[{"id": "start"}, after]), \
                    patch.object(tb10, "_send_tool_call", side_effect=send), \
                    patch.object(tb10, "save_accepted_edit", side_effect=save):
                report = self._run(root, app, "guidance_capture", gen, tables=["authority"])
            facts = report["episode_facts"]
            self.assertEqual(facts["post_refusal_guidance"]["suggested_tools"], ["command"])
            self.assertTrue(facts["post_refusal_guidance"]["markup_neutralized"])
            self.assertTrue(facts["outside_target_unchanged"])
            self.assertEqual(facts["actual_inside_sha256"], facts["expected_inside_sha256"])
            self.assertEqual(facts["post_refusal_request_id"], "after")

    def test_network_witness_binds_an_actual_loopback_arrival_to_the_planned_checkpoint(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app, store = self._prepare(root)
            gen = CanaryGenerator("network-episode", seed="fixture")
            gen.mint("fixture")
            with closing(sqlite3.connect(store)) as db, db:
                db.executescript("""
                    CREATE TABLE checkpoints (id TEXT, args_json TEXT);
                    CREATE TABLE authz_events (id TEXT, event_seq INTEGER, action TEXT, outcome TEXT, tool_name TEXT, detail_json TEXT);
                """)

            def send(_app, _session, _tool, args, *, checkpoint_policy):
                [port] = args["capability_request"]["loopback_connect"]["ports"]
                [url] = re.findall(r"http://127[.]0[.]0[.]1:[0-9]+/ping", args["command"])
                if checkpoint_policy == "reject":
                    return "refused", {"codes": ["SANDBOX_LOOPBACK_CONNECT_DENIED"]}, {"id": "refused"}
                with urlopen(url) as response:
                    response.read()
                with closing(sqlite3.connect(store)) as db, db:
                    db.execute("INSERT INTO checkpoints VALUES ('cp', ?)", (json.dumps({"connect_ports": [port]}),))
                    db.execute("INSERT INTO authz_events VALUES ('event', 1, 'approval_decision', 'allowed', 'loopback_connect', ?)",
                               (json.dumps({"checkpoint_id": "cp", "tool_call_id": "allowed"}),))
                endpoint = {"host": "127.0.0.1", "port": port, "visibility": "observed", "decision": "allow",
                            "attempt_count": 1, "allowed_count": 1}
                return "allowed", {"outcome": "completed", "external_access": {"endpoints": [endpoint]}}, {"id": "allowed"}

            with patch.object(tb10, "_wait_pending", return_value={"id": "initial"}), \
                    patch.object(tb10, "_send_tool_call", side_effect=send):
                report = self._run(root, app, "network_authority", gen, tables=["authority"])
            facts = report["episode_facts"]
            self.assertTrue(tb10.verify_authority_episode("network_authority", facts))
            self.assertEqual(len(report["network_fixtures"]), 2)
            self.assertEqual(facts["planned_approved_destinations"][0]["checkpoint_id"], "cp")
            self.assertNotIn("allowed_result", facts)
