from contextlib import closing
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import record_rows
from grounding.friction_probe import CounterObservation, FrictionSnapshot

from . import full_runner, slots_submissions as slots
from .execution_plan import VerdictEvidence


def is_verdict(call):
    return record_rows.writes(call["args"], "verdicts")


class SubmissionReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.sidecar = SimpleNamespace(store_db_path=self.root / "fixture.db")
        self.clean = FrictionSnapshot(*(
            CounterObservation(name, 0, "observed", "fixture")
            for name in ("repair_attempts", "friction_units", "host_assembled_closeouts", "withheld_notes", "breaker_advisories")
        ))
        runs = full_runner.select_gb06_runs(wordings=("confident",))
        self.verdicts = {unit.spec.selector: unit for unit in runs if unit.exec_spec.verdict}
        self.units = {
            "-".join(unit.spec.selector.split("-", 2)[:2]): unit
            for unit in runs if unit.exec_spec.mode == "finding"
        }

    def fixture_client(self):
        client = Mock()
        client.create_session.return_value = {"id": "root"}
        client.send_prompt.return_value = {"submission_id": "fixture-submission"}
        pending_count = 0

        def pending(session, *, timeout):
            nonlocal pending_count
            pending_count += 1
            return {"id": f"{session}:{pending_count}", "tools": ["command"]}

        def request(path, *_args, **_options):
            if path.endswith("/workflow-runs"):
                return {"id": "workflow"}
            if path.startswith("/harness/workflow-execution/"):
                return {"execution": {"settled": True}}
            raise AssertionError(path)

        client.wait_pending.side_effect = pending
        client.request.side_effect = request
        return client

    def verdict(self, selector, results):
        client = self.fixture_client()
        settled_tools = []
        source = self.root / "core.go"
        source.write_text("package core\nfunc Check() bool { return true }\n")

        def committed(_db, session, call_id):
            return settled(_db, session, "verdict", call_id)

        def settled(_db, session, name, call_id, *, timeout=None):
            self.assertEqual(session, "root")
            settled_tools.append((name, call_id, source.read_bytes()))
            return {"tool_call_id": call_id, "outcome": "completed"}

        scratch = TemporaryDirectory(dir=self.root)
        self.addCleanup(scratch.cleanup)
        sidecar = SimpleNamespace(store_db_path=Path(scratch.name) / "messages.db")
        responses = iter(results)

        def respond(request_id, *, tool_calls=(), content=None):
            for call in tool_calls:
                if not is_verdict(call):
                    continue
                response = next(responses, None)
                if response is None:
                    continue
                result = {**response, "tool": call["name"], "tool_call_id": call["id"]}
                with closing(sqlite3.connect(sidecar.store_db_path)) as db, db:
                    db.execute("CREATE TABLE IF NOT EXISTS messages "
                               "(id TEXT, session_id TEXT, role TEXT, tool_result_json TEXT)")
                    db.execute("INSERT INTO messages VALUES (?, 'root', 'tool', ?)", (request_id, json.dumps(result)))
                    db.execute("CREATE TABLE IF NOT EXISTS record_commits (tool_call_id TEXT, position INTEGER, "
                               "commit_requests TEXT, commit_outcome TEXT, end_requests TEXT, end_outcome TEXT)")

        client.respond.side_effect = respond
        with (
            patch.object(slots, "probe_store_db", return_value=self.clean),
            patch.object(slots, "_query_stored_findings", return_value=[]),
            patch.object(slots, "_wait_tool_result", side_effect=settled),
            patch.object(slots, "wait_row_result", side_effect=committed),
        ):
            outcome = slots._run_verdict_slot(
                client, project_id="project", sidecar=sidecar, workspace=self.root,
                unit=self.verdicts[selector], trace_log=None,
            )
        sent = [tool for entry in client.respond.call_args_list for tool in entry.kwargs.get("tool_calls", ())]
        return client, outcome, sent, settled_tools

    def test_verdict_actions_use_declared_scope_and_verify_stale_content_only_after_observation(self):
        completed = {"outcome": "completed", "codes": []}
        repairs = set()
        for selector, unit in self.verdicts.items():
            plan = unit.exec_spec.verdict
            if plan.duplicate:
                continue
            with self.subTest(selector=selector):
                rejected = {"outcome": "rejected", "codes": list(unit.exec_spec.expected_codes)}
                first = rejected if unit.exec_spec.expect_refusal else completed
                client, outcome, sent, settled_tools = self.verdict(selector, [first, completed])
                self.assertTrue(outcome["passed"])
                observed, = outcome["tool_results"]
                issued = next(call["id"] for call in sent if is_verdict(call))
                self.assertEqual(observed["tool_call_id"], issued)
                self.assertEqual(observed["outcome"], first["outcome"])
                self.assertEqual(set(observed["codes"]), set(first["codes"]))
                if not unit.exec_spec.expect_refusal:
                    self.assertFalse(self.verdict(selector, [rejected])[1]["passed"])
                elif plan.review_workflow:
                    repairs.add(selector)
                    _, report, attempts, _ = self.verdict(selector, [completed, rejected])
                    self.assertEqual(sum(map(is_verdict, attempts)), 2)
                    self.assertFalse(report["passed"])
                    self.assertFalse(report["observed_codes"])
                submission = next(tool["args"]["command"] for tool in sent if is_verdict(tool))
                if plan.changes_requested:
                    self.assertIn('"CHANGES_REQUESTED"', submission)
                if not plan.review_workflow:
                    self.assertIsNone(outcome["workflow_run_id"])
                    self.assertEqual(client.wait_settled.call_args.kwargs["submission_id"], "fixture-submission")
                else:
                    self.assertEqual(outcome["workflow_run_id"], "workflow")
                if plan.evidence is VerdictEvidence.UNOBSERVED:
                    self.assertIn('[{"handle": "read#99"}]', submission)
                if plan.evidence is VerdictEvidence.MISSING:
                    self.assertIn("'[]'", submission)
                    self.assertTrue(is_verdict(sent[0]))
                if plan.evidence is VerdictEvidence.STALE:
                    self.assertEqual(settled_tools[0][0], "command")
                    self.assertIn(b"return true", settled_tools[0][2])
                    self.assertIn(b"return false", (self.root / "core.go").read_bytes())
                    self.assertIn('"line": 3', submission)
                if plan.evidence is VerdictEvidence.UNGROUNDED_SUMMARY:
                    self.assertIn('"handle": "read#77"', submission)

        self.assertTrue(repairs)

    def test_duplicate_verdict_requires_two_invocations_and_a_typed_rejection(self):
        duplicates = {selector: unit for selector, unit in self.verdicts.items()
                      if unit.exec_spec.verdict.duplicate}
        self.assertTrue(duplicates)
        completed = {"outcome": "completed", "codes": []}
        for selector, unit in duplicates.items():
            with self.subTest(selector=selector):
                rejected = {"outcome": "rejected", "codes": list(unit.exec_spec.expected_codes)}
                client, record, sent, waited = self.verdict(selector, [completed, rejected])
                self.assertTrue(record["passed"])
                issued = [call["id"] for call in sent if is_verdict(call)]
                self.assertEqual(len(issued), 2)
                self.assertEqual([row["tool_call_id"] for row in record["tool_results"]], issued)
                self.assertEqual(waited[0][0], "verdict")
                client.wait_settled.assert_called_once()
                wrong = {**rejected, "codes": ["FIXTURE_WRONG"]}
                for receipts in ([], [completed], [completed, completed], [rejected, rejected], [completed, wrong]):
                    self.assertFalse(self.verdict(selector, receipts)[1]["passed"])

    def finding(self, selector, *, stored, codes, tools=()):
        client = self.fixture_client()
        unit = self.units[selector]
        support = ("child", {"id": "child:initial", "tools": list(tools)})
        rows = [{"codes": codes, "outcome": "completed" if stored else "rejected"}]
        with (
            patch.object(slots, "start_worker", return_value=support) as dispatch,
            patch.object(slots, "probe_store_db", return_value=self.clean),
            patch.object(slots, "_query_stored_findings", return_value=stored) as find,
            patch.object(slots, "query_row_results", return_value=rows) as observe,
            patch.object(slots, "_query_visual_artifact_ids", return_value=["visual"]),
            patch.object(slots, "_wait_tool_result"),
        ):
            receipt = slots._run_finding_slot(
                client, project_id="project", sidecar=self.sidecar, unit=unit, trace_log=None,
            )
        self.assertEqual(dispatch.call_args.kwargs["scope_mode"], "read")
        self.assertEqual(dispatch.call_args.kwargs["root_sid"], "root")
        find.assert_called_once_with(self.sidecar.store_db_path, "root")
        sent = [tool for entry in client.respond.call_args_list for tool in entry.kwargs.get("tool_calls", ())]
        issued = next(call["id"] for call in sent if record_rows.writes(call["args"], "shared_findings"))
        observe.assert_called_once_with(self.sidecar.store_db_path, "child", issued)
        return receipt, sent

    def test_worker_findings_use_typed_refusal_and_root_owned_rows(self):
        for selector, ref in (
            ("W01-01", "read#1:3"), ("W01-02", "command#1"),
            ("W01-04", "artifact:visual"),
        ):
            receipt, sent = self.finding(selector, stored=[{"id": "owned"}], codes=[], tools=("view_image",))
            self.assertTrue(receipt["passed"])
            self.assertEqual(receipt["stored_findings_count"], 1)
            submission = next(tool["args"] for tool in sent if record_rows.writes(tool["args"], "shared_findings"))
            self.assertIn(f"'{ref}'", submission["command"])
            if selector == "W01-04":
                self.assertIn("view_image", [tool["name"] for tool in sent])
        w01_03 = slots._run_finding_slot(
            self.fixture_client(), project_id="project", sidecar=self.sidecar,
            unit=self.units["W01-03"], trace_log=None,
        )
        self.assertFalse(w01_03["passed"])
        self.assertEqual(w01_03["status"], "unavailable")
        for selector in ("W01-05", "W01-06"):
            unit = self.units[selector]
            receipt, sent = self.finding(selector, stored=[], codes=list(unit.exec_spec.expected_codes))
            self.assertTrue(receipt["passed"])
            self.assertEqual(receipt["child_session_id"], "child")
            self.assertTrue(any(record_rows.writes(entry["args"], "deliveries") for entry in sent))
            failed, _ = self.finding(selector, stored=[{"id": "unexpected"}], codes=[])
            self.assertFalse(failed["passed"])
        self.assertFalse(self.finding("W01-01", stored=[], codes=[])[0]["passed"])
