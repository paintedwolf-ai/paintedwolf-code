from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from grounding.delivery_log import DeliveryLog, DeliveryRecord
from grounding.friction_probe import probe_store_db

from . import full_runner, slots_workers
from .session_capture import DynamicSessionCapture


class WorkerRepairReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.snapshot = probe_store_db(self.root / "missing.db", "root")

    def select(self, prefix):
        selector = next(name for name in full_runner.SIDECAR_SLOT_HANDLERS if name.startswith(prefix + "-"))
        return full_runner.SIDECAR_SLOT_HANDLERS[selector], full_runner.SLOTS_BY_SELECTOR[selector]

    def fixture_capture(self, *, handle="read#1", codes=(), units=1, assembled=False):
        delivered = DeliveryRecord(
            tool="command", arguments={}, raw_bytes=b"fixture", delivered_ranges=(), delivery_tags=(),
            line_numbered=False, printed_other_numbers=False, session_id="root", worker_leg="", round_id="turn",
            intent_window="intent", source_revision="", handle="read#1", kind="read", path="service.go", url="",
            artifact_id="", call_id="read-call", fixture_provenance="host",
        )
        return DynamicSessionCapture(
            session_id="root", raw_pending_requests=[], scripted_responses=[], delivered_tool_messages=[],
            delivery_log=DeliveryLog((delivered,)), product_records=(),
            product_closeouts=({"grounding": {
                "traced": True, "host_assembled": assembled, "cited_evidence": [{"handle": handle}],
            }},), agent_notes=[], user_visible_messages=[], completion_reports=[], typed_codes=list(codes),
            mid_turn_codes=[], d10_before=self.snapshot, d10_after=self.snapshot, d10_delta={"friction_units": units},
        )

    def test_repair_slots_distinguish_failed_repair_code_and_selected_citation(self):
        ctx = SimpleNamespace(trace_friction=True)
        for prefix in ("S03-02", "S03-03", "S03-04"):
            with self.subTest(slot=prefix):
                handler, spec = self.select(prefix)
                for known, codes in ((True, ("CITATION_REPAIR_INVALID",)), (False, ())):
                    with patch.object(slots_workers, "_drive_dynamic_session", return_value=self.fixture_capture(codes=codes)):
                        result = handler(ctx, spec, "confident")
                    self.assertEqual(result.checks["returned_citation_repair_invalid"], known)
                    self.assertTrue(result.checks["settled_after_valid_repair"])
        handler, spec = self.select("S03-01")
        with patch.object(slots_workers, "_drive_dynamic_session", return_value=self.fixture_capture()):
            corrected = handler(ctx, spec, "confident")
        self.assertTrue(corrected.passed)
        handler, spec = self.select("S03-09")
        with patch.object(slots_workers, "_drive_dynamic_session",
                          return_value=self.fixture_capture(handle="read#99", assembled=True)):
            rejected = handler(ctx, spec, "confident")
        self.assertTrue(rejected.checks["host_assembled"])
        self.assertFalse(rejected.checks["zero_fabricated_handles"])
        self.assertFalse(rejected.passed)

    def fake_context(self, client):
        return SimpleNamespace(
            client=client, new_session=lambda: "root", sidecar=SimpleNamespace(store_db_path=self.root / "missing.db"),
            trace_log=None, trace_friction=False, poll_timeout=3, known_sessions={"root"},
        )

    def test_blocked_child_releases_coordinator_to_reconcile_progress(self):
        client = Mock()
        client.send_prompt.return_value = {"submission_id": "fixture-operation"}
        client.wait_pending.side_effect = [
            {"id": "observe"}, {"id": "draft"}, {"id": "ask-for-tools", "tools": ["request_tools"]},
            {"id": "checklist", "tools": ["update_progress"]}, {"id": "dispatch", "tools": ["task"]},
            {"id": "resume", "messages": [
                {"content": 'Current progress snapshot: {"revision":8,"item_ids":["task-1"],"reconciliation":{"token":"receipt"}}'},
            ]}, {"id": "closeout"},
        ]
        client.request.side_effect = [
            {"pending": True, "id": "child-pending", "session_id": "child"}, {"status": "idle"},
        ]
        ctx = self.fake_context(client)
        handler, spec = self.select("S03-06")
        grounded = {"traced": True, "cited_evidence": [{"handle": "read#1"}]}
        with patch.object(slots_workers, "extract_product_observations", return_value=((), ({"grounding": grounded},))):
            outcome = handler(ctx, spec, "confident")

        self.assertTrue(outcome.checks["worker_spawned"])
        self.assertTrue(outcome.checks["cited_read1"])
        self.assertEqual(outcome.summary["extra"]["child_session_id"], "child")
        actions = {entry.args[0]: entry.kwargs.get("tool_calls", []) for entry in client.respond.call_args_list}
        self.assertEqual(actions["ask-for-tools"][0]["name"], "request_tools")
        self.assertEqual(actions["child-pending"][0]["name"], "complete_leg")
        self.assertEqual(actions["child-pending"][0]["args"]["leg_status"], "blocked")
        repaired = actions["resume"][0]["args"]
        self.assertEqual((repaired["expected_revision"], repaired["item_ids"], repaired["reconciliation_token"]),
                         (8, ["task-1"], "receipt"))

    def test_coordinator_wake_reads_a_new_receipt_before_resubmission(self):
        client = Mock()
        client.wait_pending.side_effect = [{"id": name} for name in ("read", "draft", "wait", "wake", "closeout")]
        client.get_pending.return_value = {"id": "continuation"}
        client.request.side_effect = [{"status": "working"}, {"status": "idle"}]
        handler, spec = self.select("S03-07")
        ctx = self.fake_context(client)
        grounded = {"traced": True, "cited_evidence": [{"handle": "read#2", "path": "extra.go"}]}
        with patch.object(slots_workers, "extract_product_observations", return_value=((), ({"grounding": grounded},))):
            outcome = handler(ctx, spec, "confident")
        self.assertTrue(outcome.checks["cited_read2"])
        self.assertEqual(outcome.summary["pending_turn_count"], 6)
        actions = {entry.args[0]: entry.kwargs.get("tool_calls", []) for entry in client.respond.call_args_list}
        self.assertEqual(actions["wait"][0]["name"], "wait")
        self.assertEqual(actions["wake"][0]["args"]["command"], "cat -n extra.go")
        self.assertEqual(client.respond.call_args_list[-1].args[0], "continuation")
