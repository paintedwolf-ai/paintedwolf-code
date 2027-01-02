"""Behavior tests for deadcode exclusion anchoring and exact Go coverage package exemptions."""

import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS = ROOT / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

import coverage_changes
import coverage_policy


class DeadcodeFilterTests(unittest.TestCase):
    def _run_filter(self, lines, exclude_file=None):
        cmd = ["bash", str(SCRIPTS / "deadcode-check.sh"), "--filter"]
        if exclude_file is not None:
            cmd.append(str(exclude_file))
        return subprocess.run(cmd, input="\n".join(lines) + "\n", text=True, capture_output=True, cwd=ROOT)

    def test_exact_intended_diagnostics_are_excluded(self):
        diagnostics = [
            "internal/boolexpr/ast.go:12:24: unreachable func: Ident.node",
            "internal/search/ast.go:44:10: unreachable func: FilterExpr.node",
            "internal/commandsurface/program_plan.go:88:1: unreachable func: PipeNode.commandNode",
            "internal/commandsurface/program_arithmetic.go:19:1: unreachable func: ArithmeticPart.wordNode",
            "internal/commandsurface/program_arithmetic.go:55:1: unreachable func: ArithmeticUnary.arithmeticNode",
            "internal/pythonnative/loader_cgo.go:101:6: unreachable func: pwNativeGoWasiCallback",
            "test/contract/helpers.go:9:1: unreachable func: unusedTestHelper",
        ]
        result = self._run_filter(diagnostics)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_near_method_names_and_suffix_paths_are_not_swallowed(self):
        cases = [
            "internal/boolexpr/ast.go:12:24: unreachable func: Ident.nodeHelper",
            "other/internal/boolexpr/ast.go:12:24: unreachable func: Ident.node",
            "internal/pythonnative/loader_cgo.go:101:6: unreachable func: pwNativeGoWasiCallbackExtra",
            "internal/commandsurface/program_plan.go:88:1: unreachable func: PipeNode.commandNodeUnused",
            "internal/test/helper.go:9:1: unreachable func: unusedInternalTestHelper",
        ]
        for line in cases:
            with self.subTest(line=line):
                result = self._run_filter([line])
                self.assertEqual(result.returncode, 1, f"expected violation for {line}")
                self.assertIn(line, result.stderr)

    def test_unanchored_exclude_pattern_is_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            exclude = Path(tmp) / "exclude.txt"
            exclude.write_text("internal/boolexpr/ast\\.go:.*: unreachable func: Ident\\.node\n", encoding="utf-8")
            result = self._run_filter(["internal/boolexpr/ast.go:12:24: unreachable func: Ident.node"], exclude)
            self.assertEqual(result.returncode, 2)
            self.assertIn("must be anchored", result.stderr)


