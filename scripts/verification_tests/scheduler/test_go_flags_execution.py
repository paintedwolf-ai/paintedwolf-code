"""Admission sees the same limits the compiler and test binaries inherit."""

import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest

from verification_lifecycle.go_flags import (
    CGO_ANALYSIS_DIR_DEFINE,
    cgo_analysis_cflags,
    cgo_analysis_environment,
    go_flags,
)
from verification_plan import catalog, execution_environment, expand
from verification_resources import bounded_environment

SCRIPTS_DIR = Path(__file__).resolve().parents[2]


class GoFlagTests(unittest.TestCase):
    def test_stage_and_inherited_limits_are_recognized_and_package_limits_are_replaced(self):
        other = ["-tags=integration", "-ldflags=-s -w", "-run=TestWorker"]
        for name, value in (("race", "true"), ("cpu", "1,2"), ("test.cpu", "3"), ("parallel", "4"),
                            ("test.parallel", "2"), ("p", "100")):
            for prefix in ("-", "--"):
                option = prefix + name
                for tokens in ([option], [option, value], [option + "=" + value]):
                    with self.subTest(tokens=tokens):
                        env = execution_environment({"GOFLAGS": shlex.join([*other, *tokens])})
                        self.assertTrue(go_flags(env).fixed_width)
                        self.assertTrue(go_flags({}, tokens).fixed_width)
                        self.assertEqual(go_flags(env).race, name == "race")
                        self.assertEqual(go_flags({}, tokens).race, name == "race")
                        bounded = bounded_environment(env, 3)
                        expected = other if name == "p" else [*other, *tokens]
                        self.assertEqual(shlex.split(bounded["GOFLAGS"]), ["-trimpath", *expected, "-p=3"])

    def test_snapshot_defaults_survive_nested_grants_and_preserve_explicit_choices(self):
        other = ["-ldflags=-s -w", "-run", "-trimpath", "-tags=integration"]
        for choices in ([], ["-trimpath"], ["--trimpath=true"], ["-trimpath=false"],
                        ["-trimpath", "--trimpath=0"], ["-trimpath=invalid"]):
            with self.subTest(choices=choices):
                env = execution_environment({"GOFLAGS": shlex.join([*other, *choices])})
                expected = [*other, *choices] if choices else ["-trimpath", *other]
                for workers in (4, 4, 1):
                    env = bounded_environment(env, workers)
                    self.assertEqual(shlex.split(env["GOFLAGS"]), [*expected, f"-p={workers}"])

    def test_snapshot_defaults_do_not_change_recipe_limits(self):
        for stage in expand(catalog()["go"]):
            flags = [*stage["options"], *stage["flags"]]
            with self.subTest(stage=stage["name"]):
                original = go_flags({}, flags)
                for choice in ("-trimpath", "--trimpath=false"):
                    explicit = go_flags({"GOFLAGS": choice}, flags)
                    self.assertEqual((explicit.fixed_width, explicit.race), (original.fixed_width, original.race))

    def test_race_uses_the_last_boolean_setting_and_applies_stage_options_last(self):
        for prefix in ("-", "--"):
            for value in ("0", "f", "F", "false", "False", "FALSE"):
                disabled = prefix + "race=" + value
                enabled = prefix + "race"
                with self.subTest(disabled=disabled):
                    env = {"GOFLAGS": f"{enabled} {disabled}"}
                    self.assertFalse(go_flags(env).race)
                    self.assertTrue(go_flags(env, [enabled]).race)
                    self.assertFalse(go_flags({"GOFLAGS": enabled}, [enabled, disabled]).race)
                    self.assertFalse(go_flags({}, ["-run", enabled]).race)

    def test_patterns_are_operands_and_repeated_limits_cannot_override_the_grant(self):
        patterns = ["-run", "-p", "-skip", "--race", "-tags", "-cpu", "-ldflags=-parallel=2"]
        self.assertFalse(go_flags({}, patterns).fixed_width)
        env = {"GOFLAGS": shlex.join(["--p", "8", *patterns, "-p=10"])}
        self.assertEqual(shlex.split(bounded_environment(env, 2)["GOFLAGS"]), ["-trimpath", *patterns, "-p=2"])

    def test_cgo_analysis_cflags_scopes_by_directory_and_replaces_prior_tag(self):
        with tempfile.TemporaryDirectory() as tmp:
            first = Path(tmp) / "slot-0" / "lycaon"
            second = Path(tmp) / "slot-1" / "lycaon"
            first.mkdir(parents=True)
            second.mkdir(parents=True)

            first_flags = shlex.split(cgo_analysis_cflags({}, first))
            self.assertEqual(first_flags[:2], ["-g", "-O2"])
            self.assertTrue(first_flags[2].startswith(CGO_ANALYSIS_DIR_DEFINE))

            custom = {"CGO_CFLAGS": f"-Wall {first_flags[2]} -O1"}
            second_env = cgo_analysis_environment(custom, second)
            second_flags = shlex.split(second_env["CGO_CFLAGS"])
            self.assertEqual(second_flags[:2], ["-Wall", "-O1"])
            self.assertEqual(sum(t.startswith(CGO_ANALYSIS_DIR_DEFINE) for t in second_flags), 1)
            self.assertNotEqual(first_flags[2], second_flags[2])

            cli = subprocess.run(
                [sys.executable, "-m", "verification_lifecycle.go_flags", "cgo-cflags", str(second)],
                env={**os.environ, "PYTHONPATH": str(SCRIPTS_DIR), **custom},
                capture_output=True, text=True, check=True,
            )
            self.assertEqual(cli.stdout.strip(), second_env["CGO_CFLAGS"])

    def test_cgo_analysis_environment_isolates_compiled_line_directives_across_directories(self):
        if subprocess.run(["go", "env", "CGO_ENABLED"], capture_output=True, text=True, check=True).stdout.strip() != "1":
            self.skipTest("cgo is disabled in this environment")
        go_mod = "module example.com/cgoprobe\n\ngo 1.22\n"
        cgo_src = 'package cgoprobe\n\n/*\nstatic int answer(void) { return 42; }\n*/\nimport "C"\n\nfunc Answer() int { return int(C.answer()) }\n'
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            gocache = root / "gocache"
            gocache.mkdir()
            first = root / "slot-a"
            second = root / "slot-b"
            for directory in (first, second):
                directory.mkdir()
                (directory / "go.mod").write_text(go_mod, encoding="utf-8")
                (directory / "cgo.go").write_text(cgo_src, encoding="utf-8")

            base_env = {**os.environ, "GOCACHE": str(gocache)}
            scheduled = bounded_environment(base_env, 1)
            self.assertIn("-trimpath", shlex.split(scheduled["GOFLAGS"]))

            # Populate the shared GOCACHE under scheduled -trimpath from slot-a, then remove slot-a.
            subprocess.run(
                ["go", "list", "-compiled=true", "-json", "."],
                cwd=first, env=scheduled, capture_output=True, text=True, check=True,
            )
            shutil.rmtree(first)

            # Analyzing slot-b with the same shared GOCACHE must not see //line paths from deleted slot-a.
            analysis_env = cgo_analysis_environment(scheduled, second)
            listed = subprocess.run(
                ["go", "list", "-compiled=true", "-json", "."],
                cwd=second, env=analysis_env, capture_output=True, text=True, check=True,
            )
            pkg = json.loads(listed.stdout)
            line_files = []
            for compiled in pkg["CompiledGoFiles"]:
                for line in Path(compiled).read_text(encoding="utf-8").splitlines():
                    if line.startswith("//line "):
                        target = line[len("//line "):].rsplit(":", 2)[0]
                        if target.endswith("cgo.go"):
                            line_files.append(Path(target))
            self.assertTrue(line_files, "expected //line directive for cgo.go in CompiledGoFiles")
            resolved_second = second.resolve()
            for target in line_files:
                self.assertTrue(target.exists(), f"//line target missing: {target}")
                self.assertEqual(target.resolve().parent, resolved_second)
