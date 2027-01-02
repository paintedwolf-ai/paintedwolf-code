"""Single-continuation task stages: Phase 1 narrows and releases before Phase 2 gets a fresh reservation."""

import json
import os
from pathlib import Path
import time
import tempfile
import unittest
from unittest.mock import Mock, patch

import change_report
import coverage_changes
import verification_plan
from verification_execute import Executor
from verification_tests.scheduler.test_terminal_settlement_execution import TerminalFixture
from verification_tests.support import BatchFixture, execution


class CoverageChangesContinuationTests(unittest.TestCase):
    def _packages(self):
        return {
            "m/a": {"dir": "lycaon/a", "imports": set(), "test_imports": set(), "tested": True},
            "m/b": {"dir": "lycaon/b", "imports": {"m/a"}, "test_imports": set(), "tested": True},
        }

    def test_phase1_marks_own_final_and_writes_continuation_when_importers_needed(self):
        scope = change_report.Scope("product", "base", ["lycaon/a/a.go"])
        with tempfile.TemporaryDirectory() as directory:
            cont = Path(directory) / "stage-001-continue.json"
            with patch.dict(os.environ, {"PW_TEST_STAGE_CONTINUATION": str(cont)}, clear=False), \
                    patch.object(coverage_changes.change_report, "resolve", return_value=scope), \
                    patch.object(coverage_changes.change_report, "emit") as emit, \
                    patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/a/a.go"]), \
                    patch.object(coverage_changes, "go_packages", return_value=self._packages()), \
                    patch.object(coverage_changes.verification_plan, "module_path", return_value="m"), \
                    patch.object(coverage_changes, "exempt_packages", return_value=[]), \
                    patch.object(coverage_changes.verification_plan, "catalog",
                                 return_value={"go": {"test:short": {"exclude": "^$"}}}), \
                    patch.object(coverage_changes.change_report, "changed_lines",
                                 return_value={"lycaon/a/a.go": set(range(1, 21))}), \
                    patch.object(coverage_changes, "measure_go",
                                 return_value={"lycaon/a/a.go": [("1.1", "20.1", 20, False)]}) as measure:
                os.environ.pop("PW_TEST_STAGE_CONTINUE_STATE", None)
                code = coverage_changes.main(["go"])
            self.assertEqual(code, 0)
            emit.assert_not_called()
            self.assertEqual(len(measure.call_args_list), 1)
            self.assertEqual(measure.call_args.args[0], "changes-go")
            self.assertTrue(measure.call_args.kwargs["final"])
            saved = json.loads(cont.read_text(encoding="utf-8"))
            self.assertEqual(saved["own"], ["m/a"])
            self.assertEqual(saved["blocks"], {"lycaon/a/a.go": [["1.1", "20.1", 20, False]]})

    def test_phase1_finishes_inline_without_continuation_when_own_tests_cover_change(self):
        scope = change_report.Scope("product", "base", ["lycaon/a/a.go"])
        with tempfile.TemporaryDirectory() as directory:
            cont = Path(directory) / "stage-001-continue.json"
            with patch.dict(os.environ, {"PW_TEST_STAGE_CONTINUATION": str(cont)}, clear=False), \
                    patch.object(coverage_changes.change_report, "resolve", return_value=scope), \
                    patch.object(coverage_changes.change_report, "emit") as emit, \
                    patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/a/a.go"]), \
                    patch.object(coverage_changes, "go_packages", return_value=self._packages()), \
                    patch.object(coverage_changes.verification_plan, "module_path", return_value="m"), \
                    patch.object(coverage_changes, "exempt_packages", return_value=[]), \
                    patch.object(coverage_changes.verification_plan, "catalog",
                                 return_value={"go": {"test:short": {"exclude": "^$"}}}), \
                    patch.object(coverage_changes.change_report, "changed_lines",
                                 return_value={"lycaon/a/a.go": set(range(1, 21))}), \
                    patch.object(coverage_changes, "measure_go",
                                 return_value={"lycaon/a/a.go": [("1.1", "20.1", 20, True)]}) as measure:
                os.environ.pop("PW_TEST_STAGE_CONTINUE_STATE", None)
                code = coverage_changes.main(["go"])
            self.assertEqual(code, 0)
            emit.assert_called_once()
            self.assertFalse(cont.exists())
            self.assertEqual(len(measure.call_args_list), 1)
            self.assertTrue(measure.call_args.kwargs["final"])

    def test_phase1_write_failure_raises_instead_of_exiting_zero(self):
        scope = change_report.Scope("product", "base", ["lycaon/a/a.go"])
        with tempfile.TemporaryDirectory() as directory:
            missing_dir_cont = Path(directory) / "missing-dir" / "stage-001-continue.json"
            with patch.dict(os.environ, {"PW_TEST_STAGE_CONTINUATION": str(missing_dir_cont)}, clear=False), \
                    patch.object(coverage_changes.change_report, "resolve", return_value=scope), \
                    patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/a/a.go"]), \
                    patch.object(coverage_changes, "go_packages", return_value=self._packages()), \
                    patch.object(coverage_changes.verification_plan, "module_path", return_value="m"), \
                    patch.object(coverage_changes, "exempt_packages", return_value=[]), \
                    patch.object(coverage_changes.verification_plan, "catalog",
                                 return_value={"go": {"test:short": {"exclude": "^$"}}}), \
                    patch.object(coverage_changes.change_report, "changed_lines",
                                 return_value={"lycaon/a/a.go": set(range(1, 21))}), \
                    patch.object(coverage_changes, "measure_go",
                                 return_value={"lycaon/a/a.go": [("1.1", "20.1", 20, False)]}):
                os.environ.pop("PW_TEST_STAGE_CONTINUE_STATE", None)
                with self.assertRaises(OSError):
                    coverage_changes.main(["go"])

    def test_phase2_loads_state_skips_own_and_emits_verdict(self):
        scope = change_report.Scope("product", "base", ["lycaon/a/a.go"])
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / "stage-001-continue.json"
            state.write_text(json.dumps({"own": ["m/a"], "blocks": {"lycaon/a/a.go": [["1.1", "20.1", 20, False]]}}))
            with patch.dict(os.environ, {"PW_TEST_STAGE_CONTINUE_STATE": str(state)}, clear=False), \
                    patch.object(coverage_changes.change_report, "resolve", return_value=scope), \
                    patch.object(coverage_changes.change_report, "emit") as emit, \
                    patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/a/a.go"]), \
                    patch.object(coverage_changes, "go_packages", return_value=self._packages()), \
                    patch.object(coverage_changes.verification_plan, "module_path", return_value="m"), \
                    patch.object(coverage_changes, "exempt_packages", return_value=[]), \
                    patch.object(coverage_changes.verification_plan, "catalog",
                                 return_value={"go": {"test:short": {"exclude": "^$"}}}), \
                    patch.object(coverage_changes.change_report, "changed_lines",
                                 return_value={"lycaon/a/a.go": set(range(1, 21))}), \
                    patch.object(coverage_changes, "measure_go",
                                 return_value={"lycaon/a/a.go": [("1.1", "20.1", 20, True)]}) as measure:
                os.environ.pop("PW_TEST_STAGE_CONTINUATION", None)
                code = coverage_changes.main(["go"])
            self.assertEqual(code, 0)
            emit.assert_called_once()
            self.assertFalse(emit.call_args.args[4])
            self.assertEqual([(c.args[0], c.kwargs["final"]) for c in measure.call_args_list],
                             [("changes-go-importers", True)])


