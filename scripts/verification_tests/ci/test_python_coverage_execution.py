"""Changed scripts Python coverage, measured by real suites in a disposable repository."""

from contextlib import redirect_stdout
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import change_report
import coverage_changes
from toolchain import python_tools
import coverage_policy
from ci_policy import runner_tests

ROOT = Path(__file__).resolve().parents[3]
BASE = """\
def covered():
    return 1


def legacy(value):
    first = value + 1
    second = first * 2
    third = second - 3
    fourth = third // 2
    fifth = fourth + 5
    sixth = fifth * 3
    return sixth
"""
ADDED = """

def added(value):
    doubled = value * 2
    tripled = doubled + value
    return tripled
"""


def git(root, *args):
    return subprocess.run(["git", "-C", str(root), *args], check=True, capture_output=True, text=True).stdout.strip()


class PythonChangedCoverageTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="python-coverage-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "repo"
        self.scripts = self.root / "scripts"
        self.scripts.mkdir(parents=True)
        policy = Path(self.temp.name) / "coverage-policy.json"
        policy.write_text(json.dumps({"python": {"changed": {"percent": 70, "grace": 0}, "suites": {
            "fixture": {"start": "scripts", "pattern": "test_*execution.py"}}}}))
        (self.scripts / "sample.py").write_text(BASE)
        (self.scripts / "untouched.py").write_text("def unused():\n    return 1\n")
        self.write_test("self.assertEqual(sample.covered(), 1)")
        git(self.root, "init", "-q", "-b", "main")
        git(self.root, "config", "user.email", "test@example.com")
        git(self.root, "config", "user.name", "Test")
        git(self.root, "add", ".")
        git(self.root, "commit", "-q", "-m", "base")
        base = git(self.root, "rev-parse", "HEAD")
        for target in (patch.object(coverage_changes, "ROOT", self.root),
                       patch.object(coverage_changes, "artifact_root", return_value=Path(self.temp.name) / "artifacts"),
                       patch.object(coverage_policy, "POLICY", policy),
                       patch.dict(os.environ, {change_report.BASE_ENV: base})):
            target.start()
            self.addCleanup(target.stop)

    def write_test(self, *body):
        lines = "\n".join("        " + line for line in body)
        (self.scripts / "test_sample_execution.py").write_text(
            "import os\nfrom pathlib import Path\nimport shutil\nimport subprocess\nimport sys\n"
            "import unittest\n\nimport sample\n\n\nclass SampleTests(unittest.TestCase):\n"
            f"    def test_sample(self):\n{lines}\n")

    def run_gate(self):
        scope = change_report.resolve(self.root)
        findings, failed, _ = coverage_changes.run_python(scope)
        return findings, failed

    def test_an_untested_added_statement_fails_and_names_its_lines(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED)
        findings, failed = self.run_gate()
        self.assertTrue(failed)
        errors = [f for f in findings if f.level == "error"]
        # Importing the module runs the new `def`; the body never runs.
        self.assertIn("sample.py: 1 of 4 changed statements covered (25%)", errors[0].text)
        self.assertEqual([(f.path, f.line, f.end_line) for f in errors[1:]], [("scripts/sample.py", 16, 18)])

    def test_a_tested_added_statement_passes(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED)
        self.write_test("self.assertEqual(sample.covered(), 1)", "self.assertEqual(sample.added(2), 6)")
        out = io.StringIO()
        with patch.dict(os.environ, {"GITHUB_ACTIONS": ""}), redirect_stdout(out):
            self.assertEqual(coverage_changes.main(["python"]), 0)
        self.assertIn("Changed coverage (Python): change base", out.getvalue())
        self.assertIn("1 changed file(s)", out.getvalue())

    def test_statements_run_only_in_subprocesses_count(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED + "\n\nif __name__ == '__main__':\n    added(1)\n")
        cases = {
            # A child with no environment at all, in isolated mode, still starts measurement.
            "cleared environment": ("subprocess.run([sys.executable, '-I', 'scripts/sample.py'], env={}, check=True)",),
            # A fixture that copies the script into a disposable tree is credited to the source.
            "copied script": ("copy = Path('..', 'copy', 'scripts').resolve()", "copy.mkdir(parents=True, exist_ok=True)",
                              "shutil.copy2('scripts/sample.py', copy / 'sample.py')",
                              "python = shutil.which('python3')",
                              "subprocess.run([python, str(copy / 'sample.py')], env={'PATH': os.environ['PATH']}, "
                              "cwd=copy, check=True)"),
        }
        for name, body in cases.items():
            with self.subTest(name):
                self.write_test(*body)
                findings, failed = self.run_gate()
                self.assertFalse(failed, [f.text for f in findings])
                self.assertEqual(findings, [])

    def test_deleted_and_unchanged_lines_do_not_count(self):
        # Deleting untested statements changes no statement.
        (self.scripts / "sample.py").write_text(BASE.replace("    third = second - 3\n", ""))
        self.assertEqual(self.run_gate(), ([], False))
        # legacy() stays untested; the change only deletes two of its statements and adds a comment.
        text = BASE.replace("    third = second - 3\n    fourth = third // 2\n", "    # third and fourth retired\n")
        (self.scripts / "sample.py").write_text(text.replace("fourth + 5", "second + 5"))
        lines = change_report.changed_lines(self.root, change_report.resolve(self.root).base, ["scripts/sample.py"])
        self.assertEqual(lines, {"scripts/sample.py": {8, 9}})
        findings, failed = self.run_gate()
        self.assertTrue(failed)
        # Only the edited assignment is a changed statement; the deleted lines, the comment, and the
        # untouched untested statements and file are not.
        self.assertIn("sample.py: 0 of 1 changed statements covered (0%)", findings[0].text)
        self.assertEqual([(f.path, f.line, f.end_line) for f in findings[1:]], [("scripts/sample.py", 9, 9)])
        self.assertFalse(any("untouched" in f.text or f.path == "scripts/untouched.py" for f in findings))

    def test_failing_tests_fail_without_measuring(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED)
        self.write_test("self.assertEqual(sample.added(2), 0)")
        findings, failed = self.run_gate()
        self.assertTrue(failed)
        self.assertEqual([f.text for f in findings], ["tests failed, so changed coverage was not measured; fix the tests above"])

    def test_suites_that_never_started_coverage_fail_instead_of_reading_as_uncovered(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED)
        self.write_test("self.assertEqual(sample.added(2), 6)")
        empty = Path(self.temp.name) / "no-tools"
        empty.mkdir()
        with patch.object(python_tools, "provision", return_value=empty):
            findings, failed = self.run_gate()
        self.assertTrue(failed)
        self.assertEqual([f.text for f in findings],
                         ["sample.py: statements could not be read: coverage.py did not start in any measured suite process"])

    def test_test_code_and_files_outside_scripts_are_not_units(self):
        paths = ["scripts/sample.py", "scripts/test_sample_execution.py", "scripts/verification_tests/support.py",
                 "lycaon/tool.py", "scripts/notes.md", "scripts/gone.py"]
        (self.scripts / "verification_tests").mkdir()
        (self.scripts / "verification_tests" / "support.py").write_text("")
        (self.scripts / "notes.md").write_text("")
        self.assertEqual(coverage_changes.python_coverage.sources(self.root, paths), ["scripts/sample.py"])

    def test_native_wea_preparation_keeps_unrelated_changes_engine_free(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED)
        with patch.object(coverage_changes.subprocess, "run", wraps=subprocess.run) as calls:
            self.assertEqual(coverage_changes.main(["python", "--prepare-native-wea"]), 0)
        self.assertTrue(calls.call_args_list)
        self.assertTrue(all(call.args[0][0] == "git" for call in calls.call_args_list))

    def test_native_wea_preparation_requires_an_explicit_clean_checkout(self):
        source = self.scripts / "coordinator-benchmark/wea/tb03_tb04_sidecar_runner.py"
        source.parent.mkdir(parents=True)
        source.write_text("print('fixture')\n")
        scope = change_report.resolve(self.root)
        with patch.dict(os.environ, {"PW_WEA_COVERAGE_STATE": "relative"}):
            with self.assertRaisesRegex(RuntimeError, "absolute PW_WEA_COVERAGE_STATE"):
                coverage_changes.prepare_native_wea(scope)
        state = Path(self.temp.name) / "engine-state"
        with patch.dict(os.environ, {"PW_WEA_COVERAGE_STATE": str(state)}):
            with self.assertRaisesRegex(RuntimeError, "clean source checkout"):
                coverage_changes.prepare_native_wea(scope)
            git(self.root, "add", str(source))
            git(self.root, "commit", "-qm", "worker runner")
            marker = self.scripts / "e2e-sidecar-build.sh"
            marker.write_text('mkdir -p "$LYCAON_E2E_STATE_DIR/runtime"\n'
                              'printf "%s" "$1" > "$LYCAON_E2E_STATE_DIR/call"\n'
                              'printf "fixture" > "$LYCAON_E2E_STATE_DIR/runtime/pw-document-core"\n')
            git(self.root, "add", str(marker))
            git(self.root, "commit", "-qm", "test-only engine builder")
            self.assertEqual(coverage_changes.main(["python", "--prepare-native-wea"]), 0)
        self.assertEqual((state / "call").read_text(), "--engine-only")
        receipt = json.loads((state / "runtime/coverage-inputs.json").read_text())
        self.assertEqual(receipt, {"source": git(self.root, "rev-parse", "HEAD"),
                                  "document_core_sha256": "f16d05ec6b29248d2c61adb1e9263f78e4f7bace1b955014a2d17872cfe4064d"})

    def test_native_wea_selection_reaches_the_measured_suite(self):
        prefix = "scripts/coordinator-benchmark/wea/"
        paths = [prefix + name for name in ("tb03_tb04_sidecar_runner.py", "tb07_sidecar_runner.py",
                                            "tb07_approvals.py", "tb06_sidecar_runner.py")]
        for path in paths:
            source = self.root / path
            source.parent.mkdir(parents=True, exist_ok=True)
            source.write_text("pass\n")
        self.write_test("self.assertEqual(os.environ.get('PW_WEA_COVERAGE_SELECTION'), 'approvals,workers')")
        findings, failed = self.run_gate()
        self.assertTrue(failed)  # The fixture deliberately does not import the selected modules.
        self.assertTrue(any("tb07_approvals.py: 0 of 1 changed statements covered" in f.text for f in findings))

    def test_changed_copy_does_not_credit_original_source(self):
        (self.scripts / "sample.py").write_text(BASE + ADDED)
        # Execute a modified copy of sample.py in a temp directory instead of the real file.
        self.write_test(
            "copy = Path('..', 'mutated', 'scripts').resolve()",
            "copy.mkdir(parents=True, exist_ok=True)",
            "text = Path('scripts/sample.py').read_text() + '\\n# mutated copy\\n'",
            "(copy / 'sample.py').write_text(text)",
            "subprocess.run([sys.executable, '-c', "
            "\"import sys; sys.path.insert(0, str(sys.argv[1])); import sample; sample.added(2)\", str(copy)], check=True)",
        )
        findings, failed = self.run_gate()
        self.assertTrue(failed)
        self.assertIn("sample.py: 1 of 4 changed statements covered (25%)", findings[0].text)

    def test_changed_test_file_outside_main_runner_runs_its_suite(self):
        other = self.scripts / "harness"
        other.mkdir(parents=True)
        (other / "test_extra.py").write_text(
            "import unittest\nclass Extra(unittest.TestCase):\n    def test_ok(self):\n        self.assertTrue(True)\n"
        )
        policy = Path(self.temp.name) / "coverage-policy.json"
        policy.write_text(json.dumps({"python": {"changed": {"percent": 70, "grace": 0}, "suites": {
            "fixture": {"start": "scripts", "pattern": "test_*execution.py", "areas": ["scripts"]},
            "harness": {"start": "scripts/harness", "pattern": "test_*.py"},
        }}}))
        git(self.root, "add", "scripts/harness/test_extra.py")
        git(self.root, "commit", "-q", "-m", "add harness test")
        base = git(self.root, "rev-parse", "HEAD")
        # Modify ONLY the test file in the secondary suite.
        (other / "test_extra.py").write_text(
            "import unittest\nclass Extra(unittest.TestCase):\n    def test_ok(self):\n        self.assertEqual(1, 2)\n"
        )
        with patch.dict(os.environ, {change_report.BASE_ENV: base}):
            scope = change_report.resolve(self.root)
            findings, failed, measured = coverage_changes.run_python(scope)
        self.assertTrue(failed)
        self.assertIn("harness", measured)
        self.assertTrue(any("harness failed" in f.text for f in findings))


