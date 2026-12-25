"""Stage and phase grant boundaries: flexible full lint, serial preparation, handoff, and coexistence."""

import ast
import copy
import json
import os
from pathlib import Path
import shlex
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import Mock, patch

from ci_policy import lint_scope
import verification_batch as batch
from verification_execute import Executor
from verification_lifecycle.admission import decide_operation, decide_request, serial_phase_admission
from verification_lifecycle.grants import phase_spec, useful_width
import verification_plan as plan
import verification_resources as resources
from verification_tests.scheduler.test_terminal_settlement_execution import TerminalFixture
from verification_tests.support import execution


class LintFullFlexibleGrantTests(unittest.TestCase):
    def test_catalog_declares_lint_full_floor_two_and_rejects_invalid_floors(self):
        catalog = plan.catalog()
        lint_spec = catalog["resources"]["lint:full"]
        self.assertEqual(lint_spec, {"locks": ["lint"], "workers": "shared", "floor": 2})

        base = json.loads(plan.CATALOG.read_text())
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "verification-plan.json"

            def load(mutated):
                path.write_text(json.dumps(mutated))
                with patch.object(plan, "CATALOG", path):
                    return plan.catalog()

            for invalid in (0, -2, True, 2.0, "2", None):
                mutated = copy.deepcopy(base)
                mutated["resources"]["lint:full"]["floor"] = invalid
                with self.subTest(floor=invalid), self.assertRaises(ValueError):
                    load(mutated)

    def test_lint_full_admits_down_to_floor_retaining_exclusive_lint_lock_and_fixed_overrides(self):
        catalog = plan.catalog()
        stage = {"kind": "task", "name": "lint:full", "arguments": ["lint:full"]}
        with patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=False):
            spec = resources.stage_profile(None, stage, catalog, 12, {})
            self.assertEqual(spec["floor"], 2)
            self.assertEqual(spec["locks"], ["lint"])

            # Fixed flags and dedicated hosts strip the floor to keep explicit widths.
            for flags in ("-p=4", "-cpu=2", "-race", "-parallel=3"):
                with self.subTest(goflags=flags):
                    fixed = resources.stage_profile(None, stage, catalog, 12, {"GOFLAGS": flags})
                    self.assertNotIn("floor", fixed)

            # 9 workers held -> 3 free: lint:full admits at 3 workers, clearing stale estimate.
            busy = [{"ticket": "busy-1", "name": "test:short", "state": "running", "order": 1,
                     "locks": ["go"], "shared_locks": ["go"], "workers": 9}]
            lint_cand = {"ticket": "lint-1", "name": "lint:full", "state": "queued", "order": 2,
                         "locks": ["lint"], "shared_locks": [], "workers": 6, "floor": 2, "estimate": 600.0}
            decision = decide_operation(lint_cand, busy, capacity_limit=12)
            self.assertEqual(decision["admission_state"], "admissible")
            self.assertEqual(decision["planned_grant"], 3)

            # Once lint:full is running at 3, a second lint:full is blocked by the exclusive lint lock.
            running_lint = {**lint_cand, "state": "running", "workers": 3, "estimate": None}
            second_lint = {**lint_cand, "ticket": "lint-2", "order": 3}
            second_dec = decide_operation(second_lint, [running_lint], capacity_limit=12)
            self.assertEqual(second_dec["admission_state"], "blocked")
            self.assertEqual(second_dec["first_blocker"]["kind"], "lock")
            self.assertEqual(second_dec["first_blocker"]["relevant_lock"], "lint")

            # 11 workers held -> 1 free: below floor 2, so lint:full waits on capacity.
            busy11 = [{**busy[0], "workers": 11}]
            blocked_dec = decide_operation(lint_cand, busy11, capacity_limit=12)
            self.assertEqual(blocked_dec["admission_state"], "blocked")
            self.assertEqual(blocked_dec["first_blocker"]["kind"], "capacity")

        with patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=True):
            dedicated = resources.stage_profile(None, stage, catalog, 12, {})
            self.assertNotIn("floor", dedicated)

    def test_lint_scope_passes_actual_grant_and_rejects_unsafe_overrides(self):
        for workers, expected_conc in [(2, 1), (3, 1), (5, 1), (6, 2), (8, 7)]:
            env = resources.bounded_environment({}, workers)
            with self.subTest(workers=workers), patch.dict(os.environ, env, clear=False), \
                    patch.object(lint_scope.subprocess, "call", return_value=0) as call_mock:
                self.assertEqual(lint_scope.main(["full", "/bin/golangci-lint"]), 0)
                argv = call_mock.call_args.args[0]
                child_env = call_mock.call_args.kwargs["env"]
                self.assertEqual(argv, ["/bin/golangci-lint", "run", f"--concurrency={expected_conc}", "./..."])
                self.assertEqual(child_env["PW_TEST_WORKERS"], str(workers))
                self.assertIn(f"-p={workers}", shlex.split(child_env["GOFLAGS"]))
                self.assertEqual(child_env["GOMAXPROCS"], "1")

        # Unsafe concurrency override exceeding granted workers is rejected.
        with patch.dict(os.environ, {"PW_TEST_WORKERS": "2"}, clear=False):
            with self.assertRaises(ValueError):
                lint_scope.commands("full", "/bin/golangci-lint", ["--concurrency=3"])
            with self.assertRaises(ValueError):
                lint_scope.commands("full", "/bin/golangci-lint", ["-j", "-1"])

        # Non-positive or non-integer PW_TEST_WORKERS is rejected.
        for bad_workers in ("0", "-2", "invalid"):
            with self.subTest(bad_workers=bad_workers), \
                    patch.dict(os.environ, {"PW_TEST_WORKERS": bad_workers}, clear=False):
                with self.assertRaises(ValueError):
                    lint_scope.commands("full", "/bin/golangci-lint", [])
        with self.assertRaises(ValueError):
            lint_scope.analysis_width(0)


