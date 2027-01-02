"""Behavior tests for Snib invariant Go coverage discovery, block merging, and changed coverage integration."""

from pathlib import Path
import sys
import tempfile
import tracemalloc
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS = ROOT / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

import coverage_changes
import coverage_policy
from verification_lifecycle import snib_coverage

MODULE = "github.com/lycaon/lycaon"
SAMPLE_PLAN = {
    "go": {
        "test:contract": {
            "packages": ["./test/contract/..."],
            "exclude": "/test/contract/(runner|hosted|release)(/|$)",
        }
    }
}


def _sample_packages():
    return {
        f"{MODULE}/internal/prompts": {
            "dir": "lycaon/internal/prompts",
            "imports": set(),
            "test_imports": set(),
            "tested": True,
        },
        f"{MODULE}/internal/extpacks": {
            "dir": "lycaon/internal/extpacks",
            "imports": set(),
            "test_imports": set(),
            "tested": True,
        },
        f"{MODULE}/internal/unrelated": {
            "dir": "lycaon/internal/unrelated",
            "imports": set(),
            "test_imports": set(),
            "tested": True,
        },
        f"{MODULE}/test/contract/invariants": {
            "dir": "lycaon/test/contract/invariants",
            "imports": {"github.com/paintedwolf-ai/snib"},
            "test_imports": {f"{MODULE}/internal/extpacks", f"{MODULE}/test/contract/invariants/promptrender"},
            "tested": True,
        },
        f"{MODULE}/test/contract/invariants/promptrender": {
            "dir": "lycaon/test/contract/invariants/promptrender",
            "imports": {f"{MODULE}/internal/prompts", f"{MODULE}/test/contract/invariants"},
            "test_imports": {f"{MODULE}/internal/prompts"},
            "tested": True,
        },
        f"{MODULE}/test/contract/security": {
            "dir": "lycaon/test/contract/security",
            "imports": {f"{MODULE}/internal/unrelated"},
            "test_imports": set(),
            "tested": True,
        },
        f"{MODULE}/test/contract/runner/smoke": {
            "dir": "lycaon/test/contract/runner/smoke",
            "imports": {"github.com/paintedwolf-ai/snib", f"{MODULE}/internal/unrelated"},
            "test_imports": set(),
            "tested": True,
        },
    }


class SnibBinaryDiscoveryTests(unittest.TestCase):
    def test_discovers_only_non_excluded_snib_contract_binaries(self):
        pkgs = _sample_packages()
        binaries = snib_coverage.snib_contract_binaries(pkgs, plan=SAMPLE_PLAN, module=MODULE)
        self.assertEqual(
            binaries,
            [
                f"{MODULE}/test/contract/invariants",
                f"{MODULE}/test/contract/invariants/promptrender",
            ],
        )

    def test_unrelated_target_selects_no_snib_binaries(self):
        pkgs = _sample_packages()
        binaries, targets = snib_coverage.select_snib_binaries_for_targets(
            pkgs, {f"{MODULE}/internal/unrelated"}, plan=SAMPLE_PLAN, module=MODULE
        )
        self.assertEqual(binaries, [])
        self.assertEqual(targets, set())

    def test_instruments_only_linked_targets_for_selected_binaries(self):
        pkgs = _sample_packages()
        binaries, targets = snib_coverage.select_snib_binaries_for_targets(
            pkgs,
            {f"{MODULE}/internal/prompts", f"{MODULE}/internal/unrelated"},
            plan=SAMPLE_PLAN,
            module=MODULE,
        )
        self.assertEqual(
            binaries,
            [
                f"{MODULE}/test/contract/invariants",
                f"{MODULE}/test/contract/invariants/promptrender",
            ],
        )
        self.assertEqual(targets, {f"{MODULE}/internal/prompts"})


