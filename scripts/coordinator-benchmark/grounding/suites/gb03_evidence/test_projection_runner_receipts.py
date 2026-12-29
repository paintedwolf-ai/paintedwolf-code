import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from grounding.checker import ProductRecord
from grounding.delivery_log import DeliveryLog
from grounding.sidecar_runtime import SidecarRunArtifact

from . import slots_projection as slots


class ProjectionRunnerReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        root = Path(scratch.name)
        self.context = SimpleNamespace(
            workspace=root, artifacts_dir=root, sidecar=SimpleNamespace(store_db_path=root / "missing.db"),
            project_id="fixture-project", trace_log=None, poll_timeout=3, run_session=Mock(), client=Mock(),
        )

    def run_slot(self, handler, *, info=None, records=(), messages=(), pending=(), closeouts=()):
        observation = {
            "minted_handles": [], "refused": False, "cited_evidence_count": 0, "minting_parity_defects": [],
            "retry_count": 0, "host_assembled": False, "hint_code": "", "extra_repair_prompts": 0,
        }
        observation.update(info or {})
        art = SidecarRunArtifact("root", None, pending, (), messages, DeliveryLog(), records, closeouts)
        self.context.run_session.return_value = (art, observation, {}, {}, {})
        return handler(self.context)

    def test_projection_slots_require_authorized_shape_range_and_handles(self):
        projections = (
            (slots._run_v04_01, {"minted_handles": ["command#1"]}, "command_handle_missing"),
            (slots._run_v04_02, {"minted_handles": ["read#1"]}, "f3_numbered_single_file_failure"),
            (slots._run_v04_03, {"minted_handles": ["read#1"], "cited_evidence_count": 1}, "f3_unnumbered_source_failure"),
            (slots._run_v04_04, {"refused": True}, "false_accept_gap_line"),
            (slots._run_v04_06, {"minted_handles": ["command#1"], "refused": True},
             "false_accept_opaque_command_read_authority"),
            (slots._run_v04_07, {"minted_handles": ["command#1", "read#1"], "refused": True, "host_assembled": False},
             "filtered_pipeline_source_mismatch"),
            (slots._run_v04_08, {"minted_handles": ["read#2"], "refused": True},
             "f3_mismatched_numbers_unexpected_outcome"),
            (slots._run_v04_09, {"minted_handles": ["read#2"], "cited_evidence_count": 1},
             "f3_verified_excerpt_rejected"),
        )
        for handler, info, kind in projections:
            with self.subTest(slot=handler.__name__):
                passed, divergence = self.run_slot(handler, info=info)
                self.assertTrue(passed["passed"])
                self.assertIsNone(divergence)
                failed, divergence = self.run_slot(handler)
                self.assertFalse(failed["passed"])
                self.assertEqual(divergence["kind"], kind)

    def test_tag_emission_cap_does_not_cap_the_committed_read_inventory(self):
        reads = [f"read#{index}" for index in range(1, 21)]
        info = {"minted_handles": ["command#1", *reads]}
        for count in (16, 17):
            tagged = [{"delivery_tags": [f"[{handle}]" for handle in ["command#1", *reads[:count]]]}]
            report, divergence = self.run_slot(slots._run_v04_05, info=info, messages=tuple(tagged))
            self.assertEqual(report["passed"], count == 16)
            self.assertEqual(report["read_handle_count"], 20)
            self.assertEqual(report["file_delivery_tags"], count)
            self.assertEqual(report["emitted_tags"], count + 1)
            self.assertEqual(len(list((self.context.workspace / "cap20").iterdir())), 20)
            if divergence is not None:
                self.assertEqual(divergence["kind"], "delivery_tag_cap_exceeded")

    def test_copied_tag_report_keeps_recovery_and_initial_refusal_separate(self):
        info = {"refused": True, "cited_evidence_count": 1, "retry_count": 2, "extra_repair_prompts": 1}
        report, divergence = self.run_slot(slots._run_v04_10, info=info)
        self.assertTrue(report["recovered_via_verified_excerpt"])
        self.assertTrue(report["reproduced_gb01_f3_false_reject"])
        self.assertFalse(report["passed"])
        self.assertEqual(divergence["kind"], "false_reject")
        self.assertTrue(divergence["disputed_expectation"])

    def test_compaction_retains_store_digests_but_omits_original_tool_message(self):
        original = ProductRecord(handle="read#1", kind="read", session_id="root", worker_leg="", source_revision="", raw_bytes=b"fixture read")
        grounded = {"grounding": {"cited_evidence": [{"handle": "read#1", "line": 3, "verdict": "traced"}]}}
        projection = {"messages": [{"id": "checkpoint", "compaction_checkpoint": True}]}
        initial = SidecarRunArtifact(
            "root", None, (), (), ({"message_id": "source-message", "evidence_handles": ["read#1"]},),
            DeliveryLog(), (original,), (),
        )
        observed = SidecarRunArtifact(
            "root", None, (projection,), (), (), DeliveryLog(), (original,), (grounded,),
        )
        info = {
            "delivered_handles": [], "minted_handles": ["read#1"],
            "minting_parity_defects": [{"kind": "recording_defect", "handle": "read#1"},
                                       {"kind": "body_mismatch", "handle": "read#2"}],
            "retry_count": 0, "host_assembled": False, "hint_code": "",
        }
        self.context.run_session.side_effect = [(initial, {}, {}, {}, {}), (observed, info, {}, {}, {})]
        compacted = {"session_compacted": True}
        view = {"messages": [*projection["messages"], {"id": "source-message"}]}

        def request(route, *_payload, **options):
            if route == "/v1/sessions":
                return {"id": "root"}
            if route == "/harness/model-limit":
                return {"applied": True}
            if route.endswith("/context"):
                return {"compaction_generation": int(self.context.client.wait_settled.call_count >= 10)}
            if route.endswith("/compact"):
                self.assertEqual(options["method"], "POST")
                return compacted
            if route.endswith("/messages?limit=500"):
                return view
            raise AssertionError(route)

        self.context.client.request.side_effect = request
        self.context.client.send_prompt.return_value = {"submission_id": "filler"}
        self.context.client.wait_pending.return_value = {"id": "filler-model"}
        with patch.object(slots, "extract_product_observations", return_value=((original,), ())):
            report, divergence = slots._run_v05_01(self.context)
        self.assertIsNone(divergence)
        self.assertEqual(report["observed_compaction_route"], "explicit")
        self.assertEqual(report["original_ids_present_in_transcript"], ["source-message"])
        self.assertEqual(report["retained_read_message_ids_in_projection"], [])
        self.assertEqual(report["records_before_compaction"], {"read#1": original.effective_body_sha256()})
        self.assertEqual(report["records_before_compaction"], report["records_after_compaction"])
        self.assertEqual(report["summary"]["compacted_deliveries"][0]["checkpoint_message_ids"], ["checkpoint"])
        self.assertEqual([entry["handle"] for entry in report["summary"]["minting_parity_defects"]], ["read#2"])
        self.assertEqual(json.loads(next(self.context.artifacts_dir.glob("*-compaction.json")).read_text())["checks"],
                         report["checks"])
