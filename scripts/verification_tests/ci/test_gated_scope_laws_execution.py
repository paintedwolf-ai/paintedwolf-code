"""Tests that skip without a sandbox, scanner or native host are run by a scope that provides it.

Off such a host a gated test skips, and a skip is indistinguishable from a pass, so each gate's
inventory comes from the Go sources and each scope from what the task, plan, workflow or script runs.
"""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from ci_policy.tier_reach.runs import stage_runs
from verification_plan import expand, module_path
from verification_tests.ci import gotests
from verification_tests.ci.workflows import ROOT, evaluate, plan, render, scalar, taskfile, workflow

CONFINE_PACKAGE = "./internal/confine"
SCANNER_RESOURCE = "testutil.MissingScannerResource"
SUPERVISOR = "./internal/exec"
SANDBOX_PACKAGE = "./internal/confine/linuxsandbox"
LAUNCH_PACKAGE = "./internal/launchguard"
PRIVILEGE_TEST = "TestLinuxNativePrivilegeQualification"
# The leg that needs a staged desktop artifact; its refusal without one has its own Go test.
EXPLICIT_LEGS = {"launch-desktop"}


def workflow_scopes(name, job):
    return [scope for step in workflow(name).jobs[job].steps
            for scope in gotests.script_scopes(f"{name} {job}", step.run)]


def seatbelt_scopes():
    return [*gotests.catalog_scopes("test:seatbelt"), *workflow_scopes("platform-verification", "confinement"),
            *gotests.confine_scopes()]


def scanner_scopes():
    scopes = gotests.task_scopes("test:scanners")
    if not scopes:
        raise AssertionError("test:scanners runs no Go tests")
    return scopes


def uncovered(inventory, scopes):
    return [f"{package} {test}" for package, tests in sorted(inventory.items())
            for test in tests if not any(scope.covers(package, test) for scope in scopes)]


def dead_names(scopes):
    live = gotests.live_tests()
    return sorted({f"{scope.source}: {name}" for scope in scopes for name in scope.named() - live})


def macos_selection(step, context):
    """Capture the real step's selection without starting the test scheduler."""
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / "scripts").symlink_to(ROOT / "scripts", target_is_directory=True)
        (root / "Taskfile.yml").symlink_to(ROOT / "Taskfile.yml")
        task = root / "task"
        task.write_text('#!/bin/sh\nprintf "%s\\n" "$@"\n')
        task.chmod(0o700)
        env = {**os.environ, **{key: scalar(render(value, context)) for key, value in step.env.items()}}
        result = subprocess.run(["bash", "-e", "-c", step.run], cwd=root, env=env,
                                capture_output=True, text=True, check=True)
        target, separator, *selection = result.stdout.splitlines()
        if (target, separator) != ("test:full", "--"):
            raise AssertionError(result.stdout)
        stage, = expand([target], selection)
        return stage


class SeatbeltScopeLaws(unittest.TestCase):
    def test_macos_reuses_only_completed_seatbelt_cases_in_the_same_package(self):
        steps = workflow("platform-verification").jobs["confinement"].steps
        focus, = [step for step in steps if "test:seatbelt" in step.tasks()]
        broad, = [step for step in steps if "test:full" in step.tasks()]
        self.assertLess(steps.index(focus), steps.index(broad))
        self.assertFalse(evaluate(broad.condition, {}, "cancelled"))
        gated, = [stage for stage in expand(["test:seatbelt"]) if stage["name"] == "seatbelt:gated"]
        pattern, = gated["flags"]
        self.assertRegex(pattern, r"^-run=\^\(Test\w+(?:\|Test\w+)*\)\$$")

        def cases(stage):
            run = stage_runs("confinement", stage, "darwin", "arm64", {}, module_path())
            return {(pkg, name) for pkg, names in gotests.test_functions().items()
                    if run.selects_package(pkg.removeprefix("./"))
                    for name in names if name.startswith("Test") and run.selects_name(name)}

        def selection(outcome):
            context = {"steps": {focus.id: {"outcome": outcome}}}
            self.assertTrue(evaluate(broad.condition, context, "failure"))
            return macos_selection(broad, context)

        full = selection("skipped")
        original, = expand(["test:full"], full["packages"])
        self.assertEqual(original["options"], gated["options"])
        self.assertEqual(original["bundled"], gated["bundled"])
        all_cases = cases(original)
        focused = cases(gated)
        self.assertTrue(all_cases & focused)
        for outcome in ("skipped", "failure", "cancelled"):
            with self.subTest(outcome=outcome):
                self.assertEqual(cases(selection(outcome)), all_cases)

        # Go applies -skip across all selected packages. A namesake in an unrelated
        # package must not lose its only run.
        remainder = selection("success")
        self.assertEqual(remainder["packages"], original["packages"])
        self.assertEqual(remainder["flags"], [pattern.replace("-run=", "-skip=")])
        remaining = cases(remainder)
        self.assertTrue(remaining.isdisjoint(focused))
        self.assertEqual(remaining | focused, all_cases | focused)

    def test_the_confinement_package_runs_unfiltered_and_every_catalog_leg_runs_in_full(self):
        self.assertTrue(any(scope.covers_package(CONFINE_PACKAGE) and not scope.run for scope in seatbelt_scopes()))
        commands = [command for command in taskfile()["test:seatbelt"]["cmds"]]
        self.assertTrue(any("test:seatbelt" in str(command) for command in commands))
        for scope in gotests.catalog_scopes("test:seatbelt"):
            self.assertIs(scope.option("--full"), True, scope.source)

    def test_seatbelt_filters_name_only_tests_that_exist(self):
        self.assertEqual(dead_names(seatbelt_scopes()), [])


