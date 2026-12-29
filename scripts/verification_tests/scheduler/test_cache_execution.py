"""Cache eviction and maintenance admission coverage."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import time
import unittest
from unittest.mock import patch

from verification_tests.support import GoFixture

import verification_cache as cache

spec = importlib.util.spec_from_file_location("cache_execution", Path(__file__).resolve().parents[2].joinpath("test-execution.py"))
execution = importlib.util.module_from_spec(spec)
spec.loader.exec_module(execution)


class CacheTests(GoFixture):
    def setUp(self):
        super().setUp()
        self.root = Path(os.environ["GOCACHE"])
        self.root.mkdir()
        self.now = time.time()
        self.sequence = 0
        self.host = self.host_temp

    def go_temp(self, name, age, child_age=None):
        path = self.host / name
        child = self.now - (age if child_age is None else child_age)
        if name.startswith("go-link-"):
            path.mkdir(parents=True)
            obj = path / "go.o"
            obj.write_bytes(b"x" * 4096)
            os.utime(obj, (child, child))
        else:
            (path / "b001").mkdir(parents=True)
            artifact = path / "b001" / "pkg.test"
            artifact.write_bytes(b"x" * 4096)
            os.utime(artifact, (child, child))
            os.utime(path / "b001", (child, child))
        os.utime(path, (self.now - age, self.now - age))
        return path

    def test_abandoned_go_work_is_swept_while_live_and_unrelated_temp_stays(self):
        day = cache.ABANDONED_TEMP_SECONDS
        abandoned = self.go_temp("go-build123", 2 * day)
        linker = self.go_temp("go-link-456", 2 * day)
        building = self.go_temp("go-build789", 2 * day, child_age=60)
        recent = self.go_temp("go-build000", 60)
        unrelated = self.go_temp("lycaon-harness.abc", 2 * day)
        alias = self.host / "go-build-alias"
        alias.symlink_to(unrelated)
        result = cache.sweep_go_temp(self.host, now=self.now)
        self.assertFalse(abandoned.exists())
        self.assertFalse(linker.exists())
        for kept in (building, recent, unrelated, alias):
            self.assertTrue(kept.exists(), kept.name)
        self.assertEqual(result["removed_directories"], 2)
        self.assertGreaterEqual(result["reclaimed_bytes"], 2 * 4096)
        self.assertEqual(result["failures"], [])

    def test_temp_sweep_keeps_non_go_prefixed_and_deeply_fresh_dirs_and_reports_skipped(self):
        day = cache.ABANDONED_TEMP_SECONDS
        old = self.now - 2 * day

        notes = self.host / "go-build-notes"
        notes.mkdir()
        (notes / "todo.txt").write_text("keep")
        os.utime(notes / "todo.txt", (old, old))
        os.utime(notes, (old, old))

        wrong_content = self.host / "go-build999"
        wrong_content.mkdir()
        (wrong_content / "notes.txt").write_text("not go build output")
        os.utime(wrong_content / "notes.txt", (old, old))
        os.utime(wrong_content, (old, old))

        deep_fresh = self.host / "go-build555"
        nested = deep_fresh / "b001" / "sub"
        nested.mkdir(parents=True)
        fresh_file = nested / "active.o"
        fresh_file.write_bytes(b"active")
        os.utime(fresh_file, (self.now - 60, self.now - 60))
        os.utime(nested, (old, old))
        os.utime(deep_fresh / "b001", (old, old))
        os.utime(deep_fresh, (old, old))

        result = cache.sweep_go_temp(self.host, now=self.now)
        self.assertTrue(notes.exists(), "non-numeric go-build-notes must be kept")
        self.assertTrue(wrong_content.exists(), "go-build dir without Go work content must be kept")
        self.assertTrue(deep_fresh.exists(), "go-build dir with fresh nested file must be kept")
        self.assertEqual(result["removed_directories"], 0)
        skipped = result.get("skipped", [])
        self.assertTrue(any("go-build-notes" in item for item in skipped), skipped)
        self.assertTrue(any("go-build999" in item for item in skipped), skipped)

    def test_temp_sweep_runs_once_per_interval_across_runners(self):
        queue = execution.Queue(Path(self.temp.name) / "queue", Path(self.temp.name) / "history")
        environment = dict(os.environ)
        with patch.object(cache, "sweep_go_temp", wraps=cache.sweep_go_temp) as sweep:
            cache.Maintenance(queue, environment).run()
            cache.Maintenance(queue, environment).run()
            self.assertEqual(sweep.call_count, 1)
            state = next(queue.root.glob("go-temp-*.json"))
            state.write_text(json.dumps({"checked_at": time.time() - cache.TEMP_SCAN_INTERVAL - 1}))
            cache.Maintenance(queue, environment).run()
            self.assertEqual(sweep.call_count, 2)

    def test_explicit_maintenance_sweeps_a_named_temp_directory(self):
        abandoned = self.go_temp("go-build123", 2 * cache.ABANDONED_TEMP_SECONDS)
        script = Path(cache.__file__)
        result = subprocess.run([sys.executable, str(script), "--abandoned-temp", str(self.host)],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(abandoned.exists())

    def entry(self, age, executable=False):
        self.sequence += 1
        path = self.root / "00" / (f"{self.sequence:064x}" + "-d")
        path.parent.mkdir(exist_ok=True)
        if executable:
            path.mkdir()
            (path / "fixture.test").write_bytes(b"x" * 4096)
            os.utime(path / "fixture.test", (self.now - 864000, self.now - 864000))
        else:
            path.write_bytes(b"x" * 4096)
        os.utime(path, (self.now - age, self.now - age))
        return path

    def test_pressure_evicts_oldest_to_low_watermark_without_emptying_cache(self):
        oldest, middle, newest = [self.entry(age) for age in (20000, 10000, 6000)]
        unit = cache.allocated(oldest.stat())
        result = cache.trim(self.root, cache.Budget(2 * unit, unit), now=self.now)
        self.assertFalse(oldest.exists())
        self.assertFalse(middle.exists())
        self.assertTrue(newest.exists())
        self.assertEqual(result["after_bytes"], unit)
        self.assertEqual(result["reclaimed_bytes"], 2 * unit)
        self.assertEqual(result["removed_entries"], 2)

    def test_under_budget_preserves_warm_and_old_compilation_entries(self):
        old = self.entry(864000)
        result = cache.trim(self.root, cache.Budget(), now=self.now)
        self.assertTrue(old.exists())
        self.assertEqual(result["removed_entries"], 0)

    def test_recent_executable_uses_directory_access_time_and_reports_pressure(self):
        recent = self.entry(1800, executable=True)
        old = self.entry(10000, executable=True)
        unit = cache.allocated((recent / "fixture.test").stat())
        result = cache.trim(self.root, cache.Budget(unit // 2, unit // 4), now=self.now)
        self.assertTrue((recent / "fixture.test").exists())
        self.assertFalse(old.exists())
        self.assertTrue(result["over_budget"])

    def test_explicit_age_trim_preserves_recently_used_executable_with_old_binary(self):
        recent = self.entry(1800, executable=True)
        old = self.entry(864000)
        cache.trim(self.root, cache.Budget(), now=self.now, unused_seconds=168 * 3600)
        self.assertTrue((recent / "fixture.test").exists())
        self.assertFalse(old.exists())

    def test_unknown_files_fuzz_inputs_and_symlinks_are_untouched(self):
        external = Path(self.temp.name) / "external"
        external.write_text("keep")
        entry = self.entry(10000)
        link = entry.with_name("f" * 64 + "-d")
        link.symlink_to(external)
        linked_bucket = self.root / "01"
        linked_bucket.symlink_to(entry.parent, target_is_directory=True)
        for name in ("README", "trim.txt", "fuzz/corpus", "00/unknown"):
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("keep")
        cache.trim(self.root, cache.Budget(1, 1), now=self.now, unused_seconds=0)
        self.assertEqual(external.read_text(), "keep")
        self.assertTrue(link.is_symlink())
        self.assertTrue(linked_bucket.is_symlink())
        for name in ("README", "trim.txt", "fuzz/corpus", "00/unknown"):
            self.assertEqual((self.root / name).read_text(), "keep")

    def test_access_refreshed_during_scan_is_not_evicted(self):
        entry = self.entry(10000)
        captured = list(cache.cache_entries(self.root))
        os.utime(entry, (self.now, self.now))
        with patch.object(cache, "cache_entries", return_value=iter(captured)):
            result = cache.trim(self.root, cache.Budget(1, 1), now=self.now)
        self.assertTrue(entry.exists())
        self.assertEqual(result["removed_entries"], 0)

    def test_a_scan_serves_every_queue_until_the_interval_passes_or_the_budget_changes(self):
        environment = dict(os.environ)
        queues = [execution.Queue(self.root.parent / name, self.root.parent / "history") for name in ("one", "two")]
        with patch.object(cache, "trim", wraps=cache.trim) as trim:
            for queue in queues:
                cache.Maintenance(queue, environment).run()
            self.assertEqual(trim.call_count, 1)
            cache.Maintenance(queues[0], {**environment, "GOCACHE_MAX_GIB": "10"}).run()
            self.assertEqual(trim.call_count, 2)
            with patch.object(cache.time, "time", return_value=time.time() + cache.SCAN_INTERVAL + 1):
                cache.Maintenance(queues[1], {**environment, "GOCACHE_MAX_GIB": "10"}).run()
            self.assertEqual(trim.call_count, 3)

    def test_a_failed_eviction_is_reported_and_tried_again(self):
        old = self.entry(10000)
        queue = execution.Queue(self.root.parent / "queue", self.root.parent / "history")
        maintenance = cache.Maintenance(queue, dict(os.environ))
        with patch.object(cache.Budget, "environment", return_value=cache.Budget(1, 1)):
            with patch.object(cache, "evict", side_effect=OSError("fixture failure")):
                maintenance.run()
            self.assertTrue(old.exists())
            maintenance.run()
        self.assertFalse(old.exists())

    def test_budget_settings_validate_and_derive_a_smaller_target(self):
        self.assertEqual(cache.Budget.environment({}), cache.Budget())
        self.assertEqual(cache.Budget.environment({"GOCACHE_MAX_GIB": "1"}), cache.Budget(cache.GIB, cache.GIB))
        for values in ({"GOCACHE_MAX_GIB": "0"}, {"GOCACHE_MAX_GIB": "x"},
                       {"GOCACHE_TARGET_GIB": "21"}, {"GOCACHE_TARGET_GIB": "0"}):
            with self.subTest(values=values), self.assertRaises(ValueError):
                cache.Budget.environment(values)


if __name__ == "__main__":
    unittest.main()