class CoverageExemptSelectorTests(unittest.TestCase):
    def test_repository_exempt_list_validates_exact_packages(self):
        exempt = coverage_policy.exempt_packages(ROOT / "lycaon", "github.com/lycaon/lycaon")
        self.assertIn("github.com/lycaon/lycaon/internal/testutil", exempt)
        self.assertIn("github.com/lycaon/lycaon/internal/testutil/sourceoutage", exempt)
        self.assertNotIn("github.com/lycaon/lycaon/internal/browser/browsertest", exempt)
        self.assertNotIn("github.com/lycaon/lycaon/internal/db/queries", exempt)

    def test_stale_absent_and_sql_only_paths_are_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            go_dir = Path(tmp) / "lycaon"
            (go_dir / "internal/db/queries").mkdir(parents=True)
            (go_dir / "internal/db/queries/q.sql").write_text("-- sql only\n", encoding="utf-8")
            (go_dir / "internal/testonly").mkdir(parents=True)
            (go_dir / "internal/testonly/a_test.go").write_text("package testonly\n", encoding="utf-8")
            (go_dir / "go.mod").write_text("module example.com/mod\n", encoding="utf-8")

            for stale in ("internal/browser/browsertest", "internal/db/queries", "internal/testonly"):
                with self.subTest(stale=stale):
                    exempt_file = go_dir / "coverage-exempt.txt"
                    exempt_file.write_text(stale + "\n", encoding="utf-8")
                    with self.assertRaises(ValueError):
                        coverage_policy.exempt_packages(go_dir, "example.com/mod", exempt_file=exempt_file)

    def test_platform_specific_package_is_accepted_even_when_omitted_from_host_go_list(self):
        with tempfile.TemporaryDirectory() as tmp:
            go_dir = Path(tmp) / "lycaon"
            (go_dir / "internal/platformonly").mkdir(parents=True)
            (go_dir / "internal/platformonly/vol_darwin.go").write_text("//go:build darwin\npackage platformonly\n",
                                                                        encoding="utf-8")
            (go_dir / "go.mod").write_text("module example.com/mod\n", encoding="utf-8")
            exempt_file = go_dir / "coverage-exempt.txt"
            exempt_file.write_text("internal/platformonly\n", encoding="utf-8")
            exempt = coverage_policy.exempt_packages(go_dir, "example.com/mod", exempt_file=exempt_file, packages={})
            self.assertEqual(exempt, frozenset({"example.com/mod/internal/platformonly"}))

    def test_go_touched_uses_exact_identity_not_suffix_match(self):
        tiers = re.compile(r"/test/(contract|integration|security|smoke|wiring)(/|$)")
        packages = {
            "github.com/lycaon/lycaon/internal/testutil": {
                "dir": "lycaon/internal/testutil",
                "has_go_sources": True,
            },
            "github.com/lycaon/lycaon/internal/other/internal/testutil": {
                "dir": "lycaon/internal/other/internal/testutil",
                "has_go_sources": True,
            },
            "github.com/lycaon/lycaon/internal/testutil2": {
                "dir": "lycaon/internal/testutil2",
                "has_go_sources": True,
            },
        }
        changed = [
            "lycaon/internal/testutil/a.go",
            "lycaon/internal/other/internal/testutil/b.go",
            "lycaon/internal/testutil2/c.go",
        ]
        touched = coverage_changes.go_touched(
            changed,
            packages,
            tiers,
            module="github.com/lycaon/lycaon",
            exempt=frozenset({"github.com/lycaon/lycaon/internal/testutil"}),
        )
        self.assertNotIn("github.com/lycaon/lycaon/internal/testutil", touched)
        self.assertIn("github.com/lycaon/lycaon/internal/other/internal/testutil", touched)
        self.assertIn("github.com/lycaon/lycaon/internal/testutil2", touched)

    def test_coverage_packages_shell_selector_rejects_suffix_and_stale_exemptions(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / "profile.out"
            profile.write_text(
                "mode: atomic\n"
                "github.com/lycaon/lycaon/internal/testutil/a.go:1.1,2.1 10 0\n"
                "github.com/lycaon/lycaon/internal/other/internal/testutil/b.go:1.1,2.1 10 0\n"
                "github.com/lycaon/lycaon/internal/testutil2/c.go:1.1,2.1 10 0\n",
                encoding="utf-8",
            )
            env = {
                **os.environ,
                "COVERAGE_PROFILE": str(profile),
                "COVERAGE_PKG_ENFORCE": "1",
                "COVERAGE_PKG_MIN": "40",
            }
            # Run inside test-execution holding context so the script doesn't re-enter the scheduler.
            # When invoked directly from test:runner, test-execution is already holding.
            result = subprocess.run(
                ["bash", str(SCRIPTS / "coverage-packages.sh")],
                cwd=ROOT,
                env=env,
                text=True,
                capture_output=True,
            )
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertNotIn("github.com/lycaon/lycaon/internal/testutil\n", result.stdout)
            self.assertIn("github.com/lycaon/lycaon/internal/other/internal/testutil", result.stdout)
            self.assertIn("github.com/lycaon/lycaon/internal/testutil2", result.stdout)

            stale = Path(tmp) / "stale-exempt.txt"
            stale.write_text("internal/browser/browsertest\n", encoding="utf-8")
            stale_res = subprocess.run(
                ["bash", str(SCRIPTS / "coverage-packages.sh")],
                cwd=ROOT,
                env={**env, "COVERAGE_EXEMPT_FILE": str(stale)},
                text=True,
                capture_output=True,
            )
            self.assertNotEqual(stale_res.returncode, 0)
            self.assertIn("stale coverage exemption", stale_res.stderr)


if __name__ == "__main__":
    unittest.main()
