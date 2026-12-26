"""Return only the capacity a running Go stage has irrevocably finished using."""

from contextlib import ExitStack
import json
import os
from pathlib import Path
from unittest.mock import patch

from verification_execute import Executor
from verification_lifecycle.stage_events import StageEvents
from verification_lifecycle.package_workers import PackageTail
from verification_resources import Reservation
from verification_tests.scheduler.test_terminal_settlement_execution import TerminalFixture
from verification_tests.support import BatchFixture


class PackageTailTests(TerminalFixture):
    def test_final_launch_admits_a_waiter_without_lending_it_the_stage_lock(self):
        watcher = StageEvents(self.root / "events", self.root / "raw", ["early", "slow", "last"])

        def record(source, **event):
            with watcher.paths[source].open("a") as stream:
                print(json.dumps(event), file=stream)
            Executor.early_failures(None, job)

        def reserve(batch, name, lock, workers):
            return Reservation(self.queue, self.queue.lock_file, batch, name, {"locks": [lock], "workers": workers},
                               workers)

        with patch.dict(os.environ, {"PW_TEST_HOST": "dedicated"}), \
                patch("verification_resources.capacity", return_value=8), \
                patch("verification_resources.time.time", return_value=100):
            with reserve("first", "go", "build", 8) as stage, reserve("second", "lint", "lint", 3) as waiting:
                self.assertTrue(stage.try_acquire())
                job = {"events": watcher, "reservation": stage, "failures": {}, "result": {"workers": 8}}
                record("starts", package="slow", workers=4)
                record("raw", Package="early", Action="skip")
                record("raw", Package="last", Action="start")
                record("raw", Package="slow", Test="TestUnit", Action="pass")
                self.assertFalse(waiting.try_acquire())
                self.assertEqual(stage.entry["workers"], 8)

                record("starts", package="last", workers=1)
                self.assertEqual(stage.entry["workers"], 5)
                self.assertTrue(waiting.try_acquire())
                record("raw", Package="last", Action="pass")
                self.assertEqual(stage.entry["workers"], 4)
                self.assertIsNone(stage.release_excess(8))
                self.assertEqual(job["result"], {"workers": 8, "released": [
                    {"at": 100, "workers": 5}, {"at": 100, "workers": 4}]})
                self.assertEqual(self.queue.status()["capacity"]["reserved"], 7)
                with reserve("third", "writer", "build", 1) as writer:
                    self.assertFalse(writer.try_acquire())
            # Neither the first stage's grant nor its lock belongs to a later stage.
            with ExitStack() as stages:
                with reserve("other", "writer", "build", 3) as writer:
                    self.assertTrue(writer.try_acquire())
                    later = stages.enter_context(reserve("first", "next", "build", 8))
                    self.assertFalse(later.try_acquire())
                    self.assertEqual(self.queue.status()["capacity"]["reserved"], 3)
                self.assertTrue(later.try_acquire())

    def test_only_complete_launch_records_start_packages_and_last_settlement_keeps_grant(self):
        for outcome in ({"Package": "a", "Action": "pass"}, {"Package": "a", "Action": "fail"},
                        {"ImportPath": "a [a.test]", "Action": "build-fail"}):
            tail = PackageTail(["a", "b"])
            tail.started("a", 2)
            for workers in (False, None, 0, -1):
                tail.started("b", workers)
                self.assertIsNone(tail.bound())
            tail.observe({"Package": "b", "Action": "pass"})
            tail.started("b", 3)
            self.assertEqual(tail.bound(), 2)
            tail.observe(outcome)
            self.assertIsNone(tail.bound())

    def test_bound_after_package_failure_is_sum_of_running_widths(self):
        tail = PackageTail(["a", "b", "c"])
        tail.started("a", 2)
        tail.started("b", 3)
        tail.started("c", 1)
        self.assertEqual(tail.bound(), 6)
        tail.observe({"Package": "a", "Test": "TestUnit", "Action": "fail"})
        self.assertEqual(tail.bound(), 6)
        tail.observe({"Package": "a", "Action": "fail"})
        self.assertEqual(tail.bound(), 4)
        tail.observe({"Package": "c", "Action": "pass"})
        self.assertEqual(tail.bound(), 3)
        tail.observe({"Package": "b", "Action": "fail"})
        self.assertIsNone(tail.bound())

    def test_build_failure_settles_package_without_launch_record(self):
        for event in ({"ImportPath": "bad [bad.test]", "Action": "build-fail"},
                      {"ImportPath": "bad", "Action": "build-fail"},
                      {"Package": "bad", "Action": "build-fail"}):
            tail = PackageTail(["bad", "slow"])
            tail.started("slow", 3)
            self.assertIsNone(tail.bound())
            tail.observe(event)
            self.assertEqual(tail.bound(), 3)
            tail.started("bad", 2)
            self.assertEqual(tail.bound(), 3)

    def test_pending_packages_prevent_release_with_or_without_failure(self):
        for event in ({"Package": "done", "Action": "pass"}, {"Package": "done", "Action": "fail"},
                      {"ImportPath": "done [done.test]", "Action": "build-fail"}):
            watcher = StageEvents(self.root / f"events-{event['Action']}", self.root / f"raw-{event['Action']}",
                                  ["done", "slow", "waiting"])

            def record(source, **payload):
                with watcher.paths[source].open("a") as stream:
                    print(json.dumps(payload), file=stream)
                Executor.early_failures(None, job)

            with patch.dict(os.environ, {"PW_TEST_HOST": "dedicated"}), \
                    patch("verification_resources.capacity", return_value=8):
                reservation = Reservation(self.queue, self.queue.lock_file, "first", "go",
                                          {"locks": ["build"], "workers": 8}, 8)
                with reservation as stage:
                    self.assertTrue(stage.try_acquire())
                    job = {"events": watcher, "reservation": stage, "failures": {}, "needs": [],
                           "result": {"stage_id": "stage-001", "workers": 8}}
                    record("starts", package="slow", workers=3)
                    record("raw", **event)
                    self.assertIsNone(watcher.tail.bound())
                    self.assertEqual(stage.entry["workers"], 8)
                    self.assertNotIn("released", job["result"])
                    record("starts", package="waiting", workers=2)
                    self.assertEqual(watcher.tail.bound(), 5)
                    self.assertEqual(stage.entry["workers"], 5)


