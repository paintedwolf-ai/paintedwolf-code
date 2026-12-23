"""Verification input profiles select dependencies and preserve Go download failures."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from ci_policy import go_retry
from ci_policy import hosted_plan, impact, ready_scope
from verification_tests.ci import workflows

ROOT = Path(__file__).resolve().parents[3]


def cache_input_profiles():
    name = "setup-verification"
    defaults = workflows.load(f".github/actions/{name}/action.yml")["inputs"]
    for setup in workflows.workflow("build-caches").jobs["verification"].steps:
        if setup.action() != f"./.github/actions/{name}":
            continue
        inputs = {key: spec.get("default") for key, spec in defaults.items()}
        context = {"inputs": inputs | setup.inputs}
        for step in workflows.action(name):
            if "CI_INPUT_PROFILE" in step.env and step.invokes("setup-dev", "--ci-inputs"):
                if workflows.truthy(workflows.evaluate(step.condition or "true", context)):
                    yield workflows.render(step.env["CI_INPUT_PROFILE"], context)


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
            for name in ("analysis_tools", "coverage_changes", "ci_policy/runner_tests"):
                (root / f"scripts/{name}.py").write_text(
                    'import os, sys\n'
                    'from pathlib import Path\n'
                    'with open(os.environ["CALLS"], "a") as calls:\n'
                    '    calls.write(Path(sys.argv[0]).stem + " " + " ".join(sys.argv[1:]) + "\\n")\n')
            calls = root / "calls"
            environment = {**os.environ, "PATH": str(root / "tools") + os.pathsep + os.environ["PATH"], "CALLS": str(calls)}
            common = ["go mod download", "go mod download", "workflow --provision"]
            analysis = [*common, "runner_tests --provision"]
            sqlc = "analysis_tools ensure sqlc"
            cargo = [f"cargo fetch --locked --manifest-path {root / 'lycaon' / 'internal' / crate / 'native/Cargo.toml'}"
                     for crate in ("documentcore", "decide")]
            verification = [*common, sqlc, "coverage_changes python --provision", *cargo]
            cache_profile, = cache_input_profiles()
            cases = [([], 0, verification), (["verification"], 0, verification),
                     ([cache_profile], 0, [*common, sqlc, *cargo]), (["analysis"], 0, analysis),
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

    def test_python_environments_follow_script_suites_across_profiles(self):
        lanes = hosted_plan.lanes()
        for profile in hosted_plan.PROFILES:
            rows = hosted_plan.matrix(profile)["include"]
            for name, inputs in {row["lane"]: row["ci_input_profile"] for row in rows}.items():
                lane = lanes[name]
                targets = hosted_plan.profile_targets(lane, profile)
                targets.extend(run[0] for run in hosted_plan.admission_runs(lane, None))
                stages = {stage["name"] for stage in hosted_plan.stages_of(targets)}
                with self.subTest(profile=profile, lane=name):
                    self.assertEqual(inputs, "verification" if stages & {"scripts:coverage:changes", "test:runner"}
                                     else "go-tests")

    def test_changed_scripts_run_in_a_separately_provisioned_fast_lane(self):
        for path in ("lycaon/internal/app/build.go", "scripts/ci_policy/provision.sh"):
            with self.subTest(path=path):
                scope = {"paths": [path], "full": False}
                rows = hosted_plan.matrix("fast", scope=scope)["include"]
                shards = [row for row in rows if row["lane"] == "ready-tests"]
                self.assertEqual([row["ci_input_profile"] for row in shards], ["go-tests"] * 4)
                ready = next(row for row in rows if row["lane"] == "ready")
                self.assertEqual(ready["ci_input_profile"], "go-tests")
                targets = hosted_plan.lanes()["ready"]["targets"]
                with patch.object(ready_scope, "drift_runs", return_value=[]), \
                        patch("ci_policy.impact.go_scope", return_value=[]):
                    phases = ready_scope.check_phases(targets, scope)
                self.assertNotIn(["./task", "scripts:coverage:changes"], phases)
                coverage = [row for row in rows if row["lane"] == "runner"]
                self.assertEqual(len(coverage), int(path.startswith("scripts/")))
                if coverage:
                    self.assertTrue(coverage[0]["repository_tools"])
                    self.assertEqual(coverage[0]["ci_input_profile"], "verification")
                    self.assertFalse(ready["repository_tools"])


class GoRetryTests(unittest.TestCase):

    def test_comparison_download_uses_pinned_base_and_removes_worktree(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            module = root / "lycaon"
            module.mkdir()
            manifest = module / "go.mod"
            old_manifest = "module example.com/base\n"
            new_manifest = "module example.com/candidate\n"
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            manifest.write_text(old_manifest)
            subprocess.run(["git", "add", "lycaon/go.mod"], cwd=root, check=True)
            subprocess.run(
                ["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com",
                 "commit", "-qm", "Pin comparison base"],
                cwd=root, check=True,
            )
            base = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()
            manifest.write_text(new_manifest)

            def read_download(command, *, cwd):
                self.assertEqual(command, ["go", "mod", "download"])
                self.assertEqual((cwd / "go.mod").read_text(), old_manifest)

            scope = {"base": base, "paths": ["lycaon/go.mod"]}
            with patch.object(impact, "ROOT", root), patch.object(impact, "change", return_value=scope), \
                    patch.object(go_retry, "run_go", side_effect=read_download) as download:
                go_retry.download_comparison_base(module)
                download.assert_called_once()
                self.assertFalse(download.call_args.kwargs["cwd"].exists())
                self.assertEqual(manifest.read_text(), new_manifest)

                scope["base"] = ""
                with patch.dict(os.environ, {"PW_CHANGE_BASE": base}):
                    go_retry.download_comparison_base(module)
                self.assertEqual(download.call_count, 2)

                scope["base"] = base
                scope["paths"] = ["lycaon/internal/app/app.go"]
                go_retry.download_comparison_base(module)
                self.assertEqual(download.call_count, 2)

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