class ProvisionTests(unittest.TestCase):
    def test_each_requirements_file_installs_once_per_interpreter(self):
        with tempfile.TemporaryDirectory() as directory:
            requirements = Path(directory) / "requirements.txt"
            requirements.write_text("example==1.0\n")
            calls = []

            def install(command, check):
                calls.append(command)
                Path(command[command.index("--target") + 1]).mkdir()

            with patch.dict(os.environ, {"PW_BIN_DIR": str(Path(directory) / "bin")}), \
                    patch.object(python_tools.subprocess, "run", side_effect=install):
                first = python_tools.provision(requirements)
                second = python_tools.provision(requirements)
            self.assertEqual(first, second)
            self.assertEqual(len(calls), 1)
            self.assertEqual(calls[0][-2:], ["-r", str(requirements)])
            self.assertIn("--no-deps", calls[0])
            self.assertEqual((first / "ready").read_text(), "example==1.0\n")

    def test_prepared_tools_require_a_completed_matching_pin(self):
        with tempfile.TemporaryDirectory() as temporary:
            requirements = Path(temporary) / "requirements.txt"
            requirements.write_text("example==1.0\n")
            with patch.dict(os.environ, {"PW_BIN_DIR": str(Path(temporary) / "bin")}):
                with self.assertRaisesRegex(ValueError, "setup-dev preparation"):
                    python_tools.prepared(requirements)
                target = python_tools.directory(requirements)
                target.mkdir(parents=True)
                (target / "ready").write_text(requirements.read_text())
                self.assertEqual(python_tools.prepared(requirements), target)
                requirements.write_text("example==2.0\n")
                with self.assertRaises(ValueError):
                    python_tools.prepared(requirements)

    def test_provisioning_installs_the_pin_and_every_suite_requirement(self):
        with patch.object(python_tools, "select_python", return_value=Path(sys.executable)), \
                patch.object(python_tools, "provision") as provision:
            self.assertEqual(coverage_changes.main(["python", "--provision"]), 0)
        installed = [call.args[0] for call in provision.call_args_list]
        self.assertEqual(installed, [coverage_changes.python_coverage.REQUIREMENTS,
                                     ROOT / "scripts/ci_policy/runner-requirements.txt",
                                     ROOT / "scripts/generation/requirements-test.txt",
                                     ROOT / "scripts/generation/requirements-conversion-test.txt",
                                     ROOT / "scripts/portable-python/requirements-test.txt",
                                     ROOT / "scripts/coordinator-benchmark/requirements.txt",
                                     ROOT / "scripts/bialy/custom_model/requirements-test.txt"])
        self.assertTrue(all(call.kwargs.get("python") == Path(sys.executable) for call in provision.call_args_list))
        with patch("sys.stderr"), self.assertRaises(SystemExit):
            coverage_changes.main(["den", "--provision"])

    def test_requires_python_specifier_matching_and_errors(self):
        self.assertTrue(python_tools.version_satisfies("3.12.16", ">=3.12,<3.14"))
        self.assertFalse(python_tools.version_satisfies("3.15.3", ">=3.12,<3.14"))
        self.assertFalse(python_tools.version_satisfies("3.14.0", ">=3.12,<3.14"))
        self.assertTrue(python_tools.version_satisfies("3.12.8", "==3.12.*"))
        self.assertFalse(python_tools.version_satisfies("3.13.0", "==3.12.*"))
        self.assertTrue(python_tools.version_satisfies("3.12.5", "~=3.12.0"))
        self.assertFalse(python_tools.version_satisfies("3.13.0", "~=3.12.0"))
        self.assertTrue(python_tools.version_satisfies("3.12.5", "!=3.12.0,<=3.12.5,>3.12.4"))
        self.assertFalse(python_tools.version_satisfies("3.12.0a1", ">=3.12,<3.14"))
        for bad in ("", "invalid", ">=3.12.*", "~=3"):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                python_tools.version_satisfies("3.12.0", bad)

    def test_select_python_prefers_compatible_parent_and_resolves_incompatible_parent(self):
        with tempfile.TemporaryDirectory() as directory:
            project = Path(directory)
            self.assertIsNone(python_tools.declared_python_spec(project))
            (project / "pyproject.toml").write_text('[project]\nname = "demo"\n')
            self.assertIsNone(python_tools.declared_python_spec(project))
            (project / "pyproject.toml").write_text('[project]\nrequires-python = ""\n')
            with self.assertRaises(ValueError):
                python_tools.declared_python_spec(project)

            (project / "pyproject.toml").write_text('[project]\nrequires-python = ">=3.12,<3.14"\n')
            python_tools._resolve_spec.cache_clear()
            with patch.object(python_tools.platform, "python_version", return_value="3.12.16"), \
                    patch.object(python_tools, "_resolve_spec") as resolve:
                selected = python_tools.select_python(project)
            self.assertEqual(selected, Path(sys.executable))
            resolve.assert_not_called()

            alt = Path("/opt/py312/bin/python3.12")
            python_tools._resolve_spec.cache_clear()
            with patch.object(python_tools.platform, "python_version", return_value="3.15.3"), \
                    patch.object(python_tools, "_find_with_uv", return_value=alt), \
                    patch.object(python_tools, "_interpreter_version", return_value="3.12.16"):
                selected = python_tools.select_python(project)
            self.assertEqual(selected, alt)

            python_tools._resolve_spec.cache_clear()
            with patch.object(python_tools.platform, "python_version", return_value="3.15.3"), \
                    patch.object(python_tools, "_find_with_uv", return_value=alt), \
                    patch.object(python_tools, "_interpreter_version", return_value="3.15.3"):
                with self.assertRaisesRegex(RuntimeError, "does not satisfy requires-python"):
                    python_tools.select_python(project)

            python_tools._resolve_spec.cache_clear()
            with patch.object(python_tools.platform, "python_version", return_value="3.15.3"), \
                    patch.object(python_tools, "_find_with_uv", return_value=None):
                with self.assertRaisesRegex(RuntimeError, "requires-python '>=3.12,<3.14'"):
                    python_tools.select_python(project)

    def test_uv_find_prefers_installed_before_install_and_probe_works(self):
        python_tools._probe_interpreter.cache_clear()
        version_str, version_text, platform_name = python_tools._probe_interpreter(sys.executable)
        self.assertEqual(version_str, python_tools.platform.python_version())
        self.assertTrue(version_text)
        self.assertTrue(platform_name)

        calls = []
        responses = iter([
            subprocess.CompletedProcess(["uv"], 1, stdout=""),
            subprocess.CompletedProcess(["uv"], 0, stdout=""),
            subprocess.CompletedProcess(["uv"], 0, stdout="/opt/py312/bin/python3.12\n"),
        ])

        def fake_run(command, **kwargs):
            calls.append(command)
            return next(responses)

        with patch.object(python_tools.shutil, "which", return_value="/usr/bin/uv"), \
                patch.object(python_tools.subprocess, "run", side_effect=fake_run):
            self.assertEqual(python_tools._find_with_uv(">=3.12,<3.14"), Path("/opt/py312/bin/python3.12"))
        self.assertEqual(calls, [
            ["/usr/bin/uv", "python", "find", "--no-python-downloads", ">=3.12,<3.14"],
            ["/usr/bin/uv", "python", "install", ">=3.12,<3.14"],
            ["/usr/bin/uv", "python", "find", "--no-python-downloads", ">=3.12,<3.14"],
        ])

    def test_directory_and_provision_isolate_cache_abi_by_interpreter(self):
        with tempfile.TemporaryDirectory() as directory:
            requirements = Path(directory) / "requirements.txt"
            requirements.write_text("example==1.0\n")
            alt = Path(directory) / "python3.12"
            calls = []

            def fake_run(command, **kwargs):
                calls.append(command)
                Path(command[command.index("--target") + 1]).mkdir()
                return subprocess.CompletedProcess(command, 0)

            with patch.dict(os.environ, {"PW_BIN_DIR": str(Path(directory) / "bin")}), \
                    patch.object(python_tools, "_probe_interpreter",
                                 return_value=("3.12.16", "3.12.16 (alt)", "macosx-15.0-arm64")), \
                    patch.object(python_tools.subprocess, "run", side_effect=fake_run):
                parent_dir = python_tools.directory(requirements)
                alt_dir = python_tools.directory(requirements, python=alt)
                self.assertNotEqual(parent_dir, alt_dir)
                provisioned = python_tools.provision(requirements, python=alt)
            self.assertEqual(provisioned, alt_dir)
            self.assertEqual(len(calls), 1)
            self.assertEqual(calls[0][:4], [str(alt), "-m", "pip", "install"])
            self.assertIn("--no-deps", calls[0])

    def test_unmeasured_run_scopes_selected_python_on_child_path_only(self):
        with tempfile.TemporaryDirectory(prefix="python-unmeasured-path-") as temp_dir:
            root = Path(temp_dir) / "repo"
            suite_dir = root / "scripts" / "declared"
            suite_dir.mkdir(parents=True)
            alt_bin = Path(temp_dir) / "alt-python"
            alt_bin.symlink_to(sys.executable)
            (suite_dir / "test_path.py").write_text(
                "import os, shutil, subprocess, sys, unittest\n"
                "from pathlib import Path\n"
                "class T(unittest.TestCase):\n"
                "    def test_path_child(self):\n"
                "        found = shutil.which('python3')\n"
                "        self.assertIsNotNone(found)\n"
                f"        self.assertEqual(Path(found).resolve(), Path({str(alt_bin)!r}).resolve())\n"
                "        out = subprocess.check_output([found, '-c', 'import platform; print(platform.python_version())'], text=True).strip()\n"
                f"        self.assertEqual(out, {python_tools.platform.python_version()!r})\n"
            )
            before_path = os.environ.get("PATH")
            suites = {"declared": {"start": "scripts/declared", "pattern": "test_*.py"}}
            with patch.object(python_tools, "select_python", return_value=alt_bin), \
                    patch.object(python_tools, "same_interpreter", side_effect=lambda p: p is None or Path(p) != alt_bin), \
                    patch("builtins.print"):
                failed = coverage_changes.python_coverage.run(root, suites)
            self.assertEqual(failed, [])
            self.assertEqual(os.environ.get("PATH"), before_path)

    def test_mixed_suite_measurement_unions_coverage_across_selected_interpreters(self):
        with tempfile.TemporaryDirectory(prefix="python-mixed-suites-") as temp_dir:
            root = Path(temp_dir) / "repo"
            plain = root / "scripts" / "plain"
            declared = root / "scripts" / "declared"
            plain.mkdir(parents=True)
            declared.mkdir(parents=True)
            (plain / "mod_plain.py").write_text("def plain_fn(x):\n    return x + 1\n")
            (plain / "test_plain.py").write_text(
                "import unittest\nimport mod_plain\n"
                "class T(unittest.TestCase):\n"
                "    def test_ok(self): self.assertEqual(mod_plain.plain_fn(1), 2)\n"
            )
            (declared / "pyproject.toml").write_text('[project]\nrequires-python = ">=3.10"\n')
            (declared / "mod_decl.py").write_text(
                "def decl_fn(x):\n    return x * 2\n\n"
                "if __name__ == '__main__':\n    decl_fn(3)\n"
            )
            (declared / "test_decl.py").write_text(
                "import subprocess, sys, unittest\n"
                "class T(unittest.TestCase):\n"
                "    def test_child(self):\n"
                "        res = subprocess.run([sys.executable, '-I', 'scripts/declared/mod_decl.py'], env={}, check=True)\n"
                "        self.assertEqual(res.returncode, 0)\n"
            )
            alt_bin = Path(temp_dir) / "alt-python"
            alt_bin.symlink_to(sys.executable)
            suites = {
                "plain": {"start": "scripts/plain", "pattern": "test_*.py"},
                "declared": {"start": "scripts/declared", "pattern": "test_*.py"},
            }
            files = ["scripts/plain/mod_plain.py", "scripts/declared/mod_decl.py"]
            work = Path(temp_dir) / "work"

            def fake_select(project_dir, **kwargs):
                if Path(project_dir) == declared:
                    return alt_bin
                return Path(sys.executable)

            with patch.object(python_tools, "select_python", side_effect=fake_select), \
                    patch.object(python_tools, "same_interpreter", side_effect=lambda p: p is None or Path(p) != alt_bin):
                measurements = coverage_changes.python_coverage.measure(root, files, suites, work)
            self.assertIsNotNone(measurements)
            self.assertEqual(set(measurements.keys()), set(files))
            self.assertIn(2, measurements["scripts/plain/mod_plain.py"].executed)
            self.assertIn(2, measurements["scripts/declared/mod_decl.py"].executed)
            self.assertTrue((work / "env-0" / "python").is_dir())
            self.assertTrue((work / "env-1" / "python").is_dir())

