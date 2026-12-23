"""The run's one time limit reports where a hung test waits before it ends the run."""

import importlib.util
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

from verification_lifecycle import backstop

SCRIPTS = Path(__file__).resolve().parents[2]
TESTUTIL = SCRIPTS.parent / "lycaon" / "internal" / "testutil"

HUNG = '''package hung

import (
	"os"
	"testing"

	"fixture/testutil"
)

func TestFinishesFirst(t *testing.T) {}

func TestHung(t *testing.T) {
	go func() {
		// Listed once the wait below is registered, so the watchdog starts against a real hang.
		testutil.WaitFor(t, "the hang is registered", func() bool { return testutil.Pending("the fixture channel closes") })
		if err := os.WriteFile(os.Getenv("FIXTURE_HUNG"), nil, 0o600); err != nil {
			panic(err)
		}
	}()
	testutil.AwaitClosed(t, "the fixture channel closes", make(chan struct{}))
}

func TestNeverStarts(t *testing.T) {}
'''

PENDING = '''package testutil

import "strings"

// Pending reports whether a wait on step is registered.
func Pending(step string) bool {
	var report strings.Builder
	writePendingWaits(&report)
	return strings.Contains(report.String(), ": "+step+"\\n")
}
'''

GOOD = '''package good

import "testing"

func TestGood(t *testing.T) {}
'''


