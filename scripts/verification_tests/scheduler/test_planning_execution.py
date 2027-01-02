import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import verification_batch as batch
import verification_plan as planning
import verification_resources as resources
from verification_lifecycle.admission import choose_grant, memory_context
from verification_lifecycle.grants import allocated
from verification_results import package_results
from verification_execute import shared_peers
from verification_state import read_json, write_json
from verification_tests import support
from verification_tests.ci import fixture_plan, workflows

execution = support.execution
SCRIPT = support.SCRIPT


def _blocker_reason(candidate, records, now=None):
    _, blocker = choose_grant(candidate, records, mem_ctx=memory_context(dedicated=True), now=now)
    return blocker["reason"] if blocker is not None else None


class PlanningTests(unittest.TestCase):
    def test_subscriber_reports_state_changes_without_repeated_wait_notices(self):
        with tempfile.TemporaryDirectory() as root:
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            queue.pause("fixture")
            sleeps = 0

            def advance(_seconds):
                nonlocal sleeps
                sleeps += 1
                if sleeps == 2:
                    queue.resume()
                if sleeps == 3:
                    raise KeyboardInterrupt()

            with patch.object(batch.time, "sleep", side_effect=advance), \
                    patch.object(batch.time, "monotonic", side_effect=[100, 100, 131, 131, 162, 162]), \
                    patch.object(batch, "batch_prefix", return_value=[]), \
                    patch.object(batch, "report") as report, patch("builtins.print") as output:
                with self.assertRaises(KeyboardInterrupt):
                    batch.subscribe(queue, execution.Lease, execution.lock_file, root, sys.executable,
                                    ["build"], planning.request(["build"], {}), {"PW_TEST_WORKERS": "1"})
            self.assertEqual(report.call_count, 3)
            self.assertEqual(output.call_count, 3)
            self.assertEqual(queue.status()["runs"], [])

    def test_oar_gate_proves_host_catalog_and_standard_conformance(self):
        stages = planning.expand(["oar:verify"])
        tests = next(stage for stage in stages if stage["kind"] == "go")
        for package in ("./internal/catalogview", "./internal/toolvocab", "./internal/tools", "./internal/oar", "./internal/oarcore"):
            self.assertIn(package, tests["packages"])
        self.assertTrue(any(stage["name"] == "oar:conformance" for stage in stages))
        full = {planning.stage_key(stage) for stage in planning.expand(["check"])}
        for stage in stages:
            self.assertIn(planning.stage_key(stage), full)
        self.assertIsNotNone(planning.request(["oar:verify"], {}))

    def test_stress_recipe_preserves_its_selection_and_serial_execution(self):
        self.assertIsNotNone(planning.request(["test:stress"], {}))
        stage = planning.expand(["test:stress"])[0]
        self.assertEqual(stage["flags"], ["-p=1", "-parallel=1", "-run=^TestStress"])
        self.assertEqual(stage["options"], ["--full", "--tags", "stress"])
        command = planning.digest_command(stage, stage["packages"])
        self.assertIn("./internal/db", command)
        self.assertIn("-run=^TestStress", command)
        different = {**stage, "flags": ["-run=TestOther"]}
        self.assertNotEqual(planning.stage_key(stage), planning.stage_key(different))

    def test_rust_workspace_tests_accept_no_component_or_cargo_arguments(self):
        planning.validate_selection(["den:test:rust"], [])
        for arguments in (["desktop-settings-observer"], ["--manifest-path", "/foreign/Cargo.toml"],
                          ["-p", "anything"]):
            with self.subTest(arguments=arguments), self.assertRaises(ValueError):
                planning.validate_selection(["den:test:rust"], arguments)

    def test_named_tests_rejects_extra_run_flag_and_repeated_selection(self):
        ref = "test:digest/release-candidate-corpus"
        for arguments in (
            ["--named-tests", ref, "-run=^TestOther$"],
            ["-run=^TestOther$", "--named-tests", ref],
            ["--named-tests", ref, "--named-tests", ref],
        ):
            with self.subTest(arguments=arguments), self.assertRaises(ValueError):
                planning.go_selection(arguments, "test:digest")

    def test_harness_filters_use_bounded_resources_and_reject_unsupported_flags(self):
        args = ["den:harness:test", "--", "boot.spec.ts", "--grep", "sidecar",
                "--retries=0"]
        plan = planning.request(args, {})
        self.assertEqual(plan["stages"][0]["arguments"], args)
        spec = resources.profile(plan["stages"][0], planning.catalog())
        self.assertEqual(set(spec["locks"]), {"harness", "frontend"})
        self.assertEqual(spec["workers"], "shared")
        for flags in (["--update-snapshots"], ["--workers=8"], ["--project=desktop"],
                      ["--config=other.ts"], ["--ui"], ["--grep"]):
            with self.subTest(flags=flags):
                with self.assertRaisesRegex(ValueError, "den:harness:test:"):
                    planning.request(["den:harness:test", "--", *flags], {})

    def test_targets_that_launch_the_den_shell_refuse_a_host_below_its_glibc_floor(self):
        self.assertEqual(planning.shell_floor_refusal(["den:harness:test", "test:short"], glibc="2.35"),
                         "this host has glibc 2.35; the Den shell needs 2.39, so den:harness:test cannot run here. "
                         "Run it on a newer host or in CI. No verification was queued")
        for glibc in ("2.39", "2.41.9000"):
            self.assertIsNone(planning.shell_floor_refusal(["den:harness:test"], glibc=glibc))
        self.assertIsNone(planning.shell_floor_refusal(["test:short", "den:test"], glibc="2.35"))
        with patch.object(planning, "host_glibc", return_value=None):
            self.assertIsNone(planning.shell_floor_refusal(["den:harness:canary"]))
        with tempfile.TemporaryDirectory() as root, \
                patch.object(planning, "host_glibc", return_value="2.35"), \
                patch.dict(os.environ, {"PW_TEST_EXECUTION_ROOT": root}), \
                patch.object(execution.os, "execv", side_effect=AssertionError("ran the target")), \
                patch.object(execution, "probe_task_request", side_effect=AssertionError("probed the target")):
            for arguments in (["den:sidecar"], ["--background", "den:harness:test"]):
                with self.subTest(arguments=arguments), \
                        patch.object(sys, "argv", ["test-execution.py", "task", "--", "task", root, *arguments]), \
                        self.assertRaisesRegex(ValueError, "this host has glibc 2.35; the Den shell needs 2.39"):
                    execution.main()

    def test_the_plan_refuses_a_queued_target_without_a_declaration(self):
        live = json.loads(planning.CATALOG.read_text())
        for name in ("build", "go", "go:bundled", "den:harness", "e2e:den"):
            with self.subTest(target=name), \
                    fixture_plan.plan(mutate=lambda data, name=name: data["resources"].pop(name)), \
                    self.assertRaisesRegex(ValueError, f"what these targets hold: {name}$"):
                planning.catalog()
        with tempfile.TemporaryDirectory() as root, patch.object(planning, "TASKFILE", Path(root) / "Taskfile.yml"):
            planning.TASKFILE.write_text("version: '3'\ntasks:\n  test:new:\n    cmds: [true]\n"
                                         "  test:part:\n    internal: true\n  den:unqueued:\n    cmds: [true]\n")
            with self.assertRaisesRegex(ValueError, "what these targets hold: test:new$"):
                planning.catalog()
        self.assertEqual(planning.undeclared_targets(live, planning.TASKFILE.read_text()), [])

    def test_every_target_a_person_can_name_is_read_from_the_taskfile(self):
        self.assertEqual(planning.taskfile_targets(planning.TASKFILE.read_text()),
                         {name for name, task in workflows.taskfile().items()
                          if not (isinstance(task, dict) and task.get("internal"))})

    def test_harness_preparation_starts_beside_a_long_test(self):
        with patch.object(resources, "capacity", return_value=48):
            running = {"ticket": "1", "name": "test:digest", "state": "running", "locks": ["go"],
                       "shared_locks": ["go"], "workers": 1}
            harness = {**planning.invocation_profile(["den:harness"], ["--prepare"]), "ticket": "2", "state": "queued"}
            self.assertIsNone(resources.blocked_reason(harness, [running, harness]))

    def test_invocations_hold_what_their_stages_declare(self):
        catalog = planning.catalog()
        with patch.object(resources, "capacity", return_value=6):
            dev = planning.invocation_profile(["build:lycaon-dev"])
            self.assertEqual(set(dev["locks"]), set(catalog["resources"]["build:lycaon-dev"]["locks"]))
            self.assertNotIn("*", dev["locks"])
            digest = planning.invocation_profile(["test:digest"], ["./internal/api", "-count=2"])
            self.assertEqual(digest, {"locks": ["go"], "shared_locks": ["go"], "workers": 3, "build_caches": ["go"]})
            gate = planning.invocation_profile(["check-fast"])
            self.assertIn("frontend", gate["locks"])
            self.assertIn("lint", gate["locks"])
            self.assertNotIn("frontend", gate["shared_locks"])
            self.assertEqual(gate["workers"], 3)
            self.assertEqual(planning.invocation_profile(["check:workspace"]), planning.invocation_profile(["check"]))
            self.assertIn("*", planning.invocation_profile(["build:lycaon-dev", "perf:bench"])["locks"])
            with self.assertRaisesRegex(ValueError, "den:app does not wait for admission; run it separately"):
                planning.invocation_profile(["build", "den:app"])

    def test_a_measurement_waits_for_the_whole_host(self):
        spec = planning.catalog()["resources"]["perf:bench"]
        with patch.object(resources, "capacity", return_value=6):
            candidate = {**spec, "workers": resources.demand(spec, 6), "ticket": "2", "state": "queued"}
            running = {"locks": [], "workers": 1, "ticket": "1", "state": "running", "name": "check"}
            self.assertEqual(candidate["workers"], 6)
            self.assertIn("resource held", _blocker_reason(candidate, [running, candidate]))

    def test_read_only_checks_can_overlap_harness_and_go_work(self):
        catalog = planning.catalog()
        lightweight = ["comments:check", "docs:links", "oar:vendor:check", "openapi:bundle:check",
                       "openapi:lint", "scan:rules:vendor:check", "secret-mint:vendor:check",
                       "test:fail-messages:check"]
        generators = [name for name in catalog["groups"]["check:drift"] if name.startswith("codegen:")]
        self.assertTrue(generators)
        generators.extend(["db:sqlc:check", "db:sqlc:vet", "oar:conformance", "validate:workflows"])

        def operation(name, ticket, state):
            stage = planning.expand([name])[0]
            spec = resources.profile(stage, catalog)
            return {**spec, "workers": resources.demand(spec, 6), "name": name,
                    "ticket": ticket, "state": state}

        with patch.object(resources, "capacity", return_value=6), \
                patch.object(resources, "dedicated_host", return_value=False):
            harness = operation("den:harness:test", "1", "running")
            go = operation("test:digest", "3", "queued")
            fixed = resources.bounded_profile(go, {}, ["-race"])
            for name in lightweight + generators:
                with self.subTest(stage=name):
                    check = operation(name, "2", "queued")
                    self.assertIsNone(_blocker_reason(check, [harness, check]))
                    # Go work that arrives later must not take the workers the check is about to start with:
                    # for 1-worker lightweight checks, choose_grant shrinks Go from 3 to floor 2 (3+2+1 <= 6);
                    # for 2-worker generators, even floor 2 would crowd the check (3+2+2 > 6), so Go waits.
                    if name in lightweight:
                        go_grant, go_blocker = choose_grant(
                            go, [harness, check, go], mem_ctx=memory_context(dedicated=True),
                        )
                        self.assertIsNone(go_blocker)
                        self.assertEqual(go_grant["workers"], 2)
                        self.assertIsNone(_blocker_reason(check, [harness, {**go_grant, "state": "running"}, check]))
                    else:
                        self.assertIn("earlier operation", _blocker_reason(go, [harness, check, go]))
                    check["state"] = "running"
                    self.assertIsNone(_blocker_reason(go, [check, go]))
                    running = [harness, check]
                    self.assertEqual(_blocker_reason(fixed, running), "worker capacity")
                    if name in lightweight:
                        self.assertIsNone(_blocker_reason(go, running))
                        self.assertEqual(allocated(go, running, 6)["workers"], 2)
                    else:
                        self.assertEqual(_blocker_reason(go, running), "worker capacity")
                    below_floor = [harness, {**check, "workers": 2}]
                    self.assertEqual(_blocker_reason(go, below_floor), "worker capacity")
                    exclusive = {**check, "locks": ["*"], "ticket": "0", "name": "exclusive"}
                    self.assertIsNotNone(_blocker_reason(check, [exclusive, check]))
                    busy = {**harness, "workers": 5}
                    check["state"] = "queued"
                    reason = _blocker_reason(check, [busy, check])
                    self.assertEqual(reason, None if name in lightweight else "worker capacity")

    def test_status_names_exclusive_waiter_and_held_resource(self):
        with tempfile.TemporaryDirectory() as root:
            active = {"ticket": "1-batch", "kind": "batch", "name": "verification batch", "state": "running",
                      "members": [], "directory": root, "source": root}
            invocation = {"ticket": "2", "name": "exclusive fixture", "kind": "invocation", "state": "queued",
                          "queued_at": 1}
            waiting = {"ticket": "r-2", "batch": "2", "name": "exclusive fixture", "state": "queued", "locks": ["*"],
                       "workers": 1, "order": 10 ** 9, "blocked_on": "resource held by Go digest (operation-1)"}
            request = {"ticket": "3", "name": "Checks", "kind": "request", "state": "queued", "queued_at": 2,
                       "compatibility": "same", "admission": {"locks": [], "workers": 1}}
            operation = {"ticket": "operation-1", "name": "Go digest", "state": "running", "locks": ["go"],
                         "workers": 1, "order": 0}
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            snapshot = {"paused": None, "runs": [active, invocation, request], "operations": [operation, waiting]}
            with patch.object(queue, "status", return_value=snapshot):
                result = batch.status_details(queue)
            self.assertIn("Go digest (operation-1)", result["runs"][1]["blocked_on"])
            self.assertIn("exclusive fixture (r-2)", result["runs"][2]["blocked_on"])
            request = {**request, "name": "Go tests", "admission": {"locks": ["go"], "workers": 1}}
            snapshot.update(runs=[active, request], operations=[operation])
            with patch.object(queue, "status", return_value=snapshot):
                result = batch.status_details(queue)
            self.assertIn("Go digest (operation-1)", result["runs"][1]["blocked_on"])

    def test_capacity_and_resource_conflicts_control_admission(self):
        def operation(ticket, locks, workers, state="queued"):
            return {"ticket": ticket, "locks": locks, "workers": workers, "state": state, "name": ticket}
        with patch.object(resources, "capacity", return_value=6):
            rust = operation("1", ["rust"], 3, "running")
            go = operation("2", ["go"], 3)
            self.assertIsNone(_blocker_reason(go, [rust, go]))
            self.assertIsNotNone(_blocker_reason(operation("3", ["rust"], 1), [rust]))
            self.assertIsNotNone(_blocker_reason(operation("3", ["*"], 1), [rust]))
            self.assertIsNotNone(_blocker_reason(operation("3", ["frontend"], 4), [rust]))
            self.assertIsNone(_blocker_reason(operation("3", [], 3), [rust]))
            self.assertIsNone(_blocker_reason(operation("3", [], 3), [operation("1", [], 3, "running")]))
            self.assertIsNotNone(_blocker_reason(operation("3", [], 1), [operation("1", ["*"], 1, "running")]))
            self.assertEqual(resources.demand({"workers": "shared"}, 6), 3)
            self.assertEqual(resources.demand({"workers": "shared"}, 1), 1)

    def test_later_work_cannot_take_the_workers_an_earlier_waiter_needs(self):
        # A dedicated runner's shared stages each claim every worker; stages finish while waiters sleep.
        waiter = {"ticket": "2", "locks": ["lint"], "workers": 4, "state": "queued", "name": "lint:fast",
                  "order": 1}
        with patch.object(resources, "capacity", return_value=4):
            for locks, workers in ((["go"], 4), (["frontend"], 1)):
                with self.subTest(workers=workers):
                    later = {"ticket": "3", "locks": locks, "workers": workers, "state": "queued", "name": "later",
                             "order": 1, "estimate": 30}
                    self.assertEqual(_blocker_reason(later, [waiter, later]),
                                     "earlier operation: lint:fast (2)")
            self.assertIsNone(_blocker_reason(waiter, [waiter]))

    def test_resource_wait_allows_unrelated_work_but_prevents_starvation(self):
        running = {"ticket": "1", "locks": ["rust"], "workers": 3, "state": "running", "name": "rust"}
        waiting = {"ticket": "2", "locks": ["rust"], "workers": 3, "state": "queued", "name": "next rust"}
        later = {"ticket": "3", "locks": ["frontend"], "workers": 1, "state": "queued", "name": "frontend"}
        with patch.object(resources, "capacity", return_value=6):
            self.assertIsNone(_blocker_reason(later, [running, waiting, later]))
            waiting["workers"] = 6
            self.assertIsNotNone(_blocker_reason(later, [running, waiting, later]))
            waiting.update(workers=1, locks=["*"])
            self.assertIsNotNone(_blocker_reason(later, [running, waiting, later]))

    def test_shared_resource_leases_overlap_but_respect_exclusive_holders_and_waiters(self):
        first = {"ticket": "1", "locks": ["go"], "shared_locks": ["go"], "workers": 2,
                 "state": "running", "name": "first"}
        second = {**first, "ticket": "3", "state": "queued", "name": "second"}
        exclusive = {**first, "ticket": "2", "shared_locks": [], "state": "queued", "name": "exclusive"}
        with patch.object(resources, "capacity", return_value=6):
            self.assertIsNone(_blocker_reason(second, [first, second]))
            self.assertIsNotNone(_blocker_reason(second, [first, exclusive, second]))
            self.assertIsNotNone(_blocker_reason(second, [{**first, "shared_locks": []}, second]))

    def test_groups_share_actual_stages_without_assuming_full_means_short(self):
        fast = planning.expand(["check-fast"])
        full = planning.expand(["check"])
        self.assertEqual(planning.stage_key(fast[0]), planning.stage_key(full[0]))
        self.assertNotEqual(planning.stage_key(next(s for s in fast if s["name"] == "test:short")),
                            planning.stage_key(next(s for s in full if s["name"] == "test:full")))
        self.assertEqual([s['name'] for s in full].count('scripts:coverage:changes'), 1)
        self.assertNotIn('test:runner', [s['name'] for s in full])
        self.assertNotIn("check:tests", [s["name"] for s in full])

    def test_short_scope_excludes_external_tiers_and_keeps_unit_helpers(self):
        stage = planning.expand(["test:short"])[0]
        excluded = re.compile(stage["exclude"])
        for package in ("test/contract", "test/integration", "test/security", "test/smoke", "test/wiring",
                        "test/integration/nested", "test/security/nested"):
            with self.subTest(package=package):
                self.assertIsNotNone(excluded.search("example.org/project/" + package))
        for package in ("internal/api", "pkg/api", "test/openapi", "test/property", "internal/test/wiringhelper"):
            with self.subTest(package=package):
                self.assertIsNone(excluded.search("example.org/project/" + package))

    def test_release_race_runs_integration_scenarios_without_short(self):
        stage = planning.expand(["test:race"])[0]
        command = planning.digest_command(stage, ["./internal/api"])
        self.assertIn("--full", command)
        self.assertIn("--race", command)
        self.assertEqual(command[command.index("--tags") + 1], "integration")
        self.assertNotIn("-short", command)

    def test_integration_recipe_reaches_sql_lifecycle_properties(self):
        stage = planning.expand(["test:integration"])[0]
        self.assertIn("./test/property/...", stage["packages"])
        self.assertIn("--full", stage["options"])

    def test_package_union_requires_identical_execution_options(self):
        a = planning.expand(["test:digest"], ["./internal/a", "-run", "TestA"])[0]
        b = planning.expand(["test:digest"], ["./internal/b", "-run=TestA"])[0]
        self.assertEqual(planning.stage_key(a), planning.stage_key(b))
        b["flags"] = ["-run=TestB"]
        self.assertNotEqual(planning.stage_key(a), planning.stage_key(b))

    def test_nonshareable_requests_stay_exclusive(self):
        for args in (["test:digest", "--", "./internal/api", "-count=2"],
                     ["test:digest", "--", "-coverprofile=coverage.out"],
                     ["test:digest", "--", "-bench=BenchmarkA"],
                     ["test:digest", "--", "-shuffle=on"], ["test:digest", "--", "-failfast"], ["test:failed"],
                     ["test:unknown"], ["den:lint:fix"], ["--dir", "/tmp", "build"],
                     ["check", "CONFIG=other"]):
            with self.subTest(args=args):
                self.assertIsNone(planning.request(args, {}))
        self.assertIsNone(planning.request(["check"], {"UPDATE_REPORT_GOLDEN": "1"}))
        self.assertIsNone(planning.request(["check"], {"PW_TEST_REPLAY_MANIFEST": "replay.json"}))
        self.assertIsNone(planning.request(["check"], {"GOFLAGS": "-count=2"}))
        self.assertIsNone(planning.request(["check"], {"GOFLAGS": "-failfast"}))
        self.assertIsNotNone(planning.request([], {}))

    def test_budgets_share_admission(self):
        self.assertIsNotNone(planning.request(["budgets"], {}))

    def test_unknown_flags_cannot_hide_behind_exclusive_inputs(self):
        for args in (["test:digest", "--", "./internal/a", "-bogus"],
                     ["test:digest", "--", "-count=2", "-bogus"],
                     ["test:digest", "--", "file.go", "-bogus"],
                     ["test:digest", "--", "-args", "-custom"],
                     ["den:test:digest", "--", "outside-src.test.ts", "--bogus"],
                     ["den:harness:test", "--", "e2e/fixture.spec.ts", "--workers=1"]):
            for env in ({}, {"UPDATE_REPORT_GOLDEN": "1"}, {"PW_TEST_REPLAY_MANIFEST": "replay.json"}):
                with self.subTest(args=args, env=env), self.assertRaisesRegex(ValueError, "unsupported flag"):
                    planning.request(args, env)

    def test_selection_flags_require_values_before_admission(self):
        for target, flag in (("test:digest", "-run"), ("test:digest", "-count"),
                             ("den:test:digest", "-t"), ("den:harness:test", "--grep")):
            for flags in ([flag], [flag + "="], [flag, "--bogus"]):
                with self.subTest(target=target, flags=flags), self.assertRaisesRegex(ValueError, "requires a value"):
                    planning.request([target, "--", *flags], {})

    def test_go_flag_values_are_checked_before_admission(self):
        for flags in (["-p", "0"], ["-parallel=-1"], ["-count=x"], ["-cpu", "1,,2"], ["-shuffle=sometimes"],
                      ["-timeout", "5m"], ["-timeout=0"]):
            with self.subTest(flags=flags), self.assertRaisesRegex(ValueError, "No verification was queued"):
                planning.request(["test:digest", "--", "./internal/api", *flags], {})
        for flags in (["-p=2"], ["-parallel", "4"], ["-count=0"], ["-cpu=1,2,4"], ["-shuffle=on"], ["-shuffle=-7"]):
            with self.subTest(flags=flags):
                planning.validate_selection(["test:digest"], ["./internal/api", *flags])

    def test_selections_that_match_nothing_are_refused_before_admission(self):
        for names, args, message in (
                (["test:digest"], ["./internal/no-such-package/..."], "no package directory"),
                (["test:integration"], ["./internal/apii"], "no package directory"),
                (["test:digest"], ["./internal/api/no_such_test.go"], "no package directory"),
                (["den:test:digest"], ["src/no-such-module.test.ts"], "no test file"),
                (["den:harness:test"], ["e2e/no-such.spec.ts", "--retries=0"], "no web-project spec"),
                (["den:harness:test"], ["no-such-spec"], "no web-project spec")):
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, message):
                planning.validate_selection(names, args)
        test = next((planning.DEN / "src").rglob("*.test.ts")).relative_to(planning.DEN).as_posix()
        for names, args in ((["test:digest"], ["./internal/api/...", "./..."]),
                            (["den:test:digest"], [test + ":12"]),
                            (["den:test:digest"], [test.upper()]),
                            (["den:test:digest"], ["src/"])):
            with self.subTest(args=args):
                planning.validate_selection(names, args)

        with tempfile.TemporaryDirectory() as root:
            den_root = Path(root) / "lycaon-den"
            e2e = den_root / "e2e"
            e2e.mkdir(parents=True)
            web_spec = e2e / "chat-flow.spec.ts"
            desktop_spec = e2e / "native-shell.desktop.spec.ts"
            web_spec.write_text("")
            desktop_spec.write_text("")

            for order_name, discovered in (("desktop-first", (desktop_spec, web_spec)),
                                           ("web-first", (web_spec, desktop_spec))):
                with patch.object(planning, "DEN", den_root), \
                        patch.object(Path, "rglob", side_effect=lambda _pattern, entries=discovered: iter(entries)):
                    for args in ([f"e2e/{web_spec.name}:40"],
                                 [web_spec.name.removesuffix(".spec.ts").upper()],
                                 ["/" + web_spec.name.replace(".", "\\.") + "/"],
                                 ["(unreadable"]):
                        with self.subTest(order=order_name, accepted=args):
                            planning.validate_selection(["den:harness:test"], args)
                    for args in ([f"e2e/{desktop_spec.name}"],
                                 [f"e2e/{desktop_spec.name}:40"],
                                 [desktop_spec.name.removesuffix(".spec.ts").upper()],
                                 ["/" + desktop_spec.name.replace(".", "\\.") + "/"]):
                        with self.subTest(order=order_name, rejected=args), self.assertRaises(ValueError):
                            planning.validate_selection(["den:harness:test"], args)

    def test_declared_environment_and_checkout_identity_decide_compatibility(self):
        root = SCRIPT.parent.parent

        def key(environment, checkout=root):
            return planning.compatibility(checkout, SCRIPT, planning.execution_environment(environment))
        base = {"PATH": "one", "PW_FIXTURE_INPUT": "2"}
        self.assertEqual(key(base), key({**base, "SHLVL": "2", "CLAUDE_CODE_SESSION_ID": "a", "TERM": "x"}))
        # The engine's own namespace is this run's state, so it never splits requests.
        self.assertEqual(key(base), key({**base, "LYCAON_DEBUG_SESSION_DIR": "/c/debug/boot-a"}))
        for env in ({**base, "PATH": "two"}, {**base, "JAVA_HOME": "/jdk"},
                    {**base, "PW_NEW_INPUT": "value"}, {**base, "GOFLAGS": "-tags=x"}):
            with self.subTest(env=env):
                self.assertNotEqual(key(base), key(env))
        self.assertNotEqual(key(base), key(base, root.parent))

    def test_only_declared_variables_reach_shared_execution(self):
        agent = {"CODEX_THREAD_ID": "one", "CLAUDE_CODE_SESSION_ID": "two", "CLAUDE_CODE_MESSAGING_TOKEN": "secret",
                 "SENTRY-TRACE": "trace", "SSH_AUTH_SOCK": "/socket", "TERM": "xterm"}
        declared = {"PATH": "/bin", "HOME": "/home/user", "JAVA_HOME": "/jdk",
                    "GOFLAGS": "-mod=mod", "LC_ALL": "C",
                    "PW_TEST_WORKERS": "2", "UPDATE_REPORT_GOLDEN": "1"}
        scheduler = {"PW_TEST_RESOURCE_FD": "201", "PW_TEST_EXECUTION_TICKET": "1", "PW_TEST_STAGE_EVENTS": "x"}
        # This run's state and a live network route are not inputs to a shared stage.
        host = {"LYCAON_LOG_FILE": "/c/debug/a/sidecar.log", "HTTPS_PROXY": "http://127.0.0.1:51845"}
        self.assertEqual(planning.execution_environment({**agent, **declared, **scheduler, **host}), declared)

    def test_fifo_membership_and_batch_size_bound(self):
        def entry(key="a", kind="request", state="queued"):
            return {"compatibility": key, "kind": kind, "state": state, "ticket": key, "name": key,
                    "admission": {"locks": [], "workers": 1}}
        self.assertEqual(len(batch.batch_prefix([entry(), entry(), entry("b"), entry()], [])), 2)
        # Invocations are ordered through their own reservations, not by splitting a batch.
        self.assertEqual(len(batch.batch_prefix([entry(), entry(kind="invocation"), entry()], [])), 2)
        exclusive = {"ticket": "x", "name": "x", "state": "running", "locks": ["*"], "workers": 1}
        self.assertEqual(batch.batch_prefix([entry()], [exclusive]), [])
        self.assertEqual(len(batch.batch_prefix([entry()] * 100, [])), batch.MAX_REQUESTS)

    def test_exclusive_waiters_block_only_later_arrivals(self):
        active = {"ticket": "1-batch", "kind": "batch", "state": "running", "members": ["1"]}
        subscriber = {"ticket": "1", "kind": "request", "state": "queued", "compatibility": "a",
                      "name": "request", "admission": {"locks": [], "workers": 1}, "queued_at": 10}
        waiting = {**subscriber, "ticket": "2", "compatibility": "b", "queued_at": 30}
        self.assertEqual(batch.batch_prefix([subscriber, active, waiting], []), [waiting])
        exclusive = {"ticket": "x", "name": "exclusive", "state": "queued", "locks": ["*"], "workers": 1,
                     "order": 20 * 10 ** 9}
        self.assertEqual(batch.batch_prefix([subscriber, active, waiting], [exclusive]), [])
        self.assertEqual(batch.batch_prefix([subscriber, active, {**waiting, "queued_at": 15}], [exclusive]),
                         [{**waiting, "queued_at": 15}])
        self.assertEqual(batch.batch_prefix([active] * batch.DEFAULT_MAX_ACTIVE_BATCHES + [waiting], []), [])

    def test_admission_passes_independent_work_but_not_an_earlier_conflicting_waiter(self):
        def request(ticket, locks, arrival):
            return {"ticket": ticket, "kind": "request", "state": "queued", "name": ticket, "queued_at": arrival,
                    "compatibility": ticket, "admission": {"locks": locks, "workers": 1}}
        busy = {"ticket": "active", "locks": ["frontend"], "workers": 1, "state": "running", "name": "typecheck"}
        exclusive = {"ticket": "exclusive", "name": "exclusive", "state": "queued", "locks": ["*"], "workers": 1,
                     "order": 15 * 10 ** 9}
        frontend, go = request("1", ["frontend"], 10), request("2", ["go"], 20)
        with patch.object(resources, "capacity", return_value=6):
            self.assertEqual(batch.batch_prefix([frontend, go], [busy]), [go])
            self.assertEqual(batch.batch_prefix([frontend, go], [busy, exclusive]), [])
            self.assertEqual(batch.batch_prefix([request("1", ["*"], 10), go], [busy]), [])
            self.assertEqual(batch.batch_prefix([frontend, request("2", ["frontend"], 20)], [busy]), [])

    def test_a_request_is_admissible_when_any_of_its_stages_could_start(self):
        exclusive = {"locks": ["frontend"], "workers": 2}
        profiles = {
            "build": exclusive, "lint": exclusive,
            "reader": {**exclusive, "shared_locks": ["frontend"]},
            "small": {**exclusive, "workers": 1},
            "other": {**exclusive, "locks": ["backend"]},
        }
        plan = {"stages": [{"name": name, "kind": "task"} for name in profiles]}
        with tempfile.TemporaryDirectory() as root, patch.object(resources, "capacity", return_value=3), \
                patch.object(planning, "catalog", return_value={"resources": profiles}):
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            write_json(queue.history / "durations.json", {
                "build": {"samples": [80, 80, 80]}, "lint": {"samples": [20, 20, 20]},
            })
            admissions = batch.request_admissions(queue, plan, requested=3)
            self.assertEqual(len(admissions), 4)
            self.assertEqual(admissions[0]["estimate"], 20)
            gate = {"ticket": "1", "kind": "request", "state": "queued", "name": "gate",
                    "compatibility": "a", "queued_at": 1, "admission": admissions[0]}
            active = {"ticket": "active", "state": "running", "name": "typecheck", "workers": 1}
            # Each busy host admits exactly one alternative. Losing it would block the whole request.
            for index, held in (
                (1, {"locks": ["frontend", "backend"], "shared_locks": ["frontend"]}),
                (2, {"locks": [], "workers": 2}),
                (3, {"locks": ["frontend"]}),
            ):
                with self.subTest(held=held):
                    busy = [{**active, **held}]
                    full = {**gate, "admissions": admissions}
                    self.assertEqual(batch.batch_prefix([full], busy), [full])
                    without = {**gate, "admissions": admissions[:index] + admissions[index + 1:]}
                    self.assertEqual(batch.batch_prefix([without], busy), [])

    def test_backfill_passes_a_waiter_only_within_its_expected_start(self):
        now = 1000.0
        running = {"ticket": "r", "name": "lint", "state": "running", "locks": ["lint"], "workers": 3,
                   "started_at": now - 60, "estimate": 600, "order": 1}
        waiter = {"ticket": "w", "name": "exclusive", "state": "queued", "locks": ["*"], "workers": 6, "order": 2}
        with patch.object(resources, "capacity", return_value=6):
            short = {"ticket": "c", "name": "short", "state": "queued", "locks": [], "workers": 1, "order": 3}
            self.assertIsNone(_blocker_reason({**short, "estimate": 120}, [running, waiter], now))
            self.assertIn("earlier operation", _blocker_reason({**short, "estimate": 900}, [running, waiter], now))
            self.assertIn("earlier operation", _blocker_reason(short, [running, waiter], now))
            overrun = {**running, "started_at": now - 700}
            self.assertIn("earlier operation", _blocker_reason({**short, "estimate": 1}, [overrun, waiter], now))
            unmeasured = {**running, "estimate": None}
            self.assertIn("earlier operation", _blocker_reason({**short, "estimate": 1}, [unmeasured, waiter], now))
            earlier = {**short, "order": 1, "ticket": "a", "estimate": 900}
            self.assertIsNone(_blocker_reason(earlier, [running, waiter], now))

    def test_capacity_shadow_uses_the_order_running_work_is_expected_to_finish(self):
        now = 1000.0
        first = {"ticket": "a", "name": "a", "state": "running", "locks": [], "workers": 2, "started_at": now,
                 "estimate": 100, "order": 1}
        second = {**first, "ticket": "b", "name": "b", "estimate": 500}
        waiter = {"ticket": "w", "name": "wide", "state": "queued", "locks": [], "workers": 4, "order": 2}
        with patch.object(resources, "capacity", return_value=6):
            self.assertEqual(resources.shadow_start(waiter, [first, second], now), now + 100)
            candidate = {"ticket": "c", "name": "c", "state": "queued", "locks": [], "workers": 1, "order": 3}
            self.assertIsNone(_blocker_reason({**candidate, "estimate": 50}, [first, second, waiter], now))
            self.assertIsNotNone(_blocker_reason({**candidate, "estimate": 150}, [first, second, waiter], now))

    def test_package_evidence_preserves_independent_failures_and_incomplete_results(self):
        raw = '\n'.join(json.dumps(event) for event in [
            {"Package": "a", "Action": "pass"}, {"Package": "b", "Action": "fail"},
            {"Package": "c", "Test": "TestC", "Action": "pass"},
            {"Package": "d", "Action": "skip"}])
        result = package_results(raw, 1, 1)
        self.assertTrue(result["completed"])
        self.assertEqual(result["packages"], {"a": "pass", "b": "fail", "d": "skip"})
        self.assertFalse(package_results(raw, 124, 1)["completed"])
        self.assertFalse(package_results('{"Package":"a","Action":"pass"}', 1, 1)["completed"])
        for raw in ("", "[]", '{"Package":[],"Action":"pass"}', '{"Package":"a","Action":[]}'):
            with self.subTest(raw=raw):
                self.assertFalse(package_results(raw, 0, 0)["completed"])

    def test_missing_required_children_invalidates_only_its_own_package(self):
        required = {"pkg/a": ("TestParent/child_one", "TestParent/child_two")}
        mixed_raw = "\n".join(json.dumps(event) for event in [
            {"Package": "pkg/a", "Test": "TestParent/child_one", "Action": "pass"},
            {"Package": "pkg/a", "Test": "TestParent/child_two", "Action": "skip"},
            {"Package": "pkg/a", "Test": "TestParent", "Action": "pass"},
            {"Package": "pkg/a", "Action": "pass"},
            {"Package": "pkg/b", "Action": "fail"},
            {"Package": "pkg/c", "Action": "pass"},
        ])
        mixed = package_results(mixed_raw, 1, 1, required_by_package=required)
        self.assertTrue(mixed["completed"])
        self.assertEqual(mixed["packages"], {"pkg/a": "fail", "pkg/b": "fail", "pkg/c": "pass"})
        self.assertEqual(mixed["missing_required_children"], {"pkg/a": ["TestParent/child_two"]})

        alone_raw = "\n".join(json.dumps(event) for event in [
            {"Package": "pkg/a", "Test": "TestParent/child_one", "Action": "pass"},
            {"Package": "pkg/a", "Action": "pass"},
            {"Package": "pkg/c", "Action": "pass"},
        ])
        alone = package_results(alone_raw, 0, 1, required_by_package=required)
        self.assertTrue(alone["completed"])
        self.assertEqual(alone["packages"], {"pkg/a": "fail", "pkg/c": "pass"})

        filtered = package_results(alone_raw, 0, 0, required_by_package=required, filtered=True)
        self.assertTrue(filtered["completed"])
        self.assertEqual(filtered["packages"], {"pkg/a": "pass", "pkg/c": "pass"})
        self.assertNotIn("missing_required_children", filtered)

        # Also verify the real manifest-bound package through test-digest.py.
        digest_script = SCRIPT.parent / "test-digest.py"
        wea_raw = "\n".join(json.dumps(event) for event in [
            {"Package": "github.com/lycaon/lycaon/test/wea", "Test": "TestWEATB06E06RewindBlockersAndBoundaries/blocker_working_file_changed", "Action": "skip"},
            {"Package": "github.com/lycaon/lycaon/test/wea", "Action": "pass"},
            {"Package": "github.com/lycaon/lycaon/pkg/other", "Action": "pass"},
        ])
        proc = subprocess.run(
            [sys.executable, str(digest_script), "--name", "wea", "--process-rc", "0"],
            input=wea_raw, text=True, capture_output=True,
        )
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("blocker_working_file_changed", proc.stdout)
        self.assertNotIn("pkg/other", proc.stdout)

        # A narrowed run is judged by the selection its own run manifest recorded.
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            raw = work / "raw.json"
            raw.write_text(wea_raw)
            for label, selection, code in (("narrowed", ["-run", "^X$"], 0), ("full", [], 1)):
                with self.subTest(label):
                    run_manifest = work / f"{label}.json"
                    (work / "runner.argv").write_bytes(b"run\0")
                    (work / "go.argv").write_bytes(
                        b"".join(item.encode() + b"\0" for item in ["-json", "./test/wea", *selection]))
                    subprocess.run(
                        [sys.executable, str(SCRIPT.parent / "test-run-manifest.py"), "create",
                         "--output", str(run_manifest), "--id", label, "--name", "wea",
                         "--source-commit", "a" * 40, "--source-ref", "refs/heads/main",
                         "--source-root", str(work), "--runner-argv", str(work / "runner.argv"),
                         "--go-argv", str(work / "go.argv")],
                        check=True, capture_output=True, text=True)
                    digest = subprocess.run(
                        [sys.executable, str(digest_script), "--name", "wea", "--process-rc", "0",
                         "--manifest", str(run_manifest)],
                        input=wea_raw, text=True, capture_output=True)
                    self.assertEqual(digest.returncode, code, digest.stdout + digest.stderr)
                    evidence = work / f"{label}-results.json"
                    subprocess.run(
                        [sys.executable, str(SCRIPT.parent / "verification_results.py"), str(evidence), str(raw),
                         "0", str(code), str(run_manifest)],
                        check=True, capture_output=True, text=True)
                    recorded = read_json(evidence)
                    self.assertTrue(recorded["completed"])
                    self.assertEqual("missing_required_children" in recorded, code == 1)

    def test_a_large_follower_does_not_expand_a_small_oldest_request_without_bound(self):
        stage = planning.expand(["test:digest"])[0]
        oldest = ({}, stage, ["a"])
        large = ({}, stage, [str(i) for i in range(100)])
        small = ({}, stage, ["b"])
        self.assertEqual(shared_peers([oldest, large, small]), [oldest, small])

    @unittest.skipIf(os.name == "nt", "requires POSIX file descriptions")
    def test_opening_the_active_lease_does_not_inherit_its_admission(self):
        with tempfile.TemporaryDirectory() as directory:
            queue = execution.Queue(directory, Path(directory) / "history")
            with execution.Lease(queue, "ownership fixture", 1) as lease:
                lease.entry.update(state="running", pid=987654321, lease_fd=200)
                lease.write()
                body = ("import os, sys; "
                        f"fd=os.open({str(lease.path)!r},os.O_RDWR); os.dup2(fd,200,inheritable=True); "
                        f"os.execv(sys.executable,[sys.executable,{str(SCRIPT)!r},'holding'])")
                result = subprocess.run([sys.executable, "-c", body], capture_output=True,
                                        env={**os.environ, "PW_TEST_EXECUTION_ROOT": directory,
                                             "XDG_CACHE_HOME": str(Path(directory) / "user-cache"),
                                             "PW_TEST_EXECUTION_TICKET": lease.entry["ticket"]})
                self.assertEqual(result.returncode, 1, result.stderr.decode())

    def test_abandoned_batch_recovers_captured_plan_and_completed_evidence(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary) / "batch"
            directory.mkdir()
            queue = execution.Queue(Path(temporary) / "queue", Path(temporary) / "history")
            request = {"ticket": "request", "source": temporary,
                       "plan": {"names": ["gate"], "stages": [{"name": "obsolete"}]}}
            entry = {"ticket": "batch", "kind": "batch", "directory": str(directory)}
            write_json(directory / "plan.json", {"requests": [request]})
            request["plan"]["stages"] = [{"name": "build"}, {"name": "lint"}]
            write_json(directory / "resolved-plan.json", [request])
            write_json(directory / "source.json", {"source_commit": "captured"})
            write_json(directory / "request.progress.json", {"completed": [0], "evidence": [{"stage": "build"}]})
            write_json(queue.root / "batch.lease", entry)
            self.assertEqual(queue.status()["runs"], [])
            receipt = read_json(directory / "request.json")
            self.assertEqual(receipt["status"], "unverified")
            self.assertEqual(receipt["source_commit"], "captured")
            self.assertEqual(receipt["unverified_stages"], ["lint"])
            self.assertEqual(receipt["evidence"], [{"stage": "build"}])
            self.assertTrue((directory / "finished.json").is_file())
