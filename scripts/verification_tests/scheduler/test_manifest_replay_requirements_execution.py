import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

from verification_tests import support

SCRIPT = support.SCRIPT
REQUIREMENT_SWITCHES = (
    "LYCAON_BROWSER_REQUIRED",
    "LYCAON_OCR_REQUIRED",
    "LYCAON_GIT_PARITY_REQUIRED",
    "PW_REQUIRE_NATIVE_QUAL",
)
REQUIREMENT_TOOLS = (
    "LYCAON_BROWSER_BIN",
    "LYCAON_GIT_REFERENCE",
)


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
        first = subprocess.run(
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
        replay = subprocess.run(
            ["bash", "scripts/go-test-failed.sh"],
            cwd=self.repo,
            env=replay_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        return manifest, replay

    def test_repeat_preserves_browser_required_switch(self):
        self._write_switch_package("reqbrowser", "LYCAON_BROWSER_REQUIRED")
        manifest, replay = self._run_digest_then_replay("reqbrowser", {"LYCAON_BROWSER_REQUIRED": "1"})
        self.assertEqual(manifest["environment"].get("LYCAON_BROWSER_REQUIRED"), "1")
        self.assertEqual(
            replay.returncode,
            1,
            f"replay without LYCAON_BROWSER_REQUIRED in shell must still fail:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_preserves_ocr_required_switch(self):
        self._write_switch_package("reqocr", "LYCAON_OCR_REQUIRED")
        manifest, replay = self._run_digest_then_replay("reqocr", {"LYCAON_OCR_REQUIRED": "1"})
        self.assertEqual(manifest["environment"].get("LYCAON_OCR_REQUIRED"), "1")
        self.assertEqual(
            replay.returncode,
            1,
            f"replay without LYCAON_OCR_REQUIRED in shell must still fail:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_preserves_git_parity_required_switch(self):
        self._write_switch_package("reqgitparity", "LYCAON_GIT_PARITY_REQUIRED")
        manifest, replay = self._run_digest_then_replay("reqgitparity", {"LYCAON_GIT_PARITY_REQUIRED": "1"})
        self.assertEqual(manifest["environment"].get("LYCAON_GIT_PARITY_REQUIRED"), "1")
        self.assertEqual(
            replay.returncode,
            1,
            f"replay without LYCAON_GIT_PARITY_REQUIRED in shell must still fail:\n{replay.stdout}\n{replay.stderr}",
        )

    def test_repeat_preserves_native_qual_required_switch(self):
        self._write_switch_package("reqnativequal", "PW_REQUIRE_NATIVE_QUAL")
        manifest, replay = self._run_digest_then_replay("reqnativequal", {"PW_REQUIRE_NATIVE_QUAL": "1"})
        self.assertEqual(manifest["environment"].get("PW_REQUIRE_NATIVE_QUAL"), "1")
        self.assertEqual(
            replay.returncode,
            1,
            f"replay without PW_REQUIRE_NATIVE_QUAL in shell must still fail:\n{replay.stdout}\n{replay.stderr}",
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
                replay_missing = subprocess.run(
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
