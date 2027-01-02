from contextlib import closing
from dataclasses import replace
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from grounding.checker import ProductRecord
from grounding.delivery_log import DeliveryLog, DeliveryRecord, LineRange
from grounding.friction_probe import CounterObservation, FrictionSnapshot
from grounding.sidecar_runtime import SidecarRunArtifact

from . import full_runner, headless_slots


class HeadlessReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.client = MagicMock()
        self.client.create_session.return_value = {"id": "root"}
        self.client.send_prompt.return_value = {"submission_id": "fixture-submission"}
        self.db = self.root / "store.db"
        self.sidecar = SimpleNamespace(store_db_path=self.db, provenance=SimpleNamespace(platform="linux"))
        self.manifest = SimpleNamespace(to_dict=lambda: {"engine_sha256": "fixture"})
        self.units = {"-".join(unit.spec.selector.split("-", 2)[:2]): unit
                      for unit in full_runner.select_gb08_runs()}
        self.good_cite = {"handle": "read#1", "path": "app.go", "line": 3, "verdict": "traced", "openable": True}
        self.ready = FrictionSnapshot(*(
            CounterObservation(name, 0, "observed", "fixture")
            for name in ("repair_attempts", "friction_units", "host_assembled_closeouts", "withheld_notes", "breaker_advisories")
        ))
        self.record = DeliveryRecord(
            tool="command", arguments={"command": "cat -n app.go"}, raw_bytes=b"package app\n\nfunc Main() {}\n",
            delivered_ranges=(LineRange(1, 3),), delivery_tags=("[read#1 app.go:1-3]",), line_numbered=True,
            printed_other_numbers=False, session_id="root", worker_leg="", round_id="round-1",
            intent_window="intent-1", source_revision="scanned", handle="read#1", kind="read", path="app.go",
            url="", artifact_id="", call_id="file1", fixture_provenance="host", shape="file_region",
        )

    def invoke(self, prefix, handler, *, grounding=None, content="fixture closeout", delivery=(), after=None, pending=()):
        unit = self.units[prefix]
        state = self.ready if after is None else after

        def capture(_client, **options):
            self.assertTrue(options["wait_for_settlement"])
            self.assertEqual(options["submission_id"], "fixture-submission")
            sid = options["session_id"]
            records = tuple(replace(record, session_id=sid) for record in delivery)
            product = tuple(
                ProductRecord(
                    handle=record.handle, kind=record.kind, session_id=sid, worker_leg="",
                    source_revision=record.source_revision, delivered_ranges=record.delivered_ranges,
                    body_sha256=record.body_sha256, path=record.path, shape=record.shape,
                )
                for record in records
            )
            closeout = () if grounding is None else ({"grounding": grounding, "content": content},)
            return SidecarRunArtifact(sid, None, pending, (), (), DeliveryLog(records), product, closeout)

        with (
            patch.object(headless_slots, "probe_store_db", side_effect=[self.ready, state] * 4),
            patch.object(headless_slots, "run_scripted_session", side_effect=capture),
        ):
            return handler(
                self.client, project_id="project", sidecar=self.sidecar, workspace=self.root,
                manifest=self.manifest, unit=unit, trace_log=None,
            )

    def test_wire_distinguishes_openable_sources_host_assembly_and_nonfile_targets(self):
        wire = headless_slots._run_wire_slot
        known = {"traced": True, "cited_evidence": [self.good_cite]}
        missing = self.invoke("P01-01", wire, grounding={"traced": False, "evidence_optional": True, "host_assembled": True})
        self.assertEqual(set(missing["divergences"]), {
            "expected_traced_true", "unexpected_evidence_optional_true", "unexpected_host_assembled_true",
            "missing_cited_evidence",
        })
        supported = self.invoke("P01-01", wire, grounding=known, delivery=(self.record,))
        self.assertTrue(supported["passed"])
        exempt = self.invoke("P01-02", wire, grounding={"traced": True, "evidence_optional": True})
        self.assertTrue(exempt["passed"])
        foreign = self.invoke("P01-03", wire, grounding={**known, "host_assembled": True}, delivery=())
        self.assertEqual(foreign["divergences"], ["host_assembled_handle_not_in_delivery_log:read#1"])
        assembled = self.invoke("P01-03", wire, grounding={**known, "host_assembled": True}, delivery=(self.record,))
        self.assertTrue(assembled["passed"])
        refused = self.invoke("P01-04", wire, grounding={"cited_evidence": [{**self.good_cite, "handle": "read#99"}]})
        self.assertIn("invalid_read99_marked_grounded", refused["divergences"])
        refusal_cost = replace(self.ready, friction_units=replace(self.ready.friction_units, value=1))
        self.assertTrue(self.invoke("P01-04", wire, grounding={"cited_evidence": []}, after=refusal_cost)["passed"])
        nonfile = {"cited_evidence": [{"handle": "command#1", "path": "subdir", "openable": False}]}
        self.assertTrue(self.invoke("P01-05", wire, grounding=nonfile)["passed"])
        withheld = self.invoke("P01-06", wire, grounding=known, delivery=(self.record,))
        self.assertEqual(withheld["divergences"], ["midturn_tool_batch_blocked:records=1"])

    def test_wire_fallback_reads_visible_typed_closeout_and_preserves_unknown_counter(self):
        with closing(sqlite3.connect(self.db)) as db, db:
            db.execute("""CREATE TABLE messages (
                id TEXT, session_id TEXT, role TEXT, visibility TEXT, content TEXT, grounding_json TEXT, ord INTEGER
            )""")
            db.executemany("INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?)", [
                ("first", "root", "assistant", "transcript", "", "{", 1),
                ("visible", "root", "assistant", "transcript", "fixture",
                 json.dumps({"traced": True, "evidence_optional": True}), 2),
                ("hidden", "root", "assistant", "hidden", "", '{"traced":false}', 3),
            ])
        unknown = replace(self.ready, friction_units=CounterObservation("friction_units", None, "unknown", "fixture"))
        result = self.invoke("P01-02", headless_slots._run_wire_slot, after=unknown)
        self.assertEqual(result["grounding"], {"traced": True, "evidence_optional": True})
        self.assertIsNone(result["d10_delta"]["friction_units"])
        self.assertFalse(result["passed"])
        self.assertEqual(result["d10_after"]["unknown_counters"], ["friction_units"])

    def test_diagnostic_compares_product_verdicts_against_independent_delivery(self):
        run = headless_slots._run_diagnostic_slot
        grounded = {"traced": True, "cited_evidence": [self.good_cite]}
        silence = self.invoke("P04-01", run, grounding=grounded, delivery=(self.record,))
        self.assertTrue(silence["passed"])
        self.assertEqual(silence["diagnostic"]["enabled_kinds"], [])
        contradicted = self.invoke("P04-02", run, grounding=grounded, delivery=(self.record,))
        self.assertTrue(contradicted["passed"])
        self.assertEqual(contradicted["diagnostic"]["enabled_kinds"], [
            "accepted_after_refusal", "grounded_without_support", "refusal_with_unique_support",
        ])
        self.client.create_session.side_effect = [
            {"id": "comparison-on"}, {"id": "comparison-off"},
            {"id": "refused-on"}, {"id": "refused-off"},
        ]
        refused = {"traced": False, "hint_code": "GROUNDING_REFUSED", "cited_evidence": [{"handle": "read#99", "verdict": "unverifiable"}]}
        with patch.object(
            headless_slots,
            "_extract_last_closeout",
            side_effect=[
                ({"grounding": grounded}, "ok"),
                ({"grounding": grounded}, "ok"),
                ({"grounding": refused}, "refused"),
                ({"grounding": refused}, "refused"),
            ],
        ):
            paired = self.invoke("P04-03", run, grounding=grounded, delivery=(self.record,))
        self.assertTrue(paired["passed"])
        self.assertNotEqual(paired["session_id"], paired["paired_session_id"])
        self.assertEqual(paired["diagnostic"]["enabled_verdict"], paired["diagnostic"]["disabled_verdict"])
        self.assertEqual(paired["d10_delta"], paired["d10_paired_delta"])

    def test_markdown_adapter_reports_structural_changes_separately_from_grounding(self):
        run = headless_slots._run_markdown_slot
        typed = {"traced": True, "cited_evidence": [self.good_cite]}
        leaks = self.invoke("P02-01", run, grounding=typed, content="[command#2] [read#1:3]")
        self.assertEqual(set(leaks["divergences"]), {
            "pathless_command_handle_leaked_in_presentation", "raw_read_handle_not_rewritten_in_presentation",
        })
        code = self.invoke("P02-02", run, grounding=typed, content="`[read#1:3]`\n```\n[read#99:99]\n```")
        self.assertTrue(code["passed"])
        structural = self.invoke("P02-03", run, grounding=typed, content="# Heading\n- Item\n<a href='fixture'>link</a>")
        self.assertEqual(set(structural["divergences"]), {
            "presentation_introduced_markdown_heading", "presentation_introduced_markdown_list",
            "presentation_introduced_raw_html_anchor",
        })
        ungrounded = self.invoke("P02-03", run, grounding={"traced": False}, content="fixture")
        self.assertEqual(ungrounded["divergences"], ["expected_grounded_closeout_traced"])
        escaped = self.invoke("P02-04", run, grounding=typed, content="&lt;a href='fixture'&gt;link&lt;/a&gt;")
        self.assertTrue(escaped["passed"])

    def test_feedback_audit_matches_full_typed_offender_and_retains_untyped_rendered_sample(self):
        run = headless_slots._run_feedback_slot
        rendered = {
            "id": "nudge", "host_signal_id": "coordinator.citation.grounding",
            "content": "Observed handles: read#1. Refused read#99:99.",
        }
        projection = ({"messages": [
            rendered, {"id": "other", "content": "Observed handles: read#41."},
        ]},)
        for prefix, identity in (
            ("P03-01", "read#99:99"), ("P03-02", "app.go:99"),
            ("P03-03", 'read#1 app.go:3 ("nonexistent_symbol()")'), ("P03-04", "wrong.go:3"),
        ):
            with self.subTest(slot=prefix):
                audit = {"checks": [{"kind": "citation", "status": "failed", "failed": [identity]}]}
                result = self.invoke(prefix, run, grounding=audit, pending=projection)
                feedback = result["feedback_audit"]
                self.assertTrue(feedback["offender_verified"])
                self.assertEqual(feedback["observed_offenders"], [identity])
                self.assertEqual(feedback["status"], "unverifiable_by_type")
                self.assertEqual(feedback["reason_codes"], ["feedback_offered_handles_not_exposed"])
                self.assertEqual(feedback["rendered_feedback"], [
                    {"message_id": rendered["id"], "content": rendered["content"]},
                ])
                self.assertFalse(result["passed"])

    def test_rendered_offender_cannot_cover_a_lossy_or_incorrect_typed_identity(self):
        run = headless_slots._run_feedback_slot
        pending = ({"messages": [{
            "id": "nudge", "host_signal_id": "coordinator.citation.grounding", "content": "Refused read#99:99.",
        }]},)
        cases = (
            (":99", ["offender_identity_not_exposed"], []),
            ("read#99:98", [], ["read#99:98"]),
            ("read#999:99", [], ["read#999:99"]),
        )
        for key, extra_reasons, wrong in cases:
            with self.subTest(typed=key):
                grounding = {"checks": [{"kind": "citation", "status": "failed", "failed": [key]}]}
                result = self.invoke("P03-01", run, grounding=grounding, pending=pending)
                feedback = result["feedback_audit"]
                self.assertFalse(feedback["offender_verified"])
                self.assertEqual(feedback["reason_codes"], ["feedback_offered_handles_not_exposed", *extra_reasons])
                self.assertEqual(feedback["misnamed_offenders"], wrong)
                self.assertEqual("typed_feedback_offender_mismatch" in result["divergences"], bool(wrong))
        repaired = {"checks": [{"kind": "citation", "status": "passed", "matched": ["read#1:3"]}]}
        result = self.invoke("P03-01", run, grounding=repaired, pending=pending)
        self.assertFalse(result["feedback_audit"]["offender_verified"])
        self.assertIn("offender_identity_not_exposed", result["feedback_audit"]["reason_codes"])

    def test_full_runner_keeps_native_plan_separate_from_headless_receipts(self):
        sidecar = MagicMock()
        sidecar.provenance.platform = "linux"
        sidecar.__enter__.return_value = self.client
        sidecar.build_run_manifest.return_value = self.manifest
        self.client.create_project.return_value = {"id": "project"}
        out = self.root / "run"
        selected = [self.units[key] for key in ("P01-01", "P02-01", "P03-01", "P04-01")]

        with (
            patch.object(full_runner, "select_gb08_runs", return_value=selected),
            patch.object(full_runner, "_init_git_workspace"),
            patch.object(full_runner, "IsolatedSidecarProcess", return_value=sidecar),
            patch.object(full_runner, "_run_wire_slot", return_value={"passed": True, "grounding": {"traced": True}}),
            patch.object(full_runner, "_run_markdown_slot", return_value={"passed": True}),
            patch.object(full_runner, "_run_feedback_slot", side_effect=TimeoutError),
            patch.object(full_runner, "_run_diagnostic_slot", return_value={"passed": True, "diagnostic": {"enabled_count": 0}}),
        ):
            summary = full_runner.run_gb08_full_sidecar(
                engine_bin="fixture-engine", product_root="fixture-product", out_dir=out, trace_friction=False,
            )
        self.assertEqual(summary["headless_slot_count"], 4)
        self.assertGreater(summary["native_slot_count"], 0)
        self.assertEqual(summary["failed_count"], 1)
        self.assertEqual(sidecar.__exit__.call_count, 4)
        self.assertEqual(summary["slots"][0]["grounding"], {"traced": True})
        self.assertEqual(summary["slots"][-1]["diagnostic"], {"enabled_count": 0})
        failure = json.loads((out / "gb08-sidecar-divergences.jsonl").read_text())
        self.assertEqual((failure["mode"], failure["kind"]), ("feedback", "slot_divergence"))
        self.assertEqual(json.loads(Path(summary["native_plan_path"]).read_text()), summary["native_plan"])