class DeclaredSuiteTests(unittest.TestCase):
    def test_runner_suite_is_the_test_runner_discovery(self):
        suite = coverage_policy.python_suites()["test:runner"]
        self.assertEqual(runner_tests.discovery_arguments([]),
                         ["unittest", "discover", "-s", str(ROOT / suite["start"]), "-p", suite["pattern"]])

    def test_selected_runner_and_its_isolated_children_receive_declared_packages(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts = root / "scripts"
            scripts.mkdir()
            packages = root / "packages"
            packages.mkdir()
            (packages / "declared_tool.py").write_text("value = 42\n")
            (root / "ambient_tool.py").write_text("value = -1\n")
            (scripts / "test_tools.py").write_text("""
import subprocess
import sys
import unittest
import declared_tool

class ToolTests(unittest.TestCase):
    def test_selected(self):
        self.assertEqual(declared_tool.value, 42)
        subprocess.run([sys.executable, "-I", "-c",
                        "import declared_tool, importlib.util, pathlib; "
                        "assert importlib.util.find_spec('ambient_tool') is None; "
                        "pathlib.Path('observed').write_text(str(declared_tool.value))"], env={}, check=True)

    def test_unselected(self):
        self.fail("Selection was lost")
""")
            suite = {"start": "scripts", "pattern": "test_*.py", "requirements": "requirements.txt"}
            with patch.object(runner_tests, "SCRIPTS", scripts), \
                    patch.object(coverage_policy, "python_suites", return_value={"test:runner": suite}), \
                    patch.object(python_tools, "provision") as provision, \
                    patch.object(python_tools, "prepared", return_value=packages) as prepared:
                runner_tests.main(["--provision"])
                provision.assert_called_once_with(root / suite["requirements"])
                prepared.assert_not_called()
                runner_tests.main(["-k", "test_selected"])
                prepared.assert_called_once_with(root / suite["requirements"])
            self.assertEqual((root / "observed").read_text(), "42")

    def test_every_suite_runs_with_its_requirements_and_failures_are_named(self):
        suites = {"test:runner": {"start": "scripts", "pattern": "test_*execution.py", "requirements": "runner.txt",
                                  "entry": "scripts/ci_policy/runner_tests.py"},
                  "harness": {"start": "scripts/harness/", "pattern": "test_*.py"}}

        verdicts = {"-m": 1, str(ROOT / "scripts/ci_policy/runner_tests.py"): 0}
        with patch.object(python_tools, "select_python", return_value=Path(sys.executable)), \
                patch.object(python_tools, "provision", side_effect=lambda requirements, **_: Path("/tools") / requirements.name), \
                patch.dict(os.environ, {"PYTHONPATH": "scripts"}), patch("builtins.print"), \
                patch.object(subprocess, "call", side_effect=lambda command, **_: verdicts[command[1]]) as call:
            failed = coverage_changes.python_coverage.run(ROOT, suites)
        self.assertEqual(failed, ["harness"])
        self.assertEqual([c.args[0][1:] for c in call.call_args_list],
                         [["-m", "unittest", "discover", "-s", "scripts/harness", "-p", "test_*.py"],
                          [str(ROOT / "scripts/ci_policy/runner_tests.py")]])
        # Each suite sees its own requirements and never the coverage tools.
        self.assertEqual([c.kwargs["env"]["PYTHONPATH"] for c in call.call_args_list],
                         ["scripts", os.pathsep.join(["/tools/runner.txt", "scripts"])])
        self.assertEqual({c.kwargs["cwd"] for c in call.call_args_list}, {ROOT})

    def test_the_runner_runs_every_declared_suite_unmeasured_on_request(self):
        for failed, exits in (([], False), (["harness"], True)):
            with self.subTest(failed=failed), \
                    patch.object(runner_tests.python_coverage, "run", return_value=failed) as run, \
                    patch.object(runner_tests.subprocess, "call") as discovery:
                if exits:
                    with self.assertRaisesRegex(SystemExit, "harness"):
                        runner_tests.main([runner_tests.EVERY_SUITE])
                else:
                    runner_tests.main([runner_tests.EVERY_SUITE])
            run.assert_called_once_with(ROOT, coverage_policy.python_suites())
            discovery.assert_not_called()

    def test_suites_need_a_start_and_pattern(self):
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / "policy.json"
            for suites in ({}, {"x": {"start": "scripts"}}, {"x": {"start": "scripts", "pattern": "", "other": "y"}}):
                policy.write_text(json.dumps({"python": {"suites": suites}}))
                with self.subTest(suites=suites), patch.object(coverage_policy, "POLICY", policy), \
                        self.assertRaises(ValueError):
                    coverage_policy.python_suites()

    def test_runner_refuses_orphan_test_files_and_repo_has_none(self):
        self.assertEqual(coverage_changes.python_coverage.orphan_test_files(ROOT, coverage_policy.python_suites()), [])
        with tempfile.TemporaryDirectory() as directory:
            repo = Path(directory)
            (repo / "scripts").mkdir()
            (repo / "scripts" / "test_orphan.py").write_text("import unittest\n")
            suites = {"main": {"start": "scripts", "pattern": "test_*execution.py"}}
            self.assertEqual(
                coverage_changes.python_coverage.orphan_test_files(repo, suites),
                ["scripts/test_orphan.py"],
            )

    def test_portable_python_witness_checks_missing_no_match_all_skipped_and_conditional_targets(self):
        module = "github.com/lycaon/lycaon"
        packages = {
            f"{module}/internal/tools/native/literal": {"dir": "lycaon/internal/tools/native/literal", "deps": [], "tested": True},
            f"{module}/internal/toolhost": {"dir": "lycaon/internal/toolhost", "deps": [], "tested": True},
            f"{module}/test/contract/database": {"dir": "lycaon/test/contract/database", "deps": [f"{module}/internal/tools/native/literal"], "tested": True},
            f"{module}/test/wiring/commands": {"dir": "lycaon/test/wiring/commands", "deps": [f"{module}/internal/toolhost"], "tested": True},
        }
        # Conditional target native/literal alone triggers database witness.
        with patch.object(coverage_policy, "portable_python_witnesses", return_value={
            "database": {
                "binaries": ["test/contract/database"],
                "tests": "^Test",
                "when_targets": ["internal/tools/native/literal"],
            },
            "pytest-http": {
                "binaries": ["test/wiring/commands"],
                "tests": "^TestPytest$",
                "when_targets": ["internal/toolhost"],
            },
        }):
            runs_literal = list(coverage_changes.portable_python_coverage_runs(
                packages, {f"{module}/internal/tools/native/literal"}, module,
            ))
            self.assertEqual([name for name, *_ in runs_literal], ["database"])
            runs_toolhost = list(coverage_changes.portable_python_coverage_runs(
                packages, {f"{module}/internal/toolhost"}, module,
            ))
            self.assertEqual([name for name, *_ in runs_toolhost], ["pytest-http"])

        # Missing required witness package raises with the witness name.
        with patch.object(coverage_policy, "portable_python_witnesses", return_value={
            "database": {
                "binaries": ["test/contract/missing_pkg"],
                "tests": "^Test",
                "when_targets": ["internal/tools/native/literal"],
            },
        }):
            with self.assertRaisesRegex(RuntimeError, "database"):
                list(coverage_changes.portable_python_coverage_runs(
                    packages, {f"{module}/internal/tools/native/literal"}, module,
                ))

        # _has_passed_go_test rejects no-match and all-skipped logs, accepts >=1 passed test.
        with tempfile.TemporaryDirectory() as directory:
            no_match = Path(directory) / "no_match.json"
            no_match.write_text('{"Action":"pass","Package":"p"}\n', encoding="utf-8")
            self.assertFalse(coverage_changes._has_passed_go_test(no_match))

            all_skipped = Path(directory) / "skipped.json"
            all_skipped.write_text('{"Action":"skip","Package":"p","Test":"TestA"}\n{"Action":"pass","Package":"p"}\n', encoding="utf-8")
            self.assertFalse(coverage_changes._has_passed_go_test(all_skipped))

            passed = Path(directory) / "passed.json"
            passed.write_text('{"Action":"pass","Package":"p","Test":"TestA"}\n{"Action":"pass","Package":"p"}\n', encoding="utf-8")
            self.assertTrue(coverage_changes._has_passed_go_test(passed))


if __name__ == "__main__":
    unittest.main()
