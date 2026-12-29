"""Behavior tests for invariant evidence reconciliation across binaries, shards, and failure modes."""

import json
from pathlib import Path
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS = ROOT / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

import invariant_evidence


def _suite_payload(suite, *, filtered=False, active_filters=None, exit_code=0, enrolled=False, shard="",
                   revision="abc123", selection="fast", outcome="passed", evaluated=True, violations=0, exemptions=()):
    fixture_status = "unknown"
    granularity = "none"
    if enrolled:
        granularity = "rule"
        if filtered:
            fixture_status = "partial"
        elif exit_code == 0 and evaluated:
            fixture_status = "verified"
        else:
            fixture_status = "unknown"
    filters = active_filters if active_filters is not None else ({"test.run": "^TestOnlyOne$"} if filtered else {})
    return {
        "schema_version": 1,
        "suite": suite,
        "package": f"github.com/lycaon/lycaon/test/contract/{suite}",
        "revision": revision,
        "selection": selection,
        "shard": shard,
        "filtered": filtered,
        "active_filters": filters,
        "exit_code": exit_code,
        "snibtest_enrollment_enforced": enrolled,
        "fixture_evidence_granularity": granularity,
        "fixture_evidence_status": fixture_status,
        "families": [
            {
                "name": f"{suite}-fam",
                "rules": [
                    {
                        "id": f"{suite}-fam/rule-a",
                        "name": "rule-a",
                        "evaluated": evaluated,
                        "outcome": outcome if evaluated else "not_evaluated",
                        "violation_count": violations,
                        "missing_anchor_count": 0,
                        "stale_exemption_count": 0,
                        "exemption_count": len(exemptions),
                        "exemption_keys": list(exemptions),
                    }
                ],
            }
        ],
    }


class InvariantEvidenceReconcileTests(unittest.TestCase):
    def test_full_unfiltered_both_binaries_verified_control(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(
                json.dumps(_suite_payload("invariants", enrolled=True, exemptions=("internal/x",)))
            )
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", enrolled=True)))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "verified")
        self.assertEqual(report["overall_fixture_evidence"], "verified")
        self.assertEqual(report["totals"]["declared_rules"], 2)
        self.assertEqual(report["totals"]["evaluated_rules"], 2)
        self.assertEqual(report["totals"]["passed_rules"], 2)
        self.assertEqual(report["totals"]["exemptions"], 1)
        self.assertTrue(report["informational_only"])

    def test_violations_errors_and_nonzero_exit_report_failed_beside_passing_control(self):
        # Passing control first
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="abc123")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            control = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(control["overall_status"], "verified")
        self.assertEqual(control["overall_fixture_evidence"], "unknown")

        for label, kwargs in (
            ("violation", {"outcome": "violated", "violations": 2, "exit_code": 1}),
            ("rule_error", {"outcome": "error", "exit_code": 1}),
            ("nonzero_exit_only", {"outcome": "passed", "exit_code": 1}),
        ):
            with self.subTest(case=label):
                with tempfile.TemporaryDirectory() as tmp:
                    Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="abc123", **kwargs)))
                    Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
                    report = invariant_evidence.reconcile(tmp, revision="abc123")
                by_name = {s["suite"]: s for s in report["suites"]}
                self.assertEqual(by_name["invariants"]["status"], "failed")
                self.assertEqual(by_name["invariants"]["fixture_evidence_status"], "unknown")
                self.assertEqual(by_name["promptrender"]["status"], "verified")
                self.assertEqual(report["overall_status"], "failed")
                self.assertEqual(report["overall_fixture_evidence"], "unknown")
                if label == "rule_error":
                    self.assertEqual(report["totals"]["error_rules"], 1)
                    self.assertEqual(report["totals"]["violated_rules"], 0)
                elif label == "violation":
                    self.assertEqual(report["totals"]["violated_rules"], 1)

    def test_missing_revision_is_unknown_beside_revisioned_control(self):
        # Correctly revisioned control
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="abc123")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            control = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(control["overall_status"], "verified")
        self.assertFalse(control["suites"][0]["missing_revision"])

        # Missing revision must be unknown, never verified
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertTrue(by_name["invariants"]["missing_revision"])
        self.assertEqual(by_name["invariants"]["status"], "unknown")
        self.assertEqual(by_name["invariants"]["fixture_evidence_status"], "unknown")
        self.assertEqual(report["overall_status"], "unknown")

    def test_revision_mismatch_downgrades_suite_to_unknown(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="stale999")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertTrue(by_name["invariants"]["revision_mismatch"])
        self.assertEqual(by_name["invariants"]["status"], "unknown")
        self.assertEqual(report["overall_status"], "unknown")

    def test_partial_filtered_run_and_all_filter_flags_prevent_full_credit(self):
        for flag_name in ("test.run", "test.skip", "test.list", "test.fuzz"):
            with self.subTest(flag=flag_name):
                with tempfile.TemporaryDirectory() as tmp:
                    Path(tmp, "invariants.json").write_text(
                        json.dumps(_suite_payload("invariants", enrolled=True, filtered=True, active_filters={flag_name: "Foo"}))
                    )
                    Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", enrolled=True)))
                    report = invariant_evidence.reconcile(tmp, revision="abc123")
                self.assertEqual(report["overall_status"], "partial")
                self.assertEqual(report["overall_fixture_evidence"], "partial")

    def test_omitted_suite_reported_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "partial")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertEqual(by_name["promptrender"]["status"], "missing")
        self.assertEqual(by_name["promptrender"]["fixture_evidence_status"], "missing")

    def test_duplicate_shards_identical_vs_conflicting(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants-1.json").write_text(json.dumps(_suite_payload("invariants", shard="1/2")))
            Path(tmp, "invariants-2.json").write_text(json.dumps(_suite_payload("invariants", shard="2/2")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertTrue(by_name["invariants"]["duplicate_shards"])
        self.assertFalse(by_name["invariants"]["conflicting_shards"])
        self.assertEqual(report["overall_status"], "verified")

        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants-1.json").write_text(json.dumps(_suite_payload("invariants", shard="1/2", outcome="passed")))
            Path(tmp, "invariants-2.json").write_text(json.dumps(_suite_payload("invariants", shard="2/2", outcome="violated", violations=1)))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            conflict = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in conflict["suites"]}
        self.assertTrue(by_name["invariants"]["conflicting_shards"])
        self.assertEqual(by_name["invariants"]["status"], "unknown")
        self.assertEqual(conflict["overall_status"], "unknown")

    def test_missing_evidence_dir_reports_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "missing")
        self.assertEqual(report["overall_fixture_evidence"], "missing")

    def test_explicit_only_changed_file_mapping_and_uncommitted_changes_disclosure(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="head2")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="head2")))
            report = invariant_evidence.reconcile(
                tmp,
                revision="head2",
                changed_files=["lycaon/internal/prompts/a.go", "lycaon/internal/unmapped/b.go"],
                explicit_scopes={"promptrender-fam/rule-a": ["lycaon/internal/prompts"]},
                uncommitted_changes=True,
            )
        self.assertTrue(report["uncommitted_changes"])
        mapped = {item["path"]: item for item in report["changed_files"]}
        self.assertEqual(mapped["lycaon/internal/prompts/a.go"]["status"], "mapped")
        self.assertEqual(mapped["lycaon/internal/unmapped/b.go"]["status"], "unknown")
        md = invariant_evidence.render_markdown(report)
        self.assertIn("uncommitted changes present", md)
        self.assertIn("1 explicitly mapped, 1 unknown", md)


if __name__ == "__main__":
    unittest.main()