class PhaseWidthAndSpecTests(unittest.TestCase):
    def test_useful_width_covers_serial_single_package_odd_groups_and_skew(self):
        # Serial preparation/finalization and empty package lists use one worker.
        self.assertEqual(useful_width(12, ["a", "b"], {"GO_TEST_P": "2", "GOMAXPROCS": "6"}, {}, serial=True), 1)
        self.assertEqual(useful_width(12, [], {"GO_TEST_P": "1", "GOMAXPROCS": "12"}, {}), 1)

        # Single package can run parallel tests up to its real bounded width.
        env_single = resources.bounded_environment(resources.go_stage_environment({}, 6, ["pkg"], False), 6)
        self.assertEqual(useful_width(6, ["pkg"], env_single, {}), 6)

        # Explicit GOMAXPROCS bounds a single package's useful width, while parallel floor is preserved by phase_spec.
        env_narrow = resources.bounded_environment(
            resources.go_stage_environment({"GOMAXPROCS": "1"}, 6, ["pkg"], False), 6)
        self.assertEqual(useful_width(6, ["pkg"], env_narrow, {}), 1)
        go_spec = plan.catalog()["resources"]["go"]
        self.assertEqual(phase_spec(go_spec, 6, packages=["pkg"], bounds=env_narrow)["workers"], 2)
        self.assertEqual(phase_spec(go_spec, 1, packages=["pkg"], bounds=env_narrow)["workers"], 1)

        # Odd capacity with 2 packages releases rounding slack unless measured skew exists.
        env_odd = resources.bounded_environment(resources.go_stage_environment({}, 5, ["a", "b"], False), 5)
        self.assertEqual(useful_width(5, ["a", "b"], env_odd, {}), 4)
        self.assertEqual(useful_width(5, ["a", "b"], env_odd, {"a": 100.0, "b": 1.0}), 5)

        # Serial phase spec preserves locks/shared_locks and sets workers=1 without a floor.
        serial = serial_phase_admission(go_spec)
        self.assertEqual(serial, {"locks": ["go"], "shared_locks": ["go"], "workers": 1})

        # Bundled and ThinMint profiles remain fixed without floors.
        self.assertNotIn("floor", plan.catalog()["resources"]["go:bundled"])
        self.assertEqual(plan.catalog()["resources"]["thinmint"]["workers"], "quarter")
        self.assertNotIn("floor", plan.catalog()["resources"]["thinmint"])


