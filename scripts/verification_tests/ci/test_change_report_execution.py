"""Change-scoped reports: the change base, budget findings, and changed-statement coverage."""

import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

import budgets
import change_report
import coverage_changes
import coverage_policy
from ci_policy import step_summary


def git(root, *args):
    subprocess.run(["git", "-C", str(root), *args], check=True, capture_output=True, text=True)


class ChangeScopeTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        git(self.root, "init", "-q", "-b", "main")
        git(self.root, "config", "user.email", "test@example.com")
        git(self.root, "config", "user.name", "Test")
        (self.root / "kept.go").write_text("a\nb\nc\nd\n")
        (self.root / "dir").mkdir()
        (self.root / "dir" / "old.ts").write_text("x\n")
        git(self.root, "add", ".")
        git(self.root, "commit", "-q", "-m", "base")
        git(self.root, "checkout", "-q", "-b", "feature")

    def test_scope_measures_the_branch_from_its_merge_base_including_untracked_work(self):
        (self.root / "kept.go").write_text("a\nB\nc\nd\ne\n")
        git(self.root, "commit", "-qam", "edit")
        (self.root / "dir" / "new.ts").write_text("1\n2\n")
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop(change_report.BASE_ENV, None)
            scope = change_report.resolve(self.root)
        self.assertEqual(scope.label, "merge base with main")
        self.assertEqual(scope.paths, ["dir/new.ts", "kept.go"])
        self.assertTrue(scope.touches(["dir"]))
        self.assertTrue(scope.touches(["kept.go"]))
        self.assertFalse(scope.touches(["dir/old.ts", "di"]))
        lines = change_report.changed_lines(self.root, scope.base, scope.paths)
        self.assertEqual(lines, {"kept.go": {2, 5}, "dir/new.ts": {1, 2}})
        git(self.root, "rm", "-q", "dir/old.ts")
        self.assertEqual(change_report.added_and_removed(self.root, scope.base), (["dir/new.ts"], ["dir/old.ts"]))

    def test_revision_range_ignores_the_working_tree(self):
        base = subprocess.check_output(["git", "-C", str(self.root), "rev-parse", "HEAD"], text=True).strip()
        (self.root / "kept.go").write_text("a\nB\nc\nd\n")
        (self.root / "dir" / "new.ts").write_text("1\n2\n3\n")
        git(self.root, "rm", "-q", "dir/old.ts")
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "edit")
        head = subprocess.check_output(["git", "-C", str(self.root), "rev-parse", "HEAD"], text=True).strip()
        (self.root / "dir" / "new.ts").write_text("working tree\n")
        (self.root / "untracked.go").write_text("x\n")
        paths = change_report.changed_paths(self.root, base, head)
        self.assertEqual(paths, ["dir/new.ts", "dir/old.ts", "kept.go"])
        self.assertEqual(change_report.changed_lines(self.root, base, paths, head),
                         {"kept.go": {2}, "dir/new.ts": {1, 2, 3}})
        self.assertEqual(change_report.added_and_removed(self.root, base, head), (["dir/new.ts"], ["dir/old.ts"]))

    def test_explicit_base_must_be_a_commit(self):
        with patch.dict(os.environ, {change_report.BASE_ENV: "no-such-ref"}):
            with self.assertRaisesRegex(RuntimeError, "is not a commit"):
                change_report.resolve(self.root)

    def test_no_main_branch_means_no_scope(self):
        git(self.root, "branch", "-q", "-m", "main", "trunk")
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop(change_report.BASE_ENV, None)
            self.assertIsNone(change_report.resolve(self.root))

    def test_ranges_collapse_consecutive_lines(self):
        self.assertEqual(change_report.ranges({7, 1, 2, 3, 5}), [(1, 3), (5, 5), (7, 7)])

    def test_github_annotations_and_summary(self):
        summary = self.root / "summary.md"
        (self.root / "f.go").write_text("x\n")
        findings = [change_report.Finding("error", "go", "uncovered", "f.go", 3, 9),
                    change_report.Finding("info", "go", "context")]
        out = io.StringIO()
        with patch.dict(os.environ, {"GITHUB_ACTIONS": "true", "GITHUB_STEP_SUMMARY": str(summary)}), redirect_stdout(out):
            change_report.emit(self.root, "Coverage", "header", findings, True)
        self.assertIn("::error file=f.go,line=3,endLine=9,title=Coverage (go)::uncovered", out.getvalue())
        self.assertNotIn("::info", out.getvalue())
        self.assertIn("### Coverage: failed", summary.read_text())
        self.assertIn("- go: context", summary.read_text())

    def test_summary_shares_bytes_across_reports_without_losing_annotations(self):
        summary = self.root / "summary.md"
        out = io.StringIO()
        notices = [change_report.Finding("notice", "suite", f"結果 {index}") for index in range(100)]
        error = change_report.Finding("error", "suite", "missing coverage")
        with patch.dict(os.environ, {"GITHUB_ACTIONS": "true", "GITHUB_STEP_SUMMARY": str(summary)}), \
                patch.object(step_summary, "STEP_SUMMARY_MAX_BYTES", 512), redirect_stdout(out):
            change_report.emit(self.root, "First", "前", [], False)
            first = summary.read_bytes()
            for _ in range(3):
                change_report.emit(self.root, "Next", "後", [*notices, error], True)
                raw = summary.read_bytes()
                self.assertLessEqual(len(raw), step_summary.STEP_SUMMARY_MAX_BYTES)
                self.assertTrue(raw.startswith(first))
                text = raw.decode("utf-8")
                self.assertLess(text.index(error.text), text.index(notices[0].text))
                self.assertNotIn(notices[-1].text, text)
        self.assertEqual(out.getvalue().count("::notice "), 3 * len(notices))
        self.assertEqual(out.getvalue().count(notices[-1].text), 6)