class CoverProfileMergeTests(unittest.TestCase):
    def test_reading_a_profile_needs_memory_for_its_blocks_not_for_their_repeats(self):
        repeats = 2000
        rows = "".join(f"{MODULE}/internal/prompts/render.go:{n}.1,{n}.9 1 1\n" for n in range(1, 51))
        for read in (snib_coverage.parse_coverprofile, coverage_policy.read_go_coverprofile):
            with self.subTest(read=read.__name__), tempfile.TemporaryDirectory() as tmp:
                profile = Path(tmp) / "profile.out"
                with profile.open("w", encoding="utf-8") as stream:
                    stream.write("mode: atomic\n")
                    for _ in range(repeats):
                        stream.write(rows)
                tracemalloc.start()
                try:
                    read(profile)
                    _, peak = tracemalloc.get_traced_memory()
                finally:
                    tracemalloc.stop()
                self.assertLess(peak, profile.stat().st_size / 10)

    def test_merge_credits_unique_snib_execution_preserves_overlap_and_zero_hit_blocks(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp) / "base.out"
            snib = Path(tmp) / "snib.out"
            out = Path(tmp) / "merged.out"
            # Block 1: overlap (base=2, snib=3) -> counted once (4 stmts)
            # Block 2: unique Snib execution (base=0, snib=1) -> +3 stmts
            # Block 3: untouched parsed-only branch (base=0, snib=0) -> stays 0 (5 stmts)
            base.write_text(
                "mode: atomic\n"
                f"{MODULE}/internal/prompts/render.go:10.1,15.2 4 2\n"
                f"{MODULE}/internal/prompts/render.go:20.1,25.2 3 0\n"
                f"{MODULE}/internal/prompts/render.go:30.1,35.2 5 0\n",
                encoding="utf-8",
            )
            snib.write_text(
                "mode: atomic\n"
                f"{MODULE}/internal/prompts/render.go:10.1,15.2 4 3\n"
                f"{MODULE}/internal/prompts/render.go:20.1,25.2 3 1\n"
                f"{MODULE}/internal/prompts/render.go:30.1,35.2 5 0\n"
                f"{MODULE}/internal/prompts/linked_only.go:1.1,9.2 20 1\n"
                f"{MODULE}/test/contract/invariants/helper.go:1.1,2.1 2 1\n",
                encoding="utf-8",
            )
            summary = snib_coverage.merge_coverprofiles(
                base, [snib], out, restrict_to_baseline_packages=True
            )
            self.assertEqual(summary["baseline_total"], 12)
            self.assertEqual(summary["baseline_covered"], 4)
            self.assertEqual(summary["merged_total"], 32)
            self.assertEqual(summary["merged_covered"], 27)
            self.assertEqual(summary["snib_incremental_statements"], 23)
            pkg = summary["packages"][f"{MODULE}/internal/prompts"]
            self.assertEqual(pkg["total"], 32)
            self.assertEqual(pkg["baseline_covered"], 4)
            self.assertEqual(pkg["merged_covered"], 27)
            self.assertEqual(pkg["snib_delta"], 23)
            self.assertEqual(pkg["merged_percent"], 84.38)
            # Zero-hit block is preserved in merged output; out-of-scope test package is excluded.
            merged_text = out.read_text(encoding="utf-8")
            self.assertIn("render.go:30.1,35.2 5 0", merged_text)
            self.assertNotIn("test/contract/invariants/helper.go", merged_text)

    def test_merge_rejects_missing_empty_conflicting_statements_and_mode_mismatch(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp) / "base.out"
            base.write_text(f"mode: atomic\n{MODULE}/internal/p/a.go:1.1,2.1 4 1\n", encoding="utf-8")
            out = Path(tmp) / "merged.out"

            with self.assertRaises(ValueError):
                snib_coverage.merge_coverprofiles(base, [Path(tmp) / "missing.out"], out)

            empty = Path(tmp) / "empty.out"
            empty.write_text("", encoding="utf-8")
            with self.assertRaises(ValueError):
                snib_coverage.merge_coverprofiles(base, [empty], out)

            header_only = Path(tmp) / "header_only.out"
            header_only.write_text("mode: atomic\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                snib_coverage.merge_coverprofiles(base, [header_only], out)

            conflict = Path(tmp) / "conflict.out"
            conflict.write_text(f"mode: atomic\n{MODULE}/internal/p/a.go:1.1,2.1 5 1\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                snib_coverage.merge_coverprofiles(base, [conflict], out)

            wrong_mode = Path(tmp) / "wrong_mode.out"
            wrong_mode.write_text(f"mode: set\n{MODULE}/internal/p/a.go:1.1,2.1 4 1\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                snib_coverage.merge_coverprofiles(base, [wrong_mode], out)


class ChangedCoverageSnibIntegrationTests(unittest.TestCase):
    def test_failed_snib_run_fails_changed_coverage(self):
        pkgs = _sample_packages()
        scope = mock.Mock(base="main", paths=["lycaon/internal/prompts/a.go"])

        def fake_measure(name, coverpkg, tested, module, **kwargs):
            if name == "changes-go-snib":
                return None
            return {"lycaon/internal/prompts/a.go": [("10.1", "12.1", 4, True)]}

        with (
            mock.patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/internal/prompts/a.go"]),
            mock.patch.object(coverage_changes, "go_packages", return_value=pkgs),
            mock.patch.object(coverage_changes, "go_touched", return_value={f"{MODULE}/internal/prompts": ["lycaon/internal/prompts/a.go"]}),
            mock.patch.object(coverage_changes, "measure_go", side_effect=fake_measure),
            mock.patch.object(coverage_changes, "measure_portable_python_go", return_value={}),
            mock.patch.object(coverage_changes.change_report, "changed_lines", return_value={"lycaon/internal/prompts/a.go": {10, 11, 12}}),
            mock.patch.object(snib_coverage, "snib_contract_binaries", return_value=[f"{MODULE}/test/contract/invariants/promptrender"]),
        ):
            findings, failed, _ = coverage_changes.run_go(scope)
        self.assertTrue(failed)
        self.assertTrue(any("Snib invariant tests failed" in f.text for f in findings))

    def test_already_passing_package_still_credits_incremental_snib_statements(self):
        pkgs = _sample_packages()
        scope = mock.Mock(base="main", paths=["lycaon/internal/prompts/a.go"])
        calls = []

        def fake_measure(name, coverpkg, tested, module, **kwargs):
            calls.append((name, set(coverpkg), set(tested)))
            if name == "changes-go":
                # 8 of 10 covered (80%, already passes 70% floor)
                return {
                    "lycaon/internal/prompts/a.go": [
                        ("10.1", "17.1", 8, True),
                        ("20.1", "21.1", 2, False),
                    ]
                }
            if name == "changes-go-snib":
                return {
                    "lycaon/internal/prompts/a.go": [
                        ("10.1", "17.1", 8, True),
                        ("20.1", "21.1", 2, True),
                    ]
                }
            return {}

        with (
            mock.patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/internal/prompts/a.go"]),
            mock.patch.object(coverage_changes, "go_packages", return_value=pkgs),
            mock.patch.object(coverage_changes, "go_touched", return_value={f"{MODULE}/internal/prompts": ["lycaon/internal/prompts/a.go"]}),
            mock.patch.object(coverage_changes, "measure_go", side_effect=fake_measure),
            mock.patch.object(coverage_changes, "measure_portable_python_go", return_value={}),
            mock.patch.object(coverage_changes.change_report, "changed_lines",
                              return_value={"lycaon/internal/prompts/a.go": set(range(10, 22))}),
            mock.patch.object(snib_coverage, "snib_contract_binaries",
                              return_value=[f"{MODULE}/test/contract/invariants/promptrender"]),
        ):
            findings, failed, measured = coverage_changes.run_go(scope)
        self.assertFalse(failed)
        self.assertIn("+2 Snib-executed statements", measured)
        self.assertTrue(any("added +2 covered changed statement(s)" in f.text for f in findings))
        # Snib binary ran exactly once with only the linked target.
        snib_calls = [c for c in calls if c[0] == "changes-go-snib"]
        self.assertEqual(len(snib_calls), 1)
        self.assertEqual(snib_calls[0][1], {f"{MODULE}/internal/prompts"})

    def test_merge_go_blocks_fails_on_conflicting_statement_count_at_same_coordinates(self):
        first = {"lycaon/internal/prompts/a.go": [("10.1", "12.1", 4, True)]}
        second = {"lycaon/internal/prompts/a.go": [("10.1", "12.1", 5, True)]}
        with self.assertRaises(ValueError):
            coverage_changes.merge_go_blocks(first, second)

    def test_read_go_profile_rejects_empty_profile(self):
        with tempfile.TemporaryDirectory() as tmp:
            empty = Path(tmp) / "empty.out"
            empty.write_text("mode: atomic\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                coverage_changes.read_go_profile(empty, MODULE)

    def test_snib_only_importer_is_measured_and_credited(self):
        pkgs = _sample_packages()
        pkgs[f"{MODULE}/internal/prompts"]["tested"] = False
        scope = mock.Mock(base="main", paths=["lycaon/internal/prompts/a.go"])

        def fake_measure(name, coverpkg, tested, module, **kwargs):
            if name == "changes-go-snib":
                return {"lycaon/internal/prompts/a.go": [("10.1", "15.1", 6, True)]}
            raise AssertionError(f"unexpected measure call: {name}")

        with (
            mock.patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/internal/prompts/a.go"]),
            mock.patch.object(coverage_changes, "go_packages", return_value=pkgs),
            mock.patch.object(coverage_changes, "go_touched", return_value={f"{MODULE}/internal/prompts": ["lycaon/internal/prompts/a.go"]}),
            mock.patch.object(coverage_changes, "measure_go", side_effect=fake_measure),
            mock.patch.object(coverage_changes, "measure_portable_python_go", return_value={}),
            mock.patch.object(coverage_changes.change_report, "changed_lines",
                              return_value={"lycaon/internal/prompts/a.go": set(range(10, 16))}),
            mock.patch.object(snib_coverage, "snib_contract_binaries",
                              return_value=[f"{MODULE}/test/contract/invariants/promptrender"]),
        ):
            findings, failed, measured = coverage_changes.run_go(scope)
        self.assertFalse(failed)
        self.assertIn("+6 Snib-executed statements", measured)
        self.assertTrue(any("added +6 covered changed statement(s)" in f.text for f in findings))

    def test_continuation_handoff_runs_snib_in_second_stage(self):
        import json
        import os

        pkgs = _sample_packages()
        scope = mock.Mock(base="main", paths=["lycaon/internal/prompts/a.go"])
        with tempfile.TemporaryDirectory() as tmp:
            cont_file = Path(tmp) / "continuation.json"

            def stage1_measure(name, coverpkg, tested, module, **kwargs):
                self.assertEqual(name, "changes-go")
                return {
                    "lycaon/internal/prompts/a.go": [
                        ("10.1", "17.1", 8, True),
                        ("20.1", "21.1", 2, False),
                    ]
                }

            with (
                mock.patch.dict(os.environ, {"PW_TEST_STAGE_CONTINUATION": str(cont_file)}, clear=False),
                mock.patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/internal/prompts/a.go"]),
                mock.patch.object(coverage_changes, "go_packages", return_value=pkgs),
                mock.patch.object(coverage_changes, "go_touched", return_value={f"{MODULE}/internal/prompts": ["lycaon/internal/prompts/a.go"]}),
                mock.patch.object(coverage_changes, "measure_go", side_effect=stage1_measure),
                mock.patch.object(coverage_changes.change_report, "changed_lines",
                                  return_value={"lycaon/internal/prompts/a.go": set(range(10, 22))}),
                mock.patch.object(snib_coverage, "snib_contract_binaries",
                                  return_value=[f"{MODULE}/test/contract/invariants/promptrender"]),
            ):
                os.environ.pop("PW_TEST_STAGE_CONTINUE_STATE", None)
                findings1, failed1, measured1 = coverage_changes.run_go(scope)
            self.assertIsNone(findings1)
            self.assertFalse(failed1)
            self.assertTrue(cont_file.is_file())
            saved = json.loads(cont_file.read_text(encoding="utf-8"))
            self.assertEqual(saved["own"], [f"{MODULE}/internal/prompts"])

            def stage2_measure(name, coverpkg, tested, module, **kwargs):
                self.assertEqual(name, "changes-go-snib")
                return {
                    "lycaon/internal/prompts/a.go": [
                        ("10.1", "17.1", 8, True),
                        ("20.1", "21.1", 2, True),
                    ]
                }

            with (
                mock.patch.dict(os.environ, {"PW_TEST_STAGE_CONTINUE_STATE": str(cont_file)}, clear=False),
                mock.patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/internal/prompts/a.go"]),
                mock.patch.object(coverage_changes, "go_packages", return_value=pkgs),
                mock.patch.object(coverage_changes, "go_touched", return_value={f"{MODULE}/internal/prompts": ["lycaon/internal/prompts/a.go"]}),
                mock.patch.object(coverage_changes, "measure_go", side_effect=stage2_measure),
                mock.patch.object(coverage_changes, "measure_portable_python_go", return_value={}),
                mock.patch.object(coverage_changes.change_report, "changed_lines",
                                  return_value={"lycaon/internal/prompts/a.go": set(range(10, 22))}),
                mock.patch.object(snib_coverage, "snib_contract_binaries",
                                  return_value=[f"{MODULE}/test/contract/invariants/promptrender"]),
            ):
                findings2, failed2, measured2 = coverage_changes.run_go(scope)
            self.assertFalse(failed2)
            self.assertIn("+2 Snib-executed statements", measured2)


if __name__ == "__main__":
    unittest.main()