class StageBoundaryExecutionTests(TerminalFixture):
    def _make_executor(self, *, name="test:digest", workers=6, stages=None):
        batch_dir = self.root / "batch"
        batch_dir.mkdir(exist_ok=True)
        batch_ticket = "00000000000000000010-batch"
        lease_path = self.queue.root / f"{batch_ticket}.lease"
        lease_path.write_text(json.dumps({
            "ticket": batch_ticket, "kind": "batch", "state": "running", "pid": os.getpid(),
        }))
        req_ticket = "00000000000000000010-req"
        req_lease = self.queue.root / f"{req_ticket}.lease"
        req_lease.write_text(json.dumps({
            "ticket": req_ticket, "kind": "request", "state": "queued", "pid": os.getpid(),
        }))
        plan_doc = {
            "batch": {"ticket": batch_ticket, "workers": workers, "source": str(self.root), "members": [req_ticket]},
            "requests": [{"ticket": req_ticket, "queued_at": 1.0, "compatibility": "c",
                          "source": str(self.root), "plan": {"names": [name], "stages": stages or []}}],
        }
        (batch_dir / "plan.json").write_text(json.dumps(plan_doc))
        return batch_dir, lease_path, req_lease, plan_doc

    def test_serial_package_discovery_uses_one_worker_and_releases_before_parallel_stage(self):
        batch_dir, lease_path, req_lease, plan_doc = self._make_executor(workers=6)
        req_ticket = plan_doc["requests"][0]["ticket"]
        observed = {}
        probe_script = self.root / "probe_go_list.py"
        probe_script.write_text(
            "import json, os, sys\n"
            "out = sys.argv[1]\n"
            "with open(out, 'w') as fh:\n"
            "    json.dump({'PW_TEST_WORKERS': os.environ.get('PW_TEST_WORKERS'),\n"
            "               'GOFLAGS': os.environ.get('GOFLAGS'),\n"
            "               'GOMAXPROCS': os.environ.get('GOMAXPROCS'),\n"
            "               'GIT_CONFIG_COUNT': os.environ.get('GIT_CONFIG_COUNT')}, fh)\n"
            "print(json.dumps({'ImportPath': 'github.com/lycaon/lycaon/internal/demo'}))\n",
            encoding="utf-8",
        )
        probe_out = self.root / "probe-env.json"
        (self.root / "lycaon").mkdir(exist_ok=True)
        stage = {"kind": "go", "name": "test:digest", "options": [], "flags": [],
                 "packages": ["./internal/demo"], "exclude": "", "bundled": False}

        with lease_path.open("r+") as b_lease, req_lease.open("r+") as r_lease, \
                patch("verification_resources.capacity", return_value=6), \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}), \
                patch("verification_execute.list_arguments", return_value=[sys.executable, str(probe_script), str(probe_out)]):
            execution.lock_file(b_lease)
            execution.lock_file(r_lease)
            # Occupy 5 of 6 workers so only 1 worker is free (below Go's floor of 2).
            with resources.Reservation(self.queue, self.queue.lock_file, "other-batch", "busy",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 5}, 6) as busy:
                self.assertTrue(busy.try_acquire())
                executor = Executor(self.queue, batch_dir, (b_lease.fileno(),))
                prev_cwd = os.getcwd()
                os.chdir(self.root)
                try:
                    pkgs = executor.packages(stage, req_ticket)
                finally:
                    os.chdir(prev_cwd)
                self.assertEqual(pkgs, ["github.com/lycaon/lycaon/internal/demo"])
                observed = json.loads(probe_out.read_text(encoding="utf-8"))
                self.assertEqual(observed["PW_TEST_WORKERS"], "1")
                self.assertIn("-p=1", shlex.split(observed["GOFLAGS"]))
                self.assertEqual(observed["GOMAXPROCS"], "1")
                self.assertGreaterEqual(int(observed["GIT_CONFIG_COUNT"] or "0"), 4)

                # Serial reservation is completely released before parallel stage acquisition.
                live_ops = resources.entries(self.queue, self.queue.lock_file)
                self.assertEqual([op["name"] for op in live_ops], ["busy"])

                # Parallel stage (floor 2) cannot bypass an older waiter when reacquiring.
                with resources.Reservation(self.queue, self.queue.lock_file, "older-batch", "older",
                                           {"locks": ["go"], "shared_locks": ["go"], "workers": 4}, 6,
                                           order=1) as older, \
                        resources.Reservation(self.queue, self.queue.lock_file, plan_doc["batch"]["ticket"],
                                              "test:digest", plan.catalog()["resources"]["go"], 6,
                                              order=plan_doc["requests"][0]["queued_at"] * 1e9, flexible=True) as parallel:
                    self.assertFalse(older.try_acquire())
                    self.assertFalse(parallel.try_acquire())
                # Once busy exits, older waiter still gets priority over later parallel stage.
            with resources.Reservation(self.queue, self.queue.lock_file, "older-batch", "older",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 4}, 6,
                                       order=1) as older, \
                    resources.Reservation(self.queue, self.queue.lock_file, plan_doc["batch"]["ticket"],
                                          "test:digest", plan.catalog()["resources"]["go"], 6,
                                          order=10**18, flexible=True) as parallel:
                self.assertTrue(older.try_acquire())
                self.assertTrue(parallel.try_acquire())
                self.assertEqual(parallel.entry["workers"], 2)

    def test_failed_spawn_leaves_no_orphan_grant_or_duplicate_stage(self):
        batch_dir, lease_path, req_lease, plan_doc = self._make_executor(name="lint:full", workers=6)
        req_ticket = plan_doc["requests"][0]["ticket"]
        stage = {"kind": "task", "name": "lint:full", "arguments": ["lint:full"]}
        log = batch_dir / "stage-001.log"

        with lease_path.open("r+") as b_lease, req_lease.open("r+") as r_lease, \
                patch("verification_resources.capacity", return_value=6), \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}):
            execution.lock_file(b_lease)
            execution.lock_file(r_lease)
            executor = Executor(self.queue, batch_dir, (b_lease.fileno(),))
            res = resources.Reservation(self.queue, self.queue.lock_file, plan_doc["batch"]["ticket"],
                                        "lint:full", plan.catalog()["resources"]["lint:full"], 6, flexible=True)
            res.__enter__()
            code = executor.run_command(["/nonexistent-binary-for-spawn-test"], log, [req_ticket], reservation=res)
            self.assertEqual(code, -1)
            self.assertIn("failed to start", log.read_text(encoding="utf-8"))

            future = Mock()
            future.result.return_value = code
            job = {
                "future": future, "first": stage, "key": "lint-key", "packages": ["task"],
                "reservation": res, "result_path": batch_dir / "stage-001.json",
                "result": {"stage_id": "stage-001", "names": ["lint:full"], "consumers": [req_ticket],
                           "log": str(log), "workers": 6},
                "events_path": batch_dir / "stage-001-events.jsonl",
                "needs": [(plan_doc["requests"][0], 0, stage, ["task"])],
            }
            executor.running[req_ticket].add(0)
            active = {res}
            executor.finish_stage(job, active)
            self.assertEqual(active, set())
            self.assertEqual(executor.running[req_ticket], set())
            self.assertEqual(executor.cache["lint-key"]["task"]["status"], "unverified")
            self.assertEqual(executor.cache["lint-key"]["task"]["exit_code"], 2)
            # Zero orphan grants or leaked operation PIDs remain.
            self.assertEqual(resources.entries(self.queue, self.queue.lock_file), [])
            lease_doc = json.loads(lease_path.read_text(encoding="utf-8"))
            self.assertEqual(lease_doc.get("operation_pids", {}), {})

    def test_narrowed_flexible_grant_skips_duration_history_recording(self):
        batch_dir, lease_path, req_lease, plan_doc = self._make_executor(name="lint:full", workers=6)
        req_ticket = plan_doc["requests"][0]["ticket"]
        stage = {"kind": "task", "name": "lint:full", "arguments": ["lint:full"]}
        log = batch_dir / "stage-narrow.log"
        log.write_text("lint ok\n", encoding="utf-8")

        with lease_path.open("r+") as b_lease, req_lease.open("r+") as r_lease, \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}), \
                patch("verification_execute.record_duration") as rec:
            execution.lock_file(b_lease)
            execution.lock_file(r_lease)
            executor = Executor(self.queue, batch_dir, (b_lease.fileno(),))
            future, res = Mock(), Mock()
            future.result.return_value = 0
            res.entry = {"started_at": 100.0, "requested_max": 6, "admitted_workers": 2}
            job = {
                "future": future, "first": stage, "key": "lint-narrow", "packages": ["task"],
                "reservation": res, "result_path": batch_dir / "stage-narrow.json",
                "result": {"stage_id": "stage-narrow", "names": ["lint:full"], "consumers": [req_ticket],
                           "log": str(log), "workers": 6},
                "events_path": batch_dir / "stage-narrow-events.jsonl",
                "needs": [(plan_doc["requests"][0], 0, stage, ["task"])],
            }
            executor.publish_stage(job)
            rec.assert_not_called()
            self.assertEqual(executor.cache["lint-narrow"]["task"]["status"], "passed")

    def test_cancellation_between_phases_starts_no_second_phase_and_leaves_no_orphan_grant(self):
        stage = {"kind": "task", "name": "coverage:changes", "arguments": ["coverage:changes"]}
        batch_dir, lease_path, req_lease, plan_doc = self._make_executor(
            name="coverage:changes", workers=6, stages=[stage])
        req_ticket = plan_doc["requests"][0]["ticket"]
        cont = batch_dir / "stage-001-continue.json"
        cont.write_text(json.dumps({"own": ["m/a"], "blocks": {}}), encoding="utf-8")
        log1 = batch_dir / "stage-001.log"
        log1.write_text("phase1\n", encoding="utf-8")

        with lease_path.open("r+") as b_lease, \
                patch("verification_resources.capacity", return_value=6), \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}):
            execution.lock_file(b_lease)
            # Lock req_lease during Phase 1, then release it (simulating subscriber cancellation) before Phase 2.
            with req_lease.open("r+") as r_lease:
                execution.lock_file(r_lease)
                executor = Executor(self.queue, batch_dir, (b_lease.fileno(),))
                res = resources.Reservation(self.queue, self.queue.lock_file, plan_doc["batch"]["ticket"],
                                            "coverage:changes", plan.catalog()["resources"]["coverage:changes"],
                                            6, flexible=True)
                res.__enter__()
                self.assertTrue(res.try_acquire())
                future = Mock()
                future.result.return_value = 0
                job = {
                    "future": future, "first": stage, "key": plan.stage_key(stage), "packages": ["task"],
                    "reservation": res, "result_path": batch_dir / "stage-001.json",
                    "result": {"stage_id": "stage-001", "names": ["coverage:changes"], "consumers": [req_ticket],
                               "log": str(log1), "workers": 6},
                    "events_path": batch_dir / "stage-001-events.jsonl",
                    "needs": [(plan_doc["requests"][0], 0, stage, ["task"])],
                    "continuation_path": cont,
                }
                executor.running[req_ticket].add(0)
                active = {res}
                executor.finish_stage(job, active)
                self.assertIn(plan.stage_key(stage), executor.continuations)
                self.assertEqual(resources.entries(self.queue, self.queue.lock_file), [])

            # Subscriber lease is now closed (cancelled). ready() must settle cancelled and never start Phase 2.
            self.assertEqual(executor.ready(), [])
            self.assertIn(req_ticket, executor.finished)
            receipt = json.loads((batch_dir / f"{req_ticket}.json").read_text(encoding="utf-8"))
            self.assertEqual(receipt["status"], "cancelled")
            self.assertEqual(resources.entries(self.queue, self.queue.lock_file), [])

    def test_waiting_compatible_lint_consumes_released_capacity_before_first_stage_completes(self):
        lint_stage = {"kind": "task", "name": "lint:full", "arguments": ["lint:full"]}
        batch_dir, lease_path, req_lease, plan_doc = self._make_executor(
            name="lint:full", workers=6, stages=[lint_stage])
        with lease_path.open("r+") as b_lease, req_lease.open("r+") as r_lease, \
                patch("verification_resources.capacity", return_value=6), \
                patch("verification_resources.dedicated_host", return_value=False), \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}):
            execution.lock_file(b_lease)
            execution.lock_file(r_lease)
            executor = Executor(self.queue, batch_dir, (b_lease.fileno(),))
            with resources.Reservation(self.queue, self.queue.lock_file, "other-batch", "test:short",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 6}, 6) as first, \
                    resources.Reservation(self.queue, self.queue.lock_file, plan_doc["batch"]["ticket"], "lint:full",
                                          plan.catalog()["resources"]["lint:full"], 6, flexible=True) as waiting:
                self.assertTrue(first.try_acquire())
                # All 6 workers held -> waiting lint:full cannot start.
                self.assertFalse(waiting.try_acquire())
                # First stage releases 2 tail workers while still running and holding its go lock.
                self.assertIsNotNone(first.release_excess(4))
                # Waiting compatible lint:full immediately consumes the 2 released workers before first finishes.
                self.assertTrue(waiting.try_acquire())
                self.assertEqual(waiting.entry["workers"], 2)
                self.assertEqual(waiting.entry["locks"], ["lint"])
                self.assertEqual(first.entry["workers"], 4)
                self.assertEqual(first.entry["locks"], ["go"])
                # next_stages also routes through decide_operation and sees no free workers left.
                chosen = executor.next_stages([(plan_doc["requests"][0], lint_stage, ["task"], 0)], {})
                self.assertEqual(len(chosen), 1)


