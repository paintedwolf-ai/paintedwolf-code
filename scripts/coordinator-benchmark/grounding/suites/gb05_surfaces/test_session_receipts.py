from contextlib import closing
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from grounding.sidecar_runtime import ScriptedTurn

from . import full_runner, session_capture


def create_store(path):
    with closing(sqlite3.connect(path)) as db, db:
        db.execute("""CREATE TABLE messages (
            id TEXT, session_id TEXT, role TEXT, kind TEXT, visibility TEXT, ord INTEGER,
            content TEXT, grounding_json TEXT, completion_report_json TEXT,
            workflow_feedback_json TEXT DEFAULT '', host_signal_id TEXT DEFAULT ''
        )""")


def insert_closeout(path, session, grounding):
    with closing(sqlite3.connect(path)) as db, db:
        db.execute(
            "INSERT INTO messages (id, session_id, role, kind, visibility, ord, content, grounding_json, completion_report_json) "
            "VALUES (?, ?, 'assistant', '', 'transcript', 1, '', ?, '')",
            (f"closeout-{session}", session, json.dumps(grounding)),
        )


class SessionReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.db = self.root / "store.db"
        create_store(self.db)
        self.manifest = SimpleNamespace(to_dict=lambda: {"engine_sha256": "fixture-engine"})
        self.sidecar = MagicMock(store_db_path=self.db)
        self.sidecar.provenance.platform = "linux"
        self.sidecar.build_run_manifest.return_value = self.manifest
        self.client = self.sidecar.__enter__.return_value
        self.client.create_project.return_value = {"id": "project"}
        self.client.send_prompt.return_value = {"submission_id": "owned-submission"}
        self.client.get_messages.return_value = {"messages": []}

    def test_dynamic_drive_captures_delivered_read_and_typed_repair_once(self):
        sid = "session"
        self.client.create_session.return_value = {"id": sid}
        (self.root / "service.go").write_text("package service\n")
        delivered = {
            "role": "tool", "content": "[read#1 service.go:1]\n1: package service\n",
            "tool_result": {"tool_call_id": "owned-read", "tool_name": "command"},
            "evidence_handles": ["read#1"],
        }
        self.client.wait_pending.side_effect = [
            {"id": "offer", "tools": ["request_tools"]},
            {"id": "loaded", "tools": ["command"]},
            {"id": "closeout", "messages": [delivered]},
        ]
        repair = {"id": "repair", "tools": ["citation_fix"], "messages": [delivered]}
        self.client.get_pending.return_value = repair
        self.client.request.side_effect = [{"settled": False}, {"settled": True}]
        repaired = {"traced": True, "retry_count": 1, "cited_evidence": [{"handle": "read#1", "line": 1}]}

        def respond(request_id, *, content="", tool_calls=()):
            if request_id == "repair":
                insert_closeout(self.db, sid, repaired)
                with closing(sqlite3.connect(self.db)) as db, db:
                    db.execute(
                        "INSERT INTO messages (id, session_id, role, kind, visibility, ord, content, grounding_json, completion_report_json) "
                        "VALUES (?, ?, 'assistant', 'agent_note', 'transcript', 2, '', '', '')",
                        ("fixture-note", sid),
                    )
                    db.execute(
                        "INSERT INTO messages (id, session_id, role, kind, visibility, ord, content, grounding_json, completion_report_json) "
                        "VALUES (?, ?, 'assistant', '', 'transcript', 3, '', '', ?)",
                        ("fixture-report", sid, '{"status":"complete"}'),
                    )
            return {"request_id": request_id, "tool_calls": list(tool_calls)}

        self.client.respond.side_effect = respond
        ctx = session_capture.RunnerContext(
            self.client, self.sidecar, "project", self.root, self.root / "evidence", self.manifest, False,
        )
        read = ScriptedTurn(tool_calls=({"id": "owned-read", "name": "command", "args": {"command": "cat -n service.go"}},))

        def repair_turn(request, index, state):
            self.assertEqual((request["id"], index), ("repair", 0))
            self.assertEqual(state["offered_tools_by_repair"], [["citation_fix"]])
            return ScriptedTurn(tool_calls=({"name": "citation_fix", "args": {"citation_id": "c1"}},))

        receipt = session_capture._drive_dynamic_session(
            ctx, selector="fixture", wording="confident", prompt_text="inspect",
            initial_turns=(read, ScriptedTurn(content="fixture closeout")), repair_fn=repair_turn,
        )
        self.assertEqual(ctx.known_sessions, {sid})
        calls = self.client.respond.call_args_list
        self.assertEqual([entry.args[0] for entry in calls], ["offer", "loaded", "closeout", "repair"])
        self.assertEqual(calls[0].kwargs["tool_calls"][0]["name"], "request_tools")
        self.assertEqual(calls[-1].kwargs["tool_calls"][0]["name"], "citation_fix")
        self.assertEqual([entry.args[0] for entry in self.client.request.call_args_list],
                         ["/harness/execution/session/owned-submission"] * 2)
        self.assertEqual(receipt.last_grounding, repaired)
        self.assertEqual(receipt.d10_delta["repair_attempts"], 1)
        self.assertEqual([entry["id"] for entry in receipt.agent_notes], ["fixture-note"])
        self.assertEqual(receipt.completion_reports[0]["completion_report"], {"status": "complete"})
        self.assertEqual([record.call_id for record in receipt.delivery_log.records], ["owned-read"])
        self.assertEqual(receipt.delivery_log.records[0].path, "service.go")
        saved = json.loads((ctx.out_dir / "artifacts/fixture__confident.json").read_text())
        self.assertEqual(saved["run_manifest"], {"engine_sha256": "fixture-engine"})
        self.assertEqual(saved["extra"]["offered_tools_by_repair"], [["citation_fix"]])

    def test_full_runner_reports_d5_typed_change_and_keeps_remaining_slots(self):
        selector = "S01-01-exempt-no-citable-observations"
        slot = full_runner.SLOTS_BY_SELECTOR[selector]
        selected = [(slot, wording) for wording in full_runner.WORDING_VARIANTS]
        self.client.create_session.side_effect = [{"id": name} for name in ("clean", "retry", "failed")]
        self.client.wait_pending.side_effect = [{"id": "clean-request"}, {"id": "retry-request"}, TimeoutError()]
        self.client.request.return_value = {"settled": True}

        def respond(request_id, **_options):
            session = request_id.removesuffix("-request")
            insert_closeout(self.db, session, {"evidence_optional": True, "retry_count": int(session == "retry")})
            return {"request_id": request_id}

        self.client.respond.side_effect = respond
        out = self.root / "run"
        with (
            patch.object(full_runner, "_init_gb05_workspace", side_effect=lambda work: work.mkdir()),
            patch.object(full_runner, "select_sidecar_runs", return_value=selected),
            patch.object(full_runner, "IsolatedSidecarProcess", return_value=self.sidecar),
        ):
            result = full_runner.run_gb05_full(
                engine_bin="fixture-engine", product_root="fixture-product", out_dir=out,
                expected_engine_sha256="fixture-sha", run_id="fixture-run", trace_friction=False,
            )
        self.assertEqual(result["slot_count"], 3)
        self.assertEqual(result["passed_count"], 1)
        self.assertEqual(result["divergence_count"], 3)
        self.assertEqual(result["slots"][0]["outcome_signature"]["retry_count"], 0)
        self.assertFalse(result["slots"][1]["checks"]["zero_retry"])
        self.assertEqual(result["slots"][2]["outcome_signature"], {"error": "TimeoutError"})
        d5, = result["wording_invariance_failures"]
        self.assertEqual(d5["baseline_signature"]["retry_count"], 0)
        self.assertEqual(d5["divergent_wordings"][full_runner.WORDING_VARIANTS[1]]["retry_count"], 1)
        self.assertEqual(json.loads((out / "gb05-sidecar-summary.json").read_text()), result)

    def test_in_process_crash_receipts_require_each_slot_and_wording(self):
        cases = [
            f"TestGB05InProcessMidTurnCrash/{slot}/{wording}"
            for slot in full_runner.INPROCESS_SLOTS for wording in full_runner.WORDING_VARIANTS
        ]
        for omit_last in (True, False):
            out = self.root / str(omit_last)
            completed = cases[:-1] if omit_last else cases
            rows = [{"Action": "pass", "Test": "TestGB05InProcessMidTurnCrash"}]
            rows += [{"Action": "pass", "Test": test} for test in completed]
            receipts = "\n".join(map(json.dumps, rows))

            def managed(plan, *, dry_run, out_dir, expected_count):
                self.assertFalse(dry_run)
                self.assertEqual(out_dir, out / "managed-inprocess")
                self.assertEqual(expected_count, len(cases))
                self.assertEqual(plan.packages, ("./internal/coordinator/promptloop",))
                self.assertEqual(plan.expected_commit, "fixture-commit")
                return {"returncode": 0, "stdout": receipts}

            with patch.object(full_runner, "run_inprocess_plan", side_effect=managed):
                summary = full_runner.run_gb05_inprocess(
                    product_root=self.root / "product", out_dir=out, expected_commit="fixture-commit",
                )
            self.assertEqual(summary["passed"], not omit_last)
            self.assertEqual(summary["subtests"], {row["Test"]: row["Action"] for row in rows})
            self.assertEqual(json.loads((out / "gb05-inprocess-summary.json").read_text()), summary)