class LinuxConfinementScopeLaws(unittest.TestCase):
    def test_every_default_leg_runs_in_full_and_names_only_live_tests(self):
        scopes = gotests.confine_scopes()
        self.assertTrue(scopes)
        for scope in scopes:
            self.assertIs(scope.option("--full"), True, scope.source)
        self.assertEqual(dead_names(scopes), [])
        for package in (SANDBOX_PACKAGE, LAUNCH_PACKAGE):
            self.assertTrue(any(scope.covers_package(package) and not scope.run for scope in scopes), package)

    def test_only_the_artifact_leg_waits_for_an_explicit_request(self):
        default = {scope.option("--name") for scope in gotests.confine_scopes()}
        legs = gotests.confine_legs()
        self.assertTrue(legs)
        explicit = set()
        for leg in legs:
            requested = {scope.option("--name") for scope in gotests.confine_scopes(leg)}
            self.assertEqual(len(requested), 1, leg)
            if not requested & default:
                explicit.add(leg)
        self.assertEqual(explicit, EXPLICIT_LEGS)

    def test_every_command_supervisor_test_runs_on_each_architecture(self):
        inventory = {SUPERVISOR: gotests.file_tests(SUPERVISOR, "supervisor")}
        self.assertTrue(inventory[SUPERVISOR])
        self.assertEqual(uncovered(inventory, gotests.confine_scopes()), [])

    def test_applied_helper_browser_and_process_stat_fixtures_run(self):
        fixtures = {
            "./internal/osprocess": ["TestParseLinuxStatPreservesKernelFacts",
                                     "TestParseLinuxStatRejectsMalformedRecords",
                                     "TestParseLinuxStatBoundsTheEntireRecord"],
            "./internal/mcp": ["TestLinuxStdioMCPAppliedBoundary"],
            "./internal/scan/integration": ["TestLinuxScannerBoundaryKeepsSourceReadOnlyAndOutputWritable"],
            "./internal/documentcore": ["TestLinuxDocumentCoreAppliedBoundary"],
            "./internal/browser": ["TestBrowserUnavailableLinuxBoundaryDoesNotLaunch",
                                   "TestBrowserBoundaryRefusesWhenConfinementCannotBeBuilt",
                                   "TestLaunchHeadlessRefusesUnsafeProjectRootBeforeProvisioning"],
        }
        live = gotests.test_functions()
        for package, tests in fixtures.items():
            for test in tests:
                self.assertIn(test, live[package], f"{package} {test}")
        self.assertEqual(uncovered(fixtures, gotests.confine_scopes()), [])

    def test_privilege_qualification_runs_with_its_native_build_and_setup(self):
        (scope,) = [scope for scope in gotests.confine_scopes() if scope.covers(SUPERVISOR, PRIVILEGE_TEST)]
        self.assertIn("nativeprivileges", str(scope.option("--tags")).split(","))
        self.assertEqual(scope.environment.get("PW_NATIVE_PRIVILEGE_QUALIFICATION"), "ci")

    def test_both_architectures_run_every_default_leg(self):
        default = {scope.option("--name").rsplit("-", 1)[-1] for scope in gotests.confine_scopes()}
        amd64 = []
        for job in workflow("platform-verification").jobs.values():
            for step in job.steps:
                for argv in step.commands():
                    if argv[:2] == ["./task", "test:confine:linux"]:
                        runner = job.raw["runs-on"]
                        self.assertTrue(runner.startswith("ubuntu-") and "arm" not in runner, runner)
                        legs = argv[3:] if argv[2:3] == ["--"] else []
                        self.assertNotIn("--prepare", legs)
                        amd64.extend(legs or sorted(default))
        self.assertEqual(sorted(amd64), sorted(default))
        lanes = [lane for lane in plan()["ci"].values() if "test:confine:linux" in lane["targets"]
                 and lane.get("runner", "").endswith("-arm")]
        self.assertTrue(any({"release", "nightly"} <= set(lane["profiles"]) for lane in lanes))


class ScannerScopeLaws(unittest.TestCase):
    def test_the_scanner_suite_runs_exactly_the_tests_that_need_a_bundled_scanner(self):
        inventory = gotests.reaching([SCANNER_RESOURCE])
        self.assertTrue(inventory)
        scopes = scanner_scopes()
        self.assertEqual(uncovered(inventory, scopes), [])
        allowed = {test for tests in inventory.values() for test in tests}
        self.assertEqual(sorted({name for scope in scopes for name in scope.named()} - allowed), [])
        for scope in scopes:
            self.assertIs(scope.option("--full"), True)
            self.assertTrue(scope.run)

    def test_hosted_profiles_run_the_full_suite_with_its_bundled_scanners_once(self):
        self.assertTrue(plan()["go"]["test:full"]["bundled"])
        for profile in ("check", "nightly", "release"):
            self.assertTrue(any(profile in lane["profiles"] and "test:full" in lane["targets"]
                                for lane in plan()["ci"].values()), profile)
        self.assertNotIn("test:scanners", plan()["groups"]["check:tests"])


if __name__ == "__main__":
    unittest.main()
