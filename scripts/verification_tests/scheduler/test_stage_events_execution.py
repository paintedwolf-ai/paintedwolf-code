"""Go stage events: early outcomes from the exec wrapper and the durations they record."""

import importlib.util
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

from ci_policy import resources
from verification_execute import StageEvents, read_events
from verification_history import package_durations, record_package_durations
from verification_lifecycle import backstop, custody, wait_advisory

WRAPPER = Path(__file__).resolve().parents[2] / "go-test-exec.py"


class EventTests(unittest.TestCase):
    def test_stage_events_report_failures_once_and_ignore_interruptions(self):
        with tempfile.TemporaryDirectory() as directory:
            events, raw = Path(directory) / "events.jsonl", Path(directory) / "raw.json"
            watcher = StageEvents(events, raw)
            self.assertEqual(watcher.failures(), {})
            events.write_text(json.dumps({"package": "a", "exit_code": 1, "tests": ["TestA"]}) + "\n"
                              + json.dumps({"package": "b", "exit_code": -9}) + "\n"
                              + json.dumps({"package": "c", "exit_code": 0}) + "\n" + '{"package": "d", "exit')
            raw.write_text(json.dumps({"Package": "e", "Action": "fail"}) + "\n"
                           + json.dumps({"Package": "f", "Test": "TestF", "Action": "fail"}) + "\n"
                           + json.dumps({"ImportPath": "g [g.test]", "Action": "build-fail"}) + "\n")
            self.assertEqual(watcher.failures(), {"a": {"tests": ["TestA"]}, "e": {}, "g": {"build_failed": True}})
            with events.open("a") as stream:
                stream.write('_code": 2}\n')
            self.assertEqual(watcher.failures(), {"d": {}})
            self.assertEqual(watcher.failures(), {})

    def test_terminal_event_in_a_later_read_keeps_the_failure_details(self):
        with tempfile.TemporaryDirectory() as directory:
            events, raw = Path(directory) / "events.jsonl", Path(directory) / "raw.json"
            watcher = StageEvents(events, raw)
            events.write_text(json.dumps({"package": "a", "exit_code": 1, "tests": ["TestA"]}) + "\n")
            self.assertEqual(watcher.failures(), {"a": {"tests": ["TestA"]}})
            raw.write_text(json.dumps({"Package": "a", "Action": "fail"}) + "\n")
            self.assertEqual(watcher.failures(), {})

    def test_package_durations_keep_recent_measurements_per_stage(self):
        with tempfile.TemporaryDirectory() as directory:
            queue = type("Queue", (), {"history": Path(directory), "locked": lambda self: open(os.devnull)})()
            for seconds in (10, 30, 20):
                record_package_durations(queue, "stage", {
                    "a": {"exit_code": 0, "elapsed": seconds}, "b": {"exit_code": 0, "elapsed": 1},
                    # A failure or a backstop kill stopped part-way, so neither measured the package.
                    "d": {"exit_code": 1, "elapsed": 5}, "e": {"exit_code": -3, "elapsed": 1800},
                    "f": {"elapsed": 7}})
            self.assertEqual(package_durations(queue, "stage"), {"a": 20, "b": 1})
            self.assertEqual(package_durations(queue, "other"), {})


