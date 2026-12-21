"""Each hosted profile covers its benchmark package union once."""
import io
import runpy
import unittest
from unittest.mock import patch

from ci_policy import hosted_execution, hosted_plan
from verification_plan import catalog


def discovery(files):
    output = io.StringIO()
    with patch("sys.stdin", io.StringIO("\n".join(files))), patch("sys.stdout", output):
        runpy.run_module("ci_policy.benchmark_packages", run_name="__main__")
    return output.getvalue().splitlines()


class BenchmarkPartitionTests(unittest.TestCase):
    def test_catalog_packages_cannot_mask_failed_discovery(self):
        with self.assertRaises(ValueError):
            discovery([])

    def test_every_profile_compiles_its_package_union_and_benchmarks_each_package_once(self):
        lanes = catalog()["ci"]
        focused = {package for lane in lanes.values() if "perf:bench" in lane["targets"]
                   for package in lane.get("arguments", [])}
        # Discovery overlaps one targeted package and misses packages with no benchmarks.
        discovered = {"./internal/example", min(focused)}
        files = [f"{package}/{name}_test.go" for package in discovered for name in ("one", "two")]
        broad = discovery(files)
        for profile in hosted_plan.PROFILES:
            for suite in hosted_plan.SUITES if profile == "nightly" else ["all"]:
                with self.subTest(profile=profile, suite=suite):
                    expected = {package for lane in lanes.values() if "perf:bench" in lane["targets"]
                                and profile in lane["profiles"] and (suite == "all" or lane["suite"] in (suite, "all"))
                                for package in lane.get("arguments", discovered)}
                    actual = []
                    for row in hosted_plan.matrix(profile, suite)["include"]:
                        name = row["lane"]
                        lane = lanes[name]
                        if "perf:bench" not in lane["targets"]:
                            continue
                        commands, _ = hosted_execution.lane_commands(name, lane, profile, None)
                        if lane.get("arguments"):
                            # A targeted diagnostic still needs each companion check on its original scope.
                            for target in lane["targets"]:
                                if target != "perf:bench" or not hosted_plan.benchmarks_in_discovery(lane, profile):
                                    self.assertIn(["./task", target, "--", *lane["arguments"]], commands)
                        for command in commands:
                            if "perf:bench" in command:
                                actual.extend(command[command.index("--") + 1:] if "--" in command else broad)
                    self.assertCountEqual(actual, expected)
