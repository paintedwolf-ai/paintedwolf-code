"""Run the real paired receipt grader against complete and contaminated evidence."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


HERE = Path(__file__).resolve().parent
BASELINE = HERE.parents[2] / "lycaon/test/contract/portablepython/testdata/py14/paired-baseline-receipt-sanitized.json"
GRADER = HERE / "grade_paired_receipt.py"


def compare_receipt(baseline):
    sides = ("baseline", "candidate")
    report = {
        "schema_version": "paintedwolf.portable-python.paired-compare/v2",
        "samples": 5,
        "contaminated": False,
        "identities": {},
        "priming_samples_excluded": {side: {} for side in sides},
        "comparisons": [],
    }
    for side in sides:
        report["identities"][side] = {
            "image_id": f"{side}-image", "image_manifest_sha256": f"{side}-manifest",
            "library_sha256": f"{side}-library", "product_revision": f"{side}-revision",
        }
    for workload in baseline["workloads"]:
        name = workload["workload"]
        for side in sides:
            sample = workload["warm"]["priming_sample_excluded"]
            report["priming_samples_excluded"][side][name] = {**sample, "invocation_id": f"{side}-{sample['invocation_id']}"}
        for mode in ("cold", "warm"):
            row = {"workload": name, "mode": mode, "sample_count": 5}
            samples = workload[mode]["samples"]
            for side in sides:
                row[f"{side}_service_instance_ids"] = [sample["service_instance_id"] for sample in samples]
                row[f"{side}_invocation_ids"] = [f"{side}-{sample['invocation_id']}" for sample in samples]
            report["comparisons"].append(row)
    return report


class ReceiptGraderTest(unittest.TestCase):
    def setUp(self):
        self.baseline = json.loads(BASELINE.read_text(encoding="utf-8"))

    def grade(self, kind, receipt):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "receipt.json"
            path.write_text(json.dumps(receipt), encoding="utf-8")
            return subprocess.run(
                [sys.executable, str(GRADER), "--kind", kind, "--receipt", str(path)],
                capture_output=True, text=True, check=False,
            )

    def test_complete_baseline_and_compare_receipts(self):
        for kind, payload in (("baseline", self.baseline), ("compare", compare_receipt(self.baseline))):
            with self.subTest(kind=kind):
                result = self.grade(kind, payload)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"RECEIPT_GRADE_OK: kind={kind}", result.stdout)

    def test_baseline_refuses_incomplete_identity_and_invalid_samples(self):
        self.baseline.update(
            schema_version="old", image_override_unset=False, engine_override_unset=False,
            contaminated=True, contamination_reasons=["busy host"], image_id="", native_engine={},
        )
        workload = self.baseline["workloads"][0]
        cold, warm = workload["cold"], workload["warm"]
        cold["mode"] = "old"
        cold["sample_count"] = 1
        cold["samples"][1] = {**cold["samples"][0], "service_construction_ms": 0}
        cold["samples"][2].update(mode="warm", clean_completion=False, exit_code=2, backend="",
                                   service_instance_id="", invocation_id="")
        warm["mode"] = "old"
        warm["sample_count"] = 1
        warm["init_service_construction_ms"] = 0
        warm["priming_sample_excluded"].update(
            index=1, service_instance_id=cold["samples"][0]["service_instance_id"],
            invocation_id=cold["samples"][0]["invocation_id"],
        )
        warm["samples"][0].update(mode="warm-priming", index=0, service_construction_ms=1)
        warm["samples"][2]["invocation_id"] = warm["samples"][1]["invocation_id"]
        self.baseline["workloads"] = [workload, workload, {}]
        result = self.grade("baseline", self.baseline)
        self.assertEqual(result.returncode, 1)
        for message in (
            "unexpected schema_version", "image_override_unset must be True", "engine_override_unset must be True",
            "marked contaminated", "non-empty contamination_reasons", "missing required identity field",
            "missing native_engine.engine_tag", "duplicate workload entry", "workload entry missing workload name",
            "missing required workload", "invalid or duplicate sample index", "cold sample reused service_instance_id",
            "cold sample must construct a fresh service", "duplicate invocation_id", "missing backend",
            "missing service_instance_id", "missing invocation_id", "clean_completion=False", "exit_code=2",
            "missing init_service_construction_ms", "collided with a cold service instance",
            "counted priming call", "fresh service mislabeled warm", "warm service_instance_id changed",
        ):
            with self.subTest(message=message):
                self.assertIn(message, result.stderr)

    def test_compare_refuses_shared_provenance_and_incomplete_measurement(self):
        report = compare_receipt(self.baseline)
        report.update(schema_version="old", contaminated=True, contamination_reasons=["busy host"])
        report["identities"]["candidate"].update(report["identities"]["baseline"])
        report["identities"]["candidate"]["library_sha256"] = ""
        report["identities"].update(same_root=True, same_image_and_engine_digest=True)
        cold, warm = report["comparisons"][:2]
        cold["baseline_service_instance_ids"] = ["same"] * 5
        cold["candidate_service_instance_ids"] = []
        cold["baseline_invocation_ids"] = ["same"] * 5
        warm.update(sample_count=4, baseline_median_construct_ms=1, candidate_median_construct_ms=2)
        report["priming_samples_excluded"] = {}
        report["comparisons"] = [cold, warm]
        result = self.grade("compare", report)
        self.assertEqual(result.returncode, 1)
        for message in (
            "unexpected schema_version", "marked contaminated", "non-empty contamination_reasons",
            "missing 'library_sha256'", "same_root=True", "same_image_and_engine_digest=True", "same actual image",
            "incomplete sample_count", "missing or incomplete candidate_service_instance_ids",
            "baseline_service_instance_ids not distinct", "baseline_invocation_ids missing or non-distinct",
            "service_instance_id changed across warm samples", "baseline fresh services mislabeled warm",
            "candidate fresh services mislabeled warm", "missing valid excluded priming sample",
            "missing required workload/mode pair",
        ):
            with self.subTest(message=message):
                self.assertIn(message, result.stderr)

    def test_empty_evidence_fails_closed(self):
        for kind, message in (("baseline", "zero workloads"), ("compare", "zero comparisons")):
            with self.subTest(kind=kind):
                result = self.grade(kind, {})
                self.assertEqual(result.returncode, 1)
                self.assertIn(message, result.stderr)

    def test_baseline_rejects_failed_workbook_gate_and_over_budget_median(self):
        # Failed workbook gate alone must be rejected even with an under-budget median.
        gate_failed = json.loads(json.dumps(self.baseline))
        gate_failed["workbook_gate_passed"] = False
        res_gate = self.grade("baseline", gate_failed)
        self.assertEqual(res_gate.returncode, 1)
        self.assertIn("workbook_gate_passed must be True", res_gate.stderr)

        # Over-budget median alone must be rejected even with workbook_gate_passed=True.
        over_budget = json.loads(json.dumps(self.baseline))
        for workload in over_budget["workloads"]:
            if workload["workload"] == "frozen_workbook":
                workload["warm"]["median_tool_latency_ms"] = 5400.0
                for sample in workload["warm"]["samples"]:
                    sample["tool_latency_ms"] = 5400.0
        res_budget = self.grade("baseline", over_budget)
        self.assertEqual(res_budget.returncode, 1)
        self.assertIn("exceeds 5000.0ms gate", res_budget.stderr)

        # Negative, NaN, and Infinity medians must be rejected even with workbook_gate_passed=True.
        for label, bad_median in (("negative", -1.0), ("nan", float("nan")), ("inf", float("inf")), ("ninf", float("-inf"))):
            with self.subTest(bad_median=label):
                mutated = json.loads(json.dumps(self.baseline))
                for workload in mutated["workloads"]:
                    if workload["workload"] == "frozen_workbook":
                        workload["warm"]["median_tool_latency_ms"] = bad_median
                res = self.grade("baseline", mutated)
                self.assertEqual(res.returncode, 1, f"{label} median must be rejected")

        # Reported median that disagrees with the measured sample latencies must be rejected.
        mismatched = json.loads(json.dumps(self.baseline))
        for workload in mismatched["workloads"]:
            if workload["workload"] == "frozen_workbook":
                workload["warm"]["median_tool_latency_ms"] = 100.0
        res_mismatch = self.grade("baseline", mismatched)
        self.assertEqual(res_mismatch.returncode, 1)
        self.assertIn("median_tool_latency_ms", res_mismatch.stderr)

    def test_baseline_grades_frozen_workbook_first_and_rejects_missing_or_non_numeric_median(self):
        reordered = dict(self.baseline)
        reordered["workloads"] = list(reversed(self.baseline["workloads"]))
        self.assertEqual(reordered["workloads"][0]["workload"], "frozen_workbook")
        ok = self.grade("baseline", reordered)
        self.assertEqual(ok.returncode, 0, ok.stderr)

        for bad_val in (None, "not-a-number", True):
            with self.subTest(bad_median=bad_val):
                mutated = json.loads(json.dumps(reordered))
                if bad_val is None:
                    mutated["workloads"][0]["warm"].pop("median_tool_latency_ms", None)
                else:
                    mutated["workloads"][0]["warm"]["median_tool_latency_ms"] = bad_val
                fail = self.grade("baseline", mutated)
                self.assertEqual(fail.returncode, 1)
                self.assertIn("missing or non-numeric median_tool_latency_ms", fail.stderr)

    def test_compare_rejects_priming_invocation_id_in_measured_samples(self):
        report = compare_receipt(self.baseline)
        warm = next(c for c in report["comparisons"] if c["mode"] == "warm")
        wl = warm["workload"]
        priming_id = report["priming_samples_excluded"]["candidate"][wl]["invocation_id"]
        warm["candidate_invocation_ids"][0] = priming_id
        result = self.grade("compare", report)
        self.assertEqual(result.returncode, 1)
        self.assertIn("priming invocation_id", result.stderr)
