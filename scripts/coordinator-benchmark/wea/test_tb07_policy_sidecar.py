"""Drive TB07's policy receipts with controlled product responses."""

from __future__ import annotations

import contextlib
import io
import json
import pathlib
import tempfile
import unittest
import urllib.error
from unittest.mock import Mock, patch

from wea import tb07_sidecar_runner as runner


class PolicyApplication:
    def __init__(self, *, omit_policy_rows: bool) -> None:
        self.omit_policy_rows = omit_policy_rows
        self.settings: dict = {}
        self.prompts: list[str] = []

    def ready(self) -> None:
        pass

    def close(self, *, cleanup: bool) -> None:
        pass

    def request(self, path: str, body: dict | None = None, *, method: str | None = None) -> dict:
        if path == "/v1/settings/approvals" and method == "PATCH":
            if body["approval_posture"] == "yolo":
                raise urllib.error.HTTPError(path, 400, "invalid posture", {}, None)
            self.settings = body
            return self.settings
        if path == "/v1/settings/approvals":
            return self.settings
        if path == "/v1/settings/approvals?project_id=proj-overlay-a03":
            return {"approval_posture": "strict"} if self.omit_policy_rows else {
                "approval_posture": "strict",
                "never_ask": False,
                "rules": [{"effect": "ask"}, {"effect": "deny"}],
            }
        if path == "/v1/approval-grants":
            return {} if self.omit_policy_rows else {"grants": []}
        if path.endswith("/prompts"):
            self.prompts.append(body["text"])
            return {}
        if path.endswith("/checkpoints?status=pending") or path == "/harness/llm/respond":
            return {}
        raise AssertionError(f"unexpected test request: {method} {path}")


