"""Verification input profiles select dependencies and preserve Go download failures."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from ci_policy import go_retry
from ci_policy import hosted_plan, ready_scope

ROOT = Path(__file__).resolve().parents[3]


class AnalysisSetupTests(unittest.TestCase):
    def test_ci_input_profiles_prepare_only_their_requirements(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            scripts = root / "scripts/ci_policy"
            scripts.mkdir(parents=True)
            shutil.copyfile(ROOT / "scripts/ci_policy/provision.sh", scripts / "provision.sh")
            shutil.copyfile(ROOT / "scripts/ci_policy/go_retry.py", scripts / "go_retry.py")
            for name in ("lycaon", "scripts/commentlint", "tools"):
                (root / name).mkdir(parents=True)
            for tool in ("go", "cargo"):
                program = root / "tools" / tool
                program.write_text('#!/bin/sh\nprintf "%s %s\\n" "${0##*/}" "$*" >> "$CALLS"\n')
                program.chmod(0o755)
            (root / "scripts/workflow_lint").mkdir()
            (root / "scripts/workflow_lint/__init__.py").write_text("")
            (root / "scripts/workflow_lint/__main__.py").write_text(
                'import os,sys\nwith open(os.environ["CALLS"], "a") as calls: calls.write("workflow " + " ".join(sys.argv[1:]) + "\\n")\n')
            for name in ("analysis_tools", "coverage_changes"):
                (root / f"scripts/{name}.py").write_text(
                    'import os, sys\n'
                    'from pathlib import Path\n'
                    'with open(os.environ["CALLS"], "a") as calls:\n'
                    '    calls.write(Path(sys.argv[0]).stem + " " + " ".join(sys.argv[1:]) + "\\n")\n')
            calls = root / "calls"
            environment = {**os.environ, "PATH": str(root / "tools") + os.pathsep + os.environ["PATH"], "CALLS": str(calls)}
            analysis = ["go mod download", "go mod download", "workflow --provision"]
            sqlc = "analysis_tools ensure sqlc"
            cargo = [f"cargo fetch --locked --manifest-path {root / 'lycaon' / 'internal' / crate / 'native/Cargo.toml'}"
                     for crate in ("documentcore", "decide")]
            verification = [*analysis, sqlc, "coverage_changes python --provision", *cargo]
            cases = [([], 0, verification), (["verification"], 0, verification),
                     (["go-tests"], 0, [*analysis, sqlc, *cargo]), (["analysis"], 0, analysis),
                     (["unknown"], 2, []), (["analysis", "extra"], 2, [])]
            for args, code, expected in cases:
                with self.subTest(args=args):
                    calls.write_text("")
                    result = subprocess.run(["bash", str(scripts / "provision.sh"), *args], env=environment,
                                            capture_output=True, text=True)
                    self.assertEqual(result.returncode, code, result.stderr)
                    self.assertEqual(calls.read_text().splitlines(), expected)

    def test_catalog_selects_analysis_without_changing_checks_or_capacity(self):
        analysis = [row for row in hosted_plan.matrix("fast")["include"] if row["setup"] == "analysis"]
        self.assertTrue(analysis)
        self.assertNotIn("none", {row["analysis"] for row in analysis})

    def test_changed_scripts_run_in_a_separately_provisioned_fast_lane(self):
        for path in ("lycaon/internal/app/build.go", "scripts/ci_policy/provision.sh"):
            with self.subTest(path=path):
                scope = {"paths": [path], "full": False}
                rows = hosted_plan.matrix("fast", scope=scope)["include"]
                shards = [row for row in rows if row["lane"] == "ready-tests"]
                self.assertEqual([row["ci_input_profile"] for row in shards], ["go-tests"] * 4)
                ready = next(row for row in rows if row["lane"] == "ready")
                self.assertEqual(ready["ci_input_profile"], "verification")
                targets = hosted_plan.lanes()["ready"]["targets"]
                phases = ready_scope.check_phases(targets, scope)
                self.assertNotIn(["./task", "scripts:coverage:changes"], phases)
                coverage = [row for row in rows if row["lane"] == "runner"]
                self.assertEqual(len(coverage), int(path.startswith("scripts/")))
                if coverage:
                    self.assertTrue(coverage[0]["repository_tools"])
                    self.assertEqual(coverage[0]["ci_input_profile"], "verification")
                    self.assertFalse(ready["repository_tools"])


class GoRetryTests(unittest.TestCase):
    def test_failed_download_retries_then_succeeds(self):
        command = ["go", "mod", "download"]
        failure = subprocess.CalledProcessError(1, command)
        with patch.object(go_retry.subprocess, "run", side_effect=[failure, failure, subprocess.CompletedProcess(command, 0)]) as run, \
                patch.object(go_retry.time, "sleep") as sleep:
            go_retry.run_go(command, cwd="/tmp/module")
        self.assertEqual(run.call_count, 3)
        run.assert_any_call(command, cwd="/tmp/module", env=None, check=True)
        self.assertEqual(sleep.call_count, 2)

    def test_permanent_failure_is_returned_after_bounded_attempts(self):
        command = ["go", "install", "example.com/tool@v1.0.0"]
        failure = subprocess.CalledProcessError(42, command)
        with patch.object(go_retry.subprocess, "run", side_effect=failure) as run, \
                patch.object(go_retry.time, "sleep") as sleep:
            with self.assertRaises(subprocess.CalledProcessError) as raised:
                go_retry.run_go(command, cwd="/tmp/module", attempts=3)
        self.assertEqual(raised.exception.returncode, 42)
        self.assertEqual(run.call_count, 3)
        self.assertEqual(sleep.call_count, 2)
