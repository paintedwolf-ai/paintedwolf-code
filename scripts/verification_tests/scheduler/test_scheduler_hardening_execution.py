"""Tests for verification package filtering, job lock retention, and reporting helpers."""

import fcntl
import io
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

SCRIPTS_DIR = Path(__file__).resolve().parents[2]
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import change_report
from ci_policy import timings as ci_timings
import fuzz_plan
import verification_execute
import verification_history
import verification_jobs
from verification_lifecycle import digest as lifecycle_digest
from verification_lifecycle import go_flags
from verification_lifecycle import provenance
from verification_lifecycle import queue_replay


class FakeQueue:
    def __init__(self, history_dir):
        self.history = Path(history_dir)
        self.history.mkdir(parents=True, exist_ok=True)

    def locked(self):
        return self

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False


class SchedulerHardeningTests(unittest.TestCase):
    def test_shared_direct_and_sharded_paths_produce_identical_excluded_packages(self):
        records = [
            {"ImportPath": "github.com/lycaon/lycaon/test/contract/core"},
            {"ImportPath": "github.com/lycaon/lycaon/test/contract/runner"},
            {"ImportPath": "github.com/lycaon/lycaon/test/contract/hosted"},
            {"ImportPath": "github.com/lycaon/lycaon/test/contract/release"},
            {"ImportPath": "github.com/lycaon/lycaon/test/contract/invariants"},
        ]
        stream = "\n".join(json.dumps(r) for r in records) + "\n"
        stage = {
            "name": "test:contract",
            "kind": "go",
            "options": [],
            "flags": ["-count=1"],
            "packages": ["./..."],
            "exclude": r"/(runner|hosted|release)(/|$)",
            "bundled": False,
        }
        want = [
            "github.com/lycaon/lycaon/test/contract/core",
            "github.com/lycaon/lycaon/test/contract/invariants",
        ]

        # Shared path via Executor.packages
        with tempfile.TemporaryDirectory() as tmp:
            runner = verification_execute.Executor.__new__(verification_execute.Executor)
            runner.directory = Path(tmp)
            runner.selections = {}
            runner.exclusions = {}
            runner.measured = {}
            runner.catalog = {"go": {}}

            def fake_run_command(_argv, log, _req_ids, **_kwargs):
                Path(log).write_text(stream, encoding="utf-8")
                return 0

            runner.run_command = fake_run_command
            with mock.patch.dict(os.environ, {"PW_GO_SHARD": ""}, clear=False):
                shared_pkgs = runner.packages(stage, "req-1")

        # Direct unsharded path via direct_packages
        fake_proc = subprocess.CompletedProcess(["go", "list"], 0, stdout=stream, stderr="")
        with mock.patch.object(verification_execute.subprocess, "run", return_value=fake_proc):
            with mock.patch.dict(os.environ, {"PW_GO_SHARD": ""}, clear=False):
                direct_pkgs = verification_execute.direct_packages(stage)
            # Sharded direct path (1/1 covers the full set)
            with mock.patch.dict(os.environ, {"PW_GO_SHARD": "1/1"}, clear=False):
                with mock.patch.object(verification_execute, "measured_durations", return_value={}):
                    sharded_pkgs = sorted(verification_execute.direct_packages(stage))

        self.assertEqual(shared_pkgs, want)
        self.assertEqual(direct_pkgs, want)
        self.assertEqual(sharded_pkgs, want)

    def test_callback_can_wait_for_own_job_while_running(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "repo"
            root.mkdir()
            artifact_dir = Path(tmp) / "artifacts"
            job_id = "d" * 32
            with mock.patch.dict(
                os.environ,
                {"PW_TEST_ARTIFACT_ROOT": str(artifact_dir), "PW_ARTIFACT_ROOT": str(artifact_dir)},
            ):
                jobs_dir = verification_jobs.artifact_root(root) / "jobs"
                job_dir = jobs_dir / job_id
                job_dir.mkdir(parents=True)
                wait_out = Path(tmp) / "wait_result.json"
                probe_code = (
                    "import fcntl, io, json, signal, sys\n"
                    "from contextlib import redirect_stdout\n"
                    "sys.path.insert(0, sys.argv[1])\n"
                    "import verification_jobs\n"
                    "signal.alarm(3)\n"
                    "buf = io.StringIO()\n"
                    "with redirect_stdout(buf):\n"
                    "    rc = verification_jobs.wait(sys.argv[2], sys.argv[3], lambda s: fcntl.flock(s.fileno(), fcntl.LOCK_EX))\n"
                    "open(sys.argv[4], 'w').write(json.dumps({'rc': rc, 'payload': json.loads(buf.getvalue())}))\n"
                )
                callback = [sys.executable, "-c", probe_code, str(SCRIPTS_DIR), str(root), job_id, str(wait_out)]
                (job_dir / "job.json").write_text(
                    json.dumps({"job_id": job_id, "on_complete": callback}),
                    encoding="utf-8",
                )
                fake_child = mock.MagicMock()
                fake_child.wait.return_value = 0

                def lock_file(stream):
                    fcntl.flock(stream.fileno(), fcntl.LOCK_EX)

                real_popen = subprocess.Popen

                def selective_popen(cmd, *args, **kwargs):
                    if len(cmd) > 1 and cmd[1] == "script.py":
                        return fake_child
                    return real_popen(cmd, *args, **kwargs)

                with mock.patch.object(verification_jobs.subprocess, "Popen", side_effect=selective_popen):
                    with mock.patch.object(verification_jobs.sys, "stdout", io.StringIO()):
                        verification_jobs.supervise(
                            str(job_dir), "task", str(root), ["check-fast"], "script.py", lock_file, names=["check-fast"]
                        )

                notification = json.loads((job_dir / "notification.json").read_text(encoding="utf-8"))
                self.assertEqual(notification["exit_code"], 0)
                observed = json.loads(wait_out.read_text(encoding="utf-8"))
                self.assertEqual(observed["rc"], 0)
                self.assertEqual(observed["payload"]["job_id"], job_id)
                self.assertEqual(observed["payload"]["state"], "completed")

    def test_prune_jobs_keeps_job_while_callback_is_running(self):
        with tempfile.TemporaryDirectory() as tmp:
            jobs_dir = Path(tmp) / "jobs"
            jobs_dir.mkdir()
            job_id = "a" * 32
            job_dir = jobs_dir / job_id
            job_dir.mkdir()

            def make_finished_job(name, mtime):
                d = jobs_dir / name
                d.mkdir()
                job_file = d / "job.json"
                job_file.write_text(json.dumps({"job_id": name}), encoding="utf-8")
                os.utime(job_file, (mtime, mtime))
                (d / "result.json").write_text(json.dumps({"job_id": name}), encoding="utf-8")
                return d

            unlocked_old = make_finished_job("b" * 32, 101.0)
            make_finished_job("c" * 32, 200.0)

            prune_report = Path(tmp) / "prune_report.json"
            probe_code = (
                "import json, pathlib, sys\n"
                "sys.path.insert(0, sys.argv[1])\n"
                "import verification_jobs\n"
                "jobs_dir = pathlib.Path(sys.argv[2])\n"
                "own_dir = pathlib.Path(sys.argv[3])\n"
                "unlocked_dir = pathlib.Path(sys.argv[4])\n"
                "verification_jobs.prune_jobs(jobs_dir, keep=1)\n"
                "pathlib.Path(sys.argv[5]).write_text(json.dumps({\n"
                "    'own_exists': own_dir.is_dir(),\n"
                "    'unlocked_exists': unlocked_dir.is_dir(),\n"
                "}))\n"
            )
            callback = [
                sys.executable, "-c", probe_code, str(SCRIPTS_DIR),
                str(jobs_dir), str(job_dir), str(unlocked_old), str(prune_report),
            ]
            job_file = job_dir / "job.json"
            job_file.write_text(json.dumps({"job_id": job_id, "on_complete": callback}), encoding="utf-8")
            os.utime(job_file, (100.0, 100.0))

            fake_child = mock.MagicMock()
            fake_child.wait.return_value = 0

            def lock_file(stream):
                fcntl.flock(stream.fileno(), fcntl.LOCK_EX)

            real_popen = subprocess.Popen

            def selective_popen(cmd, *args, **kwargs):
                if len(cmd) > 1 and cmd[1] == "script.py":
                    return fake_child
                return real_popen(cmd, *args, **kwargs)

            with mock.patch.object(verification_jobs.subprocess, "Popen", side_effect=selective_popen):
                with mock.patch.object(verification_jobs.sys, "stdout", io.StringIO()):
                    verification_jobs.supervise(
                        str(job_dir), "task", tmp, ["check-fast"], "script.py", lock_file, names=["check-fast"]
                    )

            observed = json.loads(prune_report.read_text(encoding="utf-8"))
            self.assertTrue(observed["own_exists"], "prune_jobs deleted a job whose callback was still running")
            self.assertFalse(observed["unlocked_exists"], "prune_jobs did not delete an unlocked old job")
            self.assertTrue((job_dir / "notification.json").is_file())

    def test_vitest_digest_shows_load_failing_file_alongside_test_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            report_path = Path(tmp) / "vitest.json"
            report_path.write_text(
                json.dumps({
                    "success": False,
                    "numTotalTests": 1,
                    "numPassedTests": 0,
                    "numFailedTests": 1,
                    "testResults": [
                        {
                            "name": "src/a.test.ts",
                            "status": "failed",
                            "assertionResults": [
                                {"status": "failed", "fullName": "a fails", "failureMessages": ["expected 1 to be 2"]}
                            ],
                        },
                        {
                            "name": "src/broken_import.test.ts",
                            "status": "failed",
                            "message": "SyntaxError: Unexpected token in broken_import",
                            "assertionResults": [],
                        },
                    ],
                }),
                encoding="utf-8",
            )
            proc = subprocess.run(
                [sys.executable, str(SCRIPTS_DIR / "vitest-digest.py"), "--name", "den:test", "--input", str(report_path)],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 1)
            self.assertIn("src/a.test.ts", proc.stdout)
            self.assertIn("src/broken_import.test.ts", proc.stdout)
            self.assertIn("SyntaxError: Unexpected token in broken_import", proc.stdout)

    def test_timings_publish_sorts_receipts_numerically(self):
        with tempfile.TemporaryDirectory() as tmp:
            receipts = Path(tmp) / "receipts"
            for attempt, secs in ((9, 90.0), (10, 42.0)):
                d = receipts / f"lane-attempt-{attempt}"
                d.mkdir(parents=True)
                (d / "timings.json").write_text(
                    json.dumps({
                        "basis": "setup-and-execution",
                        "finished": True,
                        "lane": "go-unit",
                        "shard": "1/1",
                        "seconds": secs,
                        "packages": {},
                    }),
                    encoding="utf-8",
                )
            out = Path(tmp) / "published.json"
            measured = ci_timings.publish(
                receipts,
                out,
                {"GITHUB_RUN_ID": "123", "SOURCE_SHA": "abc", "SOURCE_TREE": "def"},
            )
            self.assertEqual(measured["lanes"][ci_timings.row_key("go-unit", "1/1")], 42.0)

    def test_fuzz_explore_reports_signal_killed_as_interrupted_and_ordinary_exit_clean(self):
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(fuzz_plan, "GO_MODULE", Path(tmp)):
                # Signal-killed exploration must raise _Interrupted.
                killed = [
                    subprocess.CompletedProcess(["go"], 0),
                    subprocess.CompletedProcess(["go"], -int(signal.SIGTERM), stdout="", stderr=""),
                ]
                with mock.patch.object(fuzz_plan, "go", side_effect=killed):
                    with self.assertRaises(fuzz_plan._Interrupted) as ctx:
                        fuzz_plan.explore("./pkg", "FuzzDemo", 5, ["fuzz"], "1")
                    self.assertEqual(ctx.exception.signum, int(signal.SIGTERM))

                # Ordinary non-zero exit without crashers stays clean (0).
                ordinary = [
                    subprocess.CompletedProcess(["go"], 0),
                    subprocess.CompletedProcess(["go"], 1, stdout="", stderr=""),
                ]
                with mock.patch.object(fuzz_plan, "go", side_effect=ordinary):
                    self.assertEqual(fuzz_plan.explore("./pkg", "FuzzDemo", 5, ["fuzz"], "1"), 0)

    def test_provenance_keeps_resolved_packages_when_target_name_is_duplicated(self):
        stage = {"name": "test:digest", "kind": "go", "options": [], "flags": [], "packages": ["./..."]}
        key = json.dumps(stage, sort_keys=True)
        request = {
            "arguments": ["test:digest", "test:digest"],
            "plan": {"names": ["test:digest", "test:digest"], "stages": [stage, dict(stage)]},
            "provenance": {
                "version": 1,
                "stages": [{"name": "test:digest"}, {"name": "test:digest"}],
            },
        }
        selections = {key: ["github.com/lycaon/lycaon/internal/a"]}
        with mock.patch.object(provenance, "authoritative_tool_spec", return_value=[]):
            with mock.patch.object(provenance, "pinned_tools", return_value={}):
                with mock.patch.object(provenance, "staged_worktree_identities", return_value={}):
                    meta = provenance.receipt_metadata(
                        request, {}, "commit-sha", "tree-sha", selections, Path("/tmp")
                    )
        stages = meta["provenance"]["stages"]
        self.assertEqual(len(stages), 2)
        self.assertEqual(stages[0].get("resolved_packages"), ["github.com/lycaon/lycaon/internal/a"])
        self.assertEqual(stages[1].get("resolved_packages"), ["github.com/lycaon/lycaon/internal/a"])

    def test_queue_replay_collection_uses_observed_stage_end_and_preserves_paused_snapshot(self):
        leases = {"t1": {"kind": "request", "name": "test:digest", "stages": ["test:digest"], "queued_at": 10.0}}
        jobs = [{
            "ticket": "j1",
            "name": "test:digest",
            "members": ["t1"],
            "capture": False,
            "actual": 12.0,
            "end": 20.0,
        }]
        # Projected end (50.0) diverges from observed end (20.0); lease released at observed 22.0.
        transitions = {("j1", "actual"): 40.0, ("j1", "end"): 50.0}
        events = {"t1.lease": [(10.0, "open"), (22.0, None)]}
        rows = queue_replay.waits(leases, jobs, transitions, 0.0, events=events)
        self.assertEqual(rows["t1"]["phases"]["collection"], 2.0)

        # Probe: replay_admissions_snapshot honors paused flag from host_record.
        host_record = {
            "paused": True,
            "capacity": {"workers": 8, "batches": 2},
            "operations": [],
            "requests": [{"admission": {"workers": 2, "locks": [], "shared_locks": []}}],
        }
        replayed = queue_replay.replay_admissions_snapshot(host_record, now=100.0)
        self.assertTrue(replayed["host"]["paused"])

    def test_go_flags_ignores_race_and_concurrency_flags_after_args(self):
        parsed = go_flags.go_flags({}, ["./...", "-args", "-race", "-p", "1"])
        self.assertFalse(parsed.race)
        self.assertFalse(parsed.fixed_width)

    def test_job_digest_returns_last_failure_digest_when_log_starts_with_marker(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            first = lifecycle_digest.MARKER + "\nold failure\n"
            second = lifecycle_digest.MARKER + "\nfinal failure\n"
            (d / "output.log").write_text(first + "intermediate\n" + second, encoding="utf-8")
            got = lifecycle_digest.job_digest(d, {"state": "completed", "exit_code": 1})
            self.assertEqual(got, second)

    def test_job_digest_caps_oversized_output_after_marker_to_budget(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            tail = "".join(f"extra trailing line {i:04d}\n" for i in range(250))
            (d / "output.log").write_text(lifecycle_digest.MARKER + "\nfailure summary\n" + tail, encoding="utf-8")
            got = lifecycle_digest.job_digest(d, {"state": "completed", "exit_code": 1})
            self.assertTrue(got.startswith(lifecycle_digest.MARKER + "\nfailure summary\n"))
            self.assertLessEqual(len(got.encode("utf-8")), lifecycle_digest.budget())

    def test_verification_history_tolerates_non_list_package_entries(self):
        with tempfile.TemporaryDirectory() as tmp:
            q = FakeQueue(tmp)
            verification_history.durations_path(q).write_text(
                json.dumps({"stage": {"packages": {"pkg/a": 123}, "updated_at": 1.0}}),
                encoding="utf-8",
            )
            verification_history.record_package_durations(q, "stage", {"pkg/a": {"exit_code": 0, "elapsed": 2.5}})
            self.assertEqual(verification_history.package_durations(q, "stage")["pkg/a"], 2.5)

    def test_change_report_preserves_carriage_return_in_filenames(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            repo.mkdir()
            subprocess.run(["git", "-C", str(repo), "init", "-q"], check=True)
            (repo / "base.txt").write_text("hi\n", encoding="utf-8")
            subprocess.run(["git", "-C", str(repo), "add", "base.txt"], check=True)
            subprocess.run(
                ["git", "-C", str(repo), "-c", "user.name=T", "-c", "user.email=t@e.invalid", "commit", "-qm", "init"],
                check=True,
            )
            base = subprocess.run(
                ["git", "-C", str(repo), "rev-parse", "HEAD"], capture_output=True, text=True, check=True
            ).stdout.strip()
            cr_tracked = "bad\rname.py"
            cr_untracked = "untracked\rfile.py"
            (repo / cr_tracked).write_text("line1\nline2\n", encoding="utf-8")
            subprocess.run(["git", "-C", str(repo), "add", cr_tracked], check=True)
            subprocess.run(
                ["git", "-C", str(repo), "-c", "user.name=T", "-c", "user.email=t@e.invalid", "commit", "-qm", "add cr"],
                check=True,
            )
            (repo / cr_untracked).write_text("u1\n", encoding="utf-8")

            paths = change_report.changed_paths(repo, base)
            self.assertIn(cr_tracked, paths)
            self.assertIn(cr_untracked, paths)
            added, removed = change_report.added_and_removed(repo, base)
            self.assertIn(cr_tracked, added)
            self.assertIn(cr_untracked, added)
            self.assertEqual(removed, [])
            blobs = change_report.tree_blobs(repo, "HEAD")
            self.assertIn(cr_tracked, blobs)
            lines = change_report.changed_lines(repo, base, [cr_tracked], head="HEAD")
            self.assertEqual(lines, {cr_tracked: {1, 2}})

    def test_change_report_git_and_blob_counts_ignore_foreign_git_dir(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo_a = Path(tmp) / "a"
            repo_b = Path(tmp) / "b"
            for r, name in ((repo_a, "a.txt"), (repo_b, "b.txt")):
                r.mkdir()
                subprocess.run(["git", "-C", str(r), "init", "-q"], check=True)
                (r / name).write_text("hi\n", encoding="utf-8")
                subprocess.run(["git", "-C", str(r), "add", name], check=True)
                subprocess.run(
                    ["git", "-C", str(r), "-c", "user.name=T", "-c", "user.email=t@e.invalid", "commit", "-qm", "init"],
                    check=True,
                )
            blobs = change_report.tree_blobs(repo_b, "HEAD")
            with mock.patch.dict(os.environ, {"GIT_DIR": str(repo_a / ".git"), "GIT_WORK_TREE": str(repo_a)}):
                files = change_report.git(repo_b, "ls-files").stdout.strip().splitlines()
                self.assertEqual(files, ["b.txt"])
                counts = change_report.blob_line_counts(repo_b, {"b.txt": blobs["b.txt"]})
                self.assertEqual(counts, {"b.txt": 1})


if __name__ == "__main__":
    unittest.main()
