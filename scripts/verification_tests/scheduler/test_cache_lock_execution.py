"""Builds of every queue keep the cache entries they can hold while others are evicted."""

import json
import os
from pathlib import Path
import subprocess
import sys
import time
from unittest.mock import patch

import verification_cache as cache
from verification_lifecycle.cache_lock import elapsed_seconds, oldest_reader_started, report_unavailable, stage_cache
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
        now = time.time()
        self.assertLess(oldest_reader_started(self.cache, now), now)
        other = support.execution.Queue(self.root / "other-queue", self.root / "other-history")
        with patch.object(cache.Budget, "environment", return_value=cache.Budget(1, 1)):
            cache.Maintenance(other, self.env).run()
        self.assertFalse(self.entry.exists())
        self.release.touch()
        self.collect(process)
        self.assertEqual(oldest_reader_started(self.cache, now), now)

    def test_a_digest_is_a_reader_and_its_cache_is_trimmed_meanwhile(self):
        self.check_reader("test:digest", "--", "./good")

    def test_a_task_is_a_reader_and_its_cache_is_trimmed_meanwhile(self):
        self.check_reader("lint")

    def test_a_standalone_command_is_a_reader_and_its_cache_is_trimmed_meanwhile(self):
        self.check_reader("test:exclusive")

    def test_the_last_inherited_descriptor_ends_a_reader(self):
        now = time.time()
        with stage_cache(self.env, "lint") as descriptors, stage_cache(self.env, "go"):
            inherited = os.dup(descriptors[0])
        try:
            self.assertLess(oldest_reader_started(self.cache, now), now)
        finally:
            os.close(inherited)
        with stage_cache(self.env, "gocache:trim"):
            self.assertEqual(oldest_reader_started(self.cache, now), now)

    def test_what_a_long_build_can_hold_outlives_the_last_hour(self):
        now = time.time()
        os.utime(self.entry, (now - 7000, now - 7000))
        unneeded = self.entry.with_name("1" * 64 + "-d")
        unneeded.write_bytes(b"x" * 4096)
        os.utime(unneeded, (now - 7300, now - 7300))
        listing = subprocess.CompletedProcess([], 0, stdout="   02:03\n 01:00:00\n", stderr="")
        with patch.object(subprocess, "run", return_value=listing), \
                patch("verification_lifecycle.cache_lock.lease_holders", return_value={71, 72}):
            result = cache.trim(self.cache, cache.Budget(1, 1), now=now, unused_seconds=0)
        self.assertTrue(result["over_budget"])
        self.assertTrue(self.entry.exists())
        self.assertFalse(unneeded.exists())
        self.assertEqual(cache.trim(self.cache, cache.Budget(1, 1), now=now)["removed_entries"], 1)

    def test_unknown_readers_keep_the_whole_cache(self):
        failed = subprocess.CompletedProcess([], 2, stdout="", stderr="fixture")
        with patch.object(subprocess, "run", return_value=failed), \
                patch("verification_lifecycle.cache_lock.lease_holders", return_value={71}), \
                self.assertRaisesRegex(OSError, "fixture"):
            cache.trim(self.cache, cache.Budget(1, 1))
        self.assertTrue(self.entry.exists())

    def test_running_times_of_every_length_are_read(self):
        for text, seconds in (("00:07", 7), ("02:03", 123), ("01:00:01", 3601), ("2-03:00:00", 183600)):
            with self.subTest(text=text):
                self.assertEqual(elapsed_seconds(text), seconds)

    def test_status_reports_a_cache_that_stays_over_budget_until_a_trim_reaches_it(self):
        other = support.execution.Queue(self.root / "other-queue", self.root / "other-history")
        maintenance = cache.Maintenance(other, self.env)
        recent = time.time()
        os.utime(self.entry, (recent, recent))
        budget = cache.Budget(1, 1)

        def advisories():
            command = [sys.executable, str(support.SCRIPT), "status"]
            status = json.loads(subprocess.check_output(command, env=self.env, text=True))
            return [row for row in status["advisories"] if row["code"] == "go_cache_over_budget"]

        for i in range(4):
            self.assertEqual(advisories(), [])
            now = 200 + i * cache.SCAN_INTERVAL
            if i % 2 == 0:
                cache.trim(self.cache, budget, now=now)
            else:
                with patch.object(cache.time, "time", return_value=now), \
                        patch.object(cache.Budget, "environment", return_value=budget):
                    maintenance.run()
        alert, = advisories()
        self.assertEqual((alert["over_budget_since"], alert["last_trim_at"], alert["holder_pids"]), (200, 380, []))
        self.assertTrue(self.entry.exists())
        cache.trim(self.cache, cache.Budget(), now=500)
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