@unittest.skipIf(os.name == "nt", "the wrapper runs POSIX test binaries")
class WrapperTests(unittest.TestCase):
    """A shell script stands in for a Go test binary."""

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.module = self.root / "source" / "lycaon"
        self.package = self.module / "pkg"
        self.package.mkdir(parents=True)
        self.scratch = self.root / "scratch"
        self.scratch.mkdir()
        (self.module / "go.mod").write_text("module fixture\n")
        (self.package / "input.txt").write_text("one\n")
        self.events = self.root / "stage-001-events.jsonl"
        self.binary = self.root / "pkg.test"
        self.binary.write_bytes(b'''#!/bin/sh
read -r value < input.txt
printf '=== RUN   TestFixture\\n'
# Popen waits for exec. Only the orphan retains the package descriptor.
if [ "$FIXTURE_MODE" = orphan ] || [ "$FIXTURE_MODE" = daemon ]; then
  python3 -c '
import os, subprocess
subprocess.Popen(["/bin/sleep", "300"], close_fds=os.environ["FIXTURE_MODE"] == "daemon",
                 start_new_session=True, stdin=subprocess.DEVNULL,
                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
'
fi
if [ "$FIXTURE_MODE" = holder ]; then /bin/sleep 300 & fi
if [ "$FIXTURE_MODE" = arguments ]; then printf 'ARG %s\\n' "$@"; printf 'LEAD %s\\n' "${PW_TEST_REPORT_SECONDS:-unset}"; fi
if [ "$FIXTURE_MODE" = fail ]; then printf -- '--- FAIL: TestFixture (0.00s)\\nFAIL\\n'; exit 1; fi
printf -- '--- PASS: TestFixture (0.00s)\\nPASS %s\\n' "$value"
printf 'GOMEMLIMIT %s RACE %s\\n' "$GOMEMLIMIT" "${PW_TEST_RACE:-unset}"
if [ "$FIXTURE_MODE" = settle ]; then
  # The child inherits custody and exits when its parent's lifetime pipe closes.
  exec python3 -c '
import os, subprocess, sys
read_end, write_end = os.pipe()
os.set_inheritable(read_end, True)
subprocess.Popen([sys.executable, "-c", "import os, sys; os.read(int(sys.argv[1]), 1)", str(read_end)],
                 close_fds=False, start_new_session=True, stdin=subprocess.DEVNULL,
                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
'
fi
''')
        self.binary.chmod(0o755)

    def run_wrapper(self, mode="pass", **extra):
        self.events.unlink(missing_ok=True)
        env = {"PATH": os.environ["PATH"], "FIXTURE_MODE": mode, "PW_TEST_STAGE_EVENTS": str(self.events),
               "GOMAXPROCS": "1", "GO_TEST_PARALLEL": "1", **extra,
               "PW_TEST_SCRATCH_ROOT": str(self.scratch), "PW_TEST_MODULE_ROOT": str(self.module),
               "PW_TEST_BATCH_DIRECTORY": str(self.root / f"batch-{mode}"), "PW_TEST_STAGE_ID": "stage-001"}
        result = subprocess.run([sys.executable, str(WRAPPER), str(self.binary), "-test.paniconexit0",
                                 "-test.timeout=10m0s", "-test.v=test2json"], cwd=self.package, env=env,
                                capture_output=True)
        events = read_events(self.events)
        self.assertIn("fixture/pkg", events,
                      f"wrapper exited {result.returncode} without a package outcome\n"
                      f"stdout: {result.stdout.decode(errors='replace')}\nstderr: {result.stderr.decode(errors='replace')}")
        return result, events["fixture/pkg"]

    def test_fallback_preserves_both_run_directories_and_reaches_the_failure_receipt(self):
        self.binary.write_text("""#!/bin/sh
exec python3 -c 'import json, os, sys; print(json.dumps(dict(os.environ))); sys.exit(1)'
""")
        rule = {"files": 2048, "rss": 512}
        result, event = self.run_wrapper(
            TMPDIR=str(self.scratch), GOTMPDIR=str(self.scratch), GOMAXPROCS="1", GO_TEST_PARALLEL="1",
            PW_TEST_PACKAGE_SCRATCH=json.dumps({"fixture/pkg": rule}))
        self.assertEqual(result.returncode, 1)
        env = json.loads(result.stdout)
        self.assertNotIn("PW_TEST_PACKAGE_SCRATCH", env)
        self.assertEqual((env["TMPDIR"], env["GOTMPDIR"]), (str(self.scratch),) * 2)
        failed = StageEvents(self.events, self.root / "raw").failures()["fixture/pkg"]
        self.assertEqual(failed["scratch"], event["scratch"])
        self.assertEqual(failed["scratch"]["reason"], "grant" if sys.platform == "linux" else "platform")

    def test_outside_a_stage_the_binary_runs_unchanged(self):
        result = subprocess.run([sys.executable, str(WRAPPER), str(self.binary)], cwd=self.package,
                                env={"PATH": os.environ["PATH"]}, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(b"PASS one", result.stdout)
        self.assertFalse(self.events.exists())

    def test_the_binary_gets_what_is_left_of_the_run_as_its_go_timeout(self):
        result, event = self.run_wrapper("arguments")
        self.assertEqual((result.returncode, event["exit_code"]), (0, 0), result.stderr)
        self.assertIn(b"ARG -test.timeout=10m0s\n", result.stdout)
        self.assertIn(b"LEAD unset\n", result.stdout)

        # Use a fixed future instant within the wrapper’s valid range.
        deadline = backstop.GO_DURATION_LIMIT_SECONDS / 2
        result, event = self.run_wrapper("arguments", **{backstop.DEADLINE_ENV: repr(deadline)})
        self.assertEqual((result.returncode, event["exit_code"]), (0, 0), result.stderr)
        arguments = [line.removeprefix(b"ARG ") for line in result.stdout.splitlines() if line.startswith(b"ARG ")]
        timeouts = [argument for argument in arguments if argument.startswith(b"-test.timeout=")]
        self.assertEqual(len(timeouts), 1)
        self.assertNotEqual(timeouts[0], b"-test.timeout=10m0s")
        self.assertEqual([argument for argument in arguments if argument not in timeouts],
                         [b"-test.parallel=1", b"-test.paniconexit0", b"-test.v=test2json"])
        # The binary's deadline-bound waits give up when the wrapper asks for its pending waits.
        self.assertIn(f"LEAD {backstop.REPORT_SECONDS}\n".encode(), result.stdout)

    def test_scratch_mount_observation_follows_the_test_directory(self):
        result, event = self.run_wrapper(TMPDIR=str(self.scratch))
        self.assertEqual(result.returncode, 0)
        if Path("/proc/self/mountinfo").is_file():
            self.assertTrue(event["filesystems"]["tmpdir"])
            if Path("/dev/shm").is_dir():
                _, shared = self.run_wrapper(TMPDIR="/dev/shm")
                self.assertEqual(shared["filesystems"]["tmpdir"], event["filesystems"]["shm"])
        else:
            self.assertEqual(event["filesystems"], {})

    def test_binary_and_descendants_receive_only_their_package_grant(self):
        self.binary.write_text("""#!/bin/sh
exec python3 -c 'import json, os, sys; print(json.dumps([dict(os.environ), sys.argv[1:]]))' "$@"
""")
        for overrides, width, trim in (({"fixture/pkg": 4}, "4", "-trimpath"),
                                       ({"fixture/other": 4}, "1", "-trimpath=false")):
            starts = self.root / f"starts-{width}"
            result, event = self.run_wrapper(PW_TEST_PACKAGE_WORKERS=json.dumps(overrides), PW_TEST_PACKAGE_STARTS=str(starts),
                                             PW_TEST_WORKERS="6", GO_TEST_P="3", GOMAXPROCS="1", GOFLAGS=f"{trim} -p=3")
            self.assertEqual((result.returncode, event["exit_code"]), (0, 0))
            self.assertEqual(event["gomaxprocs"], int(width))
            self.assertGreaterEqual(event["cpu"]["user_seconds"], 0)
            self.assertGreaterEqual(event["cpu"]["system_seconds"], 0)
            self.assertGreater(sum(event["cpu"].values()), 0)
            self.assertEqual(json.loads(starts.read_text()), {"package": "fixture/pkg", "workers": int(width)})
            environment, arguments = json.loads(result.stdout)
            self.assertEqual([a for a in arguments if a.startswith("-test.parallel=")], [f"-test.parallel={width}"])
            self.assertEqual(environment["GOMAXPROCS"], width)
            self.assertEqual(environment["GO_TEST_PARALLEL"], width)
            self.assertEqual(environment["PW_TEST_WORKERS"], width)
            self.assertEqual(environment["GOFLAGS"], f"{trim} -p=1")
            self.assertNotIn("PW_TEST_PACKAGE_WORKERS", environment)
            self.assertNotIn("PW_TEST_PACKAGE_STARTS", environment)
            self.assertNotIn("PW_TEST_STAGE_STARTED_MONOTONIC", environment)
        timed_starts = self.root / "starts-timed"
        result, _ = self.run_wrapper(PW_TEST_PACKAGE_STARTS=str(timed_starts),
                                     PW_TEST_STAGE_STARTED_MONOTONIC="0.0")
        self.assertEqual(result.returncode, 0)
        timed = json.loads(timed_starts.read_text())
        self.assertEqual(timed["package"], "fixture/pkg")
        self.assertIsInstance(timed["start_offset"], float)
        self.assertGreaterEqual(timed["start_offset"], 0.0)
        environment, _ = json.loads(result.stdout)
        self.assertNotIn("PW_TEST_STAGE_STARTED_MONOTONIC", environment)

    def assert_leaked_child_gone(self, stdout):
        match = re.search(rb"package left child processes: fixture/pkg: sleep \(pid (\d+)\)", stdout)
        self.assertIsNotNone(match, f"missing leaked child pid in stdout: {stdout!r}")
        pid = int(match.group(1))
        deadline = time.monotonic() + 5.0
        while True:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return
            if time.monotonic() >= deadline:
                self.fail(f"leaked child pid {pid} is still alive after wrapper exited")
            time.sleep(0.02)

    def test_a_race_build_gets_a_scaled_memory_ceiling_the_binary_never_sees(self):
        ceiling = resources.budget("fixture/pkg")
        result, _ = self.run_wrapper()
        self.assertIn(f"GOMEMLIMIT {ceiling * 80 // 100} RACE unset".encode(), result.stdout)
        result, _ = self.run_wrapper(PW_TEST_RACE="1")
        scaled = int(ceiling * json.loads(resources.POLICY.read_text())["race_scale"])
        self.assertGreater(scaled, ceiling)
        self.assertEqual(resources.budget("fixture/pkg", race=True), scaled)
        self.assertIn(f"GOMEMLIMIT {ceiling * 80 // 100} RACE unset".encode(), result.stdout)

        # Verify go-test-exec.py enforces the scaled limit under PW_TEST_RACE=1 and fails on breach.
        wrapper = self.load_wrapper()
        seen_limits = []

        def fake_execute(binary, arguments, env, owner, fork_obs, settle, limit, report_at, cpu=None, on_advisory=None):
            seen_limits.append(limit)
            breach = {"measured_bytes": limit + 1, "limit_bytes": limit} if env.get("BREACH_LIMIT") else None
            return 0, b"PASS\n", False, breach, {}, {}

        base_env = {
            "PATH": os.environ["PATH"],
            "PW_TEST_STAGE_EVENTS": str(self.events),
            "GOMAXPROCS": "1",
            "GO_TEST_PARALLEL": "1",
            "PW_TEST_SCRATCH_ROOT": str(self.scratch),
            "PW_TEST_MODULE_ROOT": str(self.module),
            "PW_TEST_BATCH_DIRECTORY": str(self.root / "batch-race-limit"),
            "PW_TEST_STAGE_ID": "stage-001",
            "PW_TEST_RACE": "1",
        }
        old_cwd = os.getcwd()
        try:
            os.chdir(self.package)
            for breach, want_rc in ((False, 0), (True, 1)):
                self.events.unlink(missing_ok=True)
                env = {**base_env, **({"BREACH_LIMIT": "1"} if breach else {})}
                with patch.object(sys, "argv", [str(WRAPPER), str(self.binary)]), \
                        patch.dict(os.environ, env, clear=True), \
                        patch.object(wrapper, "execute", side_effect=fake_execute), \
                        patch.object(wrapper, "write_all") as written:
                    rc = wrapper.main()
                self.assertEqual(rc, want_rc)
                if breach:
                    self.assertTrue(
                        any(b"package resource budget exceeded" in call.args[0] for call in written.call_args_list),
                        written.call_args_list,
                    )
        finally:
            os.chdir(old_cwd)
        self.assertEqual(seen_limits, [scaled, scaled])

    def test_advisory_write_failure_does_not_fail_passing_package(self):
        advisories = Path(wait_advisory.advisory_path(str(self.events)))
        advisories.mkdir(exist_ok=True)
        self.binary.write_text(
            f"#!{sys.executable}\n"
            "import json\n"
            "print('wait advisory: ' + json.dumps({'type': 'wait_advisory', 'id': 1, 'test': 'TestFixture', 'step': 'session_idle_publication'}), flush=True)\n"
            "print('--- PASS: TestFixture (0.00s)\\nPASS', flush=True)\n"
        )
        self.binary.chmod(0o755)
        result, event = self.run_wrapper()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(event["exit_code"], 0)
        self.assertTrue(advisories.is_dir())

    def test_failures_are_reported_as_they_happen_with_their_output(self):
        result, event = self.run_wrapper("fail")
        self.assertEqual(result.returncode, 1)
        self.assertEqual(event["exit_code"], 1)
        self.assertEqual(event["tests"], ["TestFixture"])
        self.assertIn("--- FAIL: TestFixture", Path(event["output"]).read_text())

    @unittest.skipUnless(sys.platform in {"darwin", "linux"}, "process custody requires a supported POSIX host")
    def test_a_child_that_settles_after_the_engine_exits_is_not_a_leak(self):
        """A supervised child settles itself once the engine dies; the scan waits for it."""
        result, event = self.run_wrapper("settle")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn(b"package left child processes", result.stdout)
        self.assertEqual(event["exit_code"], 0)
        self.assertGreaterEqual(event["child_scan_seconds"], 0)

    @unittest.skipUnless(sys.platform in {"darwin", "linux"}, "process custody requires a supported POSIX host")
    def test_a_detached_child_fails_the_package(self):
        result, event = self.run_wrapper("orphan")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assert_leaked_child_gone(result.stdout)
        self.assertEqual(event["exit_code"], 1)
        self.assertGreaterEqual(event["child_scan_seconds"], 0)

    @unittest.skipUnless(sys.platform == "linux", "macOS hides the environment of Apple platform binaries")
    def test_a_daemon_that_closed_every_descriptor_fails_the_package(self):
        result, event = self.run_wrapper("daemon")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assert_leaked_child_gone(result.stdout)
        self.assertEqual(event["exit_code"], 1)

    @unittest.skipUnless(sys.platform in {"darwin", "linux"}, "process custody requires a supported POSIX host")
    def test_a_child_holding_the_output_open_fails_the_package_without_delaying_it(self):
        result, event = self.run_wrapper("holder")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn(b"PASS one", result.stdout)
        self.assert_leaked_child_gone(result.stdout)
        self.assertEqual(event["exit_code"], 1)

    @unittest.skipUnless(sys.platform == "linux", "open proc stat files can outlive a Linux process")
    def test_birth_handles_exit_between_opening_and_reading_proc_stat(self):
        with subprocess.Popen(["/bin/cat"], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL) as child:
            def read_after_exit(path):
                with path.open() as stat:
                    child.stdin.close()
                    child.wait()
                    return stat.read()

            with patch.object(Path, "read_text", read_after_exit):
                self.assertIsNone(custody.birth(child.pid))

    def load_wrapper(self):
        spec = importlib.util.spec_from_file_location("go_test_exec", WRAPPER)
        wrapper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(wrapper)
        return wrapper

    def test_missing_mount_data_never_invents_a_filesystem(self):
        wrapper = self.load_wrapper()
        with patch.object(Path, "read_bytes", side_effect=FileNotFoundError):
            self.assertEqual(wrapper.go_scratch.scratch_filesystems(self.scratch), {})

        device = self.scratch.stat().st_dev
        key = f"{os.major(device)}:{os.minor(device)}"
        mounts = f"1 0 {key} / / rw - tmpfs tmpfs rw\n".encode()
        with patch.object(Path, "read_bytes", return_value=mounts), \
                patch.object(wrapper.os, "stat", side_effect=[self.scratch.stat(), FileNotFoundError]):
            self.assertEqual(wrapper.go_scratch.scratch_filesystems(self.scratch), {"tmpdir": "tmpfs"})

    def test_a_process_gone_before_it_is_named_is_not_a_leak(self):
        wrapper = self.load_wrapper()
        births = {11: 100, 12: 200}
        with tempfile.NamedTemporaryFile() as owner, \
                patch.object(wrapper, "SETTLE_WINDOW", 0.05), \
                patch.object(wrapper.custody, "lease_holders", return_value={11}), \
                patch.object(wrapper.custody, "carriers", return_value={12}), \
                patch.object(wrapper.custody, "birth", side_effect=births.get), \
                patch.object(wrapper.custody, "commands", return_value={12: "sleep"}), \
                patch.object(wrapper.custody, "carries", return_value=True), \
                patch.object(wrapper.os, "kill") as kill:
            leaked = wrapper.settle_package_children(owner, "PW_TEST_PACKAGE_OWNER=1-x")
        self.assertEqual(leaked, {12: "sleep"})
        kill.assert_called_once_with(12, signal.SIGKILL)

    def test_every_run_executes_the_binary(self):
        (self.package / "input.txt").write_text("two\n")
        for _ in range(2):
            result, event = self.run_wrapper()
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(b"PASS two", result.stdout)
            self.assertEqual(event["exit_code"], 0)


if __name__ == "__main__":
    unittest.main()
