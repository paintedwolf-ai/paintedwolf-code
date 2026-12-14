"""Behavioral coverage for shared verification admission."""

import importlib.util
import json
import os
from pathlib import Path
import select
import signal
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).resolve().parents[2].joinpath("test-execution.py")
spec = importlib.util.spec_from_file_location("test_execution", SCRIPT)
execution = importlib.util.module_from_spec(spec)
spec.loader.exec_module(execution)
import verification_history as history  # importable once test-execution.py extends the path
import verification_resources as resources
from ci_policy import resources as package_resources
from verification_tests import support
if os.name != "nt":
    from verification_lifecycle import run_lease


class HostSettingIsolationTests(unittest.TestCase):
    def test_admission_cases_hold_on_a_host_that_exports_its_capacity(self):
        scripts = Path(__file__).resolve().parents[2]
        environment = {**os.environ, "PYTHONPATH": os.pathsep.join(sys.path), "PW_TEST_CAPACITY": "12",
                       "PW_TEST_WORKERS": "12", "PW_TEST_HOST": "dedicated"}
        result = subprocess.run([sys.executable, "-m", "unittest", f"{__name__}.TaskAdmissionTests"], cwd=scripts,
                                env=environment, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr[-4000:])


class TaskAdmissionTests(unittest.TestCase):
    def setUp(self):
        # A host's configured capacity replaces the derived budget these tests measure.
        environment = patch.dict(os.environ)
        environment.start()
        self.addCleanup(environment.stop)
        os.environ.pop("PW_TEST_CAPACITY", None)

    def test_task_option_values_cannot_bypass_admission(self):
        self.assertTrue(execution.scheduled_task(["--output-group-begin", "--dry", "check"]))
        self.assertTrue(execution.scheduled_task(["-n", "--dry=false", "check"]))
        self.assertFalse(execution.scheduled_task(["-vn", "check"]))
        for arguments in (["--unknown", "check"], ["--output"], ["--dry=maybe", "check"],
                          ["-Crazy", "check"]):
            with self.subTest(arguments=arguments), self.assertRaises(ValueError):
                execution.scheduled_task(arguments)

    def test_task_serialization_preserves_literal_option_values(self):
        self.assertEqual(execution.serial_task_arguments(
            ["-C8", "--output-group-begin", "-C", "--output-group-end=--dry", "check"]),
            ["--concurrency", "1", "--output-group-begin", "-C", "--output-group-end", "--dry", "check"])

    def test_controls_and_information_do_not_queue(self):
        for args in (["test:pause"], ["test:resume"], ["test:status"], ["--list"],
                     ["--summary", "check"], ["--dry", "test:full"], ["den:dev"]):
            with self.subTest(args=args):
                self.assertFalse(execution.scheduled_task(args))

    def test_selection_validation_handles_task_options_and_variables(self):
        for args in (["den:harness:test", "--", "--workers=1"],
                     ["--output", "group", "den:harness:test", "--", "--workers=1"],
                     ["den:harness:test", "MODE=fixture", "--", "--workers=1"]):
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, "unsupported flag"):
                execution.validate_task_selection(args)

    def test_flag_probes_never_become_a_full_suite(self):
        for args in (["test:integration", "--", "--help"], ["check", "--", "-h"],
                     ["test:digest", "--", "--help"], ["den:harness:test", "--", "--version"],
                     ["lint:full", "--", "--help"]):
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, "No verification was queued"):
                execution.validate_task_selection(args)

    def test_targets_that_would_drop_their_arguments_refuse_them(self):
        for args in (["check-fast", "--", "-run", "TestFixture"], ["check", "--", "./internal/api"],
                     ["build", "--", "./..."], ["den:test", "--", "filter"]):
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, "takes no selection arguments"):
                execution.validate_task_selection(args)

    def test_a_declared_go_target_scopes_inside_its_own_packages(self):
        execution.validate_task_selection(["test:integration", "--", "./internal/api/..."])
        execution.validate_task_selection(["test:contract", "--", "-run", "TestFixture"])
        for args in (["test:integration", "--", "./test/security/..."], ["test:oar", "--", "./internal/api"]):
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, "lies outside it"):
                execution.validate_task_selection(args)

    def test_declared_selection_targets_keep_their_grammar(self):
        for target, accepted, refused in (
                ("test:digest", ["./internal/db", "-run", "TestFixture"], ["./internal/missing-fixture"]),
                ("den:test:digest", ["src/shell-contract.test.ts"], ["src/missing-fixture.test.ts"]),
                ("den:harness:test", ["--grep", "fixture"], ["missing-fixture.spec.ts"])):
            with self.subTest(target=target):
                execution.validate_task_selection([target, "--", *accepted])
                with self.assertRaises(ValueError):
                    execution.validate_task_selection([target, "--", *refused])
        for args in (["lint:full", "--", "--timeout=40m"], ["oar:conformance", "--", "--json"],
                     ["den:bundle", "--", "--debug"]):
            with self.subTest(args=args):
                self.assertIsNone(execution.validate_task_selection(args))

    def test_heavy_tasks_queue(self):
        for args in ([], ["check"], ["check-fast"], ["test:digest", "--", "./internal/db"],
                     ["den:test"], ["lint:full"], ["build"], ["perf:bench"],
                     ["--output", "group", "test:runner"], ["--dry=false", "test:full"]):
            with self.subTest(args=args):
                self.assertTrue(execution.scheduled_task(args))

    def test_release_verification_and_packaging_acquire_admission(self):
        for task in ("den:bundle", "den:stage-engine", "bundle:verify", "bundle:smoke",
                     "upgrade:corpus:seed", "upgrade:corpus:prepare", "upgrade:corpus:boot",
                     "upgrade:rehearse", "release:preflight"):
            with self.subTest(task=task):
                self.assertTrue(execution.scheduled_task([task]))
                self.assertTrue(execution.scheduled_task([task, "--", "--debug"]))
                self.assertFalse(execution.scheduled_task(["--dry", task]))
                self.assertFalse(execution.scheduled_task(["--summary", task]))

    def test_local_app_build_does_not_queue(self):
        for args in (["den:app"], ["den:app", "--", "--debug"],
                     ["den:app", "--", "--no-devtools"], ["den:app", "--", "--open"],
                     ["den:app", "--", "--debug", "--open", "--no-devtools"],
                     ["--output", "group", "den:app", "--", "--open"]):
            with self.subTest(args=args):
                self.assertFalse(execution.scheduled_task(args))

    def test_app_exception_keeps_other_checks_queued(self):
        for args in (["den:app", "check"], ["den:app", "check", "--", "--open"],
                     ["den:app", "den:test", "--", "--open"],
                     ["den:bundle", "--", "--open"]):
            with self.subTest(args=args):
                self.assertTrue(execution.scheduled_task(args))

    def test_interactive_harness_only_queues_preparation(self):
        self.assertFalse(execution.scheduled_task(["den:harness"]))
        self.assertFalse(execution.scheduled_task(["--output", "group", "den:harness"]))
        for args in (["den:harness", "--", "--prepare"], ["den:harness:test"],
                     ["den:harness:canary"], ["den:harness:test", "--", "--grep", "fixture"]):
            with self.subTest(args=args):
                self.assertTrue(execution.scheduled_task(args))
        for args in (["den:harness", "check"], ["check", "den:harness"],
                     ["den:harness", "den:app"]):
            with self.subTest(args=args), self.assertRaises(ValueError):
                execution.scheduled_task(args)

    def test_control_cannot_share_a_task_invocation(self):
        with self.assertRaises(ValueError):
            execution.scheduled_task(["test:pause", "check"])

    def test_live_evaluation_does_not_hold_verification_admission(self):
        self.assertFalse(execution.scheduled_task(["eval:tool-usage", "BENCHMARK=run"]))
        self.assertFalse(execution.scheduled_task(["eval:tool-usage", "BENCHMARK=report"]))
        self.assertTrue(execution.scheduled_task(["eval:tool-usage", "BENCHMARK=test"]))
        self.assertTrue(execution.scheduled_task(["eval:tool-usage", "BENCHMARK=prepare"]))
        self.assertTrue(execution.scheduled_task(["eval:tool-usage", "BENCHMARK=smoke"]))
        self.assertTrue(execution.scheduled_task(["eval:tool-usage", "BUILD_ONLY=true"]))
        self.assertTrue(execution.scheduled_task(["build", "eval:tool-usage", "BENCHMARK=run"]))

    def test_task_concurrency_cannot_multiply_the_budget(self):
        self.assertEqual(execution.serial_task_arguments(
            ["--concurrency=8", "--parallel", "test:digest", "--", "-C", "fixture"]),
            ["--concurrency", "1", "--parallel", "test:digest", "--", "-C", "fixture"])

    def test_worker_limits_preserve_smaller_requests_and_other_flags(self):
        env = execution.bounded_environment({"GO_TEST_P": "99", "GOMAXPROCS": "1",
                                             "GOFLAGS": "-tags=integration -p 99"}, 4)
        self.assertEqual(env["GO_TEST_P"], "4")
        self.assertEqual(env["GO_TEST_PARALLEL"], "1")
        self.assertEqual(env["GOMAXPROCS"], "1")
        self.assertEqual(env["PW_VITEST_MAX_WORKERS"], "4")
        self.assertEqual(env["GOFLAGS"], "-tags=integration -p=4")

    def test_go_budget_favors_package_fanout_and_uses_small_scope_capacity(self):
        broad = execution.bounded_environment({}, 6)
        self.assertEqual((broad["GO_TEST_P"], broad["GOMAXPROCS"]), ("6", "1"))
        scoped = execution.bounded_environment({"GO_TEST_P": "1"}, 3)
        self.assertEqual((scoped["GO_TEST_P"], scoped["GOMAXPROCS"]), ("1", "3"))
        explicit = execution.bounded_environment({"GOMAXPROCS": "2"}, 6)
        self.assertEqual((explicit["GO_TEST_P"], explicit["GOMAXPROCS"]), ("3", "2"))

    def test_go_stage_uses_admitted_workers_for_race_default(self):
        cases = (
            (4, 1, True, {}, ("1", "4")),
            (4, 2, True, {}, ("2", "2")),
            (4, 8, True, {}, ("2", "2")),
            (1, 1, True, {}, ("1", "1")),
            (4, 1, True, {"GOMAXPROCS": "2"}, ("1", "2")),
            (4, 1, True, {"GOMAXPROCS": "8"}, ("1", "4")),
            (4, 3, True, {"GO_TEST_P": "1"}, ("1", "2")),
            (4, 2, False, {}, ("2", "2")),
        )
        for workers, count, race, overrides, want in cases:
            with self.subTest(workers=workers, count=count, race=race, overrides=overrides):
                packages = [f"example.com/m/pkg{index}" for index in range(count)]
                stage_env = resources.go_stage_environment(overrides, workers, packages, race)
                env = resources.bounded_environment(stage_env, workers)
                self.assertEqual((env["GO_TEST_P"], env["GOMAXPROCS"]), want)

    def test_race_stage_clamps_to_the_smallest_selected_package_cap(self):
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / "resources.json"
            policy.write_text(json.dumps({"packages": {
                "example.com/m/large": {"rss_mib": 3584, "race_worker_cap": 4},
                "example.com/m/larger": {"rss_mib": 3584, "race_worker_cap": 3},
            }}))
            cases = (
                (12, ["example.com/m/large"], True, {}, ("4", "4")),
                (12, ["example.com/m/large", "example.com/m/larger"], True, {}, ("3", "3")),
                (12, ["example.com/m/large"], True, {"GOMAXPROCS": "2", "GO_TEST_PARALLEL": "10"}, ("2", "4")),
                (2, ["example.com/m/large"], True, {}, ("2", "2")),
                (12, ["example.com/m/large"], False, {"GOMAXPROCS": "8"}, ("8", "12")),
            )
            with patch.object(package_resources, "POLICY", policy):
                for workers, packages, race, overrides, want in cases:
                    with self.subTest(workers=workers, packages=packages, race=race, overrides=overrides):
                        stage_env = resources.go_stage_environment(overrides, workers, packages, race)
                        env = resources.bounded_environment(stage_env, workers)
                        self.assertEqual((env["GOMAXPROCS"], env["GO_TEST_PARALLEL"]), want)

    def test_default_budget_reserves_host_capacity(self):
        for cpus, workers in ((None, 1), (1, 1), (2, 1), (4, 3), (8, 6), (16, 12), (32, 24)):
            with self.subTest(cpus=cpus), patch.object(os, "cpu_count", return_value=cpus), \
                    patch.object(resources, "memory_workers", return_value=64), \
                    patch.dict(os.environ, {"PW_TEST_HOST": "shared"}):
                self.assertEqual(execution.worker_budget({}), workers)
                self.assertEqual(resources.demand({"workers": "shared"}, 64), max(1, workers // 2))

    def test_dedicated_host_uses_every_cpu_for_shared_operations(self):
        for cpus, workers in ((1, 1), (3, 3), (4, 4), (16, 16)):
            with self.subTest(cpus=cpus), patch.object(os, "cpu_count", return_value=cpus), \
                    patch.object(resources, "memory_workers", return_value=64), \
                    patch.dict(os.environ, {"PW_TEST_HOST": "dedicated"}):
                self.assertEqual(execution.worker_budget({}), workers)
                self.assertEqual(resources.demand({"workers": "shared"}, 64), workers)
                self.assertEqual(resources.demand({"workers": 1}, 64), 1)

    def test_configured_capacity_replaces_the_derived_budget(self):
        with patch.object(os, "cpu_count", return_value=16), \
                patch.dict(os.environ, {"PW_TEST_HOST": "shared", "PW_TEST_CAPACITY": "14"}):
            self.assertEqual(execution.worker_budget({}), 14)
            self.assertEqual(resources.demand({"workers": "shared"}, 64), 7)
        for bad in ("0", "-2", "many"):
            with self.subTest(bad=bad), patch.dict(os.environ, {"PW_TEST_CAPACITY": bad}), \
                    self.assertRaises(ValueError):
                execution.worker_budget({})

    def test_memory_bounds_the_budget(self):
        for memory, workers in ((1, 1), (7, 7), (15, 12)):
            with self.subTest(memory=memory), patch.object(os, "cpu_count", return_value=16), \
                    patch.object(resources, "memory_workers", return_value=memory), \
                    patch.dict(os.environ, {"PW_TEST_HOST": "shared"}):
                self.assertEqual(execution.worker_budget({}), workers)

    def test_worker_limits_bound_oversized_requests_across_runners(self):
        names = ("GO_TEST_P", "GO_TEST_PARALLEL", "GOMAXPROCS", "PW_VITEST_MAX_WORKERS",
                 "PW_FUZZ_WORKERS", "CARGO_BUILD_JOBS", "RUST_TEST_THREADS")
        for workers in range(1, 9):
            with self.subTest(workers=workers):
                env = execution.bounded_environment(dict.fromkeys(names, "99"), workers)
                self.assertLessEqual(int(env["GO_TEST_P"]) * int(env["GOMAXPROCS"]), workers)
                self.assertLessEqual(int(env["GO_TEST_P"]) * int(env["GO_TEST_PARALLEL"]), workers)
                for name in names:
                    self.assertLessEqual(int(env[name]), workers)
                reduced = execution.bounded_environment(dict.fromkeys(names, "1"), workers)
                for name in names:
                    self.assertEqual(reduced[name], "1")

    def test_worker_budget_rejects_invalid_values(self):
        with patch.object(os, "cpu_count", return_value=8), patch.dict(os.environ, {"PW_TEST_HOST": "shared"}):
            for value in ("0", "-1", "7", "8", "9", "many"):
                with self.subTest(value=value), self.assertRaises(ValueError):
                    execution.worker_budget({"PW_TEST_WORKERS": value})

    def test_go_arguments_and_replayed_environment_obey_current_budget(self):
        env, args = execution.bounded_go_arguments(
            ["-p", "99", "./internal/db", "-parallel=99", "-run", "TestFixture", "-args", "-parallel=77"],
            {"PW_TEST_WORKERS": "1", "GO_TEST_P": "99", "GOMAXPROCS": "99"})
        self.assertEqual(env["GOMAXPROCS"], "1")
        self.assertEqual(args, ["-p=1", "./internal/db", "-parallel=1", "-run", "TestFixture", "-args", "-parallel=77"])

    def test_go_arguments_preserve_lower_concurrency(self):
        _, args = execution.bounded_go_arguments(["-p=1", "-test.parallel", "8"], {"PW_TEST_WORKERS": "1"})
        self.assertEqual(args, ["-p=1", "-test.parallel=1"])

    def test_selection_patterns_are_not_worker_flags(self):
        args = ["-run", "-parallel", "-bench", "-p", "-skip", "-args"]
        _, bounded = execution.bounded_go_arguments(args, {"PW_TEST_WORKERS": "1"})
        self.assertEqual(bounded, args)


class ExecutionLifecycleTests(unittest.TestCase):
    @unittest.skipIf(os.name == "nt", "requires POSIX file descriptions")
    def test_exclusive_cleanup_preserves_an_inherited_lease(self):
        retained = None
        try:
            with execution.Lease(self.queue, "inherited fixture", 1) as lease:
                lease.entry["state"] = "running"
                lease.write()
                retained = os.dup(lease.file.fileno())
            self.assertTrue(lease.path.exists())
            self.assertEqual(len(self.queue.status()["runs"]), 1)
        finally:
            if retained is not None:
                os.close(retained)
        self.assertEqual(self.queue.status()["runs"], [])
        self.assertFalse(lease.path.exists())

    def test_wait_notices_do_not_repeat_and_health_sampling_continues(self):
        self.queue.pause("fixture")
        with execution.Lease(self.queue, "fixture", 1, {"kind": "invocation"}) as lease, \
                execution.Reservation(self.queue, execution.lock_file, lease.entry["ticket"], "fixture",
                                      execution.EXCLUSIVE, 1, execution.order_of(lease.entry)) as reservation:
            sleeps = 0

            def advance(_seconds):
                nonlocal sleeps
                sleeps += 1
                if sleeps == 3:
                    self.queue.resume()

            with patch.object(execution.time, "sleep", side_effect=advance), \
                    patch.object(execution.time, "monotonic", side_effect=[100, 100, 131, 131, 162, 162]), \
                    patch.object(execution, "report") as report, patch("builtins.print") as output:
                lease.acquire(reservation)
            self.assertEqual(lease.entry["state"], "running")
            self.assertEqual(reservation.entry["state"], "running")
            self.assertEqual(report.call_count, 3)
            self.assertEqual(output.call_count, 2)
        self.assertEqual(self.queue.status()["runs"], [])

    def test_admission_granted_after_its_requesters_were_answered_is_declined(self):
        interest = iter([True, False])
        with execution.Reservation(self.queue, execution.lock_file, "fixture", "fixture",
                                   {"locks": ["rust"], "workers": 1}, 1) as reservation:
            self.assertFalse(reservation.acquire(lambda: next(interest)))

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.queue = execution.Queue(self.root / "queue", self.root / "user-cache/paintedwolf/verification")
        self.host_temp = self.root / "host-temp"
        self.host_temp.mkdir()
        self.env = {**os.environ, "PW_TEST_EXECUTION_ROOT": str(self.queue.root), "PW_TEST_WORKERS": "1",
                    "GOCACHE": str(self.root / "go-cache"), "XDG_CACHE_HOME": str(self.root / "user-cache"),
                    "TMPDIR": str(self.host_temp), "PW_HOST_TMPDIR": str(self.host_temp)}
        self.env.pop("PW_TEST_EXECUTION_TICKET", None)

    def start(self, name, body, env=None):
        process = subprocess.Popen([sys.executable, str(SCRIPT), "run", "--name", name,
                                    "--", sys.executable, "-c", body], env=self.env if env is None else env,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(support.reap_process, process)
        return process

    def await_state(self, predicate, *, processes=()):
        support.await_state(self, predicate, processes=processes, describe=lambda: json.dumps(self.queue.status()))

    @unittest.skipIf(os.name == "nt", "harness reservations use POSIX descriptor inheritance")
    def test_harness_child_retains_reservation_after_supervisor_crash(self):
        import fcntl
        marker = self.root / "harness-child"
        runner = self.root / "runner.sh"
        runner.write_text('exec "$TEST_PYTHON" "$TEST_CHILD"\n')
        script = self.root / "child.py"
        script.write_text('''import os, time
from pathlib import Path
os.fstat(int(os.environ['PW_TEST_RESOURCE_FD']))
Path(os.environ['TEST_MARKER']).write_text(str(os.getpid()))
while True: time.sleep(.1)
''')
        lease = self.root / "reservation"
        child_pid = None
        with lease.open("w+") as held:
            execution.lock_file(held)
            descriptor = fcntl.fcntl(held.fileno(), fcntl.F_DUPFD, 201)
        env = {**self.env, "PW_TEST_RESOURCE_FD": str(descriptor), "TEST_PYTHON": sys.executable,
               "TEST_CHILD": str(script), "TEST_MARKER": str(marker),
               "LYCAON_E2E_STATE_DIR": str(self.root / "state"), "LYCAON_HARNESS_TIMEOUT_SECONDS": "15"}
        supervisor = subprocess.Popen([sys.executable, str(SCRIPT.parent / "harness/supervise.py"), str(runner)],
                                      env=env, pass_fds=(descriptor,), stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        os.close(descriptor)
        try:
            self.await_state(marker.exists, processes=(supervisor,))
            child_pid = int(marker.read_text())
            supervisor.kill()
            supervisor.wait()
            with lease.open("r+") as probe:
                with self.assertRaises(BlockingIOError):
                    execution.lock_file(probe, blocking=False)
        finally:
            if child_pid is not None:
                try:
                    os.kill(child_pid, signal.SIGTERM)
                except ProcessLookupError:
                    pass
            support.reap_process(supervisor)
        def released():
            with lease.open("r+") as probe:
                try:
                    execution.lock_file(probe, blocking=False)
                    return True
                except BlockingIOError:
                    return False
        self.await_state(released)

    def test_only_a_passing_whole_target_invocation_records_its_duration(self):
        task = self.root / "task.py"
        task.write_text("import os, sys\n"
                        "if '--dry' in sys.argv: print(' '.join(sys.argv)); sys.exit(0)\n"
                        "sys.exit(int(os.environ['FIXTURE_STATUS']))\n")
        for arguments, status in ((["build:lycaon-dev"], 1), (["lint:fast", "--", "--fix"], 0),
                                  (["build:lycaon-dev"], 0)):
            with self.subTest(arguments=arguments, status=status):
                result = subprocess.run(
                    [sys.executable, str(SCRIPT), "task", "--", sys.executable, str(task), *arguments],
                    env={**self.env, "FIXTURE_STATUS": str(status)}, capture_output=True, text=True)
                self.assertEqual(result.returncode, status, result.stderr)
        recorded = history.read_history(self.queue)
        self.assertEqual(list(recorded), ["build:lycaon-dev"])
        self.assertEqual(len(history.samples(recorded, "build:lycaon-dev")), 1)

    def test_app_build_runs_while_queue_is_paused(self):
        self.queue.pause("fixture pause")
        task = self.root / "task.py"
        task.write_text("import sys\nprint(repr(sys.argv[1:]))\n")
        for arguments in (["den:app"], ["den:app", "--", "--debug", "--open"]):
            with self.subTest(arguments=arguments):
                result = subprocess.run(
                    [sys.executable, str(SCRIPT), "task", "--", sys.executable, str(task), *arguments],
                    env=self.env, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), repr(arguments))
        status = self.queue.status()
        self.assertEqual(status["paused"]["reason"], "fixture pause")
        self.assertEqual(status["runs"], [])

    def harness_fixture(self):
        scripts = self.root / "scripts"
        (scripts / "harness").mkdir(parents=True)
        (scripts / "e2e").mkdir()
        for name in ("den-harness.sh", "harness/lib.sh"):
            shutil.copy2(SCRIPT.parent / name, scripts / name)
        (scripts / "e2e/env.sh").write_text(":\n")
        with (scripts / "harness/lib.sh").open("a") as lib:
            lib.write('\n_harness_seed_project() { :; }\nharness_banner() { :; }\n')
        (scripts / "e2e-sidecar-build.sh").write_text(
            'set -eu\n"$TEST_PYTHON" "$TEST_EXECUTION" holding\n'
            'echo built > "$TEST_ROOT/built"\nexit "${TEST_BUILD_STATUS:-0}"\n')
        (scripts / "e2e-sidecar-bg.sh").write_text(
            'set -eu\n[[ "$1" == "--reuse-built" ]]\n[[ -f "$TEST_ROOT/built" ]]\n'
            'if "$TEST_PYTHON" "$TEST_EXECUTION" holding; then exit 92; fi\n')
        (scripts / "e2e-vite.sh").write_text(
            'echo ready > "$TEST_ROOT/ready"\n'
            'while [[ ! -f "$TEST_ROOT/finish" ]]; do sleep 0.05; done\n')
        task = self.root / "fixture-task"
        task.write_text('#!/usr/bin/env bash\nset -eu\nshift 2\n'
                        'if [[ "${1:-}" == "--dry" ]]; then echo "task: [den:harness] fixture $*" >&2; exit 0; fi\n'
                        'if [[ "${1:-}" == "--force" ]]; then shift; fi\n'
                        'if [[ "${1:-}" == "--concurrency" ]]; then shift 2; fi\n'
                        '[[ "$1" == "den:harness" ]]\nshift\n'
                        'if [[ "${1:-}" == "--" ]]; then shift; else set -- --supervised; fi\n'
                        'exec bash "$TEST_ROOT/scripts/den-harness.sh" "$@"\n')
        task.chmod(0o700)
        wrapper = self.root / "task"
        wrapper.write_text('#!/usr/bin/env bash\nexec "$TEST_PYTHON" "$TEST_HARNESS_TASK" task -- '
                           '"$TEST_TASK" "$TEST_ROOT" "$@"\n')
        wrapper.chmod(0o700)
        self.env.update(TEST_PYTHON=sys.executable, TEST_EXECUTION=str(SCRIPT),
                        TEST_HARNESS_TASK=str(Path(__file__).with_name("harness_task_fixture.py")),
                        TEST_TASK=str(task), TEST_ROOT=str(self.root),
                        LYCAON_E2E_STATE_DIR=str(self.root / "state"),
                        LYCAON_E2E_ADDR="127.0.0.1:1", LYCAON_E2E_VITE_PORT="2",
                        LYCAON_E2E_API_URL="http://127.0.0.1:1", LYCAON_E2E_TOKEN="fixture",
                        LYCAON_LLM_MOCK="1", LYCAON_LLM_MANUAL="0", LYCAON_HARNESS_REAL="0",
                        LYCAON_HARNESS_MODEL="", TMPDIR=str(self.root))
        finish = self.root / "finish"
        process = subprocess.Popen([str(wrapper), "den:harness"], env=self.env,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                   start_new_session=True)
        def cleanup():
            finish.touch()
            support.reap_process(process, process_group=True)
        self.addCleanup(cleanup)
        return process

    def test_harness_preparation_waits_then_releases_queue_before_interaction(self):
        self.queue.pause("fixture preparation pause")
        harness = self.harness_fixture()
        self.await_state(lambda: len(self.queue.status()["runs"]) == 1, processes=(harness,))
        self.assertFalse((self.root / "built").exists())
        self.assertFalse((self.root / "ready").exists())
        self.queue.resume()
        self.await_state((self.root / "ready").exists, processes=(harness,))
        self.assertEqual(self.queue.status()["runs"], [])
        following = self.start("following", "print('verified')")
        _, err = following.communicate()
        self.assertEqual(following.returncode, 0, err)
        self.queue.pause("fixture interaction pause")
        self.assertIsNone(harness.poll())
        (self.root / "finish").touch()
        _, err = harness.communicate()
        self.assertEqual(harness.returncode, 0, err)

    def test_failed_harness_preparation_does_not_start_interaction(self):
        self.env["TEST_BUILD_STATUS"] = "7"
        harness = self.harness_fixture()
        _, err = harness.communicate()
        self.assertEqual(harness.returncode, 7, err)
        self.assertFalse((self.root / "ready").exists())
        self.assertEqual(self.queue.status()["runs"], [])

    def test_pause_survives_queue_recreation_and_resume_releases_work(self):
        self.queue.pause("fixture pause")
        process = self.start("paused", "print('ran')")
        self.await_state(lambda: len(self.queue.status()["runs"]) == 1, processes=(process,))
        self.assertIsNone(process.poll())
        other = execution.Queue(self.queue.root, self.queue.history)
        self.assertEqual(other.status()["paused"]["reason"], "fixture pause")
        other.resume()
        out, err = process.communicate()
        self.assertEqual(process.returncode, 0, err)
        self.assertEqual(out.strip(), "ran")

    def test_waiters_run_in_fifo_order(self):
        self.queue.pause("queue fixture")
        result = self.root / "order"
        processes = []
        for index in range(3):
            processes.append(self.start(str(index),
                f"from pathlib import Path; p=Path({str(result)!r}); p.open('a').write('{index}\\n')"))
            self.await_state(lambda: len(self.queue.status()["runs"]) == index + 1, processes=processes)
        self.queue.resume()
        for process in processes:
            _, err = process.communicate()
            self.assertEqual(process.returncode, 0, err)
        self.assertEqual(result.read_text(), "0\n1\n2\n")

    def test_cancelled_waiter_does_not_block_following_work(self):
        self.queue.pause("cancel fixture")
        process = self.start("cancel", "raise AssertionError('must not run')")
        self.await_state(lambda: len(self.queue.status()["runs"]) == 1, processes=(process,))
        process.terminate()
        process.communicate()
        self.assertEqual(self.queue.status()["runs"], [])
        self.queue.resume()
        following = self.start("following", "print('ok')")
        out, err = following.communicate()
        self.assertEqual(following.returncode, 0, err)
        self.assertEqual(out.strip(), "ok")

    def test_active_run_excludes_another_run(self):
        ready = self.root / "ready"
        release = self.root / "release"
        first = self.start("first", f"import time; from pathlib import Path; Path({str(ready)!r}).touch()\n"
                           f"while not Path({str(release)!r}).exists(): time.sleep(.01)")
        second = None
        try:
            self.await_state(ready.exists, processes=(first,))
            second = self.start("second", "print('second')")
            self.await_state(lambda: len(self.queue.status()["runs"]) == 2, processes=(first, second))
            self.assertEqual([entry["state"] for entry in self.queue.status()["runs"]], ["running", "queued"])
            release.touch()
            _, first_err = first.communicate()
            self.assertEqual(first.returncode, 0, first_err)
            out, err = second.communicate()
            self.assertEqual(second.returncode, 0, err)
            self.assertEqual(out.strip(), "second")
        finally:
            release.touch()
            for process in (first, second):
                if process is not None:
                    support.reap_process(process)

    def test_lifecycle_wait_surfaces_early_child_exit_and_recovers_remaining_children(self):
        ready = self.root / "ready"
        release = self.root / "release"
        first = self.start("first", f"import time; from pathlib import Path; Path({str(ready)!r}).touch()\n"
                           f"while not Path({str(release)!r}).exists(): time.sleep(.01)")
        second = None
        try:
            self.await_state(ready.exists, processes=(first,))
            second = self.start("second", "print('second')", env={**self.env, "PW_TEST_WORKERS": "0"})
            with self.assertRaises(AssertionError) as raised:
                self.await_state(lambda: len(self.queue.status()["runs"]) == 2, processes=(first, second))
        finally:
            release.touch()
            for process in (first, second):
                if process is not None:
                    support.reap_process(process)
        message = str(raised.exception)
        self.assertIn("status 2", message)
        self.assertIn("PW_TEST_WORKERS", message)
        self.assertIn(first.poll(), (0, 130))
        self.assertEqual(second.poll(), 2)
        self.assertEqual(self.queue.status()["runs"], [])

    @unittest.skipIf(os.name == "nt", "requires POSIX non-blocking pipe drain")
    def test_lifecycle_wait_reports_early_exit_without_blocking_on_descendant_pipes(self):
        ctrl_r, ctrl_w = os.pipe()
        done_r, done_w = os.pipe()
        descendant = (f"import os\n"
                      f"os.write({done_w}, f'{{os.getpid()}}\\n'.encode())\n"
                      f"os.read({ctrl_r}, 1)\n")
        supervisor = None
        descendant_pid = None
        descendant_exited = False
        try:
            supervisor = subprocess.Popen(
                [sys.executable, "-c",
                 "import subprocess, sys\n"
                 f"subprocess.Popen([sys.executable, '-c', {descendant!r}], "
                 f"pass_fds=({ctrl_r}, {done_w}), start_new_session=True)\n"
                 "print('supervisor early failure', file=sys.stderr, flush=True)\n"
                 "raise SystemExit(2)"],
                pass_fds=(ctrl_r, done_w), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            os.close(ctrl_r)
            ctrl_r = None
            os.close(done_w)
            done_w = None
            # Wait for the descendant to announce its PID while still holding inherited pipes open.
            pid_bytes = bytearray()
            deadline = time.monotonic() + 5
            while b"\n" not in pid_bytes and time.monotonic() < deadline:
                ready, _, _ = select.select([done_r], [], [], max(0.0, deadline - time.monotonic()))
                if not ready:
                    break
                chunk = os.read(done_r, 64)
                if not chunk:
                    break
                pid_bytes.extend(chunk)
            self.assertTrue(pid_bytes.strip(), "descendant did not report its PID")
            descendant_pid = int(pid_bytes.decode().strip())
            with self.assertRaises(AssertionError) as raised:
                self.await_state(lambda: False, processes=(supervisor,))
        finally:
            for fd in (ctrl_r, done_w, ctrl_w):
                if fd is not None:
                    os.close(fd)
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                ready, _, _ = select.select([done_r], [], [], max(0.0, deadline - time.monotonic()))
                if not ready:
                    break
                if not os.read(done_r, 64):
                    descendant_exited = True
                    break
            if not descendant_exited and descendant_pid is not None:
                try:
                    os.kill(descendant_pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                while os.read(done_r, 64):
                    pass
                descendant_exited = True
            os.close(done_r)
            if supervisor is not None:
                support.reap_process(supervisor)
        message = str(raised.exception)
        self.assertIn("status 2", message)
        self.assertIn("supervisor early failure", message)
        self.assertEqual(supervisor.poll(), 2)
        self.assertTrue(descendant_exited)

        def descendant_gone():
            try:
                os.kill(descendant_pid, 0)
            except ProcessLookupError:
                return True
            return False

        self.await_state(descendant_gone)
        read_fd, write_fd = os.pipe()
        try:
            os.write(write_fd, b"x" * 1024)
            with os.fdopen(read_fd, "rb") as stream:
                read_fd = None
                self.assertEqual(len(support._drain_stream(stream, grace=0.02, max_bytes=64)), 64)
        finally:
            if read_fd is not None:
                os.close(read_fd)
            os.close(write_fd)

    def test_nested_run_reuses_admission(self):
        command = [sys.executable, str(SCRIPT), "run", "--name", "nested", "--", sys.executable, "-c", "print('nested')"]
        process = self.start("outer", f"import subprocess; subprocess.run({command!r}, check=True)")
        out, err = process.communicate()
        self.assertEqual(process.returncode, 0, err)
        self.assertEqual(out.strip(), "nested")
        self.assertEqual(err.count("admitted"), 1)

    @unittest.skipIf(os.name == "nt", "requires inherited POSIX file locks")
    def test_child_keeps_admission_after_supervisor_is_killed(self):
        ready = self.root / "ready"
        release = self.root / "release"
        first = self.start("interrupted supervisor",
            f"import time; from pathlib import Path; Path({str(ready)!r}).touch()\n"
            f"while not Path({str(release)!r}).exists(): time.sleep(.01)")
        second = None
        try:
            self.await_state(ready.exists, processes=(first,))
            first.kill()
            first.wait()
            from verification_batch import status_details
            status = status_details(self.queue)
            orphan = next(entry for entry in status["runs"] if entry["name"] == "interrupted supervisor")
            self.assertEqual(orphan["health"]["state"], "supervision_lost")
            self.assertEqual(orphan["health"]["action"], "none")
            second = self.start("following", "print('following')")
            self.await_state(lambda: len(self.queue.status()["runs"]) == 2, processes=(second,))
            self.assertIsNone(second.poll())
            release.touch()
            support.reap_process(first)
            out, err = second.communicate()
            self.assertEqual(second.returncode, 0, err)
            self.assertEqual(out.strip(), "following")
        finally:
            release.touch()
            for process in (first, second):
                if process is not None:
                    support.reap_process(process)

    def test_unlocked_abandoned_lease_is_collected(self):
        (self.queue.root / "abandoned.lease").write_text("interrupted write")
        self.assertEqual(self.queue.status()["runs"], [])

    @unittest.skipIf(os.name == "nt", "run temp uses POSIX leases")
    def test_a_run_builds_in_leased_temp_that_leaves_with_it(self):
        body = ("import json, os, tempfile\nfrom pathlib import Path\n"
                "Path(tempfile.gettempdir(), 'go-build1', 'b001').mkdir(parents=True)\n"
                "print(json.dumps({key: os.environ[key] for key in ('TMPDIR', 'GOTMPDIR', 'PW_HOST_TMPDIR')}))")
        process = self.start("temp", body)
        out, err = process.communicate()
        self.assertEqual(process.returncode, 0, err)
        seen = json.loads(out)
        run = Path(seen["TMPDIR"]).parent
        self.assertEqual(run.parent.resolve(), run_lease.RUN_ROOT.resolve())
        self.assertEqual(seen["GOTMPDIR"], seen["TMPDIR"])
        self.assertEqual(seen["PW_HOST_TMPDIR"], str(self.host_temp))
        self.assertFalse(run.exists())
        self.assertEqual(list(self.host_temp.iterdir()), [])

    def test_child_failure_releases_admission_and_preserves_exit_code(self):
        process = self.start("failure", "raise SystemExit(7)")
        process.communicate()
        self.assertEqual(process.returncode, 7)
        self.assertEqual(self.queue.status()["runs"], [])

    @unittest.skipIf(os.name == "nt", "requires POSIX signal handlers")
    def test_cancelling_active_run_terminates_its_child(self):
        ready = self.root / "ready"
        stopped = self.root / "stopped"
        process = self.start("cancel active",
            "import signal, time; from pathlib import Path\n"
            f"def stop(*_): Path({str(stopped)!r}).touch(); raise SystemExit(0)\n"
            "signal.signal(signal.SIGTERM, stop)\n"
            f"Path({str(ready)!r}).touch()\n"
            "while True: time.sleep(.01)")
        self.await_state(ready.exists, processes=(process,))
        process.terminate()
        process.communicate()
        self.assertEqual(process.returncode, 130)
        self.assertTrue(stopped.exists())
        self.assertEqual(self.queue.status()["runs"], [])

    def test_environment_token_alone_cannot_reuse_admission(self):
        with execution.Lease(self.queue, "fixture", 1) as lease:
            lease.entry.update(state="running", pid=987654321)
            lease.write()
            with patch.dict(os.environ, {"PW_TEST_EXECUTION_TICKET": lease.entry["ticket"]}):
                self.assertFalse(self.queue.inherited())


if __name__ == "__main__":
    unittest.main()