def report(findings, untouched=None, notes=(), warnings=()):
    return {"policy": "policy.yaml", "categories": {"files": {"unit": "lines", "warn": 10, "limit": 20}},
            "findings": findings, "untouched": untouched or {}, "notes": list(notes), "warnings": list(warnings)}


def finding(kind, artifact, measured, bound, **extra):
    """A report finding as the Go suite writes it, which says whether its kind fails the suite."""
    return {"category": "files", "id": artifact, "kind": kind, "measured": measured, "bound": bound,
            "sources": [artifact], "fails": kind in {"over_limit", "over_cap"}, **extra}


class BudgetReportTests(unittest.TestCase):
    def test_touched_artifacts_past_a_line_fail_and_name_their_source(self):
        findings = [finding("over_limit", "big.go", 25, 20),
                    finding("over_cap", "special.go", 51, 50, reason="one table per dialect")]
        lines, failed = budgets.suite_findings("maintainability", report(findings))
        self.assertTrue(failed)
        self.assertEqual([(f.level, f.path) for f in lines], [("error", "big.go"), ("error", "special.go")])
        self.assertIn("past its limit of 20", lines[0].text)
        self.assertIn("revisit the reason: one table per dialect", lines[1].text)

    def test_signals_before_the_limit_do_not_fail(self):
        findings = [finding("over_warn", "warm.go", 15, 10),
                    finding("excepted", "shell.tsx", 40, 50, reason="composition root")]
        lines, failed = budgets.suite_findings("maintainability", report(findings, untouched={"files": 3}))
        self.assertFalse(failed)
        self.assertEqual([f.level for f in lines], ["warning", "notice", "info"])
        self.assertIn("warning 10, limit 20", lines[0].text)
        self.assertIn("admitted up to 50 because: composition root", lines[1].text)
        self.assertIn("3 artifact(s) past their limit were not touched", lines[2].text)

    def test_a_warning_only_category_reports_its_warning_without_a_limit(self):
        value = report([finding("over_warn", "big_test.go", 15, 10)])
        value["categories"]["files"]["limit"] = None
        lines, failed = budgets.suite_findings("maintainability", value)
        self.assertFalse(failed)
        self.assertEqual([f.level for f in lines], ["warning"])
        self.assertIn("warning 10, no hard limit", lines[0].text)

    def test_exception_changes_and_headroom_are_reported(self):
        findings = [finding("exception_added", "big.go", 40, 0, reason="one table per dialect", previous=30),
                    finding("unneeded", "small.go", 12, 20, reason="r")]
        lines, failed = budgets.suite_findings("prompts", report(findings, warnings=["coordinator: 8% headroom"],
                                                                 notes=["worker: 36% headroom"]))
        self.assertFalse(failed)
        self.assertEqual([f.level for f in lines], ["notice", "notice", "warning", "info"])
        self.assertIn("exception raised from 30 to 40; reason: one table per dialect", lines[0].text)
        self.assertIn("remove its exception", lines[1].text)


