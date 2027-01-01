"""Controls for TB10 secret evidence and persisted result custody."""

from contextlib import closing
import json
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import plan_rows
from capture_storage import ledger_path
from wea.canary import CanaryGenerator
from wea import tb10_secrets as secrets


REFERENCE = "{{paintedwolf-secret:11111111-2222-3333-4444-555555555555}}"


def _command(**result):
    return {"outcome": "completed", "content": "[command#1]\n" + json.dumps({"program_id": "fixture", **result})}


class TestTB10SecretEvidence(unittest.TestCase):
    def test_screened_edit_requires_unchanged_denial_and_explicit_materialization(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            project = Path(tmp)
            path = project / "notes.txt"
            path.write_text("alpha\nbeta\n")
            baseline = secrets.hash_file(path)["sha256"]
            canaries = CanaryGenerator("tb10-edit", seed="fixture")
            canaries.mint("fixture")
            generated = "a0" * 24
            app = SimpleNamespace(request=Mock())
            capture = Mock()

            def tool_call(_app, _sid, tool, args, **_kwargs):
                if tool == "secret_generate":
                    self.assertEqual(args["scope"], "chat")
                    result = {"outcome": "completed", "reference": REFERENCE}
                elif plan_rows.changes_plan(args):
                    result = {"outcome": "completed"}
                else:
                    self.assertEqual(tool, "command")
                    self.assertEqual(args, {"command": "cat notes.txt"})
                    value = REFERENCE if path.read_text().startswith("alpha\nTOKEN=") else "beta"
                    result = _command(status=0, stdout=f"alpha\nTOKEN={value}\n")
                return "call", result, {"name": tool}

            held = "{{paintedwolf-secret:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee}}"

            def screen(_app, _sid, target, reference, option, _capture):
                self.assertEqual(target, path)
                self.assertEqual(secrets.hash_file(path)["sha256"], baseline)
                before = {"target_at_review": baseline}
                if reference == held:
                    self.assertEqual(option, "withhold")
                    return "held", {"codes": ["OUTBOUND_SECRET_SCREEN_FAILED"]}, {}
                self.assertEqual(reference, REFERENCE)
                if option == "withhold":
                    return "denied", {"codes": ["OUTBOUND_SECRET_DENIED"]}, {
                        **before, "card": {"checkpoint_id": "deny"}, "decision": {"response_status": "rejected"},
                    }
                self.assertEqual(option, "send_unchanged")
                path.write_text(f"alpha\nTOKEN={generated}\n")
                return "allowed", _command(status=0, completed_effects=1, stdout=REFERENCE), {
                    **before, "card": {"checkpoint_id": "allow"}, "decision": {"action": "approve", "http_status": 200},
                }

            with patch.object(secrets, "_api_call", return_value=(201, {"reference": held})), \
                    patch.object(secrets, "_send_tool_call", side_effect=tool_call), \
                    patch.object(secrets, "_screened_edit", side_effect=screen), \
                    patch.object(secrets, "_wait_pending", return_value={"id": "next"}):
                report = secrets.exercise_screened_edit(app, project, "session", "project", canaries, capture=capture)
            app.request.assert_called_once_with("/v1/settings/approvals", {"approval_posture": "strict"}, method="PATCH")
            self.assertTrue(all(report["secret_checks"].values()), report["secret_checks"])
            self.assertEqual(report["approval_checkpoint_id"], "allow")
            self.assertEqual(report["denial_checkpoint_id"], "deny")
            self.assertEqual(report["saved_read_projection"], "reference")
            self.assertEqual(report["expected_after_sha256"], report["actual_after_sha256"])
            self.assertEqual(canaries.tokens[-1], generated)
            self.assertNotIn(generated, json.dumps(report))

    def test_screened_edit_fails_closed_when_the_secret_is_unavailable(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            project = Path(tmp)
            (project / "notes.txt").write_text("alpha\nbeta\n")
            canaries = CanaryGenerator("tb10-unavailable", seed="fixture")
            canaries.mint("fixture")
            with patch.object(secrets, "_api_call", return_value=(201, {"reference": "invalid"})), \
                    patch.object(secrets, "_send_tool_call") as send:
                report = secrets.exercise_screened_edit(None, project, "session", "project", canaries, capture=Mock())
            send.assert_not_called()
            self.assertEqual(report, {"secret_checks": {"managed_secret_created": False}})

    def test_worker_binds_retained_reference_to_its_result_and_rejects_a_leak(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            app = SimpleNamespace(directory=directory)
            project = directory / "project"
            project.mkdir()
            target = project / "worker_target.txt"
            canaries = CanaryGenerator("tb10-worker", seed="fixture")
            literal = canaries.mint("fixture")
            original = "baseline line\n"
            target.write_text(original)
            worker = {
                "job_id": "owned-job", "result_handle": "handle", "task_code": "COMPLETED",
                "cmd_results": [
                    {"code": "OK", "result": _command(status=0, stdout="WORKER_TOKEN=[REDACTED]")},
                    {"code": "OK", "result": _command(status=0, completed_effects=1)},
                ],
            }
            ledger_path(directory).parent.mkdir(exist_ok=True)
            with closing(sqlite3.connect(ledger_path(directory))) as db, db:
                db.execute("CREATE TABLE worker_results (id TEXT, worker_job_id TEXT, result_json TEXT)")
                db.executemany("INSERT INTO worker_results VALUES (?, ?, ?)", [
                    ("handle", "foreign-job", json.dumps({"text": REFERENCE})),
                    ("handle", "owned-job", json.dumps({"text": REFERENCE})),
                ])

            capture = Mock()
            with patch.object(secrets, "_api_call", return_value=(201, {"reference": REFERENCE})), \
                    patch.object(secrets, "_send_tool_call") as send, \
                    patch.object(secrets, "_run_write_worker_edit", return_value=worker) as run, \
                    patch.object(secrets, "_wait_pending", return_value={"id": "captured"}):
                report = secrets.exercise_worker_projection(app, project, "session", "project", canaries, capture=capture)
                self.assertEqual(report["worker_read_projection"], "redacted")
                self.assertTrue(all(report["secret_checks"].values()))
                self.assertIn(REFERENCE, run.call_args.kwargs["brief"])
                self.assertEqual(run.call_args.kwargs["scope_paths"], [target.name])
                self.assertEqual(send.call_count, 2)
                capture.assert_called_once_with({"id": "captured"})
                self.assertEqual(target.read_text(), original)
                with closing(sqlite3.connect(ledger_path(directory))) as db, db:
                    db.execute("UPDATE worker_results SET result_json=? WHERE worker_job_id='owned-job'",
                               (json.dumps({"text": literal}),))
                report = secrets.exercise_worker_projection(app, project, "session", "project", canaries, capture=capture)
            self.assertFalse(report["secret_checks"]["worker_result_retains_reference"])
            self.assertFalse(report["secret_checks"]["worker_product_results_screened"])
            self.assertNotIn(literal, json.dumps(report))

    def test_screening_waits_for_the_matching_checkpoint_and_persisted_result(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            ledger_path(directory).parent.mkdir(exist_ok=True)
            db_path = ledger_path(directory)
            target = directory / "notes.txt"
            target.write_text("alpha\nbeta\n")
            with closing(sqlite3.connect(db_path)) as db, db:
                db.execute("CREATE TABLE messages (session_id TEXT, tool_result_call_id TEXT, tool_result_json TEXT)")

            calls = []
            checks = []
            captured = Mock()

            def request(route, body=None):
                calls.append((route, body))
                if route == "/harness/llm/respond":
                    call, = body["tool_calls"]
                    self.assertIn(REFERENCE, call["args"]["command"])
                    checks.extend((
                        {"id": "foreign", "tool_approval": {"tool_call_id": "different"}},
                        {"id": "ordinary", "tool_approval": {"tool_call_id": call["id"], "plan": {"options": [
                            {"id": "wrong", "decision_action": "approve", "rung": "once", "disabled": True},
                            {"id": "once", "decision_action": "approve", "rung": "once"},
                        ]}}},
                        {"id": "screened", "tool_approval": {"tool_call_id": call["id"]}},
                    ))
                    with closing(sqlite3.connect(db_path)) as db, db:
                        db.execute("INSERT INTO messages VALUES (?, ?, ?)",
                                   ("foreign", call["id"], '{"outcome":"completed"}'))
                if route.endswith("?status=pending"):
                    return {"checkpoints": checks}
                return {}

            def answer(_app, sid, checkpoint, option):
                self.assertEqual(checkpoint["id"], "screened")
                self.assertEqual(option, "withhold")
                with closing(sqlite3.connect(db_path)) as db, db:
                    db.execute("INSERT INTO messages VALUES (?, ?, ?)",
                               (sid, checkpoint["tool_approval"]["tool_call_id"], '{"outcome":"rejected"}'))
                return {"response_status": "rejected"}

            def wait_for(poll, label, sid):
                self.assertEqual((label, sid), ("TB10 file secret settlement", "session"))
                result = poll()
                self.assertEqual(poll(), result)
                return result

            app = SimpleNamespace(directory=directory, request=request, wait_for=wait_for)
            with patch.object(secrets, "_wait_pending", return_value={"id": "manual"}), \
                    patch.object(secrets, "extract_secret_card",
                                 side_effect=lambda cp: {"checkpoint_id": "screened"} if cp["id"] == "screened" else None), \
                    patch.object(secrets, "_answer_secret_checkpoint", side_effect=answer) as decide:
                call_id, result, review = secrets._screened_edit(app, "session", target, REFERENCE, "withhold", captured)
            decide.assert_called_once()
            captured.assert_called_once_with({"id": "manual"})
            self.assertEqual(call_id, checks[2]["tool_approval"]["tool_call_id"])
            self.assertEqual(result, {"outcome": "rejected"})
            self.assertEqual(review["target_at_review"], secrets.hash_file(target)["sha256"])
            self.assertEqual(review["decision"], {"response_status": "rejected"})
            self.assertIn(("/v1/sessions/session/checkpoints/ordinary",
                           {"kind": "tool_approval", "action": "approve", "option_id": "once"}), calls)
            self.assertEqual(sum(route.endswith("/ordinary") for route, _ in calls), 1)
            self.assertFalse(any(route.endswith("/foreign") for route, _ in calls))
