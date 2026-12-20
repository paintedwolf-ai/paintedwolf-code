"""Compare catalog obligations with the commands handed to verification."""
from collections import Counter
import json
import os
from unittest import TestCase
from unittest.mock import patch

from ci_policy import hosted_execution, hosted_plan, impact, timings
import verification_plan as plan
from verification_tests.ci.workflows import ROOT, action, evaluate, render, scalar, truthy, workflow


def leaves(names, groups):
    for name in names:
        if name in groups:
            yield from leaves(groups[name], groups)
        else:
            yield name


def obligations(lane, profile, data):
    # Admission on a broad change includes every early check and every drift input.
    targets = list(lane["targets"])
    if lane.get("phases") == "admission":
        targets += [entry["run"][0] for entry in lane["admission_checks"]]
        targets += [entry["run"][0] for entry in data["ready_drift"].values()]
    for name in leaves(targets, data["groups"]):
        if profile not in hosted_plan.BASED_PROFILES and name in hosted_plan.CHANGE_GATES:
            yield from (call[0] for call in hosted_plan.CHANGE_GATES[name])
        else:
            yield name


def expanded(command, groups):
    names = command[1:]
    arguments = []
    if "--" in names:
        split = names.index("--")
        names, arguments = names[:split], names[split + 1:]
    plan.validate_selection(names, arguments)
    for name in leaves(names, groups):
        yield name, tuple(arguments)


def setup(row, profile):
    job = workflow("verification").jobs["verify"]
    context = {"matrix": row, "inputs": {"profile": profile}}
    for step in job.steps:
        if step.action() not in {"./.github/actions/setup-verification", "./.github/actions/setup-analysis"}:
            continue
        if not truthy(evaluate(step.condition or "true", context)):
            continue
        inputs = {key: scalar(render(value, context)) for key, value in step.inputs.items()}
        system = "macOS" if row["runner"].startswith("macos") else "Linux"
        for operation in action(step.action().split("/")[-1]):
            if truthy(evaluate(operation.condition or "true", {"inputs": inputs, "runner": {"os": system}})):
                if operation.uses:
                    yield (operation.action(), *sorted(operation.inputs.items()))
                for command in operation.commands():
                    if command[0] == "./task":
                        yield tuple(command)


class VerificationInventoryTests(TestCase):
    def test_catalog_obligations_reach_the_runner_once(self):
        data = plan.catalog()
        lanes = data["ci"]
        profiles = {profile for lane in lanes.values() for profile in lane["profiles"]}
        for profile in profiles:
            scopes = [None]
            if profile in {"integration", "fast"}:
                scopes.append({"base": "", "full": True, "paths": []})
            for scope in scopes:
                with self.subTest(profile=profile, scope=scope):
                    self.check_inventory(data, profile, scope)
        self.check_inventory(data, "release", None, platform=True)

    def check_inventory(self, data, profile, scope, platform=False):
        rows = hosted_plan.matrix(profile, scope=scope, platform=platform)["include"]
        declared = {name: lane for name, lane in data["ci"].items()
                    if profile in lane["profiles"] and (not platform or hosted_plan.supplemental(lane))}
        self.assertCountEqual([row["lane"] for row in rows],
                              [name for name, lane in declared.items() for _ in range(lane.get("shards", 1))])
        inventory = Counter()
        for row in rows:
            name = row["lane"]
            lane = declared[name]
            self.assertEqual(row["runner"], lane.get("runner", "ubuntu-24.04"))
            prepared = list(setup(row, profile))
            self.assertTrue(prepared, name)
            self.assertEqual(len(prepared), len(set(prepared)), (name, prepared))
            share = row["packages"]
            if lane.get("phases") == "changed-packages" and not share:
                # Exercise planned work for this phase independently of diagnostic fallback.
                changed = {"paths": ["lycaon/internal/confine/seatbelt_darwin.go"], "full": False}
                shares = hosted_plan.matrix(profile, scope=changed)["include"]
                share, = (item["packages"] for item in shares if item["lane"] == name)
                self.assertEqual(share, impact.changed_packages(changed))
            with patch.dict(os.environ, PW_CI_SHARD_PACKAGES=json.dumps(share)):
                commands, _ = hosted_execution.lane_commands(name, lane, profile, scope)
            executed = [item for command in commands for item in expanded(command, data["groups"])]
            expected = Counter(obligations(lane, profile, data))
            # Broad discovery supplies the package union in the nightly performance suite.
            if profile == "nightly" and lane.get("arguments"):
                expected.pop("perf:bench", None)
            self.assertEqual(Counter(target for target, _ in executed), expected, name)
            for target, arguments in executed:
                inventory[row["runner"], row["shard"], target, arguments] += 1
        self.assertFalse({key: count for key, count in inventory.items() if count > 1})

    def test_comparison_platform_and_toolchain_each_require_fresh_execution(self):
        context = {"PW_CHANGE_BASE": "a" * 40, "RUNNER_OS": "Linux", "GOTOOLCHAIN": "local"}
        variants = [{"PW_CHANGE_BASE": "b" * 40}, {"RUNNER_OS": "macOS"}, {"GOTOOLCHAIN": "auto"}]
        receipts = [plan.compatibility(ROOT, "task", plan.execution_environment({**context, **delta}))
                    for delta in [{}, *variants]]
        self.assertEqual(len(set(receipts)), len(receipts))

    def test_lost_permission_to_read_timings_preserves_the_complete_schedule(self):
        for profile in hosted_plan.PROFILES:
            rows = hosted_plan.matrix(profile)["include"]
            measurements = {"lanes": {row["timing_row"]: 1 for row in rows}}
            with patch.object(timings, "latest", return_value=measurements):
                measured = hosted_plan.matrix(profile, timings=timings.resolve("fixture/repo"))["include"]
            with patch.object(timings, "latest", side_effect=PermissionError):
                fallback = hosted_plan.matrix(profile, timings=timings.resolve("fixture/repo"))["include"]
            self.assertEqual({row["timing_basis"] for row in measured}, {"measured"})
            self.assertEqual({row["timing_basis"] for row in fallback}, {"catalog-budget"})

            def selection(rows):
                return [(row["runner"], row["lane"], row["shard"], row["packages"]) for row in rows]

            self.assertCountEqual(selection(measured), selection(fallback))
