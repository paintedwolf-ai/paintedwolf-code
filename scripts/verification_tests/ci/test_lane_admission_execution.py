"""Each lane's commands meet the admission and package selection they meet when the lane runs."""
import json
import os
import unittest
from unittest.mock import patch

import verification_plan
from ci_policy import hosted_execution, hosted_plan, lane_admission

SCAN_STRESS = "lycaon/test/scanstress/baseline_test.go"


def judged(lanes, scopes):
    with patch.object(hosted_plan, "lanes", return_value=lanes):
        return lane_admission.violations(scopes)


def lane(*targets, **fields):
    return {"targets": list(targets), "profiles": ["integration"], **fields}


class LaneAdmissionTests(unittest.TestCase):
    def test_each_dispatchable_row_selects_work_or_its_full_recipe(self):
        catalog = verification_plan.catalog()
        for profile in hosted_plan.PROFILES:
            scopes = [None, {"full": True, "paths": []}, {"full": False, "paths": ["scripts/ci_verification.py"]}]
            if profile == "integration":
                scopes.append({"full": False, "paths": ["lycaon/internal/confine/seatbelt_darwin.go"]})
            for scope in scopes:
                rows = hosted_plan.matrix(profile, scope=scope)["include"]
                if scope is None or scope["full"]:
                    self.assertEqual({row["lane"] for row in rows},
                                     {name for name, lane in catalog["ci"].items() if profile in lane["profiles"]
                                      and hosted_plan.profile_invocations(lane, profile)})
                for row in rows:
                    name = row["lane"]
                    spec = catalog["ci"][name]
                    with self.subTest(profile=profile, scope=scope, lane=name, shard=row["shard"]), \
                            patch.dict(os.environ, PW_CI_SHARD_PACKAGES=json.dumps(row["packages"])), \
                            patch("ci_policy.impact.go_scope", return_value=(
                                ["./internal/confine"] if scope and not scope["full"] else None)):
                        commands, selected = hosted_execution.lane_commands(
                            name, spec, profile, scope, lane_admission.runner_system(spec))
                        self.assertTrue(commands)
                        for command in commands:
                            self.assertEqual(command[0], "./task")
                            self.assertTrue(command[1:])
                            self.assertNotEqual(command[-1], "--")
                            admitted = verification_plan.request(command[1:], {})
                            if admitted is not None:
                                self.assertTrue(admitted["stages"])
                                for stage in admitted["stages"]:
                                    if stage["kind"] == "go":
                                        self.assertTrue(stage["packages"])
                        if spec.get("phases") in {"changed-packages", "affected-packages"}:
                            stages = verification_plan.request(commands[0][1:], {})["stages"]
                            if scope is None or scope["full"]:
                                self.assertEqual(stages, verification_plan.expand(spec["targets"]))
                            elif spec["phases"] == "changed-packages":
                                self.assertTrue(selected)
                                self.assertEqual(stages[0]["packages"], row["packages"])

    def test_a_selection_admission_refuses_is_reported_with_its_lane_and_profile(self):
        found = judged({"runner": lane("test:runner", arguments=["-v"])}, [None])
        self.assertEqual(len(found), 1)
        self.assertIn("runner (integration, no scope): ./task test:runner -- -v", found[0])
        self.assertEqual(judged({"runner": lane("test:runner", arguments=[verification_plan.EVERY_SUITE])}, [None]), [])

    def test_a_package_with_no_go_files_on_the_runner_is_reported(self):
        self.assertEqual(lane_admission.command_violations(["./task", "test:race", "--", "./test/scanstress"], "linux"),
                         ["test:race selects packages with no Go files on linux: ./test/scanstress"])
        self.assertEqual(lane_admission.command_violations(["./task", "test:race", "--", "./internal/confine"], "linux"),
                         [])

    def test_a_changed_package_lane_that_selects_nothing_runnable_is_reported(self):
        scope = {"base": None, "head": None, "full": False, "reasons": [], "paths": [SCAN_STRESS]}
        found = judged({"race": lane("test:race", phases="changed-packages")}, [None, scope])
        self.assertEqual(len(found), 1)
        self.assertIn("race (integration, every path changed)", found[0])
        self.assertIn("no changed Go package that builds on this runner", found[0])

    def test_each_runner_family_names_the_system_it_builds_for(self):
        self.assertEqual(lane_admission.runner_system({"runner": "macos-15"}), "darwin")
        self.assertEqual(lane_admission.runner_system({"runner": "ubuntu-24.04-arm"}), "linux")
        self.assertEqual(lane_admission.runner_system({}), "linux")


if __name__ == "__main__":
    unittest.main()
