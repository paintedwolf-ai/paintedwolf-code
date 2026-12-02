from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from grounding.delivery_log import DeliveryLog, DeliveryRecord
from grounding.friction_probe import probe_store_db

from . import full_runner, slots_repair
from .session_capture import DynamicSessionCapture


class MidturnReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.context = SimpleNamespace(workspace=self.root, trace_friction=True)
        self.friction = probe_store_db(self.root / "empty.db", "root")
        self.handle_refusal = "MID_TURN_NOTE_HANDLE_UNGROUND"

    def delivery(self, index):
        return DeliveryRecord(
            tool="command", arguments={}, raw_bytes=b"fixture", delivered_ranges=(), delivery_tags=(),
            line_numbered=False, printed_other_numbers=False, session_id="root", worker_leg="", round_id="turn",
            intent_window="intent", source_revision="", handle=f"read#{index}", kind="read",
            path=f"fixture{index}.go", url="", artifact_id="", call_id=f"call-{index}", fixture_provenance="host",
        )

    def receipt(self, *, delivered=(), notes=0, codes=(), units=0, grounding=None, requests=(), refusal_codes=()):
        return DynamicSessionCapture(
            session_id="root", raw_pending_requests=list(requests), scripted_responses=[],
            delivered_tool_messages=[], delivery_log=DeliveryLog(tuple(self.delivery(i) for i in delivered)),
            product_records=(), product_closeouts=({"grounding": grounding or {}},),
            agent_notes=[{"id": f"note-{i}", "kind": "agent_note"} for i in range(notes)],
            user_visible_messages=[], completion_reports=[], typed_codes=list(refusal_codes), mid_turn_codes=list(codes),
            d10_before=self.friction, d10_after=self.friction, d10_delta={"friction_units": units},
        )

    def lookup(self, prefix):
        name = next(name for name in full_runner.SIDECAR_SLOT_HANDLERS if name.startswith(prefix + "-"))
        return full_runner.SIDECAR_SLOT_HANDLERS[name], full_runner.SLOTS_BY_SELECTOR[name]

    def drive_slot(self, prefix, receipt, expected_failures=()):
        handler, plan = self.lookup(prefix)
        with patch.object(slots_repair, "_drive_dynamic_session", return_value=receipt):
            outcome = handler(self.context, plan, "confident")
        self.assertEqual(outcome.passed, not expected_failures)
        self.assertEqual(set(outcome.failure_reasons), set(expected_failures))

    def test_withholding_never_stops_the_paired_tools_or_promotes_a_refusal_code(self):
        grounded = self.receipt(delivered=(1, 2), notes=1)
        blocked = self.receipt(delivered=(1, 2), codes=(self.handle_refusal,), units=1)
        unbacked = self.receipt(delivered=(1,), notes=1, units=1)
        self.drive_slot("S06-01", grounded)
        self.drive_slot("S06-01", self.receipt(delivered=(2,)), ("note_published",))
        self.drive_slot("S06-02", blocked)
        self.drive_slot("S06-02", unbacked, ("note_withheld", "typed_midturn_code", "tools_still_ran"))
        self.drive_slot("S06-03", blocked)
        self.drive_slot("S06-04", grounded)
        self.drive_slot("S06-05", grounded)
        self.drive_slot("S06-06", blocked)
        self.drive_slot("S06-06", grounded, ("source_change_line_note_withheld", "typed_midturn_code"))
        self.drive_slot("S06-08", self.receipt(delivered=(1, 2), notes=2), ("single_agent_note_persisted",))
        self.drive_slot("S06-09", blocked)

    def test_batch_receipts_distinguish_nonhandle_withhold_from_friction_and_owned_followup(self):
        both = self.receipt(delivered=(1, 2, 3), notes=1, codes=(self.handle_refusal,), units=1)
        missing = self.receipt(delivered=(1, 2), notes=1, codes=(self.handle_refusal,), units=2)
        self.drive_slot("S06-10", both)
        self.drive_slot("S06-10", missing, ("published_batch_tool_ran",))
        nonhandle = self.receipt(delivered=(2,), codes=("MID_TURN_NOTE_UNGROUNDED",))
        self.drive_slot("S06-11", nonhandle)
        self.drive_slot("S06-11", self.receipt(delivered=(2,), codes=(self.handle_refusal,), units=1),
                        ("typed_non_handle_code", "zero_friction_for_non_handle"))
        self.drive_slot("S06-12", both)
        self.drive_slot("S06-12", missing, ("all_tools_ran", "exact_one_friction_unit"))
        self.drive_slot("S06-13", both)
        self.drive_slot("S06-13", missing, ("pending_tool_still_executed", "exact_one_friction_unit"))

    def test_other_chat_and_unobserved_workspace_paths_require_refusal_before_repair(self):
        typed = {"traced": True, "cited_evidence": [{"handle": "read#1", "path": "service.go"}]}
        record = self.receipt(delivered=(1,), units=1, grounding=typed, requests=({}, {}, {}),
                              refusal_codes=("INVEST_HANDLE_NOT_OBSERVED",))
        self.drive_slot("S07-01", self.receipt(delivered=(1,), grounding=typed))
        self.drive_slot("S07-03", record)
        self.drive_slot("S07-04", record)
        bad = self.receipt(
            grounding={"traced": True, "cited_evidence": [{"handle": "read#2", "path": "unread.go"}]},
        )
        self.drive_slot("S07-03", bad,
                        ("cross_chat_refused", "read2_not_grounded", "repaired_with_read1", "friction_charged"))
        self.drive_slot("S07-04", bad,
                        ("unobserved_file_refused", "unread_not_grounded", "repaired_with_read1", "friction_charged"))

    def test_worker_scope_consumes_the_typed_child_and_preserves_its_grounding_receipt(self):
        client = Mock()
        client.send_prompt.return_value = {"submission_id": "operation"}
        client.wait_pending.side_effect = [
            {"id": "load", "tools": ["request_tools"]}, {"id": "progress", "tools": ["update_progress"]},
            {"id": "dispatch", "tools": ["task"]}, {"id": "child-report"},
            {"id": "resume", "messages": []}, {"id": "closeout"},
        ]
        client.request.side_effect = [
            {"pending": True, "session_id": "child", "id": "child-read"}, {"status": "idle"},
        ]
        ctx = SimpleNamespace(
            client=client, new_session=lambda: "root", sidecar=SimpleNamespace(store_db_path=self.root / "missing.db"),
            trace_log=None, trace_friction=False, poll_timeout=3, known_sessions={"root"},
        )
        grounded = {
            "traced": True, "cited_evidence": [{"handle": "child:read#1", "path": "service.go", "line": 3}],
        }
        runner, spec = self.lookup("S07-02")
        with patch.object(slots_repair, "extract_product_observations", return_value=((), ({"grounding": grounded},))):
            outcome = runner(ctx, spec, "confident")
        self.assertTrue(outcome.passed)
        self.assertEqual(ctx.known_sessions, {"root", "child"})
        self.assertEqual(outcome.summary["cited_evidence"], grounded["cited_evidence"])
        self.assertEqual(outcome.summary["extra"]["child_session_id"], "child")
        tools = {
            entry.args[0]: entry.kwargs["tool_calls"][0]
            for entry in client.respond.call_args_list if "tool_calls" in entry.kwargs
        }
        self.assertEqual(tools["load"]["name"], "request_tools")
        self.assertEqual(tools["dispatch"]["args"]["scope"], {"mode": "read", "paths": ["service.go"]})
        self.assertEqual(tools["child-report"]["name"], "complete_leg")
        self.assertEqual(tools["child-report"]["args"]["findings"][0]["evidence"], "read#1")
        self.assertEqual(client.respond.call_args_list[-1].args[0], "closeout")
