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


def _suite_payload(suite, *, filtered=False, exit_code=0, enrolled=True, shard="",
                   outcome="passed", evaluated=True, violations=0, exemptions=()):
    fixture_status = "unknown"
    granularity = "none"
    if enrolled:
        granularity = "rule"
        if filtered:
            fixture_status = "partial"
        elif exit_code != 0:
            fixture_status = "missing"
        else:
            fixture_status = "verified"
    return {
        "schema_version": 1,
        "suite": suite,
        "package": f"github.com/lycaon/lycaon/test/contract/{suite}",
        "shard": shard,
        "filtered": filtered,
        "test_run_filter": "^TestOnlyOne$" if filtered else "",
        "exit_code": exit_code,
        "snibtest_enrollment_enforced": enrolled,
        "fixture_evidence_granularity": granularity,
        "fixture_evidence_status": fixture_status,
        "families": [
            {
                "name": f"{suite}-fam",
                "needs_types": True,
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
    def test_full_unfiltered_both_binaries_verified(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", exemptions=("internal/x",))))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "verified")
        self.assertEqual(report["overall_fixture_evidence"], "verified")
        self.assertEqual(report["totals"]["declared_rules"], 2)
        self.assertEqual(report["totals"]["evaluated_rules"], 2)
        self.assertEqual(report["totals"]["passed_rules"], 2)
        self.assertEqual(report["totals"]["exemptions"], 1)
        self.assertTrue(report["informational_only"])

    def test_partial_filtered_run_cannot_claim_verified_enrollment(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", filtered=True)))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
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

    def test_failing_fixture_removed_marks_fixture_evidence_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", exit_code=1, enrolled=True)))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertEqual(by_name["invariants"]["fixture_evidence_status"], "missing")
        self.assertEqual(report["overall_fixture_evidence"], "missing")

    def test_rule_error_tracked_separately_from_violations(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", outcome="error", exit_code=1)))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["totals"]["error_rules"], 1)
        self.assertEqual(report["totals"]["violated_rules"], 0)

    def test_missing_evidence_dir_reports_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "missing")
        self.assertEqual(report["overall_fixture_evidence"], "missing")

    def test_baseline_diff_and_explicit_only_changed_file_mapping(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", enrolled=False)))
            baseline = invariant_evidence.reconcile(tmp, revision="base1")
            report = invariant_evidence.reconcile(
                tmp,
                revision="head2",
                baseline_report=baseline,
                changed_files=["lycaon/internal/prompts/a.go", "lycaon/internal/unmapped/b.go"],
                explicit_scopes={"promptrender-fam/rule-a": ["lycaon/internal/prompts"]},
            )
        mapped = {item["path"]: item for item in report["changed_files"]}
        self.assertEqual(mapped["lycaon/internal/prompts/a.go"]["status"], "mapped")
        self.assertEqual(mapped["lycaon/internal/unmapped/b.go"]["status"], "unknown")
        md = invariant_evidence.render_markdown(report)
        self.assertIn("Invariant Evidence Report (Informational)", md)
        self.assertIn("1 explicitly mapped, 1 unknown", md)


if __name__ == "__main__":
    unittest.main()
