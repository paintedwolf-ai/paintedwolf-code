import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

from verification_tests import support

SCRIPT = support.SCRIPT
PLAN_ENVIRONMENT = json.loads(SCRIPT.with_name("verification-plan.json").read_text())["environment"]
REQUIREMENT_SWITCHES = tuple(PLAN_ENVIRONMENT["requirement_switches"])
REQUIREMENT_TOOLS = tuple(PLAN_ENVIRONMENT["requirement_tools"])


class ManifestReplayRequirementsTests(support.BatchFixture):
    @classmethod
    def setUpClass(cls):
        super().setUpClass()
        cls.cache = cls.enterClassContext(tempfile.TemporaryDirectory())
        cls.goroot = subprocess.check_output(
            ["go", "env", "GOROOT"], cwd=SCRIPT.parent.parent / "lycaon", text=True
        ).strip()

    def setUp(self):
        super().setUp()
        for name in (
            "task.sh",
            "analysis_tools.py",
            "go-test-digest.sh",
            "go-test-failed.sh",
            "go-test-exec.py",
            "test-digest.py",
            "test-run-manifest.py",
            "process-group-watchdog.py",
            "verification_timings.py",
        ):
            shutil.copy2(SCRIPT.with_name(name), self.scripts / name)
        (self.scripts / "document-core-env.sh").write_text(
            "#!/usr/bin/env bash\nexport LYCAON_DOCUMENT_CORE_BINARY=/nonexistent/document-core\n"
        )
        shutil.copy2(SCRIPT.parent.parent / "task", self.repo / "task")
        from artifact_paths import bin_dir

        task_src = bin_dir(SCRIPT.parent.parent) / "task"
        bin_dir_target = self.root / "bin"
        bin_dir_target.mkdir(parents=True, exist_ok=True)
        shutil.copy2(task_src, bin_dir_target / "task")
        self.env["PW_BIN_DIR"] = str(bin_dir_target)
        (self.tools / "go").unlink()
        self.env.update(
            GOCACHE=self.cache,
            GOROOT=self.goroot,
            PATH=str(Path(self.goroot) / "bin") + os.pathsep + os.environ["PATH"],
        )
        live = json.loads(SCRIPT.with_name("verification-plan.json").read_text())
        self.catalog["environment"] = live["environment"]
        self.catalog["go"]["test:digest"]["report_all_failures"] = True
        self.catalog["resources"]["test:failed"] = live["resources"]["test:failed"]
        self.save_catalog()

        version = next(
            line
            for line in (SCRIPT.parent.parent / "lycaon" / "go.mod").read_text().splitlines()
            if line.startswith("go ")
        )
        (self.repo / "lycaon" / "go.mod").write_text("module fixture\n\n" + version + "\n")
        (self.repo / "Taskfile.yml").write_text(
            "version: '3'\n"
            "tasks:\n"
            "  test:digest:\n"
            "    cmds:\n"
            "      - python3 scripts/test-execution.py plan -- test:digest -- {{.CLI_ARGS}}\n"
            "  test:failed:\n"
            "    cmds:\n"
            "      - bash scripts/go-test-failed.sh\n"
        )

    def _write_switch_package(self, pkg_name: str, switch_name: str, tool_var: str = "") -> None:
        package = self.repo / "lycaon" / pkg_name
        package.mkdir(parents=True, exist_ok=True)
        tool_check = ""
        if tool_var:
            tool_check = (
                f'\tif got := os.Getenv("{tool_var}"); got == "" {{\n'
                f'\t\tt.Fatalf("expected {tool_var} to be restored on replay")\n'
                f"\t}}\n"
            )
        (package / "require_test.go").write_text(
            f'package {pkg_name}\n\nimport (\n\t"os"\n\t"testing"\n)\n\n'
            f"func TestRequiredCapability(t *testing.T) {{\n"
            f'\tif os.Getenv("{switch_name}") == "1" {{\n'
            f"{tool_check}"
            f'\t\tt.Fatalf("{switch_name} required capability missing")\n'
            f"\t}}\n"
            f'\tt.Skip("{switch_name} not set; optional capability skipped")\n'
            f"}}\n"
        )
        self.git("add", ".")
        self.git(
            "-c",
            "user.name=Verification fixture",
            "-c",
            "user.email=fixture@example.invalid",
            "commit",
            "-qm",
            f"Add {pkg_name} fixture",
        )

    def _run_digest_then_replay(self, pkg_name: str, first_env_extra: dict[str, str]):
        first_env = dict(self.env)
        for key in REQUIREMENT_SWITCHES + REQUIREMENT_TOOLS:
            first_env.pop(key, None)
        first_env.update(first_env_extra)
        self.queue.resume()
        first = self.run_queued(
            [str(self.repo / "task"), "test:digest", "--", f"./{pkg_name}"],
            cwd=self.repo,
            env=first_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.assertEqual(
            first.returncode,
            1,
            f"initial run with {first_env_extra} must fail; stdout={first.stdout}\nstderr={first.stderr}",
        )
        pointer_path = self.artifacts / "last-run" / "latest-go-failure"
        self.assertTrue(
            pointer_path.exists(),
            f"missing {pointer_path}; stdout={first.stdout}\nstderr={first.stderr}",
        )
        pointer = pointer_path.read_text().strip()
        manifest_path = self.artifacts / "last-run" / pointer / "manifest.json"
        manifest = json.loads(manifest_path.read_text())

        replay_env = dict(self.env)
        for key in REQUIREMENT_SWITCHES + REQUIREMENT_TOOLS:
            replay_env.pop(key, None)
        for key in first_env_extra:
            replay_env.pop(key, None)
        replay = self.run_queued(
            ["bash", "scripts/go-test-failed.sh"],
            cwd=self.repo,
            env=replay_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        return manifest, replay

    def test_repeat_preserves_all_declared_requirement_switches(self):
        self.assertTrue(REQUIREMENT_SWITCHES, "verification-plan.json must declare requirement_switches")
        for required_switch in (
            "LYCAON_BROWSER_REQUIRED",
            "LYCAON_GIT_PARITY_REQUIRED",
            "LYCAON_OCR_REQUIRED",
            "LYCAON_SCANNER_SUITE_REQUIRED",
            "PW_REQUIRE_NATIVE_QUAL",
            "PW_CONFINE_REQUIRED",
            "PW_NIX_REGISTRAR_REQUIRED",
        ):
            self.assertIn(required_switch, REQUIREMENT_SWITCHES)
        for index, switch_name in enumerate(REQUIREMENT_SWITCHES):
            with self.subTest(switch=switch_name):
                pkg_name = f"reqswitch{index}"
                self._write_switch_package(pkg_name, switch_name)
                manifest, replay = self._run_digest_then_replay(pkg_name, {switch_name: "1"})
                self.assertEqual(
                    manifest["environment"].get(switch_name),
                    "1",
                    f"manifest must record {switch_name}=1",
                )
                self.assertEqual(
                    replay.returncode,
                    1,
                    f"replay without {switch_name} in shell must still fail:\n{replay.stdout}\n{replay.stderr}",
                )
                replay_output = replay.stdout + "\n" + replay.stderr
                self.assertIn(
                    "TestRequiredCapability",
                    replay_output,
                    f"replay for {switch_name} must report the real test failure:\n{replay_output}",
                )
                self.assertNotIn(
                    "skipped on repeat",
                    replay_output,
                    f"replay for {switch_name} must fail in the test, not skip:\n{replay_output}",
                )

    def test_repeat_records_tool_paths_and_refuses_when_missing(self):
        for pkg, switch_var, tool_var in (
            ("reqbrowsertool", "LYCAON_BROWSER_REQUIRED", "LYCAON_BROWSER_BIN"),
            ("reqgittool", "LYCAON_GIT_PARITY_REQUIRED", "LYCAON_GIT_REFERENCE"),
        ):
            with self.subTest(tool_var=tool_var):
                self._write_switch_package(pkg, switch_var, tool_var=tool_var)
                tool_path = self.root / f"fake-{tool_var.lower()}"
                tool_path.write_text("#!/bin/sh\nexit 0\n")
                tool_path.chmod(0o755)

                manifest, replay_present = self._run_digest_then_replay(
                    pkg, {switch_var: "1", tool_var: str(tool_path)}
                )
                self.assertEqual(manifest["environment"].get(tool_var), str(tool_path))
                self.assertEqual(
                    replay_present.returncode,
                    1,
                    f"replay with present {tool_var} must fail in test:\n{replay_present.stdout}\n{replay_present.stderr}",
                )

                tool_path.unlink()
                replay_env = dict(self.env)
                for key in REQUIREMENT_SWITCHES + REQUIREMENT_TOOLS:
                    replay_env.pop(key, None)
                replay_missing = self.run_queued(
                    ["bash", "scripts/go-test-failed.sh"],
                    cwd=self.repo,
                    env=replay_env,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    text=True,
                )
                self.assertNotEqual(replay_missing.returncode, 0, f"missing {tool_var} must be refused")
                combined = replay_missing.stdout + "\n" + replay_missing.stderr
                self.assertIn(tool_var, combined, f"refusal must name {tool_var}: {combined}")
                self.assertIn(str(tool_path), combined, f"refusal must name missing path: {combined}")

    def test_recorded_tool_rejects_directory_or_non_executable_file(self):
        import importlib.util

        spec = importlib.util.spec_from_file_location("test_run_manifest_mod", SCRIPT.with_name("test-run-manifest.py"))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)

        dir_path = self.root / "tool-dir"
        dir_path.mkdir()
        non_exec = self.root / "tool-non-exec"
        non_exec.write_text("#!/bin/sh\nexit 0\n")
        non_exec.chmod(0o644)
        exec_file = self.root / "tool-exec"
        exec_file.write_text("#!/bin/sh\nexit 0\n")
        exec_file.chmod(0o755)

        mod._require_recorded_tools({"MY_TOOL": str(exec_file)}, ("MY_TOOL",))
        for bad in (dir_path, non_exec):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, "not executable"):
                mod._require_recorded_tools({"MY_TOOL": str(bad)}, ("MY_TOOL",))

    def test_manifest_never_records_scheduler_prefix_secrets(self):
        self._write_switch_package("reqsecrets", "LYCAON_BROWSER_REQUIRED")
        secrets = {
            "GITHUB_TOKEN": "ghp_fixture_secret_value",
            "NPM_CONFIG_TOKEN": "npm_fixture_secret_value",
            "PW_SECRET_TOKEN": "pw_fixture_secret_value",
        }
        manifest, _ = self._run_digest_then_replay(
            "reqsecrets", {"LYCAON_BROWSER_REQUIRED": "1", **secrets}
        )
        raw = json.dumps(manifest)
        for key, value in secrets.items():
            self.assertNotIn(key, manifest["environment"], f"secret key {key} must not be recorded")
            self.assertNotIn(value, raw, f"secret value for {key} leaked into manifest")

    def _commit_package_source(self, pkg_name: str, filename: str, content: str, message: str) -> str:
        package = self.repo / "lycaon" / pkg_name
        package.mkdir(parents=True, exist_ok=True)
        (package / filename).write_text(content)
        self.git("add", ".")
        self.git(
            "-c",
            "user.name=Verification fixture",
            "-c",
            "user.email=fixture@example.invalid",
            "commit",
            "-qm",
            message,
        )
        return self.git("rev-parse", "HEAD").strip()

    def _run_initial_failure(self, pkg_name: str, extra_env: dict[str, str] | None = None):
        first_env = dict(self.env)
        for key in REQUIREMENT_SWITCHES + REQUIREMENT_TOOLS:
            first_env.pop(key, None)
        if extra_env:
            first_env.update(extra_env)
        self.queue.resume()
        first = self.run_queued(
            [str(self.repo / "task"), "test:digest", "--", f"./{pkg_name}"],
            cwd=self.repo,
            env=first_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.assertEqual(
            first.returncode,
            1,
            f"initial run must fail; stdout={first.stdout}\nstderr={first.stderr}",
        )
        pointer = (self.artifacts / "last-run" / "latest-go-failure").read_text().strip()
        manifest_path = self.artifacts / "last-run" / pointer / "manifest.json"
        return manifest_path, json.loads(manifest_path.read_text())

    def _run_replay(self, extra_env: dict[str, str] | None = None):
        replay_env = dict(self.env)
        for key in REQUIREMENT_SWITCHES + REQUIREMENT_TOOLS:
            replay_env.pop(key, None)
        if extra_env:
            replay_env.update(extra_env)
        return self.run_queued(
            ["bash", "scripts/go-test-failed.sh"],
            cwd=self.repo,
            env=replay_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

    def test_repeat_fails_when_failed_test_is_skipped_on_replay(self):
        mode_file = self.root / "repeat-skip-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package repskip\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestOptInGated(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tswitch strings.TrimSpace(string(mode)) {\n'
            '\tcase "fail":\n\t\tt.Fatal("opt-in assertion failed")\n'
            '\tcase "skip":\n\t\tt.Skip("opt-in gate disabled on repeat")\n'
            "\t}\n}\n"
        )
        self._commit_package_source("repskip", "optin_test.go", source, "Add opt-in skip fixture")
        _, manifest = self._run_initial_failure("repskip")
        self.assertEqual(
            manifest.get("failed_tests"),
            [{"package": "fixture/repskip", "test": "TestOptInGated"}],
        )

        mode_file.write_text("skip")
        replay = self._run_replay()
        combined = replay.stdout + "\n" + replay.stderr
        self.assertNotEqual(
            replay.returncode,
            0,
            f"repeat that only skips a previously failed test must fail:\n{combined}",
        )
        self.assertIn("TestOptInGated", combined)
        self.assertIn("opt-in gate disabled on repeat", combined)

    def test_repeat_fails_when_failed_test_is_not_selected_on_replay(self):
        mode_file = self.root / "repeat-omit-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package repomit\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestSelectionMatrix(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tt.Run("always_ok", func(t *testing.T) {})\n'
            '\tif strings.TrimSpace(string(mode)) == "fail" {\n'
            '\t\tt.Run("missing_case", func(t *testing.T) {\n'
            '\t\t\tt.Fatal("selected case failed")\n'
            "\t\t})\n\t}\n}\n"
        )
        self._commit_package_source("repomit", "omit_test.go", source, "Add omitted subtest fixture")
        _, manifest = self._run_initial_failure("repomit")
        self.assertEqual(
            manifest.get("failed_tests"),
            [{"package": "fixture/repomit", "test": "TestSelectionMatrix/missing_case"}],
        )

        mode_file.write_text("omit")
        replay = self._run_replay()
        combined = replay.stdout + "\n" + replay.stderr
        self.assertNotEqual(
            replay.returncode,
            0,
            f"repeat that omits a previously failed test must fail:\n{combined}",
        )
        self.assertIn("TestSelectionMatrix/missing_case", combined)
        self.assertIn("did not run on repeat", combined)

    def test_repeat_passes_when_build_error_package_runs_and_passes(self):
        self._commit_package_source(
            "repbuild",
            "build_test.go",
            "package repbuild\n\nfunc broken( {\n",
            "Add broken package fixture",
        )
        manifest_path, manifest = self._run_initial_failure("repbuild")
        self.assertEqual(manifest.get("failed_tests"), [])
        self.assertEqual(manifest.get("failed_packages_without_tests"), ["fixture/repbuild"])

        fixed_commit = self._commit_package_source(
            "repbuild",
            "build_test.go",
            'package repbuild\n\nimport "testing"\n\nfunc TestFixedBuild(t *testing.T) {}\n',
            "Fix broken package fixture",
        )
        manifest["source_commit"] = fixed_commit
        manifest_path.write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n")

        replay = self._run_replay()
        self.assertEqual(
            replay.returncode,
            0,
            f"repeat after build error is fixed must pass:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_passes_when_failed_test_runs_and_passes(self):
        mode_file = self.root / "repeat-pass-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package reppass\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestRepairable(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tif strings.TrimSpace(string(mode)) == "fail" {\n'
            '\t\tt.Fatal("initial failure")\n'
            "\t}\n}\n"
        )
        self._commit_package_source("reppass", "pass_test.go", source, "Add repairable test fixture")
        self._run_initial_failure("reppass")

        mode_file.write_text("pass")
        replay = self._run_replay()
        self.assertEqual(
            replay.returncode,
            0,
            f"repeat where failed test runs and passes must succeed:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_allows_already_skipped_test_to_skip_again(self):
        mode_file = self.root / "repeat-already-skipped-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package repalreadyskip\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestAlreadySkipped(t *testing.T) {\n"
            '\tt.Skip("unrelated optional test always skipped")\n'
            "}\n\n"
            "func TestActualFailure(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tif strings.TrimSpace(string(mode)) == "fail" {\n'
            '\t\tt.Fatal("actual failure")\n'
            "\t}\n}\n"
        )
        self._commit_package_source(
            "repalreadyskip",
            "alreadyskip_test.go",
            source,
            "Add already-skipped negative control fixture",
        )
        _, manifest = self._run_initial_failure("repalreadyskip")
        self.assertEqual(
            manifest.get("failed_tests"),
            [{"package": "fixture/repalreadyskip", "test": "TestActualFailure"}],
        )

        mode_file.write_text("pass")
        replay = self._run_replay()
        self.assertEqual(
            replay.returncode,
            0,
            f"already-skipped test skipping again must not fail repeat:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_accepts_parent_pass_for_per_run_dynamic_subtest(self):
        mode_file = self.root / "repeat-dynamic-subtest-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package repdynamic\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestDynamicSubtest(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tif strings.TrimSpace(string(mode)) == "fail" {\n'
            '\t\tt.Run("run-123e4567-e89b-12d3-a456-426614174000", func(t *testing.T) {\n'
            '\t\t\tt.Fatal("initial dynamic subtest failure")\n'
            "\t\t})\n"
            "\t\treturn\n"
            "\t}\n"
            '\tt.Run("run-987e6543-e21b-12d3-a456-426614174999", func(t *testing.T) {})\n'
            "}\n"
        )
        self._commit_package_source(
            "repdynamic",
            "dynamic_test.go",
            source,
            "Add per-run dynamic subtest fixture",
        )
        self._run_initial_failure("repdynamic")

        mode_file.write_text("pass")
        replay = self._run_replay()
        self.assertEqual(
            replay.returncode,
            0,
            f"per-run dynamic subtest should pass when parent passes:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_fails_when_prior_failure_is_skipped_and_carries_open_failure_across_repeats(self):
        mode_file = self.root / "repeat-carry-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package skiprepeat\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestStickyFailure(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tswitch strings.TrimSpace(string(mode)) {\n'
            '\tcase "fail":\n\t\tt.Fatal("recorded failure")\n'
            '\tcase "skip":\n\t\tt.Skip("skipped on repeat")\n'
            "\t}\n"
            "}\n"
        )
        self._commit_package_source("skiprepeat", "skiprepeat_test.go", source, "Add carry-forward skip fixture")
        self._run_initial_failure("skiprepeat")

        mode_file.write_text("skip")
        repeat1 = self._run_replay()
        self.assertNotEqual(repeat1.returncode, 0, repeat1.stdout + "\n" + repeat1.stderr)
        self.assertIn("skipped on repeat", repeat1.stdout + "\n" + repeat1.stderr)

        # Second repeat with the same skip must STILL fail (open failure carried forward).
        repeat2 = self._run_replay()
        self.assertNotEqual(
            repeat2.returncode,
            0,
            f"second repeat with skipped failure must still fail:\n{repeat2.stdout}\n{repeat2.stderr}",
        )
        self.assertIn("skipped on repeat", repeat2.stdout + "\n" + repeat2.stderr)

        # Once the test genuinely runs and passes, repeat becomes green.
        mode_file.write_text("pass")
        repeat3 = self._run_replay()
        self.assertEqual(repeat3.returncode, 0, repeat3.stdout + "\n" + repeat3.stderr)

    def test_repeat_rejects_fixed_date_subtest_and_dynamic_parent_pass_without_subtest(self):
        mode_file = self.root / "repeat-subtest-confirm-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package subconfirm\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestDateAndDynamic(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tif strings.TrimSpace(string(mode)) == "fail" {\n'
            '\t\tt.Run("2025-01-01", func(t *testing.T) { t.Fatal("date case failed") })\n'
            '\t\tt.Run("run-123e4567-e89b-12d3-a456-426614174000", func(t *testing.T) { t.Fatal("uuid case failed") })\n'
            "\t}\n"
            "}\n"
        )
        self._commit_package_source("subconfirm", "subconfirm_test.go", source, "Add subtest confirmation fixture")
        self._run_initial_failure("subconfirm")

        mode_file.write_text("pass")
        replay = self._run_replay()
        self.assertNotEqual(replay.returncode, 0, replay.stdout + "\n" + replay.stderr)
        combined = replay.stdout + "\n" + replay.stderr
        self.assertIn("2025-01-01", combined)
        self.assertIn("cannot be confirmed", combined)

    def test_finalize_rejects_missing_or_damaged_failed_tests_file(self):
        manifest_path = self.root / "damaged-manifest.json"
        pkgs_path = self.root / "damaged-pkgs.txt"
        pkgs_path.write_text("fixture/pkg\n", encoding="utf-8")
        manifest_path.write_text(json.dumps({"version": 1, "failed_packages": []}), encoding="utf-8")

        missing = subprocess.run(
            [
                sys.executable,
                "scripts/test-run-manifest.py",
                "finalize",
                "--manifest",
                str(manifest_path),
                "--failed-packages",
                str(pkgs_path),
                "--failed-tests",
                str(self.root / "does-not-exist.json"),
            ],
            cwd=self.repo,
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(missing.returncode, 0, "missing failed-tests file must fail finalize")

        damaged_path = self.root / "damaged-tests.json"
        damaged_path.write_text('{"failed_tests": "not-a-list"}', encoding="utf-8")
        damaged = subprocess.run(
            [
                sys.executable,
                "scripts/test-run-manifest.py",
                "finalize",
                "--manifest",
                str(manifest_path),
                "--failed-packages",
                str(pkgs_path),
                "--failed-tests",
                str(damaged_path),
            ],
            cwd=self.repo,
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(damaged.returncode, 0, "damaged failed-tests file must fail finalize")

    def test_repeat_requires_one_passed_subtest_per_dynamic_failure(self):
        mode_file = self.root / "repeat-two-dynamic-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package repdynamicpair\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestDynamicPair(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tswitch strings.TrimSpace(string(mode)) {\n'
            '\tcase "fail":\n'
            '\t\tt.Run("run-11111111-1111-1111-1111-111111111111", func(t *testing.T) { t.Fatal("first failed") })\n'
            '\t\tt.Run("run-22222222-2222-2222-2222-222222222222", func(t *testing.T) { t.Fatal("second failed") })\n'
            '\tcase "exact-second":\n'
            '\t\tt.Run("run-22222222-2222-2222-2222-222222222222", func(t *testing.T) {})\n'
            '\tcase "one":\n'
            '\t\tt.Run("run-33333333-3333-3333-3333-333333333333", func(t *testing.T) {})\n'
            '\tcase "two":\n'
            '\t\tt.Run("run-33333333-3333-3333-3333-333333333333", func(t *testing.T) {})\n'
            '\t\tt.Run("run-44444444-4444-4444-4444-444444444444", func(t *testing.T) {})\n'
            "\t}\n"
            "}\n"
        )
        self._commit_package_source("repdynamicpair", "dynamic_pair_test.go", source, "Add paired dynamic subtest fixture")
        self._run_initial_failure("repdynamicpair")

        # Exact match settles its own failure first, leaving the other failure open.
        mode_file.write_text("exact-second")
        exact_only = self._run_replay()
        self.assertNotEqual(exact_only.returncode, 0, exact_only.stdout + "\n" + exact_only.stderr)
        self.assertIn("run-11111111-1111-1111-1111-111111111111", exact_only.stdout + "\n" + exact_only.stderr)

        # Fresh failure with two dynamic subtests: one dynamic pass leaves one open, two passes go green.
        mode_file.write_text("fail")
        self._run_initial_failure("repdynamicpair")
        mode_file.write_text("one")
        one_pass = self._run_replay()
        self.assertNotEqual(one_pass.returncode, 0, one_pass.stdout + "\n" + one_pass.stderr)
        combined = one_pass.stdout + "\n" + one_pass.stderr
        self.assertIn("cannot be confirmed", combined)
        self.assertIn("run-22222222-2222-2222-2222-222222222222", combined)

        mode_file.write_text("two")
        two_passes = self._run_replay()
        self.assertEqual(two_passes.returncode, 0, two_passes.stdout + "\n" + two_passes.stderr)

    def test_repeat_rejects_eight_digit_date_substitution(self):
        mode_file = self.root / "repeat-eight-digit-date-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package repcompactdate\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestCompactDate(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tif strings.TrimSpace(string(mode)) == "fail" {\n'
            '\t\tt.Run("20250101", func(t *testing.T) { t.Fatal("compact date failed") })\n'
            "\t\treturn\n"
            "\t}\n"
            '\tt.Run("20250102", func(t *testing.T) {})\n'
            "}\n"
        )
        self._commit_package_source("repcompactdate", "compact_date_test.go", source, "Add compact date fixture")
        self._run_initial_failure("repcompactdate")

        mode_file.write_text("pass")
        replay = self._run_replay()
        self.assertNotEqual(replay.returncode, 0, replay.stdout + "\n" + replay.stderr)
        self.assertIn("20250101", replay.stdout + "\n" + replay.stderr)

    def test_repeat_rejects_missing_or_damaged_manifest_lists(self):
        source = (
            'package repbadmanifest\n\nimport "testing"\n\n'
            'func TestBadManifest(t *testing.T) { t.Fatal("boom") }\n'
        )
        self._commit_package_source("repbadmanifest", "bad_manifest_test.go", source, "Add damaged manifest fixture")
        manifest_path, original = self._run_initial_failure("repbadmanifest")
        pointer_path = self.artifacts / "last-run" / "latest-go-failure"
        pointer_before = pointer_path.read_text(encoding="utf-8")

        cases = [
            ("missing", {k: v for k, v in original.items() if k not in ("failed_tests", "failed_packages_without_tests")}),
            ("damaged", {**original, "failed_tests": "not-a-list"}),
            ("empty", {**original, "failed_tests": [], "failed_packages_without_tests": []}),
        ]
        for label, payload in cases:
            with self.subTest(case=label):
                manifest_path.write_text(json.dumps(payload), encoding="utf-8")
                replay = self._run_replay()
                self.assertNotEqual(replay.returncode, 0, replay.stdout + "\n" + replay.stderr)
                self.assertEqual(
                    pointer_path.read_text(encoding="utf-8"),
                    pointer_before,
                    f"refused {label} replay must leave latest-go-failure pointer intact",
                )

    def test_repeat_tracks_package_failure_without_test_result(self):
        mode_file = self.root / "repeat-pkg-only-mode.txt"
        mode_file.write_text("fail")
        source = (
            'package reppkgonly\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestMain(m *testing.M) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            '\tif err == nil && strings.TrimSpace(string(mode)) == "fail" {\n'
            "\t\tos.Exit(1)\n"
            "\t}\n"
            "\tos.Exit(m.Run())\n"
            "}\n\n"
            "func TestPkgOnly(t *testing.T) {}\n"
        )
        self._commit_package_source("reppkgonly", "pkg_only_test.go", source, "Add package-only failure fixture")
        _, manifest = self._run_initial_failure("reppkgonly")
        self.assertEqual(manifest["failed_tests"], [])
        self.assertTrue(any(pkg.endswith("/reppkgonly") for pkg in manifest["failed_packages_without_tests"]), manifest)

        mode_file.write_text("pass")
        replay = self._run_replay()
        self.assertEqual(replay.returncode, 0, replay.stdout + "\n" + replay.stderr)

    def test_per_run_subtest_pattern_table(self):
        import importlib.util

        spec = importlib.util.spec_from_file_location("test_digest_mod", SCRIPT.with_name("test-digest.py"))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)

        dynamic_pairs = [
            ("pid=1234", "pid=5678", True),
            ("run_pid=1234", "run_pid=5678", True),
            ("port=43210", "port=54321", True),
            ("localhost:8080", "localhost:9090", True),
            ("temp_ab12cd", "temp_ef34gh", True),
            ("case-dead1234-end", "case-beef5678-end", True),
            ("run_dead1234_ok", "run_beef5678_ok", True),
            ("ptr_0x1234abcd_x", "ptr_0x5678ef01_x", True),
            ("2025-01-01T12:34:56.789Z", "2025-01-01T09:00:00.123456+02:00", True),
            ("temp_handoff", "temp_other", False),
            ("temp_cleanup", "temp_other", False),
            ("temperature", "temp_other", False),
            ("import=1", "import=2", False),
            ("rapid=1", "rapid=2", False),
            ("mylocalhost:8080", "mylocalhost:9090", False),
            ("xdead1234", "xbeef5678", False),
            ("dead1234z", "beef5678z", False),
            ("g0x1234abcd", "g0x5678ef01", False),
            ("0x1234abcdz", "0x5678ef01z", False),
            ("20250101", "20250102", False),
            ("2025-01-01", "2025-01-02", False),
        ]
        for first, second, expect_dynamic in dynamic_pairs:
            with self.subTest(first=first, second=second):
                self.assertEqual(mod._has_per_run_segment(first), expect_dynamic)
                if expect_dynamic:
                    self.assertEqual(mod._per_run_signature(f"TestX/{first}"), mod._per_run_signature(f"TestX/{second}"))
        self.assertEqual(mod._per_run_signature("TestX/case-dead1234-end"), "TestX/case-<DYNAMIC>-end")
        self.assertEqual(mod._per_run_signature("TestX/run_dead1234_ok"), "TestX/run_<DYNAMIC>_ok")
        self.assertEqual(mod._per_run_signature("TestX/ptr_0x1234abcd_x"), "TestX/ptr_<DYNAMIC>_x")

    def test_repeat_records_unfinished_test_and_stays_red_until_it_passes(self):
        mode_file = self.root / "repeat-unfinished-mode.txt"
        mode_file.write_text("crash")
        source = (
            'package repunfinished\n\nimport (\n\t"os"\n\t"strings"\n\t"testing"\n)\n\n'
            "func TestFirst(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tif strings.TrimSpace(string(mode)) == "crash" {\n'
            '\t\tt.Fatal("first failed")\n'
            "\t}\n"
            "}\n\n"
            "func TestUnfinished(t *testing.T) {\n"
            f'\tmode, err := os.ReadFile({json.dumps(str(mode_file))})\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            '\tswitch strings.TrimSpace(string(mode)) {\n'
            '\tcase "crash":\n\t\tos.Exit(2)\n'
            '\tcase "skip-second":\n\t\tt.Skip("second skipped on repeat")\n'
            "\t}\n"
            "}\n"
        )
        self._commit_package_source("repunfinished", "unfinished_test.go", source, "Add unfinished test fixture")
        _, manifest = self._run_initial_failure("repunfinished")
        recorded_names = {item["test"] for item in manifest["failed_tests"]}
        self.assertEqual(recorded_names, {"TestFirst", "TestUnfinished"})
        self.assertTrue(any(pkg.endswith("/repunfinished") for pkg in manifest["failed_packages_without_tests"]), manifest)

        mode_file.write_text("skip-second")
        still_red = self._run_replay()
        self.assertNotEqual(still_red.returncode, 0, still_red.stdout + "\n" + still_red.stderr)
        self.assertIn("TestUnfinished", still_red.stdout + "\n" + still_red.stderr)

        mode_file.write_text("pass")
        now_green = self._run_replay()
        self.assertEqual(now_green.returncode, 0, now_green.stdout + "\n" + now_green.stderr)
