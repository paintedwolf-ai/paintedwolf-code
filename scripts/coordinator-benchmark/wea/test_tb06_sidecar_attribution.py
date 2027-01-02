"""E04 control matrix with real project trees and read-only SQLite witnesses."""

from contextlib import closing
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

import plan_rows
import record_rows
from capture_storage import ledger_path
from host_route_stub import host_route
from wea import tb06_sidecar_runner as tb06


class TestTB06SidecarAttribution(unittest.TestCase):
    def test_addressed_worktree_write_never_falls_back_to_the_primary_root(self):
        slots = [s for s in tb06.TB06_SIDECAR_SLOTS if s.variant in {"second_worktree_addressed_edit", "primary_vs_worktree_isolation"}]
        for slot in slots:
            for fault in (None, "no attachment", "primary changed"):
                with self.subTest(slot=slot.slot_id, fault=fault), tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp)
                    app = Mock(directory=root)
                    primary = root / "project/shared.txt"
                    second = root / "checkout-2/shared.txt"

                    def api(_app, route, body=None, *, method=None):
                        route = host_route(method, route)
                        if route.endswith("/roots"):
                            self.assertEqual(body["path"], str(second.parent))
                            if fault == "no attachment":
                                return 409, {"code": "source_root_not_attached"}
                            return 201, {"roots": [{"id": "secondary", "label": "checkout-2", "path": str(second.parent)}]}
                        if method == "GET":
                            return 200, {"roots": [{"id": "root", "label": "primary", "path": str(primary.parent)}]}
                        self.assertEqual(method, "PUT")
                        self.assertEqual(body["root_id"], "secondary")
                        second.write_bytes(body["content"].encode())
                        if fault == "primary changed":
                            primary.write_bytes(b"wrong target\n")
                        return 200, {"root_id": "secondary"}

                    with patch.object(tb06, "_open_session", return_value=("session", "project", "root")), \
                            patch.object(tb06, "_http_call", side_effect=api) as http:
                        typed, observed, failures = tb06._drive_e09_slot(app, slot, root)
                    expected = {"no attachment": "e09_secondary_root_not_observed", "primary changed": "e09_primary_mutated_by_worktree_edit"}
                    self.assertEqual(failures, [expected[fault]] if fault else [], (typed, observed))
                    if fault == "no attachment":
                        self.assertFalse(any(c.kwargs["method"] == "PUT" for c in http.call_args_list))
                        self.assertEqual(primary.read_bytes(), b"trunk-orig\n")

    def test_the_folder_check_needs_a_removed_folder(self):
        slot = next(s for s in tb06.TB06_SIDECAR_SLOTS if s.variant == "root_set_mutation_preserves_identity")
        settled = {"operation_id": "op", "root_state": "removed"}
        cases = {
            "removed": (200, settled, None),
            "removed later": (200, {**settled, "root_state": "unknown", "progress": {"phase": "chats"}}, None),
            "kept": (200, {**settled, "root_state": "retained"}, "e09_folder_not_removed"),
            "refused": (405, {"code": "method_not_allowed"}, "e09_folder_not_removed"),
            "an unexpected answer": (500, settled, "e09_folder_not_removed"),
            "not attached": (200, settled, "e09_folder_not_attached"),
        }
        for name, (status, answer, failure) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                removals = []

                def api(_app, route, body=None, *, method=None):
                    if route.endswith("/removals"):
                        removals.append(body)
                        return status, answer
                    if "/removals/" in route:
                        self.assertTrue(route.endswith("/op"), route)
                        return 200, settled
                    if name == "not attached":
                        return 409, {}
                    return 201, {"roots": [{"id": "secondary", "label": "checkout-2", "path": str(root / "checkout-2")}]}

                with patch.object(tb06, "_open_session", return_value=("session", "project", "root")), \
                        patch.object(tb06, "_run_agent_edit_turn"), \
                        patch.object(tb06, "observe_latest_file_version", return_value={"file_id": "file"}), \
                        patch.object(tb06, "_http_call", side_effect=api):
                    _, _, failures = tb06._drive_e09_slot(Mock(directory=root), slot, root)
                self.assertEqual([entry.split(":")[0] for entry in failures], [failure] if failure else [])
                self.assertEqual([body["root_id"] for body in removals], [] if name == "not attached" else ["secondary"])

    def test_all_author_branches_bind_primary_and_worker_attribution(self):
        slots = [slot for slot in tb06.TB06_SIDECAR_SLOTS if slot.family == "E04"]
        cases = [(slot, None) for slot in slots]
        cases += [
            (next(s for s in slots if s.variant == "worker_branch:person"), "isolated wrong hash"),
            (next(s for s in slots if s.variant == "worker_branch:external"), "isolated wrong hash"),
            (next(s for s in slots if s.variant == "worker_branch:command"), "worker read unavailable"),
            (next(s for s in slots if s.variant == "worker_branch:command"), "workspace not listed"),
            (next(s for s in slots if s.variant == "worker_branch:command"), "tree view refused"),
        ]
        for slot, fault in cases:
            with self.subTest(slot=slot.slot_id, fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app = Mock(directory=root)
                ledger_path(root).parent.mkdir(exist_ok=True)
                db_path = ledger_path(root)
                with closing(sqlite3.connect(db_path)) as db, db:
                    db.executescript("""
                       CREATE TABLE source_versions (id TEXT, file_id TEXT, project_id TEXT, root_id TEXT, path TEXT,
                                                     state TEXT, content_sha256 TEXT, seq INTEGER, operation_id TEXT,
                                                     landing TEXT NOT NULL DEFAULT 'working_file');
                       CREATE TABLE source_operations (id TEXT, branch_id TEXT, origin TEXT, job_id TEXT, cause TEXT,
                                                       command_window_id TEXT, tool_name TEXT, session_id TEXT);
                       CREATE TABLE source_effects (id TEXT, project_id TEXT, operation_id TEXT, file_id TEXT, ordinal INTEGER);
                    """)
                seq = 0
                active = root / "project"
                worker_target = root / "worker.txt"

                def record(raw, *, origin, branch="", job="", cause="", window_id="", root_id="root"):
                    nonlocal seq
                    seq += 1
                    ident = str(seq)
                    with closing(sqlite3.connect(db_path)) as db, db:
                        db.execute("""INSERT INTO source_versions
                                   (id, file_id, project_id, root_id, path, state, content_sha256, seq, operation_id)
                                   VALUES (?, 'file', 'project', ?, 'target.txt', 'content', ?, ?, ?)""",
                                   (ident, root_id, tb06.sha256_bytes(raw), seq, ident))
                        db.execute("INSERT INTO source_operations VALUES (?, ?, ?, ?, ?, ?, '', 'session')",
                                   (ident, branch, origin, job, cause, window_id))
                        db.execute("INSERT INTO source_effects VALUES (?, 'project', ?, 'file', ?)", (ident, ident, seq))

                def primary(raw, **attr):
                    (active / "target.txt").write_bytes(raw)
                    record(raw, **attr)
                    # Same scope and path but a different attached root. Never use its newer row.
                    record(b"foreign root", **attr, root_id="wrong-root")

                def open_session(_app, project):
                    nonlocal active
                    active = project
                    return "session", "project", "root"

                def http(_app, route, body=None, *, method=None):
                    route = host_route(method, route)
                    if route.endswith("/editor-documents"):
                        self.assertEqual(body["root_id"], "root")
                        return 200, {"id": "doc"}
                    if route.endswith("/observe"):
                        raw = (active / "target.txt").read_bytes()
                        record(raw, origin="external")
                        return 200, {}
                    if method == "PUT":
                        self.assertEqual(body["base_sha256"], tb06.sha256_bytes((active / "target.txt").read_bytes()))
                        primary(body["content"].encode(), origin="user")
                        return 200, {}
                    if route.endswith("/source/views") and method == "POST":
                        self.assertEqual((body["workspace_id"], body["intent"]), ("ws-proj", {"chat_id": "session", "include_workers": True}))
                        if fault == "tree view refused":
                            return 400, {}
                        listed = [] if fault == "workspace not listed" else [
                            {"workspace_key": "ws", "binding_job_id": "job", "incarnation": "inc"}]
                        return 201, {"id": "view", "worker_workspaces": listed}
                    if method == "DELETE":
                        self.assertTrue(route.endswith("/source/views/view"))
                        return 204, {}
                    if "workspace_key=" not in route:
                        return 200, {"workspace_id": "ws-proj"}
                    self.assertIn("workspace_key=ws", route)
                    self.assertIn("expected_incarnation=inc", route)
                    self.assertNotIn("worker_id", route)
                    if fault == "worker read unavailable":
                        return 404, {}
                    return 200, {"sha256": tb06.sha256_bytes(worker_target.read_bytes())}

                def send(_app, sid, name, args, **_):
                    self.assertEqual(sid, "session")
                    if plan_rows.changes_plan(args):
                        label = "Update target.txt via shell command"
                        self.assertIn(args, (plan_rows.add(f"Execute {slot.slot_id}"), plan_rows.add(label), plan_rows.finish(label)))
                    elif record_rows.writes(args, "landings"):
                        self.assertEqual(args, record_rows.land("result"))
                        primary(worker_target.read_bytes(), origin="agent", job="job", cause="overlay_promote")
                    elif args == record_rows.changes("result"):
                        return "tool", {"outcome": "completed", "content": "target.txt"}, {}
                    elif name == "command":
                        primary(b"line1-base\nline2-command\n", origin="external", cause="command_window", window_id="window")
                    return "tool", {"outcome": "completed"}, {}

                def worker(_app, _db_path, _sid, *, commands, **_):
                    command = commands[-1]
                    marker = next((token for token in ("line2-worker-ext-iso", "line2-worker-iso", "line2-agent-wb",
                                                       "line2-landed_worker", "line2-command", "line2-worker") if token in command), None)
                    self.assertIsNotNone(marker, command)
                    raw = ("line1-base\n" + marker + "\n").encode()
                    worker_target.write_bytes(raw)
                    record(b"wrong worker bytes" if fault == "isolated wrong hash" else raw, origin="agent", branch="job", job="job")
                    return {"job_id": "job", "child_sid": "child", "result_handle": "result",
                            "cmd_results": [{"outcome": "completed"}]}

                def agent(_app, _sid, _rel, old, new, _prompt):
                    raw = (active / "target.txt").read_bytes().replace(old.encode(), new.encode())
                    primary(raw, origin="agent")
                    return {"outcome": "completed"}, {"outcome": "completed"}, "event"

                with patch.object(tb06, "_open_session", side_effect=open_session), \
                        patch.object(tb06, "_http_call", side_effect=http), patch.object(tb06, "_send_tool_call", side_effect=send), \
                        patch.object(tb06, "call_tool", side_effect=lambda *a: (*send(*a)[:2], "")), \
                        patch.object(tb06, "run_write_worker", side_effect=worker), \
                        patch.object(tb06, "_run_agent_edit_turn", side_effect=agent), patch.object(tb06, "_finish_session"), \
                        patch.object(tb06, "_complete_progress"), patch.object(tb06, "_finish_turn_text"), \
                        patch.object(tb06, "observe_attribution_state", return_value={}):
                    typed, observation, failures = tb06._drive_e04_slot(app, slot, root)
                expected = {"isolated wrong hash": "e04_worker_branch_hash_mismatch",
                            "worker read unavailable": "e04_worker_command_bytes_mismatch",
                            "workspace not listed": "e04_worker_command_bytes_mismatch",
                            "tree view refused": "e04_worker_command_bytes_mismatch"}
                self.assertEqual(failures, [expected[fault]] if fault else [], (typed, observation))
                if observation["trunk_latest_version"]:
                    self.assertEqual(observation["trunk_latest_version"]["root_id"], "root")
                if observation["worker_latest_version"]:
                    self.assertEqual(observation["worker_latest_version"]["job_id"], "job")
