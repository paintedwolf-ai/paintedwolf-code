import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class GoDigestTests(unittest.TestCase):
    def digest(self, events, directory, process_code=0, lines=None):
        options = [] if lines is None else ["--lines", str(lines)]
        return subprocess.run(
            [sys.executable, str(Path(__file__).resolve().parents[2].joinpath("test-digest.py")), "--process-rc", str(process_code), *options],
            input="\n".join(json.dumps(event) for event in events),
            text=True, capture_output=True,
            env={**os.environ, "LAST_RUN_DIR": directory}, check=False,
        )

    def test_long_failures_keep_assertion_context_and_final_cleanup_error(self):
        for names in (("TestMount",), ("TestMount/child",), ("TestMount/one", "TestMount/two")):
            with self.subTest(names=names), tempfile.TemporaryDirectory() as directory:
                events = []
                for name in names:
                    text = [f"{name} assertion context", *(f"{name} observation {i}" for i in range(20)),
                            f"{name} cleanup: device or resource busy"]
                    events.extend({"Package": "fixture/mount", "Test": name, "Action": "output", "Output": line + "\n"}
                                  for line in text)
                    events.append({"Package": "fixture/mount", "Test": name, "Action": "fail"})
                events.append({"Package": "fixture/mount", "Action": "fail"})
                result = self.digest(events, directory)
                self.assertEqual(result.returncode, 1, result.stderr)
                for name in names:
                    self.assertIn(f"{name} assertion context", result.stdout)
                    self.assertIn(f"{name} cleanup: device or resource busy", result.stdout)
                    self.assertNotIn(f"{name} observation 10\n", result.stdout)
                diagnostic = [line for line in result.stdout.splitlines()
                              if "assertion context" in line or " observation " in line
                              or "cleanup:" in line or "lines omitted" in line]
                self.assertEqual(len(diagnostic), 12 * len(names))

    def test_small_failure_line_budgets_remain_bounded_and_keep_final_error(self):
        with tempfile.TemporaryDirectory() as directory:
            for count in (2, 8):
                text = ["assertion context", *(f"observation {i}" for i in range(count - 2)), "cleanup error"]
                events = [{"Package": "fixture/mount", "Test": "TestMount", "Action": "output", "Output": line + "\n"}
                          for line in text]
                events += [{"Package": "fixture/mount", "Test": "TestMount", "Action": "fail"},
                           {"Package": "fixture/mount", "Action": "fail"}]
                for limit in (0, 1, 2, 3, 12):
                    with self.subTest(count=count, limit=limit):
                        result = self.digest(events, directory, lines=limit)
                        self.assertEqual(result.returncode, 1, result.stderr)
                        shown = [line.strip() for line in result.stdout.splitlines()
                                 if line.strip() in text or "lines omitted" in line]
                        self.assertLessEqual(len(shown), limit)
                        self.assertEqual("cleanup error" in shown, limit > 0)
                        if count <= limit:
                            self.assertEqual(shown, text)

    def test_empty_malformed_and_incomplete_captures_never_pass(self):
        cases = [[], [[]], [{"Package": [], "Action": "pass"}],
                 [{"Package": "example/test", "Action": "start"}],
                 [{"Package": "example/test", "Test": "TestOne", "Action": "pass"}]]
        with tempfile.TemporaryDirectory() as directory:
            for events in cases:
                with self.subTest(events=events):
                    result = self.digest(events, directory)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertNotIn("✓", result.stdout)
                    self.assertNotIn("Traceback", result.stderr)

    def test_process_failure_overrides_completed_package_events(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest([{"Package": "example/test", "Action": "pass"}], directory, 137)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Go exited with status 137", result.stdout)
            self.assertNotIn("✓", result.stdout)

    def test_report_distinguishes_executed_skipped_and_no_test_packages(self):
        events = [
            {"Package": "fixture/ran", "Test": "TestRan", "Action": "run"},
            {"Package": "fixture/ran", "Test": "TestRan", "Action": "pass"},
            {"Package": "fixture/ran", "Action": "pass"},
            {"Package": "fixture/skipped", "Test": "TestResource", "Action": "run"},
            {"Package": "fixture/skipped", "Test": "TestResource", "Action": "skip"},
            {"Package": "fixture/skipped", "Action": "pass"},
            {"Package": "fixture/no_tests", "Action": "skip"},
        ]
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest(events, directory)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("test and subtest results: 1 passed, 0 failed, 1 skipped", result.stdout)
        self.assertIn("1 package with no captured test results", result.stdout)

    def test_report_names_every_skipped_test_with_its_message(self):
        skipped = [
            {"Package": "fixture/a", "Test": "TestGated", "Action": "run"},
            {"Package": "fixture/a", "Test": "TestGated", "Action": "output",
             "Output": "    gate_test.go:9: this host provides no confinement\n"},
            {"Package": "fixture/a", "Test": "TestGated", "Action": "output", "Output": "--- SKIP: TestGated (0.00s)\n"},
            {"Package": "fixture/a", "Test": "TestGated", "Action": "skip"},
            {"Package": "fixture/a", "Test": "TestSilent", "Action": "run"},
            {"Package": "fixture/a", "Test": "TestSilent", "Action": "skip"},
            {"Package": "fixture/a", "Action": "pass"},
        ]
        failing = [
            {"Package": "fixture/b", "Test": "TestBroken", "Action": "run"},
            {"Package": "fixture/b", "Test": "TestBroken", "Action": "fail"},
            {"Package": "fixture/b", "Action": "fail"},
        ]
        for events in (skipped, skipped + failing):
            with self.subTest(failing=len(events) > len(skipped)), tempfile.TemporaryDirectory() as directory:
                result = self.digest(events, directory)
            self.assertIn("skipped fixture/a TestGated: gate_test.go:9: this host provides no confinement",
                          result.stdout)
            self.assertIn("skipped fixture/a TestSilent\n", result.stdout)

    def test_all_skipped_and_no_test_reports_never_claim_executed_tests(self):
        cases = [
            ([{"Package": "fixture/no_tests", "Action": "skip"}], 0, 1),
            ([{"Package": "fixture/filtered", "Action": "pass"}], 0, 1),
            ([{"Package": "fixture/build_failed", "Action": "fail"}], 0, 1),
            ([{"Package": "fixture/skipped", "Test": "TestResource", "Action": "skip"},
              {"Package": "fixture/skipped", "Action": "pass"}], 1, 0),
        ]
        with tempfile.TemporaryDirectory() as directory:
            for events, skipped, empty in cases:
                with self.subTest(events=events):
                    result = self.digest(events, directory)
                    expected_status = 1 if events[-1]["Action"] == "fail" else 0
                    self.assertEqual(result.returncode, expected_status, result.stderr)
                    self.assertIn(f"test and subtest results: 0 passed, 0 failed, {skipped} skipped", result.stdout)
                    self.assertIn(f"{empty} package", result.stdout)

    def test_repeated_test_and_subtest_completions_are_not_deduplicated(self):
        events = [{"Package": "fixture/repeated", "Test": name, "Action": "pass"}
                  for _ in range(2) for name in ("TestRepeated/child", "TestRepeated")]
        events.append({"Package": "fixture/repeated", "Action": "pass"})
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest(events, directory)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("test and subtest results: 4 passed, 0 failed, 0 skipped", result.stdout)
        self.assertIn("0 packages with no captured test results", result.stdout)

    def test_skipped_package_establishes_completion(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest([{"Package": "example/test", "Action": "skip"}], directory)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_wait_advisory_output_is_not_parsed_as_failure_or_pending_wait(self):
        advisory = json.dumps({"type": "wait_advisory", "id": 1, "test": "TestEarlyRecovered",
                               "step": "session_idle_publication"})
        passing = [
            {"Package": "fixture/a", "Test": "TestEarlyRecovered", "Action": "run"},
            {"Package": "fixture/a", "Test": "TestEarlyRecovered", "Action": "output",
             "Output": f"wait advisory: {advisory}\n"},
            {"Package": "fixture/a", "Test": "TestEarlyRecovered", "Action": "pass"},
            {"Package": "fixture/a", "Action": "pass"},
        ]
        with tempfile.TemporaryDirectory() as directory:
            ok = self.digest(passing, directory)
            self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)
            self.assertIn("1 passed, 0 failed, 0 skipped", ok.stdout)

        failing = [
            {"Package": "fixture/a", "Test": "TestEarlyRecovered", "Action": "run"},
            {"Package": "fixture/a", "Test": "TestEarlyRecovered", "Action": "output",
             "Output": f"wait advisory: {advisory}\n"},
            {"Package": "fixture/a", "Test": "TestEarlyRecovered", "Action": "pass"},
            {"Package": "fixture/a", "Test": "TestLaterFail", "Action": "run"},
            {"Package": "fixture/a", "Test": "TestLaterFail", "Action": "output",
             "Output": "    later_test.go:10: real failure\n"},
            {"Package": "fixture/a", "Test": "TestLaterFail", "Action": "fail"},
            {"Package": "fixture/a", "Action": "fail"},
        ]
        with tempfile.TemporaryDirectory() as directory:
            bad = self.digest(failing, directory)
            self.assertEqual(bad.returncode, 1, bad.stdout + bad.stderr)
            self.assertIn("TestLaterFail", bad.stdout)
            self.assertNotIn("TestEarlyRecovered", bad.stdout)
            self.assertNotIn("session_idle_publication", bad.stdout)

    def test_compiler_failure_includes_dependency_diagnostics(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest([
                {"ImportPath": "example/source", "Action": "build-output", "Output": "source.go:10: undefined: Missing\n"},
                {"ImportPath": "example/source", "Action": "build-fail"},
                {"Package": "example/consumer", "Action": "fail"},
            ], directory)
            self.assertEqual(result.returncode, 1)
            self.assertIn("source.go:10: undefined: Missing", result.stdout)
            self.assertIn("example/source: build failed", result.stdout)
            self.assertEqual(
                Path(directory, "failed-go-pkgs.txt").read_text().splitlines(),
                ["example/consumer", "example/source"],
            )

    def test_successful_build_diagnostics_do_not_fail_tests(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest([
                {"ImportPath": "example/source", "Action": "build-output", "Output": "compiler diagnostic\n"},
                {"Package": "example/consumer", "Action": "pass"},
            ], directory)
            self.assertEqual(result.returncode, 0)
            self.assertIn("1 package, no failures", result.stdout)
            self.assertFalse(Path(directory, "failed-go-pkgs.txt").exists())

    def test_timings_are_bounded_and_do_not_double_count_subtests_or_cached_runs(self):
        events = [{"Package": "example/slow", "Test": f"Test{i}", "Action": "pass", "Elapsed": i}
                  for i in range(1, 8)]
        events.extend([
            {"Package": "example/slow", "Test": "Test7/child", "Action": "pass", "Elapsed": 7},
            {"Package": "example/slow", "Action": "pass", "Elapsed": 28},
            {"Package": "example/cached", "Test": "TestCached", "Action": "pass", "Elapsed": 90},
            {"Package": "example/cached", "Action": "output", "Output": "ok  example/cached\t(cached)\n"},
            {"Package": "example/cached", "Action": "pass", "Elapsed": 100},
        ])
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest(events, directory)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("28.00s  example/slow", result.stdout)
        self.assertLess(result.stdout.index("Test7"), result.stdout.index("Test3"))
        for omitted in ("Test1", "Test2", "/child", "example/cached"):
            self.assertNotIn(omitted, result.stdout)

    def test_missing_or_invalid_timings_do_not_change_failure_evidence(self):
        with tempfile.TemporaryDirectory() as directory:
            for elapsed in (None, "slow", True, -1, float("nan"), float("inf"), 10**1000):
                with self.subTest(elapsed=elapsed):
                    result = self.digest([
                        {"Package": "example/test", "Test": "TestOne", "Action": "fail", "Elapsed": elapsed},
                        {"Package": "example/test", "Action": "fail"},
                    ], directory)
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertIn("TestOne", result.stdout)
                    self.assertNotIn("slowest", result.stdout)

    def test_parallel_subtest_is_visible_when_its_parent_has_no_elapsed_time(self):
        events = [
            {"Package": "example/test", "Test": "TestArchive/zip", "Action": "pass", "Elapsed": 4},
            {"Package": "example/test", "Test": "TestArchive/tar", "Action": "pass", "Elapsed": 3},
            {"Package": "example/test", "Test": "TestArchive", "Action": "pass", "Elapsed": 0},
            {"Package": "example/test", "Action": "pass", "Elapsed": 4},
        ]
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest(events, directory)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("4.00s  example/test TestArchive/zip", result.stdout)
        self.assertNotIn("TestArchive/tar", result.stdout)

    def test_repeated_run_failure_followed_by_pass_preserves_failure_output(self):
        events = [
            {"Package": "fixture/flaky", "Test": "TestFlaky", "Action": "run"},
            {"Package": "fixture/flaky", "Test": "TestFlaky", "Action": "output",
             "Output": "    flaky_test.go:12: first run assertion failed\n"},
            {"Package": "fixture/flaky", "Test": "TestFlaky", "Action": "fail"},
            {"Package": "fixture/flaky", "Test": "TestFlaky", "Action": "run"},
            {"Package": "fixture/flaky", "Test": "TestFlaky", "Action": "output",
             "Output": "    flaky_test.go:18: second run passed\n"},
            {"Package": "fixture/flaky", "Test": "TestFlaky", "Action": "pass"},
            {"Package": "fixture/flaky", "Action": "fail"},
        ]
        with tempfile.TemporaryDirectory() as directory:
            result = self.digest(events, directory)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("first run assertion failed", result.stdout)


class LifecycleDigestTests(unittest.TestCase):
    def test_long_test_output_keeps_first_assertion_within_line_cap(self):
        scripts_dir = str(Path(__file__).resolve().parents[2])
        if scripts_dir not in sys.path:
            sys.path.insert(0, scripts_dir)
        from verification_lifecycle import digest as lifecycle_digest

        records = {"pkg/a": {"failed": [], "tests": {}, "package": [], "build": [], "pending": []}}
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestFirst", "Action": "output",
                                                "Output": "    first_test.go:10: initial assertion failed\n"})
        for i in range(100):
            lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestFirst", "Action": "output",
                                                    "Output": f"    cleanup trace line {i}\n"})
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestFirst", "Action": "output",
                                                "Output": "    final cleanup error\n"})
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestFirst", "Action": "fail"})

        _, lines = lifecycle_digest.go_diagnostics(records["pkg/a"])
        self.assertLessEqual(len(lines), lifecycle_digest.TEST_OUTPUT_LINES)
        self.assertTrue(any("initial assertion failed" in line for line in lines), lines[:5])
        self.assertTrue(any("final cleanup error" in line for line in lines), lines[-5:])

    def test_repeated_passing_output_does_not_evict_failed_attempt_assertion(self):
        scripts_dir = str(Path(__file__).resolve().parents[2])
        if scripts_dir not in sys.path:
            sys.path.insert(0, scripts_dir)
        from verification_lifecycle import digest as lifecycle_digest

        records = {"pkg/a": {"failed": [], "tests": {}, "package": [], "build": [], "pending": []}}
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "run"})
        for i in range(40):
            lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "output",
                                                    "Output": f"    pass1 trace {i}\n"})
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "pass"})

        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "run"})
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "output",
                                                "Output": "    repeat_test.go:42: failed attempt assertion\n"})
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "fail"})

        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "run"})
        for i in range(40):
            lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "output",
                                                    "Output": f"    pass2 trace {i}\n"})
        lifecycle_digest.record_event(records, {"Package": "pkg/a", "Test": "TestRepeat", "Action": "pass"})

        _, lines = lifecycle_digest.go_diagnostics(records["pkg/a"])
        self.assertTrue(any("failed attempt assertion" in line for line in lines), lines)

    def test_lead_lines_respect_available_line_limit(self):
        scripts_dir = str(Path(__file__).resolve().parents[2])
        if scripts_dir not in sys.path:
            sys.path.insert(0, scripts_dir)
        from verification_lifecycle import digest as lifecycle_digest

        target = {
            "name": "test:digest pkg/a",
            "status": "failed",
            "exit_code": 1,
            "lead": ["Waiting: w1", "Waiting: w2", "Waiting: w3", "Tests: TestOne"],
            "lines": ["failure detail 1", "failure detail 2"],
        }
        block = lifecycle_digest.target_block(target, available_bytes=2000, available_lines=3)
        self.assertLessEqual(len(block), 3, block)
        self.assertTrue(any("Tests: TestOne" in line for line in block), block)

        record = {
            "failed": ["TestOne"],
            "tests": {},
            "package": [],
            "build": [],
            "pending": ["w1", "w2", "w3"],
        }
        lead, _ = lifecycle_digest.go_diagnostics(record)
        self.assertTrue(lead and lead[0].startswith("Tests: TestOne"), lead)