class StageContinuationUnitTests(TerminalFixture):
    def _executor(self, name="coverage:changes"):
        batch_dir = self.root / "batch"
        batch_dir.mkdir(exist_ok=True)
        batch_ticket = "00000000000000000001-batch"
        lease_path = self.queue.root / f"{batch_ticket}.lease"
        lease_path.write_text(json.dumps({"ticket": batch_ticket, "kind": "batch", "state": "running", "pid": os.getpid()}))
        plan = {
            "batch": {"ticket": batch_ticket, "workers": 6, "source": str(self.root), "members": ["req-1"]},
            "requests": [{"ticket": "req-1", "queued_at": 1.0, "compatibility": "c",
                          "source": str(self.root), "plan": {"names": [name], "stages": []}}],
        }
        (batch_dir / "plan.json").write_text(json.dumps(plan))
        return batch_dir, lease_path, plan

    def test_fixed_width_task_stage_receives_no_continuation_env(self):
        batch_dir, lease_path, plan = self._executor()
        captured = {}
        pool = Mock()

        def capture_submit(_fn, _command, _log, _consumers, *, env=None, reservation=None, go_stage=None):
            captured[reservation.entry["name"]] = dict(env)
            future = Mock()
            future.result.return_value = 0
            return future

        pool.submit.side_effect = capture_submit
        stage = {"kind": "task", "name": "coverage:changes", "arguments": ["coverage:changes"]}
        with lease_path.open("r+") as lease:
            execution.lock_file(lease)
            for label, goflags, expect_cont in (("flex", "", True), ("fixed", "-p=2", False)):
                with patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40, "GOFLAGS": goflags}):
                    executor = Executor(self.queue, batch_dir, (lease.fileno(),))
                    job = executor.start_stage([(plan["requests"][0], stage, [], 0)], f"stage-{label}", pool)
                    job["reservation"].__exit__(None, None, None)
                env = captured["coverage:changes"]
                if expect_cont:
                    self.assertEqual(env.get("PW_TEST_STAGE_CONTINUATION"), str(batch_dir / f"stage-{label}-continue.json"))
                else:
                    self.assertNotIn("PW_TEST_STAGE_CONTINUATION", env)
                self.assertNotIn("PW_TEST_STAGE_CONTINUE_STATE", env)

    def test_plan_task_stages_only_grant_continuation_to_declared_continuable_resources(self):
        catalog = verification_plan.catalog()
        plan_tasks = sorted(catalog["tasks"])
        expected_continuable = {name for name in plan_tasks if catalog["resources"].get(name, {}).get("continuable")}
        self.assertEqual(expected_continuable, {"coverage:changes"})
        batch_dir, lease_path, plan = self._executor()
        captured = {}
        pool = Mock()

        def capture_submit(_fn, _command, _log, _consumers, *, env=None, reservation=None, go_stage=None):
            captured[reservation.entry["name"]] = dict(env)
            future = Mock()
            future.result.return_value = 0
            return future

        pool.submit.side_effect = capture_submit
        with lease_path.open("r+") as lease, \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40, "GOFLAGS": ""}):
            execution.lock_file(lease)
            executor = Executor(self.queue, batch_dir, (lease.fileno(),))
            for index, name in enumerate(plan_tasks, start=1):
                stage = {"kind": "task", "name": name, "arguments": [name]}
                job = executor.start_stage([(plan["requests"][0], stage, [], 0)], f"stage-{index:03d}", pool)
                if name in expected_continuable:
                    self.assertIn("continuation_path", job, name)
                else:
                    self.assertNotIn("continuation_path", job, name)
                job["reservation"].__exit__(None, None, None)

        for name in plan_tasks:
            if name in expected_continuable:
                self.assertIn("PW_TEST_STAGE_CONTINUATION", captured[name], name)
            else:
                self.assertNotIn("PW_TEST_STAGE_CONTINUATION", captured[name], name)

        # Even if a stray continue file exists on disk, a non-continuable stage never continues.
        with lease_path.open("r+") as lease, \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}):
            execution.lock_file(lease)
            executor = Executor(self.queue, batch_dir, (lease.fileno(),))
            stage = {"kind": "task", "name": "test:runner", "arguments": ["test:runner"]}
            (batch_dir / "stage-runner-continue.json").write_text(json.dumps({"own": ["m/a"], "blocks": {}}))
            log = batch_dir / "stage-runner.log"
            log.write_text("runner\n")
            future, res = Mock(), Mock()
            future.result.return_value = 0
            res.entry = {"started_at": 100.0, "admitted_workers": 1}
            job = {
                "future": future, "first": stage, "key": "runner", "packages": ["task"],
                "reservation": res, "result_path": batch_dir / "stage-runner.json",
                "result": {"stage_id": "stage-runner", "names": ["test:runner"], "consumers": ["req-1"],
                           "log": str(log), "workers": 1},
                "events_path": batch_dir / "stage-runner-events.jsonl",
                "needs": [(plan["requests"][0], 0, stage, ["task"])],
            }
            executor.publish_stage(job)
            self.assertEqual(executor.cache["runner"]["task"]["status"], "passed")
            self.assertEqual(executor.continuations, {})

    def test_unreadable_or_corrupt_continuation_file_fails_stage_without_passing(self):
        batch_dir, lease_path, plan = self._executor()
        stage = {"kind": "task", "name": "coverage:changes", "arguments": ["coverage:changes"]}
        for label, setup in (
            ("invalid-json", lambda p: p.write_text("{not-json")),
            ("non-dict", lambda p: p.write_text("[]")),
            ("unreadable-dir", lambda p: p.mkdir()),
        ):
            with self.subTest(case=label), lease_path.open("r+") as lease, \
                    patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}), \
                    patch("verification_execute.record_duration") as rec:
                execution.lock_file(lease)
                executor = Executor(self.queue, batch_dir, (lease.fileno(),))
                cont = batch_dir / f"stage-{label}-continue.json"
                setup(cont)
                log = batch_dir / f"stage-{label}.log"
                log.write_text("phase1\n")
                future = Mock()
                future.result.return_value = 0
                res = Mock()
                res.entry = {"started_at": 100.0, "admitted_workers": 6}
                job = {
                    "future": future, "first": stage, "key": f"k-{label}", "packages": ["task"],
                    "reservation": res, "result_path": batch_dir / f"stage-{label}.json",
                    "result": {"stage_id": f"stage-{label}", "names": ["coverage:changes"], "consumers": ["req-1"],
                               "log": str(log), "workers": 6},
                    "events_path": batch_dir / f"stage-{label}-events.jsonl",
                    "needs": [(plan["requests"][0], 0, stage, ["task"])],
                    "continuation_path": cont,
                }
                executor.publish_stage(job)
                self.assertEqual(executor.cache[f"k-{label}"]["task"]["status"], "failed")
                self.assertEqual(executor.cache[f"k-{label}"]["task"]["exit_code"], 1)
                self.assertEqual(executor.continuations, {})
                rec.assert_not_called()

    def test_continuation_wait_recorded_separately_and_excluded_from_duration_history(self):
        batch_dir, lease_path, plan = self._executor()
        stage = {"kind": "task", "name": "coverage:changes", "arguments": ["coverage:changes"]}
        with lease_path.open("r+") as lease, \
                patch.dict(os.environ, {"PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40}), \
                patch("verification_execute.record_duration") as rec:
            execution.lock_file(lease)
            executor = Executor(self.queue, batch_dir, (lease.fileno(),))
            executor.interested = lambda _: True
            cont = batch_dir / "stage-001-continue.json"
            cont.write_text(json.dumps({"own": ["m/a"], "blocks": {}}))
            log1 = batch_dir / "stage-001.log"
            log1.write_text("phase1\n")
            f1, r1 = Mock(), Mock()
            f1.result.return_value = 0
            r1.entry = {"started_at": 100.0, "admitted_workers": 6}
            job1 = {
                "future": f1, "first": stage, "key": "cov", "packages": ["task"],
                "reservation": r1, "result_path": batch_dir / "stage-001.json",
                "result": {"stage_id": "stage-001", "names": ["coverage:changes"], "consumers": ["req-1"],
                           "log": str(log1), "workers": 6},
                "events_path": batch_dir / "stage-001-events.jsonl",
                "needs": [(plan["requests"][0], 0, stage, ["task"])],
                "continuation_path": cont,
            }
            with patch("verification_execute.time.time", return_value=110.0):
                executor.publish_stage(job1)
            rec.assert_not_called()
            self.assertNotIn("cov", executor.cache)
            self.assertTrue(executor.stages[0]["continued"])
            prior = executor.continuations.pop("cov")

            log2 = batch_dir / "stage-002.log"
            log2.write_text("phase2\n")
            f2, r2 = Mock(), Mock()
            f2.result.return_value = 0
            # 25s queue wait between Phase 1 end (110.0) and Phase 2 start (135.0); 15s run (135.0 -> 150.0).
            r2.entry = {"started_at": 135.0, "admitted_workers": 6}
            job2 = {
                "future": f2, "first": stage, "key": "cov", "packages": ["task"],
                "reservation": r2, "result_path": batch_dir / "stage-002.json",
                "result": {"stage_id": "stage-002", "names": ["coverage:changes"], "consumers": ["req-1"],
                           "log": str(log2), "workers": 6},
                "events_path": batch_dir / "stage-002-events.jsonl",
                "needs": [(plan["requests"][0], 0, stage, ["task"])],
                "continued_from": prior,
            }
            with patch("verification_execute.time.time", return_value=150.0):
                executor.publish_stage(job2)
            rec.assert_called_once_with(self.queue, ["coverage:changes"], 25.0)
            self.assertEqual(executor.stages[1]["continued_from"], "stage-001")
            self.assertEqual(executor.stages[1]["continuation_wait"], 25.0)
            self.assertEqual(executor.cache["cov"]["task"]["prior_logs"], [str(log1)])
            self.assertEqual(executor.cache["cov"]["task"]["prior_stage_ids"], ["stage-001"])


class StageContinuationBatchTests(BatchFixture):
    def _configure_continuation_fixture(self, *, fail_phase2=False, write_cont=True):
        for key in ("GOFLAGS", "GO_TEST_P", "GO_TEST_PARALLEL", "GOMAXPROCS"):
            self.env.pop(key, None)
        self.env.update(PW_TEST_WORKERS="6", PW_TEST_CAPACITY="6", PW_TEST_HOST="dedicated")
        self.catalog["resources"]["cov"] = {"workers": 6, "locks": ["cov-lock"], "continuable": True}
        self.catalog["resources"]["waiter"] = {"workers": 4, "locks": ["other-lock"]}
        self.catalog["resources"]["later"] = {"workers": 6, "locks": ["later-lock"]}
        for name in ("cov", "waiter", "later"):
            self.catalog["tasks"][name] = [name]
        self.save_catalog()
        self.p1_release = self.root / "p1-release"
        self.p2_started = self.root / "p2-started"
        self.p2_release = self.root / "p2-release"
        (self.repo / "task").write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys, time
args = sys.argv[1:]
if "--dry" in args:
    sys.exit(0)
name = [a for a in (args[:args.index("--")] if "--" in args else args) if not a.startswith("-")][-1]
state = os.environ.get("PW_TEST_STAGE_CONTINUE_STATE")
cont = os.environ.get("PW_TEST_STAGE_CONTINUATION")
phase = 2 if state else 1
record = {{"name": name, "phase": phase, "workers": int(os.environ["PW_TEST_WORKERS"]),
           "go_test_p": int(os.environ["GO_TEST_P"]), "has_cont": bool(cont), "has_state": bool(state)}}
with open(os.environ["FIXTURE_CALLS"], "a") as f:
    f.write(json.dumps(record) + "\\n")
if name == "cov" and phase == 1:
    starts = pathlib.Path(os.environ["PW_TEST_NESTED_PACKAGE_STARTS"])
    raw = pathlib.Path(os.environ["PW_TEST_NESTED_STAGE_RAW"])
    with starts.open("a") as f:
        f.write(json.dumps({{"packages": ["fixture/a", "fixture/b"]}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/a", "workers": 1}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/b", "workers": 1}}) + "\\n")
    while not pathlib.Path({str(self.p1_release)!r}).exists():
        time.sleep(0.01)
    with raw.open("a") as f:
        f.write(json.dumps({{"Package": "fixture/a", "Action": "pass"}}) + "\\n")
        f.write(json.dumps({{"Package": "fixture/b", "Action": "pass"}}) + "\\n")
    if {write_cont!r} and cont:
        pathlib.Path(cont).write_text(json.dumps({{"own": ["fixture/a"], "blocks": {{}}}}))
    sys.exit(0)
if name == "cov" and phase == 2:
    assert cont is None
    assert json.loads(pathlib.Path(state).read_text())["own"] == ["fixture/a"]
    starts = pathlib.Path(os.environ["PW_TEST_NESTED_PACKAGE_STARTS"])
    raw = pathlib.Path(os.environ["PW_TEST_NESTED_STAGE_RAW"])
    with starts.open("a") as f:
        f.write(json.dumps({{"packages": ["fixture/c", "fixture/d"]}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/c", "workers": 1}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/d", "workers": 1}}) + "\\n")
    pathlib.Path({str(self.p2_started)!r}).touch()
    while not pathlib.Path({str(self.p2_release)!r}).exists():
        time.sleep(0.01)
    with raw.open("a") as f:
        f.write(json.dumps({{"Package": "fixture/c", "Action": "pass"}}) + "\\n")
        f.write(json.dumps({{"Package": "fixture/d", "Action": "pass"}}) + "\\n")
    sys.exit(1 if {fail_phase2!r} else 0)
