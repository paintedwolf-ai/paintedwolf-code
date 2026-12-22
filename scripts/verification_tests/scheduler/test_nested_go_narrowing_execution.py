"""Opt-in nested Go runs inside task stages narrow their enclosing reservation like Go stages."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

import budgets
import change_report
import coverage_changes
import verification_plan
from verification_execute import Executor, StageEvents
from verification_lifecycle.grants import useful_width
from verification_resources import Reservation
from verification_tests.scheduler.test_terminal_settlement_execution import TerminalFixture
from verification_tests.support import BatchFixture, execution


SCRIPT_DIR = Path(__file__).resolve().parents[2]


class NestedGoCallerOptInTests(unittest.TestCase):
    def test_budgets_passes_resolved_nested_packages(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory) / "work"
            completed = subprocess.CompletedProcess(
                [], 0,
                stdout="github.com/lycaon/lycaon/test/contract/maintainability\n"
                       "github.com/lycaon/lycaon/test/contract/agentcontext\n",
                stderr="",
            )
            with patch.object(budgets.subprocess, "run", return_value=completed) as run, \
                    patch.object(budgets.subprocess, "call", return_value=0) as call:
                code, _ = budgets.run_suites(work, {"base": "abc", "lines": {}, "added": [], "removed": [], "inspect": []})
        self.assertEqual(code, 0)
        self.assertEqual(run.call_args.args[0][:3], ["go", "list", "-tags=budgets"])
        self.assertEqual(
            json.loads(call.call_args.kwargs["env"]["PW_TEST_NESTED_PACKAGES"]),
            ["github.com/lycaon/lycaon/test/contract/agentcontext",
             "github.com/lycaon/lycaon/test/contract/maintainability"],
        )

    def test_coverage_changes_floors_first_run_and_caps_follow_up_width(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            base_env = {"PW_TEST_NESTED_PACKAGES": '["stale"]', "PW_TEST_NESTED_FLOOR": "9",
                        "PW_TEST_WORKERS": "12", "GO_TEST_P": "12", "GO_TEST_PARALLEL": "1",
                        "GOMAXPROCS": "1", "GOFLAGS": "-trimpath -p=12"}
            with patch.object(coverage_changes, "artifact_root", return_value=root), \
                    patch.dict(os.environ, base_env), \
                    patch.object(coverage_changes.subprocess, "call", return_value=1) as call:
                coverage_changes.measure_go("unmarked", {"m/a"}, {"m/a"}, "m", final=False)
                self.assertNotIn("PW_TEST_NESTED_PACKAGES", call.call_args.kwargs["env"])
                self.assertNotIn("PW_TEST_NESTED_FLOOR", call.call_args.kwargs["env"])

                coverage_changes.measure_go("floored", {"m/a"}, {"m/a"}, "m", final=False, floor=4)
                floored_env = call.call_args.kwargs["env"]
                self.assertEqual(json.loads(floored_env["PW_TEST_NESTED_PACKAGES"]), ["m/a"])
                self.assertEqual(floored_env["PW_TEST_NESTED_FLOOR"], "4")
                self.assertEqual(floored_env["PW_TEST_WORKERS"], "12")
                self.assertEqual(floored_env["GO_TEST_P"], "12")

                coverage_changes.measure_go("second", {"m/a"}, {"m/a"}, "m", final=True, max_workers=4)
                second_env = call.call_args.kwargs["env"]
                self.assertEqual(json.loads(second_env["PW_TEST_NESTED_PACKAGES"]), ["m/a"])
                self.assertNotIn("PW_TEST_NESTED_FLOOR", second_env)
                self.assertEqual(second_env["PW_TEST_WORKERS"], "4")
                self.assertEqual(second_env["GO_TEST_P"], "4")
                self.assertIn("-p=4", second_env["GOFLAGS"])

        packages = {
            "m/a": {"dir": "lycaon/a", "imports": set(), "test_imports": set(), "tested": True},
            **{f"m/b{i}": {"dir": f"lycaon/b{i}", "imports": {"m/a"}, "test_imports": set(), "tested": True}
               for i in range(6)},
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
            findings, failed, _ = coverage_changes.run_go(scope)
        self.assertFalse(failed, findings)
        self.assertEqual(
            [(c.args[0], c.kwargs["final"], c.kwargs["floor"], c.kwargs.get("max_workers"))
             for c in measure.call_args_list],
            [("changes-go", False, coverage_changes.FIRST_RUN_FLOOR, None),
             ("changes-go-importers", True, None, coverage_changes.FIRST_RUN_FLOOR)],
        )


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

    def test_floored_first_run_holds_floor_and_second_final_run_narrows_to_one(self):
        raw1 = self.root / "raw-1.json"
        raw2 = self.root / "raw-2.json"
        watcher = StageEvents(self.root / "events", self.root / "raw")

        def record(path, **event):
            with path.open("a") as stream:
                print(json.dumps(event), file=stream)
            Executor.early_failures(None, job)

        with patch("verification_resources.capacity", return_value=12), patch("verification_resources.time.time", return_value=100):
            with self._reserve("first", "coverage:changes", "go", 12) as stage:
                self.assertTrue(stage.try_acquire())
                job = {"events": watcher, "reservation": stage, "result": {"workers": 12}}
                first_pkgs = [f"example.com/m/p{i}" for i in range(6)]
                record(watcher.paths["starts"], packages=first_pkgs, bounds={"GO_TEST_P": 12, "GOMAXPROCS": 1},
                       floor=4, raw=str(raw1))
                self.assertEqual(stage.entry["workers"], 6)
                for pkg in first_pkgs:
                    record(watcher.paths["starts"], package=pkg, workers=1)
                record(raw1, Package="example.com/m/p0", Action="pass")
                self.assertEqual(stage.entry["workers"], 5)
                record(raw1, Package="example.com/m/p1", Action="pass")
                self.assertEqual(stage.entry["workers"], 4)
                # Further settlements in run 1 must not drop below the floor of 4.
                for pkg in first_pkgs[2:]:
                    record(raw1, Package=pkg, Action="pass")
                    self.assertEqual(stage.entry["workers"], 4)

                # Second (final) run starts within the held 4 workers and has no floor.
                second_pkgs = ["example.com/m/imp1", "example.com/m/imp2", "example.com/m/imp3"]
                record(watcher.paths["starts"], packages=second_pkgs, bounds={"GO_TEST_P": 4, "GOMAXPROCS": 1},
                       raw=str(raw2))
                self.assertEqual(stage.entry["workers"], 3)
                for pkg in second_pkgs:
                    record(watcher.paths["starts"], package=pkg, workers=1)
                record(raw2, Package="example.com/m/imp1", Action="pass")
                self.assertEqual(stage.entry["workers"], 2)
                record(raw2, Package="example.com/m/imp2", Action="pass")
                self.assertEqual(stage.entry["workers"], 1)
                record(raw2, Package="example.com/m/imp3", Action="pass")
                self.assertEqual(stage.entry["workers"], 1)
                self.assertEqual([entry["workers"] for entry in job["result"]["released"]], [6, 5, 4, 3, 2, 1])

    def test_task_stage_without_nested_go_run_keeps_its_grant(self):
        watcher = StageEvents(self.root / "events", self.root / "raw")
        with patch("verification_resources.capacity", return_value=8), self._reserve("first", "lint", "lint", 6) as stage:
            self.assertTrue(stage.try_acquire())
            job = {"events": watcher, "reservation": stage, "result": {"workers": 6}}
            Executor.early_failures(None, job)
            self.assertEqual(stage.entry["workers"], 6)
            self.assertNotIn("released", job["result"])

    def test_plan_task_stages_keep_unmarked_nested_runs_off_exec_wrapper_and_narrowing(self):
        plan_tasks = sorted(verification_plan.catalog()["tasks"])
        self.assertTrue(plan_tasks)
        batch_dir = self.root / "batch"
        batch_dir.mkdir()
        batch_ticket = "00000000000000000001-batch"
        lease_path = self.queue.root / f"{batch_ticket}.lease"
        lease_path.write_text(json.dumps({"ticket": batch_ticket, "kind": "batch", "state": "running", "pid": os.getpid()}))
        plan = {
            "batch": {"ticket": batch_ticket, "workers": 6, "source": str(self.root), "members": ["req-1"]},
            "requests": [{"ticket": "req-1", "queued_at": 1.0, "compatibility": "c",
                          "source": str(self.root), "plan": {"names": [plan_tasks[0]], "stages": []}}],
        }
        (batch_dir / "plan.json").write_text(json.dumps(plan))

        captured_envs = {}
        pool = Mock()

        def capture_submit(_fn, _command, _log, _consumers, *, env=None, reservation=None, go_stage=None):
            captured_envs[reservation.entry["name"]] = dict(env)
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
                job["reservation"].__exit__(None, None, None)

        for name in plan_tasks:
            env = captured_envs[name]
            self.assertNotIn("PW_TEST_STAGE_EVENTS", env, name)
            self.assertNotIn("PW_TEST_STAGE_RAW", env, name)
            self.assertNotIn("PW_TEST_PACKAGE_STARTS", env, name)
            self.assertNotIn("PW_TEST_NESTED_PACKAGES", env, name)
            self.assertIn("PW_TEST_NESTED_STAGE_EVENTS", env, name)
            self.assertIn("PW_TEST_NESTED_STAGE_RAW", env, name)
            self.assertIn("PW_TEST_NESTED_PACKAGE_STARTS", env, name)

        # Exercise the real go-test-digest.sh with an unmarked vs marked nested run.
        repo = self.root / "digest-repo"
        (repo / "scripts").mkdir(parents=True)
        (repo / "lycaon").mkdir()
        for path in SCRIPT_DIR.glob("verification_*.py"):
            shutil.copy2(path, repo / "scripts" / path.name)
        for script_name in (
            "go-test-digest.sh", "go-test-exec.py", "artifact-paths.sh", "checkout-cache-dir.sh", "sha256.sh",
            "digest-run-lock.sh", "test-run-isolation.sh", "test-run-lease.py", "document-core-env.sh",
            "process-group-watchdog.py", "test-run-manifest.py", "test-digest.py",
            "test-execution.py", "artifact_paths.py",
        ):
            src = SCRIPT_DIR / script_name
            if src.exists():
                shutil.copy2(src, repo / "scripts" / script_name)
        for subdir in ("verification_lifecycle", "ci_policy"):
            shutil.copytree(SCRIPT_DIR / subdir, repo / "scripts" / subdir,
                            ignore=shutil.ignore_patterns("__pycache__"))
        (repo / "scripts" / "verification-plan.json").write_text(
            (SCRIPT_DIR / "verification-plan.json").read_text())
        for stub in ("test-source-snapshot.sh", "repo-snapshot-lock.sh"):
            path = repo / "scripts" / stub
            path.write_text("#!/usr/bin/env bash\nexit 0\n")
            path.chmod(0o755)
        (repo / "scripts" / "document-core-env.sh").write_text("#!/usr/bin/env bash\n")

        tools = self.root / "fake-goroot" / "bin"
        tools.mkdir(parents=True)
        go_calls = self.root / "go-calls.jsonl"
        (tools / "go").write_text(f'''#!/usr/bin/env python3
import json, os, sys
if len(sys.argv) >= 2 and sys.argv[1] == "env":
    print({str(tools.parent)!r})
    sys.exit(0)
with open({str(go_calls)!r}, "a") as f:
    f.write(json.dumps({{
        "argv": sys.argv[1:],
        "stage_events": os.environ.get("PW_TEST_STAGE_EVENTS"),
        "package_starts": os.environ.get("PW_TEST_PACKAGE_STARTS"),
        "nested_packages": os.environ.get("PW_TEST_NESTED_PACKAGES"),
    }}) + "\\n")
print(json.dumps({{"Action": "pass", "Package": "fixture/a"}}))
''')
        (tools / "go").chmod(0o755)

        unmarked_dir = self.root / "unmarked"
        unmarked_dir.mkdir()
        marked_dir = self.root / "marked"
        marked_dir.mkdir()
        base_env = {
            **os.environ,
            "PATH": str(tools) + os.pathsep + os.environ["PATH"],
            "PW_ARTIFACT_ROOT": str(self.root / "digest-artifacts"),
            "PW_SOURCE_SNAPSHOT_COMMIT": "0" * 40,
            "PW_TEST_EXECUTION_ROOT": str(self.queue.root),
            "PW_TEST_WORKERS": "6",
            "PW_TEST_CAPACITY": "6",
            "GO_TEST_P": "6",
            "GO_TEST_PARALLEL": "1",
            "GOMAXPROCS": "1",
            "PW_GO_TEST_TIMEOUT_SECONDS": "30",
        }
        for key in ("PW_TEST_STAGE_RESULT", "PW_TEST_STAGE_RAW", "PW_TEST_STAGE_EVENTS",
                    "PW_TEST_PACKAGE_STARTS", "PW_TEST_NESTED_PACKAGES", "GOFLAGS"):
            base_env.pop(key, None)

        # Stub holding check so go-test-digest.sh runs directly inside this fixture.
        with lease_path.open("r+") as lease:
            execution.lock_file(lease)
            for label, target_dir, extra in (
                ("unmarked", unmarked_dir, {}),
                ("marked", marked_dir, {"PW_TEST_NESTED_PACKAGES": json.dumps(["fixture/a"])}),
            ):
                env = {
                    **base_env,
                    "PW_TEST_EXECUTION_TICKET": batch_ticket,
                    "PW_TEST_EXECUTION_FD": str(lease.fileno()),
                    "PW_TEST_NESTED_STAGE_EVENTS": str(target_dir / "events.jsonl"),
                    "PW_TEST_NESTED_STAGE_RAW": str(target_dir / "go.json"),
                    "PW_TEST_NESTED_PACKAGE_STARTS": str(target_dir / "events.starts"),
                    **extra,
                }
                result = subprocess.run(
                    ["bash", str(repo / "scripts" / "go-test-digest.sh"), "--name", label, "--", "fixture/a"],
                    cwd=repo, env=env, pass_fds=(lease.fileno(),), capture_output=True, text=True,
                )
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

        unmarked_call, marked_call = [json.loads(line) for line in go_calls.read_text().splitlines()]
        self.assertNotIn("-exec", unmarked_call["argv"])
        self.assertIsNone(unmarked_call["stage_events"])
        self.assertIsNone(unmarked_call["package_starts"])
        self.assertFalse((unmarked_dir / "events.starts").exists())
        self.assertFalse((unmarked_dir / "go.json").exists())

        self.assertIn("-exec", marked_call["argv"])
        self.assertEqual(marked_call["stage_events"], str(marked_dir / "events.jsonl"))
        self.assertEqual(marked_call["package_starts"], str(marked_dir / "events.starts"))
        self.assertIsNone(marked_call["nested_packages"])
        selection = json.loads((marked_dir / "events.starts").read_text().strip())
        self.assertEqual(selection["packages"], ["fixture/a"])
        self.assertEqual(selection["bounds"], {"GO_TEST_P": 6, "GOMAXPROCS": 1})
        self.assertNotIn("floor", selection)
        raw_path = Path(selection["raw"])
        self.assertEqual(raw_path.parent, marked_dir)
        self.assertTrue(raw_path.exists())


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
    assert "PW_TEST_STAGE_EVENTS" not in os.environ
    assert "PW_TEST_PACKAGE_STARTS" not in os.environ
    # First nested run is unmarked and holds the full grant.
    while not pathlib.Path({str(first_done)!r}).exists():
        time.sleep(0.01)
    # Second (final) nested run opts in, reports selection, launches binaries, and settles one package.
    starts = pathlib.Path(os.environ["PW_TEST_NESTED_PACKAGE_STARTS"])
    raw = pathlib.Path(os.environ["PW_TEST_NESTED_STAGE_RAW"])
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
        # During the first (unmarked) nested run, the full 6-worker grant remains reserved.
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
