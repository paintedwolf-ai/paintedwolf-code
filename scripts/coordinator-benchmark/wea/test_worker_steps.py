"""Worker rounds start, and refusals count, only as the product recorded them."""
import contextlib
import json
import pathlib
import sqlite3
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock

import record_rows
from capture_storage import ledger_path
from wea import worker_steps
from wea.worker_runs import latest_result, row_refusal

COMPLETED = {"outcome": "completed"}


class WorkerStepsTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.app = SimpleNamespace(directory=pathlib.Path(directory.name))
        self.database = ledger_path(self.app.directory)
        self.database.parent.mkdir(parents=True, exist_ok=True)
        self.store("""
            CREATE TABLE worker_jobs (id TEXT, parent_session_id TEXT, child_session_id TEXT, status TEXT, error TEXT, created_at TEXT);
            CREATE TABLE worker_results (id TEXT, worker_job_id TEXT, created_at TEXT);
            CREATE TABLE record_commits (tool_call_id TEXT, position INTEGER, commit_requests TEXT, commit_outcome TEXT, end_requests TEXT, end_outcome TEXT);
            CREATE TABLE result_decisions (tool_call_id TEXT, outcome TEXT, code TEXT);
            INSERT INTO worker_jobs VALUES ('first', 'parent', 'child', 'complete', '', '1'), ('second', 'parent', 'child', 'running', '', '2'),
                                           ('foreign', 'other', 'elsewhere', 'running', '', '3');
        """)

    def store(self, script):
        with contextlib.closing(sqlite3.connect(self.database)) as db, db:
            db.executescript(script)

    def decide(self, call_id, **outcomes):
        with contextlib.closing(sqlite3.connect(self.database)) as db, db:
            db.execute("INSERT INTO record_commits VALUES (?, 1, NULL, ?, NULL, ?)", (call_id, *(
                json.dumps(outcomes[name]) if name in outcomes else None for name in ("commit", "end"))))

    def start(self, result=COMPLETED):
        with mock.patch.object(worker_steps, "_send_tool_call", return_value=("call", result, {})) as calls:
            job, _, code = worker_steps.start_worker(self.app, "parent", goal="Edit a", paths=["a"], worker_name="editor")
        self.assertTrue(record_rows.writes(calls.call_args.args[3], "workers"))
        return job, code

    def test_a_start_names_the_round_that_its_own_commit_opened(self):
        self.decide("other", commit={"rows": [{"outcome": "started", "job_id": "first"}]})
        self.decide("call", commit={"rows": [{"outcome": "started", "job_id": "second"}]})
        self.assertEqual(self.start(), ("second", ""))

    def test_a_refused_start_has_no_round(self):
        self.assertEqual(self.start({"outcome": "rejected", "rejection": {"code": "REFUSED"}}), ("", "REFUSED"))
        stopped = COMPLETED | {"content": '[command#2]\n{"state": "failed", "refusal": {"code": "WORKER_NAME_UNKNOWN"}}'}
        self.assertEqual(self.start(stopped), ("", "WORKER_NAME_UNKNOWN"))
        self.decide("call", commit={"refused": {"code": "TASK_WORKER_NAME_TAKEN"}})
        self.assertEqual(self.start(), ("", "TASK_WORKER_NAME_TAKEN"))

    def test_an_unstarted_worker_runs_no_commands(self):
        with mock.patch.object(worker_steps, "_send_tool_call", return_value=("call", {"outcome": "rejected"}, {})) as calls, \
                mock.patch.object(worker_steps, "park_wait") as park:
            run = worker_steps.run_write_worker(self.app, self.database, "parent", goal="Edit a", scope_paths=["a"], commands=["edit a"])
        self.assertEqual(run["job_id"], "")
        calls.assert_called_once()
        park.assert_not_called()

    def test_a_refusal_is_found_when_the_row_settles_late(self):
        self.decide("end", commit={"rows": []}, end={"refused": {"code": "RESULT_HANDLE_UNKNOWN"}})
        self.store("INSERT INTO result_decisions VALUES ('conflict', 'conflicts', 'OVERLAY_PROMOTE_CONFLICT'), ('landed', 'landed', '')")
        self.assertEqual([row_refusal(self.database, call) for call in ("end", "conflict", "landed", "unknown")],
                         ["RESULT_HANDLE_UNKNOWN", "OVERLAY_PROMOTE_CONFLICT", "", ""])

    def test_a_round_without_a_result_has_no_handle(self):
        self.assertEqual(latest_result(self.database, "second"), "")


if __name__ == "__main__":
    unittest.main()