if name == "waiter":
    while not pathlib.Path(os.environ["FIXTURE_RELEASE"]).exists():
        time.sleep(0.01)
sys.exit(0)
''')
        (self.repo / "task").chmod(0o755)
        self.git("add", "task", "scripts/verification-plan.json")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Continuation fixture")

    def test_phase1_shrinks_and_phase2_gets_fresh_full_reservation_ahead_of_later_request(self):
        self._configure_continuation_fixture(fail_phase2=False, write_cont=True)
        cov = self.start("cov")
        self.queued(1)
        self.queue.resume()
        # Phase 1 narrows 6 -> 2 once both binaries start, letting 4-worker waiter run alongside it.
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 2, cov)
        waiter = self.start("waiter")
        self.await_condition(lambda: any(r.get("name") == "waiter" for r in self.records()), waiter)
        # Queue a later 6-worker request; Phase 2 must go ahead of it once waiter finishes.
        later = self.start("later")
        self.await_condition(lambda: len([r for r in self.queue.status()["runs"] if r.get("kind") == "request"]) >= 3)

        # Let Phase 1 finish while waiter still holds 4 workers -> Phase 1 releases its 2 workers,
        # no receipt is issued, and Phase 2 queues waiting for all 6 workers.
        self.p1_release.touch()
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 4, cov)
        self.assertEqual(self.receipts(), [])

        # Release waiter -> Phase 2 gets all 6 workers (not 2) ahead of later!
        self.release.touch()
        self.collect(waiter)
        self.await_condition(lambda: self.p2_started.exists(), cov)
        self.assertFalse(any(r.get("name") == "later" for r in self.records()))
        # Wait for Phase 2's 6 -> 2 narrowing to register before letting it finish.
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 2, cov)
        self.p2_release.touch()
        self.collect(cov)
        self.collect(later)

        cov_records = [r for r in self.records() if r["name"] == "cov"]
        self.assertEqual([(r["phase"], r["workers"], r["go_test_p"]) for r in cov_records],
                         [(1, 6, 6), (2, 6, 6)])
        receipts = {r["names"][0]: r for r in self.receipts()}
        cov_receipt = receipts["cov"]
        self.assertEqual(cov_receipt["status"], "passed")
        task_ev = cov_receipt["evidence"][0]["results"]["task"]
        self.assertEqual(len(task_ev["prior_logs"]), 1)
        self.assertTrue(Path(task_ev["prior_logs"][0]).exists())
        self.assertEqual([w["stage_id"] for w in cov_receipt["worker_releases"]], ["stage-001", "stage-002"])
        batch_dir = Path(task_ev["log"]).parent
        stages = json.loads((batch_dir / "stages.json").read_text())
        self.assertTrue(stages[0]["continued"])
        self.assertEqual(stages[1]["continued_from"], "stage-001")
        self.assertGreaterEqual(stages[1]["continuation_wait"], 0.0)

    def test_phase2_failure_preserves_both_logs_in_receipt(self):
        self._configure_continuation_fixture(fail_phase2=True, write_cont=True)
        self.p1_release.touch()
        self.p2_release.touch()
        cov = self.start("cov")
        self.queued(1)
        self.queue.resume()
        self.collect(cov, 1)
        receipt, = self.receipts()
        self.assertEqual(receipt["status"], "failed")
        task_ev = receipt["evidence"][0]["results"]["task"]
        self.assertTrue(task_ev["log"].endswith("stage-002.log"))
        self.assertEqual(len(task_ev["prior_logs"]), 1)
        self.assertTrue(task_ev["prior_logs"][0].endswith("stage-001.log"))

    def test_cancel_between_phase1_and_phase2_releases_everything_without_pass(self):
        self._configure_continuation_fixture(fail_phase2=False, write_cont=True)
        cov = self.start("cov")
        self.queued(1)
        self.queue.resume()
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 2, cov)
        waiter = self.start("waiter")
        self.await_condition(lambda: any(r.get("name") == "waiter" for r in self.records()), waiter)
        self.p1_release.touch()
        # Wait until Phase 1 has released its reservation while waiter still blocks Phase 2.
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 4, cov)
        cov.terminate()
        self.collect(cov, 130)
        self.release.touch()
        self.collect(waiter)
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 0)
        self.assertFalse(self.p2_started.exists())
        receipts = {r["names"][0]: r for r in self.receipts()}
        self.assertIn(receipts["cov"]["status"], {"cancelled", "unverified"})
        self.assertNotEqual(receipts["cov"]["status"], "passed")

    def test_no_second_reservation_when_phase1_needs_no_continuation(self):
        self._configure_continuation_fixture(fail_phase2=False, write_cont=False)
        self.p1_release.touch()
        cov = self.start("cov")
        self.queued(1)
        self.queue.resume()
        self.collect(cov, 0)
        receipt, = self.receipts()
        self.assertEqual(receipt["status"], "passed")
        task_ev = receipt["evidence"][0]["results"]["task"]
        self.assertNotIn("prior_logs", task_ev)
        stages = json.loads((Path(task_ev["log"]).parent / "stages.json").read_text())
        self.assertEqual(len(stages), 1)
        self.assertNotIn("continued", stages[0])


if __name__ == "__main__":
    unittest.main()
