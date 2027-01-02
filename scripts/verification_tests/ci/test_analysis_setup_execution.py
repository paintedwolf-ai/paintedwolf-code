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
            (scripts / "__init__.py").write_text("")
            (scripts / "hosted_plan.py").write_text(
                'def lanes():\n'
                '    return {"external": {"targets": ["test:digest"], "arguments": ["example.com/shell/syntax"]}}\n')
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
            external = "go list -deps -test -f {{with .Error}}{{.Err}}{{end}} example.com/shell/syntax"
            sqlc = "analysis_tools ensure sqlc"
            cargo = [f"cargo fetch --locked --manifest-path {root / 'lycaon' / 'internal' / crate / 'native/Cargo.toml'}"
                     for crate in ("documentcore", "decide")]
            verification = [*common, external, sqlc, "coverage_changes python --provision", *cargo]
            cache_profile, = cache_input_profiles()
            cases = [([], 0, verification), (["verification"], 0, verification),
                     ([cache_profile], 0, [*common, external, sqlc, *cargo]), (["analysis"], 0, analysis),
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

    def test_external_test_inputs_cover_every_dependency_lane(self):
        planned = {argument for name, lane in hosted_plan.lanes().items() if name.startswith("third-party-")
                   for argument in lane["arguments"]}
        self.assertTrue(planned)
        with patch.object(go_retry, "run_go") as download, \
                patch("sys.argv", ["go_retry", "/tmp/module", "--external-tests"]):
            go_retry.main()
        command, = download.call_args.args
        self.assertEqual(command[:4], ["go", "list", "-deps", "-test"])
        self.assertLessEqual(planned, set(command))
        self.assertFalse([argument for argument in command if argument.startswith("./")])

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


class FrontendPatchedDependencySetupTests(unittest.TestCase):
    PATCH_V2 = (
        "diff --git a/index.js b/index.js\n"
        "--- a/index.js\n"
        "+++ b/index.js\n"
        "@@ -1 +1 @@\n"
        '-export const marker = "base";\n'
        '+export const marker = "v2";\n'
    )

    def _prepare_fixture(self, root: Path, *, always_stale: bool = False, fail_second_install: bool = False):
        subprocess.run(["git", "init", "-q"], cwd=root, check=True)
        scripts = root / "scripts"
        scripts.mkdir(parents=True)
        shutil.copyfile(ROOT / "scripts/setup-dev.sh", scripts / "setup-dev.sh")

        den = root / "lycaon-den"
        patches = den / "patches"
        patches.mkdir(parents=True)
        (patches / "widget-v2.patch").write_text(self.PATCH_V2, encoding="utf-8")
        (den / "package.json").write_text(
            '{\n'
            '  "name": "synthetic-den",\n'
            '  "patchedDependencies": {\n'
            '    "@demo/widget@1.0.0": "patches/widget-v2.patch"\n'
            '  }\n'
            '}\n',
            encoding="utf-8",
        )

        shared_cache = root / "shared-bun-cache"
        stale_entry = shared_cache / "@demo/widget@1.0.0@@@1_patch_hash=stale"
        stale_entry.mkdir(parents=True)
        (stale_entry / "index.js").write_text('export const marker = "v1";\n', encoding="utf-8")

        base_pkg = root / "registry/@demo/widget"
        base_pkg.mkdir(parents=True)
        (base_pkg / "index.js").write_text('export const marker = "base";\n', encoding="utf-8")

        tools = root / "tools"
        tools.mkdir(parents=True)
        calls_log = root / "bun-calls.log"
        fake_bun = tools / "bun"
        fake_bun.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, shutil, subprocess, sys\n"
            "from pathlib import Path\n"
            "cache_dir = Path(os.environ.get('BUN_INSTALL_CACHE_DIR') or os.environ['SHARED_CACHE'])\n"
            "with open(os.environ['CALLS_LOG'], 'a', encoding='utf-8') as log:\n"
            "    log.write(f'{cache_dir}\\n')\n"
            "call_count = len(Path(os.environ['CALLS_LOG']).read_text(encoding='utf-8').splitlines())\n"
            "if os.environ.get('FAIL_SECOND_INSTALL') == '1' and call_count >= 2:\n"
            "    sys.exit(23)\n"
            "den_dir = Path.cwd()\n"
            "dest = den_dir / 'node_modules/@demo/widget'\n"
            "if dest.exists():\n"
            "    sys.exit(0)\n"
            "dest.parent.mkdir(parents=True, exist_ok=True)\n"
            "cached = cache_dir / '@demo/widget@1.0.0@@@1_patch_hash=stale'\n"
            "if os.environ.get('ALWAYS_STALE') == '1' or cached.is_dir():\n"
            "    src = Path(os.environ['SHARED_CACHE']) / '@demo/widget@1.0.0@@@1_patch_hash=stale'\n"
            "    shutil.copytree(src, dest)\n"
            "else:\n"
            "    shutil.copytree(Path(os.environ['BASE_PKG']), cached)\n"
            "    pkg = json.loads((den_dir / 'package.json').read_text(encoding='utf-8'))\n"
            "    patch_file = (den_dir / pkg['patchedDependencies']['@demo/widget@1.0.0']).resolve()\n"
            "    env = {k: v for k, v in os.environ.items() if k not in ('GIT_DIR', 'GIT_WORK_TREE', 'GIT_INDEX_FILE')}\n"
            "    env['GIT_CEILING_DIRECTORIES'] = str(cache_dir)\n"
            "    env['GIT_CONFIG_GLOBAL'] = os.devnull\n"
            "    env['GIT_CONFIG_NOSYSTEM'] = '1'\n"
            "    subprocess.run(['git', 'apply', str(patch_file)], cwd=cached, env=env, check=True)\n"
            "    shutil.copytree(cached, dest)\n",
            encoding="utf-8",
        )
        fake_bun.chmod(0o755)

        env = {
            **os.environ,
            "PATH": str(tools) + os.pathsep + os.environ["PATH"],
            "SHARED_CACHE": str(shared_cache),
            "BASE_PKG": str(base_pkg),
            "CALLS_LOG": str(calls_log),
            "ALWAYS_STALE": "1" if always_stale else "0",
            "FAIL_SECOND_INSTALL": "1" if fail_second_install else "0",
        }
        env.pop("BUN_INSTALL_CACHE_DIR", None)
        return den, shared_cache, stale_entry, calls_log, env

    def test_frontend_setup_reinstalls_with_isolated_cache_when_patched_dep_is_stale(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            den, shared_cache, stale_entry, calls_log, env = self._prepare_fixture(root)
            result = subprocess.run(
                ["bash", "scripts/setup-dev.sh", "--frontend"],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 0, msg=result.stderr)
            installed = (den / "node_modules/@demo/widget/index.js").read_text(encoding="utf-8")
            self.assertEqual(installed, 'export const marker = "v2";\n')
            self.assertEqual((stale_entry / "index.js").read_text(encoding="utf-8"), 'export const marker = "v1";\n')
            calls = calls_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(calls), 2)
            self.assertEqual(Path(calls[0]), shared_cache)
            self.assertNotEqual(Path(calls[1]), shared_cache)
            self.assertFalse(Path(calls[1]).exists())

    def test_frontend_setup_stops_with_clear_error_when_isolated_reinstall_still_mismatches(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            _, _, stale_entry, calls_log, env = self._prepare_fixture(root, always_stale=True)
            result = subprocess.run(
                ["bash", "scripts/setup-dev.sh", "--frontend"],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("@demo/widget@1.0.0", result.stderr)
            calls = calls_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(calls), 2)
            self.assertFalse(Path(calls[1]).exists())
            self.assertEqual((stale_entry / "index.js").read_text(encoding="utf-8"), 'export const marker = "v1";\n')

    def test_frontend_setup_cleans_up_temp_cache_when_second_install_fails(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            _, shared_cache, stale_entry, calls_log, env = self._prepare_fixture(root, fail_second_install=True)
            result = subprocess.run(
                ["bash", "scripts/setup-dev.sh", "--frontend"],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 23)
            calls = calls_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(calls), 2)
            self.assertEqual(Path(calls[0]), shared_cache)
            self.assertFalse(Path(calls[1]).exists())
            self.assertEqual((stale_entry / "index.js").read_text(encoding="utf-8"), 'export const marker = "v1";\n')

    def test_frontend_setup_preserves_node_modules_on_check_execution_error(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            den, _, _, calls_log, env = self._prepare_fixture(root)
            (den / "package.json").write_text("{not valid json", encoding="utf-8")
            result = subprocess.run(
                ["bash", "scripts/setup-dev.sh", "--frontend"],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 2)
            self.assertIn("package.json", result.stderr)
            self.assertTrue((den / "node_modules/@demo/widget/index.js").is_file())
            self.assertEqual(len(calls_log.read_text(encoding="utf-8").splitlines()), 1)

    def test_setup_verification_bun_cache_keys_include_patches_and_match(self):
        steps = workflows.load(".github/actions/setup-verification/action.yml")["runs"]["steps"]
        by_name = {step.get("name"): step for step in steps if isinstance(step, dict)}
        restore_key = by_name["Restore pinned frontend packages"]["with"]["key"]
        save_key = by_name["Save pinned frontend packages"]["with"]["key"]
        self.assertEqual(restore_key, save_key)
        self.assertIn("'lycaon-den/patches/**'", restore_key)
