"""Cross-queue readers keep their export data through scheduled and explicit eviction."""

import json
import os
from pathlib import Path
import subprocess
import sys
from unittest.mock import patch

import verification_cache as cache
from verification_lifecycle.cache_lock import HISTORY, holder_pids, report_unavailable, stage_cache
from verification_tests import support


class CacheReaderTests(support.BatchFixture):
    def setUp(self):
        super().setUp()
        self.cache = Path(self.env["GOCACHE"])
        self.entry = self.cache / "00" / ("0" * 64 + "-d")
        self.entry.parent.mkdir(parents=True, exist_ok=True)
        self.entry.write_bytes(b"x" * 4096)
        os.utime(self.entry, (1, 1))

    def check_reader(self, *args):
        self.hold.touch()
        process = self.start(*args)
        self.await_condition(lambda: bool(self.queue.status()["runs"]), process)
        self.queue.resume()
        self.await_condition(lambda: bool(self.records()), process)
        other = support.execution.Queue(self.root / "other-queue", self.root / "other-history")
        maintenance = cache.Maintenance(other, self.env)
        budget = cache.Budget(1, 1)
        with patch.object(cache.Budget, "environment", return_value=budget):
            maintenance.scheduled("another-batch")
        state = json.loads((self.cache / HISTORY).read_text())
        self.assertEqual(state["skip_count"], 1)
        self.assertTrue(self.entry.exists())
        command = [sys.executable, cache.__file__, str(self.cache), "--unused-hours", "0"]
        subprocess.run(command, env=self.env, check=True)
        self.assertEqual(self.entry.read_bytes(), b"x" * 4096)
        self.release.touch()
        self.collect(process)
        if args[0] != "test:exclusive":
            stages, = (self.artifacts / "verification").glob("*/stages.json")
            stage, = json.loads(stages.read_text())
            wait = stage["cache_lock_wait"]
            self.assertLessEqual(stage["started_at"], wait["started_at"])
            self.assertLessEqual(wait["started_at"], wait["finished_at"])
            self.assertLessEqual(wait["finished_at"], stage["finished_at"])
        subprocess.run(command, env=self.env, check=True)
        self.assertFalse(self.entry.exists())

    def test_digest_protects_exports(self):
        self.check_reader("test:digest", "--", "./good")

    def test_task_protects_exports(self):
        self.check_reader("lint")

    def test_standalone_command_protects_exports(self):
        self.check_reader("test:exclusive")

    def test_last_inherited_descriptor_releases_the_cache(self):
        with stage_cache(self.env, "lint") as descriptors, stage_cache(self.env, "go"):
            inherited = os.dup(descriptors[0])
        try:
            result = cache.trim(self.cache, cache.Budget(), unused_seconds=0)
            self.assertEqual(result["skipped"], "cache busy")
            self.assertTrue(self.entry.exists())
        finally:
            os.close(inherited)
        with stage_cache(self.env, "gocache:trim"):
            self.assertEqual(cache.trim(self.cache, cache.Budget(), unused_seconds=0)["removed_entries"], 1)

    def test_status_combines_explicit_and_automatic_skips_across_queues_until_success(self):
        other = support.execution.Queue(self.root / "other-queue", self.root / "other-history")
        scheduled = cache.Maintenance(other, self.env)
        budget = cache.Budget(1, 1)
        cache.trim(self.cache, cache.Budget(), now=100)

        def advisories():
            command = [sys.executable, str(support.SCRIPT), "status"]
            status = json.loads(subprocess.check_output(command, env=self.env, text=True))
            return [row for row in status["advisories"] if row["code"] == "go_cache_busy"]

        with stage_cache(self.env, "go"):
            for i in range(4):
                now = 200 + i * cache.SCAN_INTERVAL
                if i % 2 == 0:
                    result = cache.trim(self.cache, budget, now=now, unused_seconds=0)
                    self.assertEqual(result["skipped"], "cache busy")
                else:
                    with patch.object(cache.time, "time", return_value=now), \
                            patch.object(cache.Budget, "environment", return_value=budget):
                        scheduled.scheduled("another-batch")
                state = json.loads((self.cache / HISTORY).read_text())
                self.assertEqual((state["skip_count"], state["last_trim_at"]), (i + 1, 100))
                if i < 3:
                    self.assertEqual(advisories(), [])
            alert, = advisories()
            self.assertEqual((alert["skipped_since"], alert["last_trim_at"], alert["skip_count"]), (200, 100, 4))
            self.assertTrue(self.entry.exists())
            cooldown = json.loads(scheduled.state_path(budget).read_text())
            self.assertFalse(cooldown.keys() & state.keys())
            self.assertFalse(list(self.queue.root.glob("go-cache-*.json")))
        cache.trim(self.cache, budget, now=500, unused_seconds=0)
        self.assertFalse(self.entry.exists())
        self.assertEqual(json.loads((self.cache / HISTORY).read_text()), {"last_trim_at": 500})
        self.assertEqual(advisories(), [])


class CacheSharingTests(support.GoFixture):
    def test_unsupported_platform_never_evicts(self):
        with patch.object(os, "name", "nt"), patch.object(cache, "evict") as evict:
            with stage_cache(os.environ, "go") as readers:
                self.assertEqual(readers, ())
            result = cache.trim(self.root, cache.Budget(), unused_seconds=0)
        self.assertEqual(result["skipped"], "unsupported platform")
        evict.assert_not_called()

    def test_go_resolution_errors_leave_a_non_go_stage_runnable_and_log_once(self):
        failures = [FileNotFoundError(), subprocess.CalledProcessError(1, "go"), subprocess.TimeoutExpired("go", 30)]
        report_unavailable.cache_clear()
        self.addCleanup(report_unavailable.cache_clear)
        with patch.object(subprocess, "check_output", side_effect=failures), patch("builtins.print") as report:
            for _ in failures:
                with stage_cache({}, "frontend") as readers:
                    self.assertEqual(readers, ())
            self.assertEqual(report.call_count, 1)
        with stage_cache({"GOCACHE": "off"}, "frontend") as readers:
            self.assertEqual(readers, ())

    def test_holder_diagnostics_match_only_the_locks_device_and_inode(self):
        path = self.root / "lock"
        path.touch()
        info = path.stat()
        key = f"{os.major(info.st_dev):02x}:{os.minor(info.st_dev):02x}:{info.st_ino}"
        locks = f"1: FLOCK ADVISORY READ 71 {key} 0 EOF\n2: FLOCK ADVISORY READ 22 {key}0 0 EOF"
        with patch.object(Path, "read_text", return_value=locks):
            self.assertEqual(holder_pids(path), [71])
        with patch.object(Path, "read_text", side_effect=FileNotFoundError), patch.object(subprocess, "run") as run:
            run.return_value.stdout = "34\n72\n34\n"
            self.assertEqual(holder_pids(path), [34, 72])
            run.side_effect = FileNotFoundError
            self.assertEqual(holder_pids(path), [])