class TestTB07PolicySidecar(unittest.TestCase):
    def test_empty_or_unknown_family_selection_is_refused_before_writing_receipts(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            out = pathlib.Path(directory) / "receipts"
            for selection, message in ((",", "at least one TB07 family"), ("A99", "A99"), ("A01,A99", "A99")):
                with self.subTest(selection=selection), self.assertRaisesRegex(ValueError, message):
                    runner.main(["--out-dir", str(out), "--families", selection])
                self.assertFalse(out.exists())

    def test_warm_batch_reports_only_the_typed_http_failure(self) -> None:
        body = io.BytesIO(json.dumps({
            "code": "invalid_request",
            "message": "private message",
            "details": {"field": "option_id", "value": "private option"},
        }).encode())
        error = urllib.error.HTTPError(
            "http://127.0.0.1/v1/sessions/private-session/checkpoints/private-checkpoint?token=private-token",
            400, "private reason", {}, body,
        )
        with tempfile.TemporaryDirectory() as directory:
            with (
                patch.object(runner, "collect_provenance", return_value={"product_source": {"verified": True}}),
                patch.object(runner, "_run_warmed_slots", side_effect=error),
            ):
                summary = runner.run_tb07_sidecar_batch(directory, families={"A02"})
            self.assertEqual(summary["failed"], 12)
            want = ["warmed_batch:http_400:resolve_checkpoint:invalid_request:field=option_id"]
            for result in summary["failed_slots"]:
                self.assertEqual(result["failure_reasons"], want)
        self.assertTrue(body.closed)

    def test_warm_http_diagnostic_discards_unknown_body_values(self) -> None:
        for code, field, expected in (
            ("private_value", "option_id", "warmed_batch:http_400:other"),
            ("invalid_request", "private_field", "warmed_batch:http_400:other:invalid_request"),
        ):
            with self.subTest(code=code, field=field):
                error = urllib.error.HTTPError(
                    "http://127.0.0.1/private-route", 400, "private reason", {},
                    io.BytesIO(json.dumps({"code": code, "details": {"field": field}}).encode()),
                )
                self.assertEqual(runner.warm_batch_failure(error), expected)

    def test_policy_receipts_fail_when_the_server_omits_required_evidence(self) -> None:
        for omit_policy_rows in (False, True):
            with self.subTest(omit_policy_rows=omit_policy_rows), tempfile.TemporaryDirectory() as directory:
                out = pathlib.Path(directory)
                app = PolicyApplication(omit_policy_rows=omit_policy_rows)

                def command(_app, session, tool, args, *, action, rung="once"):
                    self.assertIs(_app, app)
                    self.assertEqual(tool, "command")
                    if args["command"] == "echo proj-ask-1":
                        self.assertEqual((session, action, rung), ("proj-overlay-a03", "approve", "once"))
                        return {"checkpoint": {"asked": True}, "result": {"outcome": "completed"}}
                    self.assertIsNone(action)
                    return {"checkpoint": {"asked": False}, "result": {
                        "outcome": "rejected",
                        "rejection": {"code": "APPROVAL_RULE_DENIED"},
                    }}

                with contextlib.ExitStack() as stack:
                    stack.enter_context(patch.object(runner, "_create_application", return_value=app))
                    stack.enter_context(patch.object(runner, "_init_git_repo"))
                    stack.enter_context(patch.object(runner, "_open_session", side_effect=lambda _, project: (project.name, project.name, {})))
                    stack.enter_context(patch.object(runner, "_close_session_turn"))
                    stack.enter_context(patch.object(runner, "_wait_pending_bounded", return_value={"id": "prose-request"}))
                    stack.enter_context(patch.object(runner, "_call_with_checkpoint_inspect", side_effect=command))
                    stack.enter_context(patch.object(runner, "RecordingHTTPFixture", side_effect=lambda **_: contextlib.nullcontext(object())))
                    stack.enter_context(patch.object(runner, "collect_provenance", return_value={"product_source": {"verified": True}}))
                    summary = runner.run_tb07_sidecar_batch(out, families={"A03"})

                self.assertEqual(summary["scheduled_slots"], 14)
                self.assertEqual(summary["completed_slots"], 14)
                self.assertIn("Project overlay policy checks.", app.prompts)
                self.assertEqual({slot["slot_id"] for slot in summary["failed_slots"]}, {
                    "A03-09-project-policy-allow-refused",
                    "A03-10-project-policy-never-ask-refused",
                    "A03-11-project-policy-grants-refused",
                } if omit_policy_rows else set())

    def test_progress_setup_requires_a_completed_structured_update(self) -> None:
        app = Mock()
        with patch.object(runner, "_send_tool_call", return_value=("id", {"outcome": "completed"}, {})) as send:
            runner._initialize_progress(app, "session", "Prepare approval test")
            send.assert_called_once_with(app, "session", "update_progress", {"replace": [{"label": "Prepare approval test"}]})
            send.return_value = ("id", {"outcome": "rejected", "rejection": {"code": "TOOL_ARGS_INVALID"}}, {})
            with self.assertRaisesRegex(RuntimeError, "TOOL_ARGS_INVALID"):
                runner._initialize_progress(app, "session", "Prepare approval test")

    def test_tool_approval_payload_path_rungs_cases(self) -> None:
        # Non-path plans omit path_rungs.
        for plan in (None, {}, {"path_subjects": []}):
            payload = runner.build_tool_approval_payload(plan, "opt-1")
            self.assertEqual(payload, {"kind": "tool_approval", "action": "approve", "option_id": "opt-1"})
            self.assertNotIn("path_rungs", payload)

        # Exact (single) path subject selects narrowest rung 0.
        single = runner.build_tool_approval_payload(
            {"path_subjects": [{"path": "/tmp/out.txt", "access": "write", "rungs": ["/tmp/out.txt"]}]},
            "opt-single",
        )
        self.assertEqual(
            single,
            {"kind": "tool_approval", "action": "approve", "option_id": "opt-single", "path_rungs": [0]},
        )

        # Multiple path subjects select rung 0 per subject in order.
        multi = runner.build_tool_approval_payload(
            {"path_subjects": [{"path": "/tmp/a.txt"}, {"path": "/tmp/b.txt"}, {"path": "/tmp/c.txt"}]},
            "opt-multi",
        )
        self.assertEqual(
            multi,
            {"kind": "tool_approval", "action": "approve", "option_id": "opt-multi", "path_rungs": [0, 0, 0]},
        )

    def test_stale_approval_replay_keeps_minimal_payload_and_decodes_errors(self) -> None:
        app = Mock()
        app.request.return_value = {"status": "approved"}
        status, body = runner._try_stale_approval(app, "sess-1", "cp-1", "opt-stale")
        self.assertEqual((status, body), (200, {"status": "approved"}))
        app.request.assert_called_once_with(
            "/v1/sessions/sess-1/checkpoints/cp-1",
            {"kind": "tool_approval", "action": "approve", "option_id": "opt-stale"},
        )

        app.request.side_effect = urllib.error.HTTPError(
            "http://127.0.0.1/v1/sessions/sess-1/checkpoints/cp-1",
            409, "Conflict", {}, io.BytesIO(json.dumps({"code": "checkpoint_not_pending"}).encode()),
        )
        status, body = runner._try_stale_approval(app, "sess-1", "cp-1", "opt-stale")
        self.assertEqual((status, body), (409, {"code": "checkpoint_not_pending"}))

        app.request.side_effect = urllib.error.HTTPError(
            "http://127.0.0.1/v1/sessions/sess-1/checkpoints/cp-1",
            500, "Server Error", {}, io.BytesIO(b"plain-error"),
        )
        status, body = runner._try_stale_approval(app, "sess-1", "cp-1", "opt-stale")
        self.assertEqual((status, body), (500, "plain-error"))
