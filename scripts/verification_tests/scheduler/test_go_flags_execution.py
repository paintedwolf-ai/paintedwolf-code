"""Admission sees the same limits the compiler and test binaries inherit."""

import shlex
import unittest

from verification_lifecycle.go_flags import go_flags
from verification_plan import execution_environment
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
                        self.assertEqual(shlex.split(bounded["GOFLAGS"]), [*expected, "-p=3"])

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
        self.assertEqual(shlex.split(bounded_environment(env, 2)["GOFLAGS"]), [*patterns, "-p=2"])
