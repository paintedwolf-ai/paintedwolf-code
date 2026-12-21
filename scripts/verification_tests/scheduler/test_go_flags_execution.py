"""Admission sees the same limits the compiler and test binaries inherit."""

import shlex
import unittest

from verification_lifecycle.go_flags import go_flags, without_trimpath
from verification_plan import catalog, execution_environment, expand
from verification_resources import bounded_environment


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

    def test_without_trimpath_removes_only_trimpath_and_preserves_other_flags_and_operands(self):
        base = {"PATH": "/usr/bin"}
        self.assertEqual(without_trimpath(base), base)
        self.assertEqual(without_trimpath({"GOFLAGS": "-trimpath --trimpath=true"})["GOFLAGS"], "-trimpath=false")
        self.assertEqual(without_trimpath({"GOFLAGS": ""})["GOFLAGS"], "-trimpath=false")

        other = ["-tags=integration", "-ldflags=-s -w", "-run", "-trimpath", "-p=4"]
        for trim in (["-trimpath"], ["--trimpath"], ["-trimpath=true"], ["--trimpath=false"], ["-trimpath=0"]):
            with self.subTest(trim=trim):
                original = {"GOFLAGS": shlex.join([*trim, *other, *trim]), "GOCACHE": "/tmp/cache"}
                scoped = without_trimpath(original)
                self.assertEqual(shlex.split(scoped["GOFLAGS"]), other)
                self.assertEqual(scoped["GOCACHE"], "/tmp/cache")
                # Input environment is not mutated.
                self.assertEqual(shlex.split(original["GOFLAGS"]), [*trim, *other, *trim])
