"""Cross-queue readers keep their export data through scheduled and explicit eviction."""

import json
import os
from pathlib import Path
import subprocess
import sys
from unittest.mock import Mock, patch

import verification_cache as cache
from verification_lifecycle.cache_lock import cache_lock, stage_cache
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
        state = json.loads(maintenance.state_path(budget).read_text())
        self.assertEqual(state["skipped"], "cache busy")
        self.assertEqual(state["removed_entries"], 0)
        command = [sys.executable, cache.__file__, str(self.cache), "--unused-hours", "0"]
        subprocess.run(command, env=self.env, check=True)
        self.assertEqual(self.entry.read_bytes(), b"x" * 4096)
        self.release.touch()
        self.collect(process)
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


class CacheSharingTests(support.GoFixture):
    def test_windows_readers_share_and_a_busy_writer_skips(self):
        api = Mock()
        busy = PermissionError()
        busy.winerror = 32
        api.CreateFile.side_effect = [busy, 41, 42, busy, 43]
        with patch.dict(sys.modules, _winapi=api), patch.object(os, "name", "nt"), patch("time.sleep"):
            with cache_lock(self.root, exclusive=False), cache_lock(self.root, exclusive=False):
                with cache_lock(self.root, exclusive=True) as acquired:
                    self.assertIsNone(acquired)
            with cache_lock(self.root, exclusive=True) as acquired:
                self.assertIsNotNone(acquired)
        self.assertEqual([call.args[2] for call in api.CreateFile.call_args_list], [1, 1, 1, 0, 0])
        self.assertEqual([call.args[0] for call in api.CloseHandle.call_args_list], [42, 41, 43])

    def test_no_go_installation_or_disabled_cache_creates_no_lease(self):
        with patch.object(subprocess, "check_output", side_effect=FileNotFoundError):
            with stage_cache({}, "frontend") as descriptors:
                self.assertEqual(descriptors, ())
        with stage_cache({"GOCACHE": "off"}, "frontend") as descriptors:
            self.assertEqual(descriptors, ())