class VitestDigestTests(unittest.TestCase):
    def test_timing_summary_uses_assertion_milliseconds_and_ignores_skipped_tests(self):
        report = {"numTotalTests": 3, "numPassedTests": 2, "success": True, "testResults": [{
            "name": "/snapshot/lycaon-den/src/clock.test.ts", "status": "passed",
            "assertionResults": [
                {"fullName": "slow clock", "status": "passed", "duration": 2500},
                {"fullName": "fast clock", "status": "passed", "duration": 25},
                {"fullName": "skipped clock", "status": "pending", "duration": 10000},
            ],
        }]}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "report.json"
            path.write_text(json.dumps(report))
            result = subprocess.run([sys.executable, str(Path(__file__).resolve().parents[2].joinpath("vitest-digest.py")),
                                     "--input", str(path)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("2.50s  src/clock.test.ts slow clock", result.stdout)
        self.assertNotIn("fast clock", result.stdout)
        self.assertNotIn("skipped clock", result.stdout)

    def test_malformed_or_failed_report_cannot_pass_with_zero_process_exit(self):
        passed = {"numTotalTests": 1, "numPassedTests": 1, "testResults": [], "success": True}
        cases = [[], {}, {**passed, "success": False}, {**passed, "success": "false"}, {**passed, "testResults": [None]},
                 {**passed, "numPassedTests": 2}, {**passed, "numFailedTests": 1}]
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "report.json"
            for report in [*cases, passed]:
                with self.subTest(report=report):
                    path.write_text(json.dumps(report))
                    result = subprocess.run([sys.executable, str(Path(__file__).resolve().parents[2].joinpath("vitest-digest.py")),
                                             "--input", str(path)], capture_output=True, text=True,
                                            env={**os.environ, "LAST_RUN_DIR": directory})
                    self.assertEqual(result.returncode, 0 if report == passed else 1, result.stdout + result.stderr)
                    self.assertNotIn("Traceback", result.stderr)


class WireGeneratorTests(unittest.TestCase):
    def test_missing_local_generator_does_not_run_an_ancestor_installation(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            script = root / "scripts/codegen-den-types.sh"
            script.parent.mkdir()
            script.write_bytes(Path(__file__).resolve().parents[2].joinpath("codegen-den-types.sh").read_bytes())
            schema = root / "docs/openapi.yaml"
            schema.parent.mkdir()
            schema.write_text("openapi: 3.1.0\n")
            ancestor = root / "node_modules/.bin/openapi-typescript"
            ancestor.parent.mkdir(parents=True)
            marker = root / "ancestor-ran"
            ancestor.write_text('#!/bin/sh\ntouch "$GENERATOR_MARKER"\n')
            ancestor.chmod(0o755)
            binary = root / "bin/node"
            binary.parent.mkdir()
            binary.write_text("#!/bin/sh\nprintf '1.0.0'\n")
            binary.chmod(0o755)
            result = subprocess.run(["bash", str(script), str(root / "out.ts")],
                                    env={**os.environ, "PATH": str(binary.parent) + os.pathsep + os.environ["PATH"],
                                         "GENERATOR_MARKER": str(marker)},
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 1)
            self.assertIn("openapi-typescript not found under lycaon-den/node_modules", result.stderr)
            self.assertFalse(marker.exists())


class WatchdogValidationTests(unittest.TestCase):
    def test_invalid_timeout_is_rejected_before_starting_a_watchdog(self):
        script = str(Path(__file__).resolve().parents[2].joinpath("process-group-watchdog.py"))
        for mode in ("--validate", "--deadline"):
            for value in ("nan", "inf", "0", "-1", "1e300", "9223372036.854775808", "invalid", ""):
                with self.subTest(mode=mode, value=value):
                    result = subprocess.run([sys.executable, script, mode, value],
                                            capture_output=True, text=True)
                    self.assertEqual(result.returncode, 2)
                    self.assertNotIn("Traceback", result.stderr)
            result = subprocess.run([sys.executable, script, mode, "0.5"], capture_output=True)
            self.assertEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