class MixedVersionAndCrashRecoveryTests(TerminalFixture):
    def test_mixed_old_fixed_and_new_flexible_lint_entries_coexist_cleanly(self):
        # Old scheduler entry: fixed 6-worker lint:full without floor or scheduler_revision.
        old_req = {
            "ticket": "00000000000000000001-old-lint",
            "kind": "request",
            "name": "lint:full",
            "state": "queued",
            "queued_at": 10.0,
            "workers": 12,
            "compatibility": "old-compat",
            "admission": {"locks": ["lint"], "shared_locks": [], "workers": 6},
            "admissions": [{"locks": ["lint"], "shared_locks": [], "workers": 6}],
        }
        # New scheduler entry: flexible lint:full with floor: 2.
        new_req = {
            "ticket": "00000000000000000002-new-lint",
            "kind": "request",
            "name": "lint:full",
            "state": "queued",
            "queued_at": 11.0,
            "workers": 12,
            "compatibility": "new-compat",
            "scheduler_revision": "new-rev",
            "admission": {"locks": ["lint"], "shared_locks": [], "workers": 6, "floor": 2},
            "admissions": [{"locks": ["lint"], "shared_locks": [], "workers": 6, "floor": 2}],
        }
        # Running serial 1-worker preparation from new scheduler + running 7-worker stage from old scheduler (8 used, 4 free).
        ops = [
            {"ticket": "00000000000000000000-old-run", "name": "test:short", "state": "running",
             "order": 1, "locks": ["go"], "shared_locks": ["go"], "workers": 7},
            {"ticket": "00000000000000000000-new-prep", "name": "selection-0", "state": "running",
             "order": 2, "locks": ["go"], "shared_locks": ["go"], "workers": 1},
        ]
        # Old fixed lint:full (needs 6, only 4 free) is blocked by capacity; new lint:full respects FIFO behind old.
        old_dec = decide_request(old_req, [old_req, new_req], ops, capacity_limit=12, now=100.0)
        new_dec = decide_request(new_req, [old_req, new_req], ops, capacity_limit=12, now=100.0)
        self.assertEqual(old_dec["admission_state"], "blocked")
        self.assertEqual(old_dec["first_blocker"]["kind"], "capacity")
        self.assertEqual(new_dec["admission_state"], "blocked")
        self.assertEqual(new_dec["first_blocker"]["kind"], "earlier_operation")
        self.assertEqual(new_dec["first_blocker"]["blocking_ticket"], old_req["ticket"])

        # When only new flexible lint:full is queued with 4 free, it is admissible at 4 workers.
        solo_new = decide_request(new_req, [new_req], ops, capacity_limit=12, now=100.0)
        self.assertEqual(solo_new["admission_state"], "admissible")
        self.assertIsNone(solo_new["first_blocker"])

    @unittest.skipIf(os.name == "nt", "POSIX flock crash recovery")
    def test_killed_holder_releases_flock_grants_and_locks_for_waiting_work(self):
        ready_file = self.root / "holder-ready"
        res_path = self.queue.root / "00000000000000000001-crash.resource"
        holder_code = (
            "import fcntl, json, os, sys, time\n"
            "res_path, ready_path = sys.argv[1], sys.argv[2]\n"
            "with open(res_path, 'x+') as fh:\n"
            "    fcntl.flock(fh.fileno(), fcntl.LOCK_EX)\n"
            "    fh.write(json.dumps({'ticket': '00000000000000000001-crash', 'order': 1,\n"
            "        'batch': 'b-crash', 'name': 'lint:full', 'locks': ['lint'], 'shared_locks': [],\n"
            "        'workers': 6, 'requested_max': 6, 'floor': 2, 'state': 'running', 'pid': os.getpid()}))\n"
            "    fh.flush()\n"
            "    open(ready_path, 'w').close()\n"
            "    time.sleep(60)\n"
        )
        holder = subprocess.Popen([sys.executable, "-c", holder_code, str(res_path), str(ready_file)])
        try:
            deadline = time.monotonic() + 10.0
            while not ready_file.exists() and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertTrue(ready_file.exists())

            with patch("verification_resources.capacity", return_value=12), \
                    patch("verification_resources.dedicated_host", return_value=False):
                # While holder is alive, a waiting lint:full is blocked by the lint lock.
                with resources.Reservation(self.queue, self.queue.lock_file, "b-wait", "lint:full",
                                           plan.catalog()["resources"]["lint:full"], 12, flexible=True) as waiter:
                    self.assertFalse(waiter.try_acquire())
                    self.assertIn("lint:full", waiter.entry["blocked_on"])

                    # Kill holder abruptly with SIGKILL; OS releases flock immediately.
                    os.kill(holder.pid, signal.SIGKILL)
                    holder.wait(timeout=5)

                    # Waiter immediately reclaims the crashed reservation and acquires its nominal grant and lock.
                    self.assertTrue(waiter.try_acquire())
                    self.assertEqual(waiter.entry["workers"], 6)
                    self.assertFalse(res_path.exists())
        finally:
            if holder.poll() is None:
                holder.kill()
                holder.wait(timeout=5)

    def test_stage_boundaries_single_source_of_truth_invariant(self):
        """Structural invariant: stage/phase width math delegates to phase_spec and serial_phase_admission."""
        scripts_dir = Path(__file__).resolve().parents[2]

        def func_calls(rel_path, func_name, *, class_name=None):
            tree = ast.parse((scripts_dir / rel_path).read_text(encoding="utf-8"), filename=rel_path)
            if class_name is None:
                node = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == func_name)
            else:
                cls = next(n for n in tree.body if isinstance(n, ast.ClassDef) and n.name == class_name)
                node = next(n for n in cls.body if isinstance(n, ast.FunctionDef) and n.name == func_name)
            calls = set()
            for child in ast.walk(node):
                if isinstance(child, ast.Call):
                    if isinstance(child.func, ast.Name):
                        calls.add(child.func.id)
                    elif isinstance(child.func, ast.Attribute):
                        calls.add(child.func.attr)
            return calls

        self.assertIn("phase_spec", func_calls("verification_resources.py", "bounded_profile"))
        self.assertIn("phase_spec", func_calls("verification_resources.py", "stage_profile"))
        self.assertNotIn("useful_width", func_calls("verification_resources.py", "stage_profile"))
        self.assertIn("phase_spec", func_calls("verification_lifecycle/admission.py", "serial_phase_admission"))
        self.assertIn("serial_phase_admission", func_calls("verification_execute.py", "run_command", class_name="Executor"))


if __name__ == "__main__":
    unittest.main()
