"""Eviction beside running work: every queue's operations keep what they can hold, and nothing waits."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
from unittest.mock import patch

import verification_cache as cache
from verification_lifecycle.cache_use import cache_advisories, register_queue, report_unavailable, running_since
from verification_resources import Reservation
from verification_tests import support

HOUR = 3600
EVERYTHING = cache.Budget(1, 1)


def running(queue):
    return Reservation(queue, support.execution.lock_file, "fixture", "Active build", {"locks": [], "workers": 1}, 1)


class RunningOperationTests(support.GoFixture):
    def setUp(self):
        super().setUp()
        self.cache = Path(os.environ["GOCACHE"])
        self.cache.mkdir()
        self.queue = self.other_queue("queue")

    def other_queue(self, name):
        queue = support.execution.Queue(self.root / name, self.root / f"{name}-history")
        register_queue(self.cache, queue.root)
        return queue

    def entry(self, digit, renewed):
        path = self.cache / "00" / (digit * 64 + "-d")
        path.parent.mkdir(exist_ok=True)
        path.write_bytes(b"x" * 4096)
        os.utime(path, (renewed, renewed))
        return path

    def test_an_operation_of_any_queue_keeps_what_it_can_hold(self):
        started = time.time()
        for name in ("queue", "second-queue"):
            with self.subTest(queue=name), running(self.other_queue(name)) as operation:
                self.assertTrue(operation.try_acquire())
                # Go left this entry's time alone when the operation used it in its first minute.
                held = self.entry("1", started - HOUR + 60)
                unused = self.entry("2", started - HOUR - 60)
                result = cache.trim(self.cache, EVERYTHING, now=started + 5 * HOUR, unused_seconds=0)
                self.assertTrue(held.exists())
                self.assertFalse(unused.exists())
                self.assertTrue(result["over_budget"])
                self.assertEqual(result["oldest_operation_started_at"], operation.entry["started_at"])
            cache.trim(self.cache, EVERYTHING, now=started + 5 * HOUR)
            self.assertFalse(held.exists())

    def test_a_process_that_outlives_its_operation_keeps_its_entries(self):
        with running(self.queue) as operation:
            self.assertTrue(operation.try_acquire())
            inherited = os.dup(operation.file.fileno())
        try:
            self.assertEqual(running_since(self.queue.root), [operation.entry["started_at"]])
        finally:
            os.close(inherited)
        self.assertEqual(running_since(self.queue.root), [])

    def test_a_queued_operation_holds_nothing(self):
        with running(self.queue):
            self.assertEqual(running_since(self.queue.root), [])

    def test_an_operation_that_cannot_be_read_stops_the_eviction(self):
        unused = self.entry("1", 1)
        with running(self.queue) as operation:
            self.assertTrue(operation.try_acquire())
            for content in ("{", json.dumps({"state": "running"})):
                operation.path.write_text(content)
                with self.subTest(content=content):
                    with self.assertRaises(ValueError):
                        cache.trim(self.cache, EVERYTHING)
                    self.assertEqual([row["code"] for row in cache_advisories(os.environ)], ["go_cache_trim_failed"])
            self.assertTrue(unused.exists())
        cache.trim(self.cache, cache.Budget())
        self.assertEqual(list(cache_advisories(os.environ)), [])

    def test_a_requested_trim_sees_its_queue_in_a_cache_no_run_has_named(self):
        queue = support.execution.Queue(self.root / "unnamed", self.root / "unnamed-history")
        with running(queue) as operation:
            self.assertTrue(operation.try_acquire())
            started = time.time() - 5 * HOUR
            operation.path.write_text(json.dumps({**operation.entry, "started_at": started}))
            held, unused = self.entry("1", started), self.entry("2", started - 2 * HOUR)
            with patch.dict(os.environ, {"PW_TEST_EXECUTION_ROOT": str(queue.root)}), \
                    patch.object(sys, "argv", ["verification_cache.py", str(self.cache), "--unused-hours", "0"]):
                cache.main()
            self.assertTrue(held.exists())
            self.assertFalse(unused.exists())

    def test_a_removed_fixture_queue_is_forgotten(self):
        shutil.rmtree(self.other_queue("gone").root)
        unused = self.entry("1", 1)
        cache.trim(self.cache, EVERYTHING)
        self.assertFalse(unused.exists())

    def test_status_names_the_operation_that_keeps_the_cache_over_its_limit(self):
        self.entry("1", time.time())
        with running(self.queue) as operation:
            self.assertTrue(operation.try_acquire())
            cache.trim(self.cache, EVERYTHING)
            advisory, = cache_advisories(os.environ)
            self.assertEqual((advisory["code"], advisory["oldest_operation_started_at"]),
                             ("go_cache_over_limit", operation.entry["started_at"]))
        cache.trim(self.cache, cache.Budget())
        self.assertEqual(list(cache_advisories(os.environ)), [])

    def test_only_one_eviction_runs_and_the_next_finishes_an_abandoned_removal(self):
        unused = self.entry("1", 1)
        abandoned = self.entry("2", 1).rename(self.cache / "00" / ("2" * 64 + "-d" + cache.EVICTING))
        with cache.eviction_lock(self.cache) as held:
            self.assertTrue(held)
            self.assertIn("skipped", cache.trim(self.cache, EVERYTHING))
            self.assertTrue(unused.exists())
            self.assertTrue(abandoned.exists())
        cache.trim(self.cache, EVERYTHING)
        self.assertFalse(unused.exists())
        self.assertFalse(abandoned.exists())

    def test_a_use_between_the_check_and_the_removal_puts_the_entry_back(self):
        for directory in (False, True):
            with self.subTest(directory=directory):
                path = self.entry("1", 1)
                if directory:
                    path.unlink()
                    path.mkdir()
                    (path / "fixture.test").write_bytes(b"x" * 4096)
                    os.utime(path, (1, 1))
                rename = Path.rename

                def use_first(source, target, path=path, rename=rename):
                    if source == path:
                        os.utime(path)
                    return rename(source, target)

                with patch.object(Path, "rename", use_first):
                    result = cache.trim(self.cache, EVERYTHING)
                self.assertTrue(path.exists())
                self.assertEqual(result["removed_entries"], 0)
                shutil.rmtree(path) if directory else path.unlink()

    def test_unsupported_platform_never_evicts(self):
        with patch.object(os, "name", "nt"), patch.object(cache, "evict") as evict:
            result = cache.trim(self.cache, cache.Budget(), unused_seconds=0)
        self.assertEqual(result["skipped"], "unsupported platform")
        evict.assert_not_called()

    def test_go_resolution_errors_leave_a_non_go_run_usable_and_log_once(self):
        failures = [FileNotFoundError(), subprocess.CalledProcessError(1, "go"), subprocess.TimeoutExpired("go", 30)]
        report_unavailable.cache_clear()
        self.addCleanup(report_unavailable.cache_clear)
        with patch.object(subprocess, "check_output", side_effect=failures), patch("builtins.print") as report:
            for _ in failures:
                self.assertIsNone(cache.Maintenance(self.queue, {}).root)
            self.assertEqual(report.call_count, 1)
        self.assertIsNone(cache.Maintenance(self.queue, {"GOCACHE": "off"}).root)


class RealGoTests(support.GoFixture):
    """The pinned Go command decides which entries a build holds and when it renews them."""

    def setUp(self):
        super().setUp()
        # Ages, operation starts and evictions share this moment, so a slow command changes none of them.
        self.now = int(time.time())
        self.cache = Path(os.environ["GOCACHE"])
        self.queue = support.execution.Queue(self.root / "queue", self.root / "history")
        self.maintenance = cache.Maintenance(self.queue, dict(os.environ))
        self.module = self.root / "module"
        for name, body in (("held", "package held\n\nfunc Value() int { return 1 }\n"),
                           ("unused", "package unused\n\nfunc Value() string { return \"unused\" }\n"),
                           ("importer", "package importer\n\nimport \"fixture/held\"\n\nvar Value = held.Value()\n")):
            (self.module / name).mkdir(parents=True)
            (self.module / name / f"{name}.go").write_text(body)
        lycaon = support.SCRIPT.parent.parent / "lycaon"
        version = next(line for line in (lycaon / "go.mod").read_text().splitlines() if line.startswith("go "))
        (self.module / "go.mod").write_text(f"module fixture\n\n{version}\n")
        goroot = subprocess.check_output(["go", "env", "GOROOT"], cwd=lycaon, text=True).strip()
        self.go = str(Path(goroot) / "bin" / "go")
        self.env = {**os.environ, "GOFLAGS": "", "GOWORK": "off"}

    def export(self, package):
        return Path(subprocess.check_output([self.go, "list", "-export", "-f", "{{.Export}}", f"./{package}"],
                                            cwd=self.module, env=self.env, text=True).strip())

    def age(self, seconds, pattern="*"):
        renewed = self.now - seconds
        for path in self.cache.glob(f"[0-9a-f][0-9a-f]/{pattern}"):
            os.utime(path, (renewed, renewed))

    def start(self, operation):
        with patch.object(time, "time", return_value=self.now):
            self.assertTrue(operation.try_acquire())

    def test_a_build_that_runs_across_an_eviction_finds_everything_it_holds(self):
        for minutes in (59, 61, 600):
            with self.subTest(minutes_since_last_use=minutes):
                exports = {name: self.export(name) for name in ("held", "unused")}
                self.age(minutes * 60)
                with running(self.queue) as operation:
                    self.start(operation)
                    held = self.export("held")
                    contents = held.read_bytes()
                    result = cache.trim(self.cache, EVERYTHING, now=self.now + 5 * HOUR)
                    self.assertEqual(held.read_bytes(), contents)
                    # Entries used in the hour before the operation are kept, because Go does not renew those.
                    self.assertEqual(exports["unused"].exists(), minutes < 60)
                    self.assertEqual(result["removed_entries"] > 0, minutes > 60)
                    config = self.root / "importcfg"
                    config.write_text(f"packagefile fixture/held={held}\n")
                    subprocess.run([self.go, "tool", "compile", "-p", "fixture/importer", "-importcfg", str(config),
                                    "-o", str(self.root / "importer.a"), "importer/importer.go"],
                                   cwd=self.module, env=self.env, check=True)

    def test_a_build_admitted_while_an_eviction_removes_entries_keeps_what_it_uses(self):
        remove = cache.remove_unused
        for minutes in (59, 91, 600):
            with self.subTest(minutes_since_last_use=minutes), running(self.queue) as operation:
                unused = self.export("unused")
                self.export("held")
                self.age(minutes * 60)
                held = []

                def build_first(entry, held=held, operation=operation):
                    if not held:
                        self.start(operation)
                        held.append(self.export("held"))
                    return remove(entry)

                # The eviction has already read which operations run and listed the entries.
                with patch.object(cache, "remove_unused", build_first):
                    cache.trim(self.cache, EVERYTHING, now=self.now)
                    self.assertEqual(bool(held), minutes > 90)
                self.assertEqual(unused.exists(), minutes < 90)
                self.assertTrue(all(path.exists() for path in held))

    def test_go_renews_an_old_output_that_a_new_action_reproduces(self):
        export = self.export("held")
        for action in self.cache.glob("[0-9a-f][0-9a-f]/*-a"):
            action.unlink()
        self.age(2 * HOUR)
        self.assertEqual(self.export("held"), export)
        self.assertGreaterEqual(export.stat().st_mtime, self.now)


class BatchEvictionTests(support.BatchFixture):
    def test_an_eviction_does_not_wait_for_a_running_stage(self):
        root = Path(self.env["GOCACHE"])
        now = time.time()
        paths = {}
        for digit, renewed in (("1", now - 60), ("2", 1)):
            path = root / "00" / (digit * 64 + "-d")
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b"x" * 4096)
            os.utime(path, (renewed, renewed))
            paths[digit] = path
        self.hold.touch()
        process = self.start("test:digest", "--", "./good")
        self.await_condition(lambda: bool(self.queue.status()["runs"]), process)
        self.queue.resume()
        self.await_condition(lambda: bool(self.records()), process)
        command = [sys.executable, cache.__file__, str(root), "--unused-hours", "0"]
        subprocess.run(command, env=self.env, check=True)
        self.assertTrue(paths["1"].exists())
        self.assertFalse(paths["2"].exists())
        self.release.touch()
        self.collect(process)