class TailCancellationTests(BatchFixture):
    def test_cancelling_one_request_keeps_the_reduced_stage_and_other_receipt(self):
        self.hold.touch()
        self.env.update(PW_TEST_WORKERS="6", PW_TEST_CAPACITY="6", PW_TEST_HOST="dedicated")
        self.catalog["resources"]["go"] = {"workers": 6, "locks": ["go"]}
        self.save_catalog()
        first = self.start("test:digest", "--", "./good", "./shared")
        self.queued(1)
        second = self.start("test:digest", "--", "./shared")
        self.queued(2)
        self.queue.resume()
        self.await_condition(lambda: self.records(), second)
        batch = next(r for r in self.queue.status()["runs"] if r.get("kind") == "batch")
        directory = Path(batch["directory"])
        (directory / "stage-001-events.starts").write_text(
            json.dumps({"package": "fixture/shared", "workers": 3}) + "\n")
        (directory / "stage-001-go.json").write_text(
            json.dumps({"Package": "fixture/good", "Action": "pass"}) + "\n")
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 3, second)
        # The early terminal event is a scheduling fact, never a request receipt.
        self.assertEqual(self.receipts(), [])
        first.terminate()
        self.collect(first, 130)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 3)
        self.await_condition(lambda: self.receipts(), second)
        self.release.touch()
        self.collect(second)
        receipts = self.receipts()
        self.assertEqual(sorted(r["status"] for r in receipts), ["cancelled", "passed"])
        survivor = next(r for r in receipts if r["status"] == "passed")
        self.assertEqual(set(survivor["evidence"][0]["results"]), {"fixture/shared"})
        self.assertEqual(len(self.records()), 1)
        stage, = json.loads((directory / "stages.json").read_text())
        accounting, = survivor["worker_releases"]
        self.assertEqual(accounting, {k: stage[k] for k in
                                      ("stage_id", "workers", "started_at", "finished_at", "released")})
        self.assertEqual(accounting["workers"], 6)
        release, = accounting["released"]
        self.assertEqual(release["workers"], 3)
        self.assertLessEqual(accounting["started_at"], release["at"])
        self.assertLessEqual(release["at"], accounting["finished_at"])

    def test_failed_package_releases_tail_while_keeping_early_answer_and_stage_result(self):
        self.hold.touch()
        self.env.update(PW_TEST_WORKERS="6", PW_TEST_CAPACITY="6", PW_TEST_HOST="dedicated", FIXTURE_EARLY="1")
        self.catalog["resources"]["go"] = {"workers": 6, "locks": ["go"]}
        self.save_catalog()
        first = self.start("test:digest", "--", "./bad", "./shared")
        self.queued(1)
        second = self.start("test:digest", "--", "./shared")
        self.queued(2)
        self.queue.resume()
        self.await_condition(lambda: self.records(), second)
        self.collect(first, 1)
        batch = next(r for r in self.queue.status()["runs"] if r.get("kind") == "batch")
        directory = Path(batch["directory"])
        (directory / "stage-001-events.starts").write_text(
            json.dumps({"package": "fixture/shared", "workers": 3}) + "\n")
        (directory / "stage-001-go.json").write_text(
            json.dumps({"Package": "fixture/bad", "Action": "fail"}) + "\n")
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 3, second)
        early, = self.receipts()
        self.assertEqual(early["status"], "failed")
        self.assertEqual(early["exit_code"], 1)
        self.assertIn("before the stage finished", early["reason"])
        self.assertEqual(early["evidence"][0]["results"]["fixture/bad"]["tests"], ["TestBad"])
        self.release.touch()
        self.collect(second)
        receipts = self.receipts()
        self.assertEqual(sorted(r["status"] for r in receipts), ["failed", "passed"])
        survivor = next(r for r in receipts if r["status"] == "passed")
        self.assertEqual(set(survivor["evidence"][0]["results"]), {"fixture/shared"})
        stage, = json.loads((directory / "stages.json").read_text())
        self.assertEqual(stage["exit_code"], 1)
        self.assertEqual(stage["workers"], 6)
        self.assertEqual([entry["workers"] for entry in stage["released"]], [3])
        report = json.loads((directory / "stage-001.json").read_text())
        self.assertEqual(report["packages"], {"fixture/bad": "fail", "fixture/shared": "pass"})
        self.assertEqual((report["process_exit_code"], report["digest_exit_code"]), (1, 1))
        accounting, = survivor["worker_releases"]
        self.assertEqual(accounting, {k: stage[k] for k in
                                      ("stage_id", "workers", "started_at", "finished_at", "released")})
