import json
import os
from pathlib import Path
import shutil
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


class VerificationResultsDiagnosticsTests(unittest.TestCase):
    def _run_results(self, root, raw_events, process_code, digest_code, *, stderr_text=None, stage_events=None,
                     go_pgid=None, watchdog_alive=None, timeout_flag=None):
        script = str(Path(__file__).resolve().parents[2].joinpath("verification_results.py"))
        raw = root / "go.json"
        raw.write_text("\n".join(json.dumps(ev) for ev in raw_events) + ("\n" if raw_events else ""))
        manifest = root / "manifest.json"
        manifest.write_text(json.dumps({"id": "run-1"}))
        output = root / "stage.json"
        argv = [sys.executable, script, str(output), str(raw), str(process_code), str(digest_code), str(manifest)]
        if stderr_text is not None:
            stderr_path = root / "go.stderr"
            stderr_path.write_text(stderr_text)
            argv += ["--stderr-file", str(stderr_path)]
        if stage_events is not None:
            events_path = root / "events.jsonl"
            events_path.write_text("\n".join(json.dumps(ev) for ev in stage_events) + "\n")
            argv += ["--events-file", str(events_path)]
        if go_pgid is not None:
            argv += ["--go-pgid", str(go_pgid)]
        if watchdog_alive is not None:
            argv += ["--watchdog-alive", "1" if watchdog_alive else "0"]
        if timeout_flag is not None:
            argv += ["--timeout-flag", "1" if timeout_flag else "0"]
        proc = subprocess.run(argv, capture_output=True, text=True, check=False)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        return json.loads(output.read_text())

    def test_nonzero_process_exit_without_package_failure_stays_incomplete_and_records_diagnostics(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            result = self._run_results(
                root,
                [{"Package": "example/a", "Action": "pass"}],
                process_code=1,
                digest_code=1,
                stderr_text="",
                stage_events=[{"package": "example/a", "exit_code": 0}],
                go_pgid=4242,
                watchdog_alive=True,
                timeout_flag=False,
            )
            self.assertFalse(result["completed"])
            self.assertEqual(result["process_exit_code"], 1)
            self.assertEqual(result["packages"], {"example/a": "pass"})
            self.assertEqual(
                result["process_diagnostics"],
                {
                    "go_pgid": 4242,
                    "go_stderr_bytes": 0,
                    "watchdog_alive_before_reap": True,
                    "timeout_flag_present": False,
                    "package_events": {"example/a": 0},
                },
            )

    def test_nonzero_process_exit_with_stderr_records_bytes_and_feeds_digest(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            stderr_payload = "go: downloading example.com/mod v1.0.0\nfatal: diagnostic marker\n"
            result = self._run_results(
                root,
                [{"Package": "example/a", "Action": "pass"}],
                process_code=1,
                digest_code=1,
                stderr_text=stderr_payload,
                stage_events=[{"package": "example/a", "exit_code": 0}],
                go_pgid=5151,
                watchdog_alive=False,
                timeout_flag=True,
            )
            self.assertFalse(result["completed"])
            self.assertEqual(result["process_diagnostics"]["go_stderr_bytes"], len(stderr_payload.encode()))
            self.assertFalse(result["process_diagnostics"]["watchdog_alive_before_reap"])
            self.assertTrue(result["process_diagnostics"]["timeout_flag_present"])

            stderr_path = root / "go.stderr"
            digest_script = str(Path(__file__).resolve().parents[2].joinpath("test-digest.py"))
            digest = subprocess.run(
                [sys.executable, digest_script, "--process-rc", "1", "--stderr-file", str(stderr_path)],
                input=json.dumps({"Package": "example/a", "Action": "pass"}) + "\n",
                text=True,
                capture_output=True,
                env={**os.environ, "LAST_RUN_DIR": directory},
                check=False,
            )
            self.assertEqual(digest.returncode, 1)
            self.assertIn("fatal: diagnostic marker", digest.stdout)
            self.assertNotIn("go: downloading", digest.stdout)

    def test_normal_zero_exit_omits_process_diagnostics_and_completes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            result = self._run_results(
                root,
                [{"Package": "example/a", "Action": "pass"}],
                process_code=0,
                digest_code=0,
                stderr_text="",
                stage_events=[{"package": "example/a", "exit_code": 0}],
                go_pgid=6060,
                watchdog_alive=True,
                timeout_flag=False,
            )
            self.assertTrue(result["completed"])
            self.assertEqual(result["process_exit_code"], 0)
            self.assertNotIn("process_diagnostics", result)

    def test_watchdog_and_timeout_diagnostic_flags_propagate_both_boolean_states(self):
        cases = (
            (True, False),
            (False, False),
            (False, True),
        )
        for watchdog_alive, timeout_flag in cases:
            with self.subTest(watchdog_alive=watchdog_alive, timeout_flag=timeout_flag), \
                    tempfile.TemporaryDirectory() as directory:
                result = self._run_results(
                    Path(directory),
                    [{"Package": "example/a", "Action": "pass"}],
                    process_code=1,
                    digest_code=1,
                    stderr_text="",
                    stage_events=[{"package": "example/a", "exit_code": 0}],
                    go_pgid=7070,
                    watchdog_alive=watchdog_alive,
                    timeout_flag=timeout_flag,
                )
                self.assertFalse(result["completed"])
                self.assertEqual(result["process_exit_code"], 1)
                self.assertEqual(
                    result["process_diagnostics"],
                    {
                        "go_pgid": 7070,
                        "go_stderr_bytes": 0,
                        "watchdog_alive_before_reap": watchdog_alive,
                        "timeout_flag_present": timeout_flag,
                        "package_events": {"example/a": 0},
                    },
                )


class GoTestDigestWrapperTests(unittest.TestCase):
    def _run_wrapper(self, root, *, go_rc, stderr_text=""):
        scripts_src = Path(__file__).resolve().parents[2]
        scripts_dst = root / "scripts"
        scripts_dst.mkdir()
        for name in (
            "go-test-digest.sh", "test-digest.py", "verification_results.py",
            "verification_state.py", "verification_timings.py", "test-run-manifest.py",
            "digest-run-lock.sh", "test-run-isolation.sh",
            "test-run-lease.py", "artifact-paths.sh", "artifact_paths.py",
        ):
            shutil.copy2(scripts_src / name, scripts_dst / name)
        shutil.copytree(scripts_src / "verification_lifecycle", scripts_dst / "verification_lifecycle")
        (scripts_dst / "test-source-snapshot.sh").write_text("#!/usr/bin/env bash\nexit 0\n")
        (scripts_dst / "repo-snapshot-lock.sh").write_text("#!/usr/bin/env bash\nexit 0\n")
        (scripts_dst / "document-core-env.sh").write_text("#!/usr/bin/env bash\nexport LYCAON_DOCUMENT_CORE_BINARY=/nonexistent\n")
        timeout_bound = os.environ.get("PW_GO_TEST_TIMEOUT_SECONDS") or "1"
        (scripts_dst / "test-execution.py").write_text(
            "import os, sys\n"
            "action = sys.argv[1]\n"
            "if action == 'holding':\n"
            "    raise SystemExit(0)\n"
            "if action == 'backstop':\n"
            "    print(os.environ.get('PW_GO_TEST_TIMEOUT_SECONDS') or '1')\n"
            "    raise SystemExit(0)\n"
            "if action == 'go-arguments':\n"
            "    args = sys.argv[sys.argv.index('--') + 1:]\n"
            "    sys.stdout.buffer.write(('\\0'.join(['1', '1', '1', *args]) + '\\0').encode())\n"
            "    raise SystemExit(0)\n"
            "raise SystemExit(2)\n"
        )
        (scripts_dst / "process-group-watchdog.py").write_text(
            "import os, signal, sys\n"
            "if len(sys.argv) >= 2 and sys.argv[1] == '--validate':\n"
            "    raise SystemExit(0)\n"
            "with open(os.environ['STUB_WATCHDOG_READY'], 'w') as fifo:\n"
            "    fifo.write(f'{os.getpid()}\\n')\n"
            "signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))\n"
            "signal.pause()\n"
        )
        (root / "lycaon").mkdir()
        subprocess.run(["git", "init", "-q"], cwd=root, check=True)
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                        "commit", "--allow-empty", "-qm", "init"], cwd=root, check=True)
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()

        ready_fifo = root / "watchdog-ready.fifo"
        os.mkfifo(ready_fifo)

        fake_bin = root / "bin"
        fake_bin.mkdir()
        fake_go = fake_bin / "go"
        fake_go.write_text(
            "#!/usr/bin/env bash\n"
            "if [[ \"${1:-}\" == \"env\" ]]; then\n"
            "  case \"${2:-}\" in\n"
            "    GOROOT) printf '%s\\n' \"${STUB_GOROOT}\" ;;\n"
            "    *) printf '%s\\n' \"${STUB_GOROOT}/cache\" ;;\n"
            "  esac\n"
            "  exit 0\n"
            "fi\n"
            "if [[ \"${1:-}\" != \"test\" ]]; then\n"
            "  exit 0\n"
            "fi\n"
            "read -r _ <\"${STUB_WATCHDOG_READY}\"\n"
            "printf '%s\\n' '{\"Package\":\"example/a\",\"Test\":\"TestOne\",\"Action\":\"pass\"}'\n"
            "printf '%s\\n' '{\"Package\":\"example/a\",\"Action\":\"pass\"}'\n"
            "if [[ -n \"${STUB_GO_EVENTS_FILE:-}\" ]]; then\n"
            "  printf '%s\\n' '{\"package\":\"example/a\",\"exit_code\":0}' >\"${STUB_GO_EVENTS_FILE}\"\n"
            "fi\n"
            "if [[ -n \"${STUB_GO_STDERR:-}\" ]]; then\n"
            "  printf '%s' \"${STUB_GO_STDERR}\" >&2\n"
            "fi\n"
            "exit \"${STUB_GO_RC}\"\n"
        )
        fake_go.chmod(0o755)

        stage_result = root / "stage-result.json"
        stage_raw = root / "stage-raw.json"
        stage_events = root / "stage-events.jsonl"
        artifacts = root / "artifacts"
        env = {
            **os.environ,
            "PATH": str(fake_bin) + os.pathsep + os.environ["PATH"],
            "PW_ARTIFACT_ROOT": str(artifacts),
            "PW_SOURCE_ROOT_ORIGINAL": str(root),
            "PW_SOURCE_SNAPSHOT_COMMIT": head,
            "GO_TEST_P": "1",
            "GO_TEST_PARALLEL": "1",
            "PW_GO_TEST_TIMEOUT_SECONDS": timeout_bound,
            "PW_TEST_STAGE_RESULT": str(stage_result),
            "PW_TEST_STAGE_RAW": str(stage_raw),
            "PW_TEST_STAGE_EVENTS": str(stage_events),
            "STUB_GO_RC": str(go_rc),
            "STUB_GO_STDERR": stderr_text,
            "STUB_GO_EVENTS_FILE": str(stage_events),
            "STUB_GOROOT": str(root),
            "STUB_WATCHDOG_READY": str(ready_fifo),
        }
        env.pop("PW_TEST_REPLAY_MANIFEST", None)
        proc = subprocess.run(
            ["bash", str(scripts_dst / "go-test-digest.sh"), "--", "./..."],
            cwd=root, env=env, capture_output=True, text=True, check=False,
        )
        return proc, json.loads(stage_result.read_text()), artifacts

    def test_wrapper_propagates_zero_exit_and_omits_process_diagnostics(self):
        with tempfile.TemporaryDirectory() as directory:
            proc, result, _ = self._run_wrapper(Path(directory), go_rc=0)
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertTrue(result["completed"])
            self.assertEqual(result["process_exit_code"], 0)
            self.assertEqual(result["packages"], {"example/a": "pass"})
            self.assertNotIn("process_diagnostics", result)

    def test_wrapper_propagates_nonzero_exit_fail_closed_and_records_diagnostics(self):
        for stderr_text in ("", "fatal: synthetic wrapper error\n"):
            with self.subTest(stderr_bytes=len(stderr_text.encode())), tempfile.TemporaryDirectory() as directory:
                proc, result, artifacts = self._run_wrapper(
                    Path(directory), go_rc=1, stderr_text=stderr_text,
                )
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertFalse(result["completed"])
                self.assertEqual(result["process_exit_code"], 1)
                self.assertEqual(result["packages"], {"example/a": "pass"})
                diag = result["process_diagnostics"]
                self.assertIsInstance(diag["go_pgid"], int)
                self.assertGreater(diag["go_pgid"], 0)
                self.assertEqual(diag["go_stderr_bytes"], len(stderr_text.encode()))
                self.assertTrue(diag["watchdog_alive_before_reap"])
                self.assertFalse(diag["timeout_flag_present"])
                self.assertEqual(diag["package_events"], {"example/a": 0})
                failure_rel = (artifacts / "last-run" / "latest-go-failure").read_text().strip()
                retained_stderr = artifacts / "last-run" / failure_rel / "go-test.stderr"
                if stderr_text:
                    self.assertEqual(retained_stderr.read_text(), stderr_text)
                else:
                    self.assertFalse(retained_stderr.exists())


if __name__ == "__main__":
    unittest.main()