@unittest.skipIf(os.name == "nt", "the wait report is a POSIX signal")
class HungTestBackstopTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="backstop-fixture-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        version = next(line for line in (SCRIPTS.parent / "lycaon" / "go.mod").read_text().splitlines()
                       if line.startswith("go "))
        (self.root / "go.mod").write_text("module fixture\n\n" + version + "\n")
        helpers = self.root / "testutil"
        helpers.mkdir()
        # The product's own wait helpers, which depend on nothing outside the standard library.
        for name in ("wait.go", "wait_report_unix.go"):
            shutil.copy2(TESTUTIL / name, helpers / name)
        (helpers / "pending.go").write_text(PENDING)
        for name, body in (("hung", HUNG), ("good", GOOD)):
            (self.root / name).mkdir()
            (self.root / name / "fixture_test.go").write_text(body)

    def test_hung_test_is_named_with_its_step_and_stacks_and_fails_nothing_else(self):
        hung = self.root / "hung-marker"
        raw = self.root / "go-test.json"
        with raw.open("wb") as output:
            run = subprocess.Popen(["go", "test", "-json", "-timeout", "0", "-count=1", "-p", "2", "./..."],
                                   cwd=self.root, stdout=output, stderr=subprocess.STDOUT, start_new_session=True,
                                   env={**os.environ, "FIXTURE_HUNG": str(hung)})
        self.addCleanup(self.reap, run)
        flag = self.root / "timed-out"
        # The limit is counted from the hang, so no host speed decides the outcome.
        while not hung.exists():
            self.assertIsNone(run.poll(), raw.read_text())
            time.sleep(.02)
        watchdog = subprocess.run([sys.executable, str(SCRIPTS / "process-group-watchdog.py"),
                                   "0.1", str(run.pid), str(flag), "fixture"], capture_output=True, text=True)
        self.assertEqual(watchdog.returncode, 0, watchdog.stderr)
        self.assertTrue(flag.exists())
        self.assertNotEqual(run.wait(), 0)
        log = raw.read_text()
        self.assertIn("pending wait: TestHung: the fixture channel closes", log)
        self.assertIn("SIGQUIT: quit", log)
        self.assertRegex(log, r"goroutine \d+ [^\n]*\[chan receive|goroutine \d+ [^\n]*\[select")
        self.assertIn("testutil.AwaitClosed", log)
        digest = subprocess.run([sys.executable, str(SCRIPTS / "test-digest.py"), "--name", "fixture",
                                 "--process-rc", "124"], input=log, capture_output=True, text=True)
        self.assertEqual(digest.returncode, 1, digest.stdout + digest.stderr)
        self.assertIn("pending wait: TestHung: the fixture channel closes", digest.stdout)
        # The hang fails its package; no test that ran or never started is reported failed.
        self.assertIn("2 passed, 0 failed", digest.stdout)
        self.assertIn("0 failing tests across 1 package", digest.stdout)

    def test_hung_go_process_without_a_test_binary_still_dumps_its_stacks(self):
        holder = self.root / "holder"
        holder.mkdir()
        (holder / "main.go").write_text(
            'package main\nimport (\n\t"os"\n\t"os/signal"\n)\nfunc main() {\n'
            '\tsignal.Notify(make(chan os.Signal, 1), os.Interrupt)\n'
            '\tif err := os.WriteFile(os.Getenv("FIXTURE_HUNG"), nil, 0o600); err != nil { panic(err) }\n'
            '\tselect {}\n}\n'
        )
        binary = self.root / "go-holder"
        subprocess.run(["go", "build", "-o", str(binary), "./holder"], cwd=self.root, check=True)
        hung = self.root / "holder-hung"
        raw = self.root / "holder.log"
        with raw.open("wb") as output:
            run = subprocess.Popen([str(binary)], cwd=self.root, stdout=output, stderr=subprocess.STDOUT,
                                   start_new_session=True, env={**os.environ, "FIXTURE_HUNG": str(hung)})
        self.addCleanup(self.reap, run)
        while not hung.exists():
            self.assertIsNone(run.poll(), raw.read_text())
            time.sleep(.02)
        flag = self.root / "holder-timed-out"
        watchdog = subprocess.run([sys.executable, str(SCRIPTS / "process-group-watchdog.py"),
                                   "0.1", str(run.pid), str(flag), "fixture"], capture_output=True, text=True)
        self.assertEqual(watchdog.returncode, 0, watchdog.stderr)
        self.assertTrue(flag.exists())
        self.assertNotEqual(run.wait(), 0)
        log = raw.read_text()
        self.assertIn("SIGQUIT: quit", log)
        self.assertRegex(log, r"goroutine \d+ [^\n]*\[select")

    def reap(self, run):
        try:
            os.killpg(run.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        run.wait()


class FailureReportTests(unittest.TestCase):
    def test_preparation_does_not_restart_the_hosted_backstop(self):
        spec = importlib.util.spec_from_file_location("watchdog", SCRIPTS / "process-group-watchdog.py")
        watchdog = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(watchdog)
        with tempfile.TemporaryDirectory() as directory:
            flag = Path(directory) / "timeout"
            # Admission finished at 110 after the lane's deadline of 100.
            with patch.object(sys, "argv", ["watchdog", "60", "123", str(flag), "fixture"]), \
                    patch.dict(os.environ, {"PW_TEST_WATCHDOG_DEADLINE": "100"}), \
                    patch.object(watchdog.time, "monotonic", side_effect=[110, 110, 171]), \
                    patch.object(watchdog.time, "sleep") as sleep, \
                    patch.object(watchdog.os, "killpg"), \
                    patch.object(watchdog, "report_waits") as report:
                self.assertEqual(watchdog.main(), 0)
                report.assert_called_once_with(123)
                # Only teardown sleeps; there is no new 60-second execution window.
                sleep.assert_called_once_with(5)
                self.assertTrue(flag.exists())

    def test_a_group_left_with_only_unreaped_exits_ends_the_watchdog_cleanly(self):
        spec = importlib.util.spec_from_file_location("watchdog", SCRIPTS / "process-group-watchdog.py")
        watchdog = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(watchdog)
        sent = []

        def killpg(pgid, number):
            sent.append(number)
            if number == signal.SIGTERM:
                raise PermissionError(1, "Operation not permitted")

        with tempfile.TemporaryDirectory() as directory:
            flag = Path(directory) / "timeout"
            with patch.object(sys, "argv", ["watchdog", "1", "123", str(flag), "fixture"]), \
                    patch.object(watchdog.time, "monotonic", side_effect=[0, 2]), \
                    patch.object(watchdog.time, "sleep") as sleep, \
                    patch.object(watchdog.os, "killpg", killpg), \
                    patch.object(watchdog, "report_waits"):
                self.assertEqual(watchdog.main(), 0)
            self.assertTrue(flag.exists())
        self.assertEqual(sent, [0, signal.SIGTERM])
        sleep.assert_not_called()

    def test_a_test_found_waiting_is_named_with_the_tests_that_failed(self):
        spec = importlib.util.spec_from_file_location("go_test_exec", SCRIPTS / "go-test-exec.py")
        wrapper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(wrapper)
        output = (b"--- FAIL: TestFailed (0.00s)\n"
                  b"pending wait: TestHung/sub: the job ends\n"
                  b"pending wait: TestHung/sub: the job ends\n"
                  b"pending waits: none\n")
        with tempfile.TemporaryDirectory() as directory:
            report = wrapper.failure_report(str(Path(directory) / "stage-events.jsonl"), "fixture/p", output)
        self.assertEqual(report["tests"], ["TestFailed", "TestHung/sub"])


def load_wrapper():
    spec = importlib.util.spec_from_file_location("go_test_exec", SCRIPTS / "go-test-exec.py")
    wrapper = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(wrapper)
    return wrapper


class RunDeadlineTests(unittest.TestCase):
    def test_an_inherited_deadline_bounds_the_budget_and_never_extends_it(self):
        earlier = {backstop.DEADLINE_ENV: "130"}
        later = {backstop.DEADLINE_ENV: "500"}
        self.assertEqual(backstop.run_deadline("60", {}, 100), 160)
        self.assertEqual(backstop.run_deadline("60", earlier, 100), 130)
        self.assertEqual(backstop.run_deadline("60", later, 100), 160)
        for budget, environ in (("0", {}), ("inf", {}), ("60", {backstop.DEADLINE_ENV: "nan"})):
            with self.subTest(budget=budget, environ=environ), self.assertRaises(ValueError):
                backstop.run_deadline(budget, environ, 100)

    def test_each_binary_times_out_on_what_is_left_before_the_watchdog_acts(self):
        wrapper = load_wrapper()
        arguments = ["-test.paniconexit0", "-test.timeout=0s", "-test.v=test2json"]
        window = 10 * backstop.REPORT_SECONDS
        for started in (100, 100 + window / 2):
            with self.subTest(started=started):
                watchdog = backstop.run_deadline(backstop.BINARY_LEAD_SECONDS + window, {}, 100)
                bounded, report_at = wrapper.bounded(arguments, {backstop.DEADLINE_ENV: repr(watchdog)}, started)
                timeouts = [argument for argument in bounded if argument.startswith("-test.timeout=")]
                self.assertEqual(len(timeouts), 1)
                timeout = float(timeouts[0].removeprefix("-test.timeout=").removesuffix("s"))
                # A binary that starts later gets less, so every binary's Go timeout precedes the watchdog.
                self.assertAlmostEqual(started + timeout + backstop.BINARY_LEAD_SECONDS, watchdog, places=3)
                self.assertAlmostEqual(report_at + backstop.REPORT_SECONDS, started + timeout, places=3)
                self.assertGreater(report_at, started)
                self.assertEqual([argument for argument in bounded if argument not in timeouts],
                                 ["-test.paniconexit0", "-test.v=test2json"])

    def test_the_watchdog_alone_bounds_a_binary_with_no_room_left_or_no_run_deadline(self):
        wrapper = load_wrapper()
        arguments = ["-test.timeout=0s", "-test.run=^TestX$"]
        late = repr(100 + backstop.BINARY_LEAD_SECONDS + backstop.REPORT_SECONDS)
        for environ in ({}, {backstop.DEADLINE_ENV: late}):
            with self.subTest(environ=environ):
                self.assertEqual(wrapper.bounded(arguments, environ, 100), (arguments, None))

    @unittest.skipIf(os.name == "nt", "the wait report is a POSIX signal")
    def test_a_binary_is_asked_for_its_pending_waits_when_its_report_falls_due(self):
        wrapper = load_wrapper()
        # The wrapper forwards these signals to its binary; this process keeps its own handlers.
        for number in (signal.SIGTERM, signal.SIGINT, signal.SIGQUIT, signal.SIGHUP, signal.SIGUSR1):
            self.addCleanup(signal.signal, number, signal.getsignal(number))
        with tempfile.TemporaryDirectory() as directory:
            ready = Path(directory) / "ready"
            binary = Path(directory) / "fixture.test"
            binary.write_text(f"""#!{sys.executable}
import os, signal, sys
signal.signal(signal.SIGUSR1, lambda *_: (print("pending wait: TestHung: the job ends", flush=True), sys.exit(0)))
open({str(ready)!r}, "w").close()
while True:
    signal.pause()
""")
            binary.chmod(0o755)
            report_at = 1000.0
            # The report falls due once the fixture's handler is installed, so no host speed decides it.
            clock = lambda: report_at if ready.exists() else report_at - 1  # noqa: E731
            with tempfile.NamedTemporaryFile(dir=directory) as owner, \
                    patch.object(wrapper.time, "monotonic", clock), patch.object(wrapper, "write_all"):
                status, output, _, _, _, _ = wrapper.execute(str(binary), [], dict(os.environ), owner, False,
                                                             lambda: {}, report_at=report_at)
        self.assertEqual(os.waitstatus_to_exitcode(status), 0)
        self.assertIn(b"pending wait: TestHung: the job ends", output)


if __name__ == "__main__":
    unittest.main()
