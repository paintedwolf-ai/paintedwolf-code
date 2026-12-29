"""Observe the installed product's phase transition, durable progress and exact tool outcomes."""
from contextlib import nullcontext
import json
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.installed_cases import conversation_workflow as workflow


class WorkflowEvidenceTests(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.addCleanup(self.db.close)
        self.db.executescript("""
            CREATE TABLE workflow_runs(id,current_phase,revision,workflow_version,project_id,session_id,
                                       workflow_id,parent_run_id,status,attach_policy);
            CREATE TABLE session_progress(workflow_run_id,session_id,document_version);
            CREATE TABLE session_progress_items(session_id,item_id,state,label);
            CREATE TABLE messages(session_id,role,tool_result_call_id,tool_result_json);
        """)
        self.project = "00000000-0000-4000-8000-000000000001"
        self.session = "00000000-0000-4000-8000-000000000002"
        self.db.execute("INSERT INTO workflow_runs VALUES ('abc','boot',1,'1.0.0',?,?,'implement',NULL,'running','session_create')",
                        (self.project, self.session))
        self.directory = self.enterContext(tempfile.TemporaryDirectory())
        self.turn = SimpleNamespace(app=object(), session_id=self.session, observations={"project_id": self.project},
                                    workspace=Path(self.directory), submit=self.submit)
        self.provider = SimpleNamespace(calls=[])
        self.enterContext(patch.object(workflow, "_database", side_effect=lambda app: nullcontext(self.db)))
        self.serial = 0
        self.tool_status = "completed"

    def submit(self):
        call = self.provider.calls[0]
        args = call["arguments"]
        self.serial += 1
        content = ""
        if "replace" in args:
            self.db.execute("INSERT INTO session_progress VALUES ('abc',?,1)", (self.session,))
            self.db.execute("INSERT INTO session_progress_items VALUES (?,'p1','pending',?)",
                            (self.session, args["replace"][0]["label"]))
        elif "update" in args:
            self.db.execute("UPDATE session_progress SET document_version=2")
            self.db.execute("UPDATE session_progress_items SET state='done'")
        else:
            content = (self.turn.workspace / "workflow-check.txt").read_text()
        result = {"tool": call["name"], "outcome": self.tool_status, "tool_args": args, "content": content}
        self.db.execute("INSERT INTO messages VALUES (?,'tool',?,?)",
                        (self.session,"id-" + str(self.serial),json.dumps(result,sort_keys=True)))

    def exercise(self):
        before = workflow.snapshot(self.turn.app, self.session, self.project, "Verify")
        self.db.execute("UPDATE workflow_runs SET current_phase='work', revision=2")
        return workflow.verify(self.turn, self.provider, "Verify", before, lambda *a: (True, "idle"))

    def test_durable_phase_and_workflow_progress_requires_three_new_results(self):
        passed, facts = self.exercise()
        self.assertTrue(passed)
        self.assertEqual(facts["pending"]["progress"]["state"], "pending")
        self.assertEqual(facts["finished"]["progress"]["state"], "done")
        self.assertEqual([row["id"] for row in facts["steps"]], ["id-1","id-2","id-3"])

    def test_failed_tool_cannot_claim_the_workflow(self):
        self.tool_status = "rejected"
        self.assertFalse(self.exercise()[0])

    def test_unrelated_command_result_cannot_claim_the_workflow(self):
        real_submit = self.submit

        def submit_unrelated_command():
            call = self.provider.calls[0]
            if call["name"] == "command":
                self.serial += 1
                result = {
                    "tool": "command",
                    "outcome": "completed",
                    "tool_args": {"command": "echo unrelated"},
                    "content": "unrelated",
                }
                self.db.execute(
                    "INSERT INTO messages VALUES (?,'tool',?,?)",
                    (self.session, "id-" + str(self.serial), json.dumps(result, sort_keys=True)),
                )
                return
            real_submit()

        self.turn.submit = submit_unrelated_command
        with self.assertRaisesRegex(ValueError, "no matching durable result"):
            self.exercise()

    def test_missing_or_ambiguous_run_is_not_accepted(self):
        self.db.execute("INSERT INTO workflow_runs SELECT * FROM workflow_runs")
        with self.assertRaisesRegex(ValueError, "ambiguous"):
            workflow.snapshot(self.turn.app, self.session, self.project, "Verify")
        self.db.execute("DELETE FROM workflow_runs")
        self.assertFalse(self.exercise()[0])

    def test_stale_or_duplicate_tool_result_is_not_admitted(self):
        args = {"command": "cat fixture.txt"}
        result = json.dumps({"tool": "command", "tool_args": args, "outcome": "completed"})
        for ident in ["a","b"]:
            self.db.execute("INSERT INTO messages VALUES (?,'tool',?,?)", (self.session,ident,result))
        with self.assertRaisesRegex(ValueError,"multiple matching invocations"):
            workflow.completed_call(self.turn, "command", args, set())
        self.assertEqual(workflow.completed_call(self.turn, "command", args, {"a"})["id"],"b")
        self.assertEqual(workflow.completed_call(self.turn, "command", {"command":"other"}, set()), {})
