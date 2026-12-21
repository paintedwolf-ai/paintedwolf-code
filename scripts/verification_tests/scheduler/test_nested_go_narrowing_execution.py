"""Nested Go runs inside task stages narrow their enclosing reservation like Go stages."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import change_report
import coverage_changes
from verification_execute import Executor, StageEvents
from verification_lifecycle.grants import useful_width
from verification_lifecycle.package_workers import nested_go_selection
from verification_resources import Reservation
from verification_tests.scheduler.test_terminal_settlement_execution import TerminalFixture
from verification_tests.support import BatchFixture


class NestedGoSelectionTests(unittest.TestCase):
    def test_canonical_packages_resolve_without_go_list_and_skip_flags_and_args(self):
        with patch("verification_lifecycle.package_workers.subprocess.run") as run:
            selected = nested_go_selection([
                "-count=1", "-covermode=atomic", "-run", "^TestFoo$",
                "example.com/m/b", "example.com/m/a", "example.com/m/a",
                "-args", "./not-a-package",
            ])
        self.assertEqual(selected, ["example.com/m/a", "example.com/m/b"])
        run.assert_not_called()

    def test_relative_patterns_resolve_with_go_list_and_tags(self):
        completed = subprocess.CompletedProcess([], 0, stdout="example.com/m/b\nexample.com/m/a\n", stderr="")
        with patch("verification_lifecycle.package_workers.subprocess.run", return_value=completed) as run:
            selected = nested_go_selection(["-run", "^TestBudget$", "./b", "./a"], tags="budgets")
        self.assertEqual(selected, ["example.com/m/a", "example.com/m/b"])
        self.assertEqual(run.call_args.args[0], ["go", "list", "-tags=budgets", "--", "./b", "./a"])

    def test_fixed_width_or_failed_go_list_suppresses_narrowing(self):
        for args, kwargs in (
            (["./a"], {"race": True}),
            (["-race", "./a"], {}),
            (["-p=1", "./a"], {}),
            (["-parallel", "2", "./a"], {}),
        ):
            self.assertIsNone(nested_go_selection(args, **kwargs))
        failed = subprocess.CompletedProcess([], 1, stdout="", stderr="bad package")
        with patch("verification_lifecycle.package_workers.subprocess.run", return_value=failed):
            self.assertIsNone(nested_go_selection(["./missing"]))


class NestedGoNarrowingUnitTests(TerminalFixture):
    def _reserve(self, batch, name, lock, workers):
        return Reservation(self.queue, self.queue.lock_file, batch, name, {"locks": [lock], "workers": workers},
                           workers)

    def test_selection_narrows_to_useful_width_and_follows_tail_including_after_failure(self):
        watcher = StageEvents(self.root / "events", self.root / "raw")

        def record(source, **event):
            with watcher.paths[source].open("a") as stream:
                print(json.dumps(event), file=stream)
            Executor.early_failures(None, job)

        with patch("verification_resources.capacity", return_value=8), patch("verification_resources.time.time", return_value=100):
            with self._reserve("first", "coverage:changes", "cov", 8) as stage, \
                    self._reserve("second", "lint", "lint", 4) as waiting:
                self.assertTrue(stage.try_acquire())
                job = {"events": watcher, "reservation": stage, "result": {"workers": 8}}
                bounds = {"GO_TEST_P": 8, "GOMAXPROCS": 1}
                selected = ["example.com/m/a", "example.com/m/b", "example.com/m/c"]
                expected_initial = useful_width(8, selected, bounds, {})
                self.assertEqual(expected_initial, 3)

                record("starts", packages=selected, bounds=bounds)
                self.assertEqual(stage.entry["workers"], expected_initial)
                self.assertTrue(waiting.try_acquire())
                self.assertEqual(stage.entry["locks"], ["cov"])

                record("starts", package="example.com/m/a", workers=1)
                record("starts", package="example.com/m/b", workers=1)
                record("starts", package="example.com/m/c", workers=1)
                self.assertEqual(stage.entry["workers"], 3)

                record("raw", Package="example.com/m/a", Action="fail")
                self.assertEqual(stage.entry["workers"], 2)
                record("raw", Package="example.com/m/b", Action="pass")
                self.assertEqual(stage.entry["workers"], 1)
                record("raw", Package="example.com/m/c", Action="pass")
                self.assertEqual(stage.entry["workers"], 1)
                self.assertEqual(job["result"], {"workers": 8, "released": [
                    {"at": 100, "workers": 3}, {"at": 100, "workers": 2}, {"at": 100, "workers": 1}]})
                with self._reserve("third", "writer", "cov", 1) as writer:
                    self.assertFalse(writer.try_acquire())

    def test_task_stage_without_nested_go_run_keeps_its_grant(self):
        watcher = StageEvents(self.root / "events", self.root / "raw")
        with patch("verification_resources.capacity", return_value=8), self._reserve("first", "lint", "lint", 6) as stage:
            self.assertTrue(stage.try_acquire())
            job = {"events": watcher, "reservation": stage, "result": {"workers": 6}}
            Executor.early_failures(None, job)
            self.assertEqual(stage.entry["workers"], 6)
            self.assertNotIn("released", job["result"])

    def test_coverage_changes_suppresses_narrowing_until_final_nested_run(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with patch.object(coverage_changes, "artifact_root", return_value=root), \
                    patch.dict(os.environ, {"PW_TEST_PACKAGE_STARTS": "/tmp/starts"}), \
                    patch.object(coverage_changes.subprocess, "call", return_value=1) as call:
                coverage_changes.measure_go("first", {"m/a"}, {"m/a"}, "m", final=False)
                self.assertNotIn("PW_TEST_PACKAGE_STARTS", call.call_args.kwargs["env"])
                coverage_changes.measure_go("last", {"m/a"}, {"m/a"}, "m", final=True)
                self.assertEqual(call.call_args.kwargs["env"]["PW_TEST_PACKAGE_STARTS"], "/tmp/starts")

        packages = {
            "m/a": {"dir": "lycaon/a", "imports": set(), "test_imports": set(), "tested": True},
            "m/b": {"dir": "lycaon/b", "imports": {"m/a"}, "test_imports": set(), "tested": True},
        }
        scope = change_report.Scope("product", "base", ["lycaon/a/a.go"])
        with patch.object(coverage_changes, "go_changed_files", return_value=["lycaon/a/a.go"]), \
                patch.object(coverage_changes, "go_packages", return_value=packages), \
                patch.object(coverage_changes.verification_plan, "module_path", return_value="m"), \
                patch.object(coverage_changes, "exempt_packages", return_value=[]), \
                patch.object(coverage_changes.verification_plan, "catalog",
                             return_value={"go": {"test:short": {"exclude": "^$"}}}), \
                patch.object(coverage_changes.change_report, "changed_lines",
                             return_value={"lycaon/a/a.go": set(range(1, 21))}), \
                patch.object(coverage_changes, "measure_go",
                             side_effect=[{"lycaon/a/a.go": [("1.1", "20.1", 20, False)]},
                                          {"lycaon/a/a.go": [("1.1", "20.1", 20, True)]}]) as measure:
            coverage_changes.run_go(scope)
        self.assertEqual([(c.args[0], c.kwargs["final"]) for c in measure.call_args_list],
                         [("changes-go", False), ("changes-go-importers", True)])


class NestedGoNarrowingBatchTests(BatchFixture):
    def test_two_nested_runs_keep_grant_on_first_and_narrow_on_second_preserving_lock_and_result(self):
        for key in ("GOFLAGS", "GO_TEST_P", "GO_TEST_PARALLEL", "GOMAXPROCS"):
            self.env.pop(key, None)
        self.env.update(PW_TEST_WORKERS="6", PW_TEST_CAPACITY="6")
        self.catalog["resources"]["nested"] = {"workers": 6, "locks": ["nested-lock"]}
        self.catalog["resources"]["waiter"] = {"workers": 4, "locks": ["other-lock"]}
        self.catalog["resources"]["contender"] = {"workers": 1, "locks": ["nested-lock"]}
        for name in ("nested", "waiter", "contender"):
            self.catalog["tasks"][name] = [name]
        self.save_catalog()
        first_done = self.root / "first-done"
        second_started = self.root / "second-started"
        second_release = self.root / "second-release"
        (self.repo / "task").write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys, time
args = sys.argv[1:]
if "--dry" in args:
    sys.exit(0)
name = [a for a in (args[:args.index("--")] if "--" in args else args) if not a.startswith("-")][-1]
with open(os.environ["FIXTURE_CALLS"], "a") as f:
    f.write(json.dumps({{"name": name, "workers": int(os.environ["PW_TEST_WORKERS"])}}) + "\\n")
if name == "nested":
    # First nested run suppresses PW_TEST_PACKAGE_STARTS and holds the full grant.
    while not pathlib.Path({str(first_done)!r}).exists():
        time.sleep(0.01)
    # Second (final) nested run reports selection, launches binaries, and settles one package.
    starts = pathlib.Path(os.environ["PW_TEST_PACKAGE_STARTS"])
    raw = pathlib.Path(os.environ["PW_TEST_STAGE_RAW"])
    with starts.open("a") as f:
        f.write(json.dumps({{"packages": ["fixture/a", "fixture/b"],
                             "bounds": {{"GO_TEST_P": int(os.environ["GO_TEST_P"]),
                                         "GOMAXPROCS": int(os.environ["GOMAXPROCS"])}}}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/a", "workers": 1}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/b", "workers": 1}}) + "\\n")
    pathlib.Path({str(second_started)!r}).touch()
    while not pathlib.Path({str(second_release)!r}).exists():
        time.sleep(0.01)
    with raw.open("a") as f:
        f.write(json.dumps({{"Package": "fixture/a", "Action": "pass"}}) + "\\n")
    while not pathlib.Path(os.environ["FIXTURE_RELEASE"]).exists():
        time.sleep(0.01)
    with raw.open("a") as f:
        f.write(json.dumps({{"Package": "fixture/b", "Action": "pass"}}) + "\\n")
sys.exit(1 if name == os.environ.get("FIXTURE_FAIL") else 0)
''')
        (self.repo / "task").chmod(0o755)
        self.git("add", "task", "scripts/verification-plan.json")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Nested fixture")

        nested = self.start("nested")
        self.queued(1)
        self.queue.resume()
        self.await_condition(lambda: any(r.get("name") == "nested" for r in self.records()), nested)
        # During the first nested run, the full 6-worker grant remains reserved.
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 6)
        waiter = self.start("waiter")
        contender = self.start("contender")
        self.await_condition(lambda: len([r for r in self.queue.status()["runs"] if r.get("kind") == "request"]) >= 3)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 6)
        self.assertFalse(any(r.get("name") == "waiter" for r in self.records()))

        # Allow the second (final) nested run to announce its 2-package selection.
        first_done.touch()
        self.await_condition(lambda: second_started.exists(), nested)
        self.await_condition(lambda: any(r.get("name") == "waiter" for r in self.records()), waiter)
        self.collect(waiter)
        # Waiter finished; nested holds 2 workers and still holds its lock against contender.
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 2, nested)
        self.assertFalse(any(r.get("name") == "contender" for r in self.records()))

        # First package settles -> tail narrows from 2 to 1; lock still blocks contender.
        second_release.touch()
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 1, nested)
        self.assertFalse(any(r.get("name") == "contender" for r in self.records()))

        self.release.touch()
        self.collect(nested)
        self.collect(contender)
        receipts = {r["names"][0]: r for r in self.receipts()}
        self.assertEqual(receipts["nested"]["status"], "passed")
        self.assertEqual(receipts["contender"]["status"], "passed")
        accounting, = receipts["nested"]["worker_releases"]
        self.assertEqual(accounting["workers"], 6)
        self.assertEqual([entry["workers"] for entry in accounting["released"]], [2, 1])


if __name__ == "__main__":
    unittest.main()
