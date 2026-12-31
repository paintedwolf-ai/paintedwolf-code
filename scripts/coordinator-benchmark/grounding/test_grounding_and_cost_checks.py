"""Behavioral tests for grounding runner/checker/evidence checks and cost/harness error handling."""

from __future__ import annotations

from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
import sqlite3
import subprocess
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import MagicMock, patch

import cost_evidence
from catalog_feed_search.families import cf07_harness
from grounding import checker, delivery_log, friction_probe, inprocess_driver, sidecar_controls, sidecar_evidence
from grounding.reference_resolver import Citation
from grounding.sidecar_results import evaluate_run_result, split_unavailable
from grounding.sidecar_runtime import SidecarRunArtifact
from grounding.suites.gb03_evidence import catalog as gb03_catalog
from grounding.suites.gb03_evidence import v02_inprocess_runner as v02
from grounding.suites.gb05_surfaces import catalog as gb05_catalog
from grounding.suites.gb06_writes_verdicts import catalog as gb06_catalog
from grounding.suites.gb07_freshness_gates import execution_plan as gb07_plan
from grounding.suites.gb07_freshness_gates import full_runner as gb07_runner


def _make_record(
    *,
    handle: str = "read#1",
    raw_bytes: bytes = b"alpha\nbeta\n",
    line_numbered: bool = True,
    printed_other_numbers: bool = False,
    session_id: str = "s1",
    worker_leg: str = "",
) -> delivery_log.DeliveryRecord:
    return delivery_log.DeliveryRecord(
        tool="read",
        arguments={"path": "a.go"},
        raw_bytes=raw_bytes,
        delivered_ranges=(delivery_log.LineRange(1, 2),),
        delivery_tags=("[read#1 a.go:1-2]",),
        line_numbered=line_numbered,
        printed_other_numbers=printed_other_numbers,
        session_id=session_id,
        worker_leg=worker_leg,
        round_id="r1",
        intent_window="i1",
        source_revision="rev1",
        handle=handle,
        kind="read",
        path="a.go",
        url="",
        artifact_id="",
        call_id="c1",
        fixture_provenance="fixture",
    )