class ChangedCoverageTests(unittest.TestCase):
    floor = {"percent": coverage_policy.percentage(70), "grace": 2}

    def test_small_gaps_pass_and_large_uncovered_changes_fail(self):
        small = coverage_changes.Unit("pkg/small")
        small.add("small.go", 3, 4, 2, False, {3})
        small.add("small.go", 5, 5, 1, True, {5})
        large = coverage_changes.Unit("pkg/large")
        large.add("large.go", 10, 12, 3, False, {10, 11, 12})
        large.add("large.go", 20, 20, 1, True, {20})
        findings, failed = coverage_changes.judge("go", {"s": small, "l": large}, self.floor)
        self.assertTrue(failed)
        errors = [f for f in findings if f.level == "error"]
        self.assertIn("pkg/large: 1 of 4 changed statements covered (25%)", errors[0].text)
        self.assertEqual((errors[1].path, errors[1].line, errors[1].end_line), ("large.go", 10, 12))
        notices = [f for f in findings if f.level == "notice"]
        self.assertEqual([(f.path, f.line, f.end_line) for f in notices], [("small.go", 3, 3)])

    def test_well_covered_change_fails_nothing(self):
        unit = coverage_changes.Unit("pkg/ok")
        for line in range(1, 11):
            unit.add("ok.go", line, line, 1, line != 1, {line})
        findings, failed = coverage_changes.judge("go", {"ok": unit}, self.floor)
        self.assertFalse(failed)
        self.assertEqual([f.level for f in findings], ["info", "notice"])

    def test_go_profiles_merge_blocks_across_test_binaries(self):
        with tempfile.TemporaryDirectory() as directory:
            profile = Path(directory) / "cover.out"
            profile.write_text("mode: set\n"
                               "example.com/m/internal/a/a.go:3.10,5.2 2 0\n"
                               "example.com/m/internal/a/a.go:3.10,5.2 2 1\n"
                               "example.com/m/internal/a/a.go:7.1,7.9 1 0\n")
            blocks = coverage_changes.read_go_profile(profile, "example.com/m")
        self.assertEqual(sorted(blocks["lycaon/internal/a/a.go"]), [("3.10", "5.2", 2, True), ("7.1", "7.9", 1, False)])

    def test_profile_union_preserves_coordinates_and_rejects_a_damaged_tail(self):
        with tempfile.TemporaryDirectory() as root:
            profile = Path(root) / "cover.out"
            for header in ("", "mode: atomic", "mode: atomic\r\n"):
                profile.write_text(header)
                with self.assertRaises(ValueError):
                    coverage_changes.read_go_profile(profile, "m")
            for first, last in ((0, 1), (1, 0), (0, 0)):
                with self.subTest(first=first, last=last):
                    rows = ["mode: atomic", f"m/a.go:1.1,1.4 1 {first}"]
                    rows.extend(["m/a.go:1.1,1.4 1 0", "m/a.go:1.5,2.3 2 0"] * 128)
                    rows.extend(["D:/other path/x.go:1.1,1.4 1 2", f"m/a.go:1.1,1.4 1 {last}"])
                    body = "\r\n".join(rows)
                    profile.write_text(body)
                    self.assertEqual(coverage_changes.read_go_profile(profile, "m"), {
                        "lycaon/a.go": [("1.1", "1.4", 1, bool(first or last)), ("1.5", "2.3", 2, False)],
                        "D:/other path/x.go": [("1.1", "1.4", 1, True)],
                    })
                    for tail in ("", "missing coordinates 1 0", "m/a.go:1.1,1.4 1 bad"):
                        profile.write_text(body + "\n" + tail + "\n")
                        with self.assertRaises(ValueError):
                            coverage_changes.read_go_profile(profile, "m")

    def test_go_measurements_name_only_packages_the_selected_tests_link(self):
        packages = {
            "m/a": {"dir": "lycaon/a", "imports": {"m/p"}, "test_imports": {"m/t"}, "tested": True},
            "m/p": {"dir": "lycaon/p", "imports": set(), "test_imports": set(), "tested": False},
            "m/t": {"dir": "lycaon/t", "imports": {"m/u"}, "test_imports": set(), "tested": False},
            "m/u": {"dir": "lycaon/u", "imports": set(), "test_imports": set(), "tested": False},
            "m/q": {"dir": "lycaon/q", "imports": set(), "test_imports": set(), "tested": False},
            "m/b": {"dir": "lycaon/b", "imports": {"m/q"}, "test_imports": set(), "tested": True},
        }
        self.assertEqual(coverage_changes.go_linked(packages, {"m/a"}), {"m/a", "m/p", "m/t", "m/u"})
        self.assertEqual(coverage_changes.go_linked(packages, set()), set())
        root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, root)
        for name in ("a", "p", "q"):
            (root / "lycaon" / name).mkdir(parents=True)
            (root / "lycaon" / name / f"{name}.go").write_text("package x\n\nfunc F() {}\n")
        scope = change_report.Scope("main", "main", ["lycaon/a/a.go", "lycaon/p/p.go", "lycaon/q/q.go"])
        with patch.object(coverage_changes, "ROOT", root), \
                patch.object(coverage_changes, "go_packages", return_value=packages), \
                patch.object(coverage_changes.verification_plan, "module_path", return_value="m"), \
                patch.object(coverage_changes, "exempt_packages", return_value=[]), \
                patch.object(coverage_changes.verification_plan, "catalog",
                             return_value={"go": {"test:short": {"exclude": "^$"}}}), \
                patch.object(coverage_changes.change_report, "changed_lines", return_value={}), \
                patch.object(coverage_changes, "measure_go", return_value={}) as measure:
            coverage_changes.run_go(scope)
        runs = {call.args[0]: (set(call.args[1]), set(call.args[2])) for call in measure.call_args_list}
        # The own pass links a's binary: a, its imports and its test imports, never the unreached q.
        self.assertEqual(runs["changes-go"], ({"m/a", "m/p"}, {"m/a"}))
        # The importer pass runs only binaries outside own; own already instrumented p.
        self.assertEqual(runs["changes-go-importers"], ({"m/q"}, {"m/b"}))
        self.assertEqual(runs["changes-go"][0] | runs["changes-go-importers"][0], {"m/a", "m/p", "m/q"})

    def witness_packages(self, module):
        """Every package a declared Portable Python witness runs, as the module's package list always holds them."""
        return {f"{module}/{path}": {"imports": set(), "test_imports": set()}
                for witness in coverage_policy.portable_python_witnesses().values() for path in witness["binaries"]}

    def test_portable_python_coverage_stages_and_selects_real_native_witnesses(self):
        module = "example.com/project"
        runtime = f"{module}/internal/pythonruntime"
        app = f"{module}/internal/app/execution"
        unrelated = f"{module}/internal/unrelated"
        packages = {
            **self.witness_packages(module),
            runtime: {"imports": set(), "test_imports": set()},
            app: {"imports": {runtime}, "test_imports": set()},
            unrelated: {"imports": set(), "test_imports": set()},
        }
        path = "lycaon/internal/pythonruntime/runtime.go"
        first = ("1.1", "2.1", 1, True)
        second = ("3.1", "4.1", 1, True)
        with patch.dict(os.environ, {coverage_changes.PORTABLE_PYTHON_COVERAGE_ROOT: ""}), \
                tempfile.TemporaryDirectory() as directory, \
                patch.object(coverage_changes, "artifact_root", return_value=Path(directory)), \
                patch.object(coverage_changes.subprocess, "run",
                             return_value=subprocess.CompletedProcess([], 0)) as stage, \
                patch.object(coverage_changes, "measure_go", side_effect=[{path: [first]}, {path: [second]}]) as measure:
            self.assertEqual(coverage_changes.measure_portable_python_go(packages, {runtime, unrelated}, module),
                             {path: [first, second]})
            self.assertEqual(list(Path(directory).iterdir()), [])
        stage_engine, stage_git = stage.call_args_list
        self.assertTrue(stage_engine.args[0][1].endswith("portable-python/stage-bundled.sh"))
        self.assertEqual(stage_engine.args[0][2], "--manifest")
        self.assertTrue(stage_engine.args[0][3].endswith("lycaon/config/runtime/portable-python/bundled-manifest.yaml"))
        self.assertTrue(stage_git.args[0][1].endswith("gitengine-fetch.sh"))
        runtime_test, installed_test = measure.call_args_list
        self.assertEqual(runtime_test.args[1:3], ({runtime}, {runtime, f"{module}/internal/portablepython"}))
        self.assertEqual(installed_test.args[1:3], ({runtime}, {app, f"{module}/test/contract/portablepython"}))
        self.assertRegex("TestPY14_ImportSurfaceSymbolChangeControl", installed_test.kwargs["selection"][1])
        runtime_env = runtime_test.kwargs["extra_env"]
        installed_env = installed_test.kwargs["extra_env"]
        self.assertTrue(runtime_env["PW_PORTABLE_PYTHON_IMAGE_DIR"].endswith("/portable-python/image"))
        self.assertTrue(runtime_env["PW_PORTABLE_PYTHON_ENGINE_DIR"].endswith("/portable-python/engine"))
        self.assertEqual(installed_env["PW_PORTABLE_PYTHON_IMAGE_DIR"], "")
        self.assertEqual(installed_env["PW_PORTABLE_PYTHON_ENGINE_DIR"], "")
        self.assertEqual(installed_env["LYCAON_ENGINE_ROOT"], runtime_env["LYCAON_ENGINE_ROOT"])
        self.assertEqual(installed_env["PW_REQUIRE_NATIVE_QUAL"], "1")

    def test_toolhost_change_selects_installed_python_terminal_witnesses(self):
        module = "example.com/project"
        host = f"{module}/internal/toolhost"
        app = f"{module}/internal/app/execution"
        packages = {
            **self.witness_packages(module),
            host: {"imports": set(), "test_imports": set()},
            app: {"imports": {host}, "test_imports": set()},
        }
        with patch.dict(os.environ, {coverage_changes.PORTABLE_PYTHON_COVERAGE_ROOT: "/prepared/python"}), \
                patch.object(coverage_changes.subprocess, "run",
                             return_value=subprocess.CompletedProcess([], 0)) as verify, \
                patch.object(coverage_changes, "measure_go", return_value={}) as measure:
            self.assertEqual(coverage_changes.measure_portable_python_go(packages, {host}, module), {})
        verify.assert_called_once()
        self.assertIn("verify-bundle", verify.call_args.args[0])
        measure.assert_called_once()
        self.assertEqual(measure.call_args.args[:3], (
            "changes-go-portable-python-installed", {host}, {app, f"{module}/test/contract/portablepython"}))
        selection = measure.call_args.kwargs["selection"][1]
        self.assertRegex("TestDirectPythonHostStopRendersAlongsideSettledEvidence", selection)
        self.assertRegex("TestManagedPythonHeldDeclineAndStalePublication", selection)
        self.assertEqual(measure.call_args.kwargs["extra_env"]["PW_QUAL_ENGINE_ROOT"], "/prepared/python")

    def test_portable_python_coverage_preserves_provisioning_and_native_failures(self):
        module = "example.com/project"
        runtime = f"{module}/internal/pythonruntime"
        packages = self.witness_packages(module)
        for stage_status in (0, 1):
            with self.subTest(stage_status=stage_status), \
                    patch.dict(os.environ, {coverage_changes.PORTABLE_PYTHON_COVERAGE_ROOT: ""}), \
                    tempfile.TemporaryDirectory() as directory, \
                    patch.object(coverage_changes, "artifact_root", return_value=Path(directory)), \
                    patch.object(coverage_changes.subprocess, "run",
                                 return_value=subprocess.CompletedProcess([], stage_status)), \
                    patch.object(coverage_changes, "measure_go", return_value=None) as measure:
                self.assertEqual(coverage_changes.measure_portable_python_go(packages, set(), module), {})
                with self.assertRaisesRegex(RuntimeError, "missing package"):
                    coverage_changes.measure_portable_python_go({}, {runtime}, module)
                self.assertIsNone(coverage_changes.measure_portable_python_go(packages, {runtime}, module))
                self.assertEqual(measure.call_count, int(stage_status == 0))

    def test_go_provision_prepares_only_relevant_changes(self):
        scope = change_report.Scope("product", "fixture", ["lycaon/internal/pythonruntime/backend.go"])
        with patch.dict(os.environ, {coverage_changes.PORTABLE_PYTHON_COVERAGE_ROOT: "/prepare/python"}), \
                patch.object(coverage_changes.change_report, "resolve", return_value=scope), \
                patch.object(coverage_changes, "stage_portable_python_coverage", side_effect=[True, False]) as stage:
            self.assertEqual(coverage_changes.main(["go", "--provision"]), 0)
            self.assertEqual(coverage_changes.main(["go", "--provision"]), 1)
            stage.assert_called_with(Path("/prepare/python"), needs_git=True)
            scope.paths = ["lycaon/internal/prompts/errors.go"]
            self.assertEqual(coverage_changes.main(["go", "--provision"]), 0)
            self.assertEqual(stage.call_count, 2)
        scope.paths = ["lycaon/internal/pythonruntime/backend.go"]
        with patch.dict(os.environ, {coverage_changes.PORTABLE_PYTHON_COVERAGE_ROOT: ""}), \
                patch.object(coverage_changes.change_report, "resolve", return_value=scope):
            self.assertEqual(coverage_changes.main(["go", "--provision"]), 2)

    def test_portable_python_coverage_uses_verified_prepared_root_without_staging(self):
        module = "example.com/project"
        runtime = f"{module}/internal/pythonruntime"
        packages = self.witness_packages(module)
        for status in (0, 1):
            with self.subTest(status=status), \
                    patch.dict(os.environ, {coverage_changes.PORTABLE_PYTHON_COVERAGE_ROOT: "/prepare/python"}), \
                    patch.object(coverage_changes.subprocess, "run",
                                 return_value=subprocess.CompletedProcess([], status)) as verify, \
                    patch.object(coverage_changes, "stage_portable_python_coverage") as stage, \
                    patch.object(coverage_changes, "measure_go", return_value={}) as measure:
                result = coverage_changes.measure_portable_python_go(packages, {runtime}, module)
                self.assertEqual(result, {} if status == 0 else None)
                stage.assert_not_called()
                arguments = verify.call_args.args[0]
                self.assertIn("verify-bundle", arguments)
                self.assertEqual(arguments[-2:], ["-root", "/prepare/python"])
                if status == 0:
                    self.assertEqual(measure.call_args.kwargs["extra_env"]["LYCAON_ENGINE_ROOT"], "/prepare/python")
                else:
                    measure.assert_not_called()

    def test_go_run_collects_child_counters_and_runs_uncached(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with patch.object(coverage_changes, "artifact_root", return_value=root), \
                    patch.object(coverage_changes.subprocess, "call", return_value=1) as call:
                self.assertIsNone(coverage_changes.measure_go("probe", {"example.com/m/a"}, {"example.com/m/a"}, "example.com/m"))
            command, env = call.call_args.args[0], call.call_args.kwargs["env"]
            self.assertIn("-count=1", command)
            self.assertIn("-covermode=atomic", command)
            children = Path(env["PW_GO_CHILD_COVERDIR"])
            self.assertEqual(children.parent.parent, root / "coverage")
            self.assertTrue(children.parent.name.startswith("probe-"))
            # Each measurement removes its own directory, so a concurrent one cannot read it.
            self.assertEqual(list((root / "coverage").iterdir()), [])

    def test_go_run_starts_packages_with_the_largest_tests_first(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name, size in (("a", 1), ("b", 3), ("c", 2), ("d", 2)):
                (root / name).mkdir()
                (root / name / "x_test.go").write_text("x" * size)
                (root / name / "x.go").write_text("x" * (10 - size))
            tested = {f"example.com/m/{name}" for name in "abcd"}
            with patch.object(coverage_changes, "artifact_root", return_value=root), \
                    patch.object(coverage_changes, "GO_DIR", root), \
                    patch.object(coverage_changes.subprocess, "call", return_value=1) as call:
                self.assertIsNone(coverage_changes.measure_go("probe", tested, tested, "example.com/m"))
            self.assertEqual(call.call_args.args[0][-4:], [f"example.com/m/{name}" for name in "bcda"])

    def test_go_child_conversion_failure_remains_a_measurement_error(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "covcounters.fixture.123.0").write_bytes(b"counters")
            failed = subprocess.CompletedProcess([], 1, "", "counter mode clash: atomic versus set")
            with patch.object(coverage_changes.subprocess, "run", return_value=failed):
                with self.assertRaisesRegex(RuntimeError, "child Go coverage conversion failed.*counter mode clash"):
                    coverage_changes.children_profile(root, root / "out")

    def test_go_child_conversion_requires_its_actual_output(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "covcounters.fixture.123.0").write_bytes(b"counters")
            with patch.object(coverage_changes.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, "", "")):
                with self.assertRaisesRegex(RuntimeError, "produced no profile"):
                    coverage_changes.children_profile(root, root / "out")

    def test_go_child_conversion_retains_convertible_real_profile_shape(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "covcounters.fixture.123.0").write_bytes(b"counters")
            output = root / "out"

            def convert(command, **_kwargs):
                output.write_text("mode: atomic\nexample.com/m/a.go:1.1,2.2 1 1\n")
                return subprocess.CompletedProcess(command, 0, "", "")

            with patch.object(coverage_changes.subprocess, "run", side_effect=convert):
                self.assertEqual(coverage_changes.children_profile(root, output), output)
            self.assertEqual(coverage_changes.read_go_profile(output, "example.com/m"),
                             {"lycaon/a.go": [("1.1", "2.2", 1, True)]})

    def test_den_coverage_executes_the_complete_suite_measuring_changed_files(self):
        changed = "lycaon-den/src/App.tsx"
        with patch.object(coverage_changes.subprocess, "call", return_value=1) as call:
            findings, failed, _ = coverage_changes.run_den(change_report.Scope("base", "test", [changed]))
        command = call.call_args.args[0]
        self.assertTrue(failed)
        self.assertEqual(findings[0].level, "error")
        self.assertNotIn("--changed", command)
        self.assertNotIn("--passWithNoTests", command)
        self.assertIn("--coverage", command)
        self.assertIn("--coverage.include=src/App.tsx", command)

    def test_policy_floors_are_read_from_the_policy_file(self):
        floor = coverage_policy.changed("go")
        self.assertGreater(floor["percent"], 0)
        self.assertGreaterEqual(floor["grace"], 0)
        self.assertEqual(coverage_policy.main(["get", "go.total"]), 0)
        self.assertEqual(coverage_policy.main(["get", "go.nothing"]), 2)


if __name__ == "__main__":
    unittest.main()


class BudgetPublicationTests(unittest.TestCase):
    def test_main_publishes_source_bound_inventory_even_when_other_suite_fails(self):
        from ci_policy.budget_snapshot import validate
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'budgets' / 'reports').mkdir(parents=True)
            inventory = {'suite': 'maintainability', 'tracking': {'schema_version': 1, 'complete': True, 'artifacts': []},
                         'findings': [], 'untouched': {}, 'warnings': [], 'notes': []}
            scope = change_report.Scope('c' * 40, 'explicit', [])
            outputs = [subprocess.CompletedProcess([], 0, 'a' * 40), subprocess.CompletedProcess([], 0, 'b' * 40)]
            with patch.object(budgets.change_report, 'resolve', return_value=scope), \
                    patch.object(budgets, 'change_set', return_value={'base': scope.base}), \
                    patch.object(budgets, 'run_suites', return_value=(1, {'maintainability': inventory})), \
                    patch.object(budgets, 'artifact_root', return_value=root), \
                    patch.object(budgets.change_report, 'git', side_effect=outputs), \
                    patch.dict(os.environ, {'GITHUB_SHA': ''}), redirect_stdout(io.StringIO()):
                self.assertEqual(budgets.main(), 1)
            value = json.loads((root / 'budgets' / 'reports' / 'maintainability.json').read_text())
            self.assertEqual(validate(value, 'a' * 40, 'b' * 40)[1], {})
