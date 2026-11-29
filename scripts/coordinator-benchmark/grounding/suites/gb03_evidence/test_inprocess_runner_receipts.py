from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from . import v02_inprocess_runner as v02
from . import v07_inprocess_runner as v07


class InProcessRunnerReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()
        self.product = self.root / "product"
        self.product.mkdir()

    def arguments(self, out):
        return ["--product-root", str(self.product), "--out-dir", str(out),
                "--expected-commit", "fixture-commit", "--expected-tree", "fixture-tree"]

    def read_rows(self, path):
        return [json.loads(line) for line in path.read_text().splitlines() if line]

    def test_v02_preserves_raw_divergence_and_detects_missing_generated_case(self):
        out = self.root / "v02"
        divergence = {"passed": False, "instance_index": 1, "minted_tags": ["read#1"]}

        def managed(plan, *, out_dir, expected_count, results_path):
            self.assertEqual(plan.expected_commit, "fixture-commit")
            self.assertEqual(plan.expected_tree, "fixture-tree")
            self.assertEqual(plan.run_pattern, "^TestGB03V02InProcessLookalikes$")
            self.assertEqual(expected_count, 3)
            staged, case_file = next(iter(plan.input_files.items()))
            self.assertEqual(staged.name, "gb03_v02_cases.jsonl")
            self.assertEqual(out_dir, out / "managed-v02")
            expected = self.read_rows(case_file)
            self.assertEqual([case["instance_index"] for case in expected], [0, 1, 2])
            self.assertTrue(all(case["imitated_markers"] for case in expected))
            results_path.write_text(json.dumps({"passed": True, "instance_index": 0}) + "\n\n"
                                    + json.dumps(divergence) + "\n")
            return {"returncode": 0, "verified": {"commit": plan.expected_commit, "tree": plan.expected_tree}}

        with patch.object(v02, "run_inprocess_plan", side_effect=managed), redirect_stdout(StringIO()) as stdout:
            self.assertEqual(v02.main(self.arguments(out) + ["--count", "3"]), 1)
        result = json.loads(stdout.getvalue())
        self.assertEqual(result["executed_instances"], 2)
        self.assertEqual(result["requested_instances"], 3)
        self.assertEqual(result["passed_instances"], 1)
        self.assertFalse(result["passed"])
        self.assertEqual(result["sample_divergences"], [divergence])
        self.assertEqual(self.read_rows(out / "v02-divergences-20261127.jsonl"), [divergence])
        self.assertEqual(json.loads((out / "gb03-v02-inprocess-summary-20261127.json").read_text()), result)

    def test_v07_requires_every_restart_or_refusal_selector(self):
        selectors = v07.V07_INPROCESS_SELECTORS

        for omit_last in (True, False):
            with self.subTest(omit_last=omit_last):
                out = self.root / str(omit_last)

                def managed(plan, *, out_dir, expected_count, results_path):
                    self.assertEqual(plan.packages, ("./internal/session/store",))
                    self.assertEqual(plan.expected_tree, "fixture-tree")
                    self.assertEqual(out_dir, out / "managed-v07")
                    self.assertEqual(expected_count, len(selectors))
                    rows = selectors[:-1] if omit_last else selectors
                    results_path.write_text("\n" + "\n".join(
                        json.dumps({"passed": True, "selector": selector}) for selector in reversed(rows)
                    ))
                    return {"returncode": 0, "verified": {"commit": plan.expected_commit, "tree": plan.expected_tree}}

                with patch.object(v07, "run_inprocess_plan", side_effect=managed), redirect_stdout(StringIO()) as stdout:
                    self.assertEqual(v07.main(self.arguments(out)), int(omit_last))
                result = json.loads(stdout.getvalue())
                self.assertEqual(result["expected_slots"], list(selectors))
                self.assertEqual(result["executed_slots"], len(selectors) - int(omit_last))
                self.assertEqual(result["passed"], not omit_last)
                self.assertEqual(self.read_rows(out / "v07-inprocess-divergences.jsonl"), [])