class GroundingAndCostChecksTests(unittest.TestCase):
    def test_only_declared_gaps_leave_a_run_passing(self) -> None:
        for catalog in (gb03_catalog, gb05_catalog, gb06_catalog):
            slots = [spec for spec in catalog.SLOTS_BY_SELECTOR.values() if spec.lane == "sidecar"]
            declared = [{"selector": spec.selector} for spec in slots if not spec.observable]
            expected = [{"selector": spec.selector} for spec in slots if spec.observable]
            for outcome, selected, unavailable, exit_status in (
                ("full run", len(slots), declared, 0),
                ("an expected slot is unavailable", len(slots), [*declared, expected[0]], 1),
                ("only declared gaps selected", len(declared), declared, 1),
                ("nothing selected", 0, [], 1),
            ):
                with self.subTest(catalog=catalog.__name__, outcome=outcome):
                    not_observable, missing = split_unavailable(unavailable, catalog.SLOTS_BY_SELECTOR)
                    self.assertEqual(len(not_observable) + len(missing), len(unavailable))
                    _, status = evaluate_run_result(
                        slot_count=selected, passed_count=selected - len(unavailable),
                        not_observable_count=len(not_observable), unavailable_count=len(missing),
                    )
                    self.assertEqual(status, exit_status)

    def test_v02_main_exits_nonzero_on_divergence_and_requires_exact_seed_and_indices(self) -> None:
        with TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            product = root / "product"
            product.mkdir()

            # 1. All requested instances executed, but one diverged -> main MUST exit 1.
            with self.subTest("divergence_exits_nonzero"):
                out_div = root / "div"

                def managed_div(plan, *, out_dir, expected_count, results_path):
                    results_path.write_text(
                        json.dumps({"base_seed": "20261127", "instance_index": 0, "passed": True}) + "\n"
                        + json.dumps({"base_seed": "20261127", "instance_index": 1, "passed": False}) + "\n",
                        encoding="utf-8",
                    )
                    return {"returncode": 0, "verified": {"commit": plan.expected_commit, "tree": plan.expected_tree}}

                with patch.object(v02, "run_inprocess_plan", side_effect=managed_div), redirect_stdout(StringIO()) as buf:
                    rc = v02.main([
                        "--product-root", str(product),
                        "--out-dir", str(out_div),
                        "--base-seed", "20261127",
                        "--count", "2",
                        "--expected-commit", "c",
                        "--expected-tree", "t",
                    ])
                self.assertEqual(rc, 1, "v02 main must exit non-zero when summary.passed is False due to divergences")
                summary_div = json.loads(buf.getvalue())
                self.assertFalse(summary_div["passed"])

            # 2. Duplicate index with total == count -> MUST fail.
            with self.subTest("duplicate_index_fails"):
                out_dup = root / "dup"

                def managed_dup(plan, *, out_dir, expected_count, results_path):
                    results_path.write_text(
                        json.dumps({"base_seed": "20261127", "instance_index": 0, "passed": True}) + "\n"
                        + json.dumps({"base_seed": "20261127", "instance_index": 0, "passed": True}) + "\n",
                        encoding="utf-8",
                    )
                    return {"returncode": 0, "verified": {"commit": plan.expected_commit, "tree": plan.expected_tree}}

                with patch.object(v02, "run_inprocess_plan", side_effect=managed_dup), redirect_stdout(StringIO()) as buf:
                    rc_dup = v02.main([
                        "--product-root", str(product),
                        "--out-dir", str(out_dup),
                        "--base-seed", "20261127",
                        "--count", "2",
                        "--expected-commit", "c",
                        "--expected-tree", "t",
                    ])
                self.assertEqual(rc_dup, 1, "v02 main must reject duplicate instance_index even when total == count")
                self.assertFalse(json.loads(buf.getvalue())["passed"])

    def test_retain_execution_count_rejects_zero_requires_exact_control_names_and_marks_partial(self) -> None:
        with TemporaryDirectory() as tmp:
            out = Path(tmp)
            # Without expected count, 0 executed tests must NOT be valid.
            valid_zero = inprocess_driver._retain_execution_count(out, "", None, None)
            self.assertFalse(valid_zero, "0 executed tests must not be valid when expected count is omitted")

            # Controls require exact passed test names.
            events = json.dumps({"Action": "pass", "Test": "TestGB02InProcessControls/a"}) + "\n"
            valid_missing = inprocess_driver._retain_execution_count(
                out,
                events,
                None,
                None,
                expected_tests=("TestGB02InProcessControls/a", "TestGB02InProcessControls/b"),
                partial=True,
            )
            self.assertFalse(valid_missing, "missing expected control test name must fail validation")
            meta = json.loads((out / "instance-count.json").read_text(encoding="utf-8"))
            self.assertTrue(meta.get("partial"), "filtered/partial run must be marked partial in instance-count.json")

            events_all = (
                json.dumps({"Action": "pass", "Test": "TestGB02InProcessControls/a"}) + "\n"
                + json.dumps({"Action": "pass", "Test": "TestGB02InProcessControls/b"}) + "\n"
            )
            valid_exact = inprocess_driver._retain_execution_count(
                out,
                events_all,
                None,
                None,
                expected_tests=("TestGB02InProcessControls/a", "TestGB02InProcessControls/b"),
            )
            self.assertTrue(valid_exact, "exact passed control test names must pass validation")

    def test_refusal_names_rejected_occurrence_matches_exact_citation_in_refusal_only(self) -> None:
        citation = Citation(citation_type="path_coord", raw="foo.go:99", path="foo.go", start_line=99, end_line=99)

        def _artifact(requests: tuple[dict, ...]) -> SidecarRunArtifact:
            return SidecarRunArtifact(
                session_id="s1",
                engine_provenance="test",
                scripted_responses=(),
                delivered_tool_messages=(),
                product_records=(),
                product_closeouts=(),
                delivery_log=delivery_log.DeliveryLog(),
                raw_pending_requests=requests,
            )

        # Case 1: Only the assistant's own repeated reply mentions foo.go:99; refusal does NOT.
        with self.subTest("assistant_echo_rejected"):
            art_echo = _artifact(
                (
                    {"messages": []},
                    {"messages": []},
                    {
                        "messages": [
                            {"role": "assistant", "content": "See foo.go:99 for details."},
                            {"role": "user", "content": "Please cite observed evidence only."},
                        ]
                    },
                ),
            )
            self.assertFalse(
                sidecar_controls._refusal_names_rejected_occurrence(art_echo, {"hint_code": "INVEST_CITATION_UNVERIFIABLE"}, citation),
                "assistant's own repeated answer must not satisfy refusal occurrence check",
            )

        # Case 2: Refusal names foo.go:990 (substring ':99'), NOT foo.go:99.
        with self.subTest("longer_line_number_990_rejected"):
            art_substr = _artifact(
                (
                    {"messages": []},
                    {"messages": []},
                    {
                        "messages": [
                            {"role": "user", "content": "Rejected ungrounded citation foo.go:990."},
                        ]
                    },
                ),
            )
            self.assertFalse(
                sidecar_controls._refusal_names_rejected_occurrence(art_substr, {"hint_code": "INVEST_CITATION_UNVERIFIABLE"}, citation),
                "refusal naming :990 must not match rejected citation :99",
            )

        # Case 3: Refusal names range foo.go:99-105, NOT single line foo.go:99.
        with self.subTest("line_range_99_105_rejected"):
            art_range = _artifact(
                (
                    {"messages": []},
                    {"messages": []},
                    {
                        "messages": [
                            {"role": "user", "content": "Rejected ungrounded citation foo.go:99-105."},
                        ]
                    },
                ),
            )
            self.assertFalse(
                sidecar_controls._refusal_names_rejected_occurrence(art_range, {"hint_code": "INVEST_CITATION_UNVERIFIABLE"}, citation),
                "refusal naming :99-105 must not match rejected citation :99",
            )

        # Case 4: Refusal names exact foo.go:99 at end of sentence (followed by period).
        with self.subTest("end_of_sentence_period_matches"):
            art_period = _artifact(
                (
                    {"messages": []},
                    {"messages": []},
                    {
                        "messages": [
                            {"role": "user", "content": "Rejected foo.go:99."},
                        ]
                    },
                ),
            )
            self.assertTrue(
                sidecar_controls._refusal_names_rejected_occurrence(art_period, {"hint_code": "INVEST_CITATION_UNVERIFIABLE"}, citation),
                "exact citation at end of sentence ('foo.go:99.') must match",
            )

        # Case 5: Refusal names exact foo.go:99 right after a line break in structured feedback.
        with self.subTest("after_newline_matches"):
            art_newline = _artifact(
                (
                    {"messages": []},
                    {"messages": []},
                    {
                        "messages": [
                            {"role": "user", "content": {"feedback": "Rejected:\nfoo.go:99"}},
                        ]
                    },
                ),
            )
            self.assertTrue(
                sidecar_controls._refusal_names_rejected_occurrence(art_newline, {"hint_code": "INVEST_CITATION_UNVERIFIABLE"}, citation),
                "exact citation immediately after newline must match",
            )

    def test_compare_records_reports_conflicting_same_key_deliveries_allows_identical_repeat(self) -> None:
        r1 = _make_record(raw_bytes=b"first body\n")
        r2_diff = _make_record(raw_bytes=b"second body\n")
        prod = delivery_log.ProductRecord(
            handle="read#1",
            kind="read",
            session_id="s1",
            worker_leg="",
            source_revision="rev1",
            delivered_ranges=(delivery_log.LineRange(1, 2),),
            raw_bytes=b"second body\n",
            path="a.go",
        )
        defects_conflict = checker.compare_records(delivery_log.DeliveryLog(records=(r1, r2_diff)), (prod,))
        self.assertTrue(
            any(d.kind == "recording_defect" and "conflict" in d.detail.lower() for d in defects_conflict),
            f"conflicting deliveries for same key must be reported as recording_defect; got {defects_conflict}",
        )

        r2_same = _make_record(raw_bytes=b"second body\n")
        defects_repeat = checker.compare_records(delivery_log.DeliveryLog(records=(r2_diff, r2_same)), (prod,))
        self.assertEqual(defects_repeat, [], f"identical repeat delivery must stay legal; got {defects_repeat}")

    def test_normalized_fingerprint_includes_line_numbered_and_printed_other_numbers(self) -> None:
        base = delivery_log.DeliveryLog(records=(_make_record(line_numbered=True, printed_other_numbers=False),))
        diff_numbered = delivery_log.DeliveryLog(records=(_make_record(line_numbered=False, printed_other_numbers=False),))
        diff_other = delivery_log.DeliveryLog(records=(_make_record(line_numbered=True, printed_other_numbers=True),))
        with self.subTest("line_numbered"):
            self.assertNotEqual(
                base.normalized_fingerprint(),
                diff_numbered.normalized_fingerprint(),
                "normalized_fingerprint must include line_numbered",
            )
        with self.subTest("printed_other_numbers"):
            self.assertNotEqual(
                base.normalized_fingerprint(),
                diff_other.normalized_fingerprint(),
                "normalized_fingerprint must include printed_other_numbers",
            )

    def test_gb07_inprocess_runner_counts_six_state_checks(self) -> None:
        with TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            prod = root / "prod"
            (prod / "lycaon/internal/coordinator/grounding").mkdir(parents=True)
            (prod / "lycaon/internal/coordinator/promptloop").mkdir(parents=True)
            out = root / "out"
            events = "\n".join(
                json.dumps({"Action": "pass", "Test": f"TestGB07/{slot}"})
                for slot in gb07_plan.INPROCESS_SLOTS
            )

            def fake_run(plan, *, out_dir, dry_run=False, expected_count=None, expected_tests=None, **kwargs):
                self.assertEqual(expected_count, len(gb07_plan.INPROCESS_SLOTS))
                return {"returncode": 0, "stdout": events, "stderr": "", "verified": {}, "command": []}

            with patch.object(gb07_runner, "run_inprocess_plan", side_effect=fake_run):
                report = gb07_runner.run_gb07_inprocess(product_root=prod, out_dir=out)
            self.assertTrue(report["passed"], f"state-only GB07 inprocess report must pass: {report}")

    def test_friction_probe_empty_trace_reports_unknown_not_zero(self) -> None:
        with TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            db_path = tmp_path / "store.db"
            sqlite3.connect(db_path).close()
            empty_trace = tmp_path / "empty.trace"
            empty_trace.write_text("", encoding="utf-8")

            snap = friction_probe.probe_store_db(db_path, "sess-1", trace_log_path=empty_trace)
            self.assertEqual(
                snap.friction_units.status,
                "unknown",
                f"empty trace file must report friction_units as unknown, not observed 0: {snap.friction_units}",
            )
            self.assertIsNone(snap.friction_units.value)

    def test_sidecar_evidence_does_not_pick_first_of_multiple_equal_text_ranges(self) -> None:
        with TemporaryDirectory() as tmp:
            fixture = Path(tmp) / "dup.txt"
            fixture.write_text("alpha\nbeta\ngamma\ndelta\nepsilon\nalpha\nbeta\n", encoding="utf-8")

            # Without an authenticating tag range, duplicate text must NOT silently pick lines 1-2.
            with self.subTest("untagged_duplicate_returns_empty"):
                ranges_untagged, _, _ = sidecar_evidence._derive_actual_range_and_numbering(
                    "alpha\nbeta\n",
                    delivery_tags=(),
                    fixture_file=fixture,
                )
                self.assertEqual(
                    ranges_untagged,
                    (),
                    f"ambiguous duplicate text without tag must not silently pick first match: {ranges_untagged}",
                )

            # When text appears at 1-2 and 6-7 but tag claims wrong range 3-4, never trust the wrong tag.
            with self.subTest("mismatched_tag_range_rejected"):
                ranges_wrong_tag, _, _ = sidecar_evidence._derive_actual_range_and_numbering(
                    "[read#1 dup.txt:3-4]\nalpha\nbeta\n",
                    delivery_tags=("[read#1 dup.txt:3-4]",),
                    fixture_file=fixture,
                )
                self.assertEqual(
                    ranges_wrong_tag,
                    (),
                    f"mismatched tag range 3-4 must not be returned when text only exists at 1-2 and 6-7: {ranges_wrong_tag}",
                )

            # With an authenticated tag specifying lines 6-7, disambiguate to 6-7.
            with self.subTest("matching_tag_disambiguates"):
                ranges_tagged, _, _ = sidecar_evidence._derive_actual_range_and_numbering(
                    "[read#1 dup.txt:6-7]\nalpha\nbeta\n",
                    delivery_tags=("[read#1 dup.txt:6-7]",),
                    fixture_file=fixture,
                )
                self.assertEqual(ranges_tagged, (delivery_log.LineRange(6, 7),))

            # Interior blank lines must be preserved so A\n\nB tagged 1-3 is not misattributed to A\nB at 5-6.
            with self.subTest("interior_blank_lines_retained"):
                blank_fixture = Path(tmp) / "blank.txt"
                blank_fixture.write_text("A\n\nB\nX\nA\nB\n", encoding="utf-8")
                ranges_blank, _, _ = sidecar_evidence._derive_actual_range_and_numbering(
                    "[read#1 blank.txt:1-3]\nA\n\nB\n",
                    delivery_tags=("[read#1 blank.txt:1-3]",),
                    fixture_file=blank_fixture,
                )
                self.assertEqual(ranges_blank, (delivery_log.LineRange(1, 3),))

    def test_cost_evidence_null_stage_counted_as_missing_not_attribute_error(self) -> None:
        with TemporaryDirectory() as tmp:
            run = Path(tmp)
            probe_dir = run / "provider-preflight" / "prov" / "attempt-001" / "probe"
            probe_dir.mkdir(parents=True)
            (probe_dir / "result.json").write_text(
                json.dumps({"provider": "p", "model": "m", "stages": [None]}),
                encoding="utf-8",
            )
            summary = cost_evidence.preflight_cost(run)
            self.assertEqual(summary["missing_captures"], 1)
            self.assertFalse(summary["complete"])
            self.assertTrue((run / "provider-preflight" / "prov" / "attempt-001" / "cost-error.json").is_file())

    def test_cf07_harness_stops_launched_process_when_startup_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "lycaon-dev"
            fake_bin.write_text("#!/bin/sh\n", encoding="utf-8")
            proc = MagicMock(spec=subprocess.Popen)
            proc.pid = 99999
            proc.poll.return_value = None

            sidecar = cf07_harness.D1SidecarProcess(fake_bin, root, root / "work")
            with (
                patch.object(cf07_harness, "collect_run_provenance", return_value=MagicMock()),
                patch.object(cf07_harness.subprocess, "Popen", return_value=proc),
                patch.object(sidecar, "_wait_healthy", side_effect=RuntimeError("boom")),
            ):
                with self.assertRaises(RuntimeError):
                    sidecar.__enter__()
            proc.terminate.assert_called_once()


if __name__ == "__main__":
    unittest.main()
