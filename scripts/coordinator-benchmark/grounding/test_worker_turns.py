import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import record_rows
from grounding import worker_turns
from grounding.friction_probe import probe_worker_report_refusals
from grounding.sidecar_records import query_row_results

SCHEMA = """
    CREATE TABLE messages (id TEXT, session_id TEXT, role TEXT, ord INTEGER, tool_calls_json TEXT, tool_result_json TEXT,
        content_parts_json TEXT, workflow_feedback_json TEXT, grounding_json TEXT);
    CREATE TABLE record_commits (tool_call_id TEXT, position INTEGER, commit_requests TEXT, commit_outcome TEXT,
        end_requests TEXT, end_outcome TEXT);
    CREATE TABLE worker_jobs (id TEXT, parent_session_id TEXT, child_session_id TEXT, status TEXT, error TEXT);
"""
REFUSED = {"status": "refused", "refused": {"relation": "deliveries", "position": 1, "code": "WORKER_EVIDENCE_HANDLE_UNKNOWN"}}


class Engine:
    """A product that stores each command it is given and starts the worker of a new row."""

    def __init__(self, path):
        self.db = sqlite3.connect(path, isolation_level=None)
        self.db.executescript(SCHEMA)
        self.turns = 0
        self.waits = []

    def record(self, session, call, *, end=None):
        number = self.db.execute("SELECT count(*) FROM messages").fetchone()[0]
        self.db.executemany("INSERT INTO messages VALUES (?,?,?,?,?,?,NULL,NULL,NULL)", [
            (f"m{number}", session, "assistant", number, json.dumps([call]), None),
            (f"m{number + 1}", session, "tool", number + 1, None,
             json.dumps({"tool": "command", "tool_call_id": call["id"], "outcome": "completed"})),
        ])
        self.db.execute("INSERT INTO record_commits VALUES (?,1,NULL,NULL,'[]',?)", (call["id"], json.dumps(end or {"status": "applied"})))

    def wait_pending(self, session, *, timeout):
        self.turns += 1
        return {"id": f"{session}:{self.turns}"}

    def get_pending(self, session):
        return {"id": f"{session}:ready"} if session == "root" or self.waits else None

    def respond(self, request, *, tool_calls):
        call, = tool_calls
        if record_rows.writes(call["args"], "workers"):
            self.db.execute("INSERT INTO worker_jobs VALUES ('round','root','child','running','')")
        if "timeout" in call["args"]["command"]:
            self.waits.append(call)
        self.record(request.split(":")[0], call)


class WorkerTurns(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.path = Path(scratch.name) / "store.db"
        self.engine = Engine(self.path)
        self.addCleanup(self.engine.db.close)

    def start(self):
        with patch.object(worker_turns.time, "sleep"):
            return worker_turns.start_worker(
                self.engine, db_path=self.path, root_sid="root", agent_type="repo-researcher", scope_mode="read",
                scope_paths=["gate.go"], goal="inspect", ignore_sessions={"root"}, prompt=False, timeout=5,
            )

    def test_the_coordinator_waits_until_the_worker_asks_its_model(self):
        self.assertEqual(self.start(), ("child", {"id": "child:ready"}))
        self.assertEqual(len(self.engine.waits), 1)

    def test_a_failed_round_ends_the_start(self):
        self.engine.db.execute("INSERT INTO worker_jobs VALUES ('old','root','gone','failed','no model')")
        with self.assertRaisesRegex(RuntimeError, "no model"):
            self.start()

    def test_a_refused_row_makes_its_command_a_rejected_one(self):
        first, = worker_turns.delivery_calls("Done.", [])
        second, = worker_turns.delivery_calls("Repaired.", [])
        self.engine.record("child", first, end=REFUSED)
        self.engine.record("child", second)
        receipts = query_row_results(self.path, "child", first["id"], second["id"])
        self.assertEqual([(row["outcome"], row["codes"]) for row in receipts],
                         [("rejected", ["WORKER_EVIDENCE_HANDLE_UNKNOWN"]), ("completed", [])])
        report = probe_worker_report_refusals(self.path, "child")
        self.assertEqual((report.total_submissions, report.refusal_codes, report.finally_accepted),
                         (2, ("WORKER_EVIDENCE_HANDLE_UNKNOWN",), True))


if __name__ == "__main__":
    unittest.main()
