"""Terminal producer ownership, distinct from custody after a supervisor crash."""

import importlib.util
import json
import os
import select
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch

import verification_lifecycle.custody as custody
import verification_lifecycle.terminal as lifetime
if os.name != "nt":
    import fcntl
    from verification_lifecycle import run_lease
from verification_health import owner_identity
from verification_resources import Reservation, entries as reservations
import verification_execute
from verification_execute import Executor

SCRIPT = Path(__file__).resolve().parents[2] / "test-execution.py"
spec = importlib.util.spec_from_file_location("terminal_execution", SCRIPT)
execution = importlib.util.module_from_spec(spec)
spec.loader.exec_module(execution)


@unittest.skipIf(os.name == "nt", "requires inherited POSIX capability locks")
class TerminalFixture(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.queue = execution.Queue(self.root / "queue", self.root / "history")
        self.sequence = 0

    def capability(self, suffix="resource", batch="shared"):
        self.sequence += 1
        path = self.queue.root / f"fixture-{self.sequence}.{suffix}"
        file = path.open("x+")
        execution.lock_file(file)
        entry = {"ticket": path.stem, "kind": "invocation", "state": "running", "name": "fixture",
                 "pid": os.getpid(), "owner_identity": owner_identity(os.getpid()), "batch": batch,
                 "locks": ["fixture"], "shared_locks": [], "workers": 1}
        capability = lifetime.Capability(path, file, entry)
        capability.write()
        self.addCleanup(lambda: capability.file.close())
        return capability

    def producer(self, capability, code=0, ignore_term=False, extra=()):
        self.sequence += 1
        ready, stop = self.root / f"ready-{self.sequence}", self.root / f"stop-{self.sequence}"
        descendant = ("import os,signal,time\nfrom pathlib import Path\n"
                      + ("signal.signal(signal.SIGTERM,signal.SIG_IGN)\n" if ignore_term else "")
                      + f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      + f"while not Path({str(stop)!r}).exists(): time.sleep(.01)\n")
        inherited = tuple([capability.file.fileno(), *extra])
        parent = ("import subprocess,sys,time\nfrom pathlib import Path\n"
                  f"subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds={inherited!r},"
                  "start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                  f"while not Path({str(ready)!r}).exists(): time.sleep(.01)\n"
                  f"sys.exit({code})\n")
        child = subprocess.Popen([sys.executable, "-c", parent], pass_fds=inherited,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        self.addCleanup(stop.touch)
        child.wait()
        self.assertEqual(child.returncode, code)
        pid = int(ready.read_text())
        created = custody.birth(pid)
        def stop_fixture():
            stop.touch()
            if custody.birth(pid) == created:
                custody.signal_holder(pid, created, capability.path,
                                      (capability.path.stat().st_dev, capability.path.stat().st_ino), signal.SIGKILL)
        self.addCleanup(stop_fixture)
        return child, pid, stop


class TerminalProcessTests(TerminalFixture):
    def test_success_failure_and_term_ignoring_escapees_settle_before_release(self):
        for code, ignore in [(0, False), (1, False), (0, True)]:
            with self.subTest(code=code, ignore=ignore):
                cap = self.capability()
                child, pid, _ = self.producer(cap, code, ignore)
                with patch.object(lifetime, "DRAIN_SECONDS", .01), patch.object(lifetime, "SIGNAL_SECONDS", .1):
                    self.assertFalse(lifetime.TerminalSettlement(self.queue, cap, child).finish())
                self.assertEqual(child.returncode, code, "cleanup replaced the actual producer outcome")
                self.assertFalse(custody.holds(pid, cap.path, (cap.path.stat().st_dev, cap.path.stat().st_ino)))
                self.assertEqual(cap.entry["terminal_settlement"]["state"], "settled")
                self.assertIn(pid, [r["pid"] for r in cap.entry["terminal_settlement"]["reclaimed"]])

    def test_clean_completion_uses_kernel_probe_without_global_holder_scan(self):
        cap = self.capability()
        child = subprocess.Popen([sys.executable, "-c", "pass"], pass_fds=(cap.file.fileno(),))
        child.wait()
        with patch.object(custody, "lease_holders", side_effect=AssertionError("unnecessary global FD scan")):
            self.assertFalse(lifetime.TerminalSettlement(self.queue, cap, child).finish())

    def test_neighbor_in_the_same_batch_and_source_custody_are_untouched(self):
        first, neighbor, source = self.capability(), self.capability(), self.capability("source")
        child, _, _ = self.producer(first)
        neighbor_child, neighbor_pid, neighbor_stop = self.producer(neighbor, extra=(source.file.fileno(),))
        self.assertFalse(lifetime.TerminalSettlement(self.queue, first, child).finish())
        expected = neighbor.path.stat()
        self.assertTrue(custody.holds(neighbor_pid, neighbor.path, (expected.st_dev, expected.st_ino)))
        source_info = source.path.stat()
        self.assertTrue(custody.holds(neighbor_pid, source.path, (source_info.st_dev, source_info.st_ino)))
        probe = source.path.open("r+")
        with probe, self.assertRaises(BlockingIOError):
            execution.lock_file(probe, blocking=False)
        self.assertEqual(neighbor.entry.get("terminal_settlement"), None)
        neighbor_stop.touch()
        self.assertFalse(lifetime.TerminalSettlement(self.queue, neighbor, neighbor_child).finish())

    def test_live_producer_is_not_terminal_authority(self):
        cap = self.capability()
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"],
                                 pass_fds=(cap.file.fileno(),))
        try:
            with self.assertRaisesRegex(ValueError, "reaped"):
                lifetime.TerminalSettlement(self.queue, cap, child)
            self.assertIsNone(child.poll())
        finally:
            child.terminate()
            child.wait()

    def test_uninspectable_cleanup_keeps_original_owner_and_both_capabilities(self):
        run = self.capability("lease")
        cap = self.capability()
        child, _, stop = self.producer(cap, extra=(run.file.fileno(),))
        blocked = threading.Event()
        result = []
        def settle():
            result.append(lifetime.TerminalSettlement(self.queue, cap, child).finish(blocked.set))
        with patch.object(custody, "lease_holders", side_effect=PermissionError("uninspectable")):
            thread = threading.Thread(target=settle)
            thread.start()
            try:
                blocked.wait()
                self.assertTrue(thread.is_alive(), "cleanup abandoned the original supervisor")
                self.assertTrue(lifetime.retained(cap.entry))
                for capability in (run, cap):
                    probe = capability.path.open("r+")
                    with probe, self.assertRaises(BlockingIOError):
                        execution.lock_file(probe, blocking=False)
                with self.queue.locked():
                    self.assertIn(cap.entry["ticket"], [r["ticket"] for r in reservations(self.queue, execution.lock_file)])
            finally:
                stop.touch()
                thread.join()
        self.assertFalse(thread.is_alive())
        self.assertEqual(result, [True], "an unverified cleanup later recovered into a pass")
        self.assertTrue(cap.entry["terminal_settlement"]["unverified"])

    def test_a_stage_builds_in_leased_temp_that_leaves_with_it(self):
        batch = self.capability("lease")
        directory = self.root / "batch"
        directory.mkdir()
        plan = {"batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": ["request"]},
                "requests": [{"ticket": "request", "order": 1}]}
        (directory / "plan.json").write_text(json.dumps(plan))
        producer = ("import json, os, tempfile\nfrom pathlib import Path\n"
                    "Path(tempfile.gettempdir(), 'go-build1', 'b001').mkdir(parents=True)\n"
                    "print(json.dumps([os.environ['TMPDIR'], os.environ['GOTMPDIR']]))")
        log = directory / "stage.log"
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())):
            executor = Executor(self.queue, directory, (batch.file.fileno(),))
            spec = {"locks": ["fixture"], "workers": 1}
            with Reservation(self.queue, execution.lock_file, batch.entry["ticket"], "fixture", spec, 1) as cap, \
                    patch.object(executor, "interested", return_value=True):
                code = executor.run_command([sys.executable, "-c", producer], log, ["request"], reservation=cap)
        self.assertEqual(code, 0, log.read_text())
        temp, go_temp = json.loads(log.read_text())
        self.assertEqual(go_temp, temp)
        self.assertEqual(Path(temp).parent.parent.resolve(), run_lease.RUN_ROOT.resolve())
        self.assertFalse(Path(temp).parent.exists())

    def test_exception_cleanup_cannot_manufacture_stage_terminal_authority(self):
        batch = self.capability("lease")
        directory = self.root / "batch"
        directory.mkdir()
        request = {"ticket": "request", "order": 1}
        plan = {"batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": ["request"]},
                "requests": [request]}
        (directory / "plan.json").write_text(json.dumps(plan))
        ready, stop = self.root / "stage-holder", self.root / "stage-stop"
        self.addCleanup(stop.touch)
        descendant = ("import os,time\nfrom pathlib import Path\n"
                      f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      f"while not Path({str(stop)!r}).exists(): os.kill({os.getpid()},0); time.sleep(.01)\n")
        producer = ("import os,subprocess,sys,time\n"
                    "fds=tuple(int(os.environ[key]) for key in ('PW_TEST_EXECUTION_FD','PW_TEST_RESOURCE_FD'))\n"
                    f"subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds=fds,start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                    "while True: time.sleep(.01)\n")
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())):
            executor = Executor(self.queue, directory, (batch.file.fileno(),))
            calls = 0
            def interrupted_interest(_consumers):
                nonlocal calls
                calls += 1
                if calls <= 2:
                    return True
                for _ in range(1000):
                    if ready.exists():
                        raise OSError("owned subscriber inspection interrupted")
                    threading.Event().wait(.01)
                self.fail("actual stage producer never created its escaped holder")
            spec = {"locks": ["fixture"], "workers": 1}
            with Reservation(self.queue, execution.lock_file, batch.entry["ticket"], "fixture", spec, 1) as cap, \
                    patch.object(executor, "interested", side_effect=interrupted_interest), \
                    patch("verification_execute.TerminalSettlement", side_effect=AssertionError("false terminal authority")):
                with self.assertRaisesRegex(OSError, "subscriber inspection interrupted"):
                    executor.run_command([sys.executable, "-c", producer], directory / "stage.log", ["request"],
                                         reservation=cap)
                pid = int(ready.read_text())
                info = cap.path.stat()
                self.assertTrue(custody.holds(pid, cap.path, (info.st_dev, info.st_ino)))
                with self.queue.locked():
                    self.assertTrue(reservations(self.queue, execution.lock_file), "exception released admission")
                pin = os.pidfd_open(pid) if hasattr(os, "pidfd_open") else None
                try:
                    stop.touch()
                    if pin is not None:
                        exited = select.poll()
                        exited.register(pin, select.POLLIN)
                        self.assertTrue(exited.poll(10000), "owned holder did not finish exiting")
                    else:
                        for _ in range(1000):
                            if not custody.holds(pid, cap.path, (info.st_dev, info.st_ino)):
                                break
                            threading.Event().wait(.01)
                        self.assertFalse(custody.holds(pid, cap.path, (info.st_dev, info.st_ino)))
                finally:
                    if pin is not None:
                        os.close(pin)
            with self.queue.locked():
                self.assertEqual(reservations(self.queue, execution.lock_file), [])

    def test_unlocked_probe_still_has_live_owner_admission_guard(self):
        cap = self.capability()
        cap.entry["terminal_settlement"] = {"state": "blocked"}
        cap.write()
        cap.file.close()
        cap.file = cap.path.open("r+")
        with self.queue.locked():
            self.assertIn(cap.entry["ticket"], [r["ticket"] for r in reservations(self.queue, execution.lock_file)])
        self.assertTrue(cap.path.exists(), "a probe interval was mistaken for an abandoned reservation")
        cap.entry["owner_identity"] = "a different process incarnation"
        cap.write()
        with self.queue.locked():
            self.assertNotIn(cap.entry["ticket"], [r["ticket"] for r in reservations(self.queue, execution.lock_file)])

    def test_sigterm_stops_active_stage_and_releases_reservation(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "sigterm-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:sigterm", "arguments": ["fixture:sigterm"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:sigterm"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        ready = self.root / "stage-ready"
        stage_script = (
            "import os, time\n"
            "from pathlib import Path\n"
            f"tmp = Path({str(ready)!r} + '.tmp')\n"
            "tmp.write_text(str(os.getpid()))\n"
            f"tmp.replace({str(ready)!r})\n"
            "while True:\n"
            "    time.sleep(0.05)\n"
        )
        driver = (
            "import importlib.util, os, sys\n"
            "import verification_batch\n"
            "custody = verification_batch.inherited_custody(os.environ)\n"
            "from pathlib import Path\n"
            "from types import SimpleNamespace\n"
            "from unittest.mock import patch\n"
            "import verification_advisories, verification_execute\n"
            f"spec = importlib.util.spec_from_file_location('exec_mod', {str(SCRIPT)!r})\n"
            "mod = importlib.util.module_from_spec(spec)\n"
            "spec.loader.exec_module(mod)\n"
            f"queue = mod.Queue(Path({str(self.queue.root)!r}), Path({str(self.queue.history)!r}))\n"
            f"stage_cmd = [sys.executable, '-c', {stage_script!r}]\n"
            "git_ok = SimpleNamespace(stdout='d' * 40 + '\\n', returncode=0)\n"
            "with patch.object(verification_execute.subprocess, 'run', return_value=git_ok), \\\n"
            "        patch.object(verification_advisories, 'source_stamp', return_value={}), \\\n"
            "        patch.object(verification_execute, 'resolve_request', side_effect=lambda r: r['plan']['stages']), \\\n"
            "        patch.object(verification_execute, 'task_command', return_value=stage_cmd), \\\n"
            "        patch.object(verification_execute, 'profile', return_value={'locks': ['fixture'], 'workers': 1}):\n"
            f"    sys.exit(verification_execute.Executor(queue, Path({str(directory)!r}), custody).run())\n"
        )
        env = {
            **os.environ,
            "PYTHONPATH": str(SCRIPT.parent),
            "PW_SOURCE_SNAPSHOT_COMMIT": "c" * 40,
            "PW_SOURCE_SNAPSHOT_TREE": "d" * 40,
            "PW_TEST_EXECUTION_FD": str(batch.file.fileno()),
        }
        proc = subprocess.Popen(
            [sys.executable, "-c", driver],
            env=env,
            pass_fds=(batch.file.fileno(),),
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        try:
            for _ in range(1000):
                if ready.exists():
                    break
                if proc.poll() is not None:
                    self.fail(f"executor exited early ({proc.returncode}): {proc.stdout.read()}")
                threading.Event().wait(0.01)
            self.assertTrue(ready.exists(), "stage process never became ready")
            stage_pid = int(ready.read_text().strip())
            os.kill(stage_pid, 0)
            with self.queue.locked():
                self.assertTrue(reservations(self.queue, execution.lock_file), "stage did not hold a reservation")
            proc.send_signal(signal.SIGTERM)
            code = proc.wait()
            output = proc.stdout.read()
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()
            proc.stdout.close()
        self.assertEqual(code, 128 + signal.SIGTERM, output)
        with self.assertRaises(ProcessLookupError):
            os.kill(stage_pid, 0)
        with self.queue.locked():
            self.assertEqual(reservations(self.queue, execution.lock_file), [], "SIGTERM leaked stage reservation")
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "unverified")
        self.assertEqual(receipt["exit_code"], 2)
        self.assertIn("interrupted", receipt["reason"].lower())

    def test_sigterm_during_startup_before_stages_writes_unverified_receipt(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "sigterm-pre-stages-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:prestage", "arguments": ["fixture:prestage"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:prestage"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        import verification_advisories
        import verification_execute
        real_run = subprocess.run
        git_ok = subprocess.CompletedProcess(["git"], 0, stdout="d" * 40 + "\n")
        fake_git = lambda cmd, *a, **kw: git_ok if cmd and cmd[0] == "git" else real_run(cmd, *a, **kw)

        def sigterm_during_source_stamp(_source):
            os.kill(os.getpid(), signal.SIGTERM)
            return {}

        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())), \
                patch.object(subprocess, "run", side_effect=fake_git), \
                patch.object(verification_advisories, "source_stamp", side_effect=sigterm_during_source_stamp), \
                patch.object(verification_execute, "resolve_request", side_effect=AssertionError("resolved after SIGTERM")):
            code = Executor(self.queue, directory, (batch.file.fileno(),)).run()
        self.assertEqual(code, 128 + signal.SIGTERM)
        with self.queue.locked():
            self.assertEqual(reservations(self.queue, execution.lock_file), [], "pre-stage SIGTERM leaked reservation")
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "unverified")
        self.assertEqual(receipt["exit_code"], 2)
        self.assertIn("interrupted", receipt["reason"].lower())

    def test_sigterm_during_stage_startup_releases_reservation_and_skips_spawn(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "sigterm-startup-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:startup", "arguments": ["fixture:startup"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:startup"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        import verification_advisories
        import verification_execute
        real_run = subprocess.run
        git_ok = subprocess.CompletedProcess(["git"], 0, stdout="d" * 40 + "\n")
        fake_git = lambda cmd, *a, **kw: git_ok if cmd and cmd[0] == "git" else real_run(cmd, *a, **kw)
        original_start = Executor.start_stage
        original_acquire = Reservation.acquire
        acquired = threading.Event()
        release_worker = threading.Event()

        def paused_acquire(res, interested):
            ok = original_acquire(res, interested)
            acquired.set()
            release_worker.wait()
            return ok

        def sigterm_after_submit(executor_self, peers, stage_id, pool, active_reservations=None):
            job = original_start(executor_self, peers, stage_id, pool, active_reservations)
            acquired.wait()
            try:
                os.kill(os.getpid(), signal.SIGTERM)
            finally:
                release_worker.set()
            return job

        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())), \
                patch.object(subprocess, "run", side_effect=fake_git), \
                patch.object(verification_advisories, "source_stamp", return_value={}), \
                patch.object(verification_execute, "resolve_request", side_effect=lambda r: r["plan"]["stages"]), \
                patch.object(verification_execute, "task_command", return_value=[sys.executable, "-c", "pass"]), \
                patch.object(verification_execute, "profile", return_value={"locks": ["fixture"], "workers": 1}), \
                patch.object(Reservation, "acquire", paused_acquire), \
                patch.object(Executor, "start_stage", sigterm_after_submit), \
                patch.object(verification_execute.subprocess, "Popen", side_effect=AssertionError("spawned after SIGTERM")):
            code = Executor(self.queue, directory, (batch.file.fileno(),)).run()
        self.assertEqual(code, 128 + signal.SIGTERM)
        with self.queue.locked():
            self.assertEqual(reservations(self.queue, execution.lock_file), [], "startup SIGTERM leaked reservation")
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "unverified")
        self.assertEqual(receipt["exit_code"], 2)
        self.assertIn("interrupted", receipt["reason"].lower())

    def test_normal_completion_releases_reservation_and_writes_passed_receipt(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "normal-complete-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:ok", "arguments": ["fixture:ok"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:ok"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        import verification_advisories
        import verification_execute
        real_run = subprocess.run
        git_ok = subprocess.CompletedProcess(["git"], 0, stdout="d" * 40 + "\n")
        fake_git = lambda cmd, *a, **kw: git_ok if cmd and cmd[0] == "git" else real_run(cmd, *a, **kw)
        previous = signal.getsignal(signal.SIGTERM)
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())), \
                patch.object(subprocess, "run", side_effect=fake_git), \
                patch.object(verification_advisories, "source_stamp", return_value={}), \
                patch.object(verification_execute, "resolve_request", side_effect=lambda r: r["plan"]["stages"]), \
                patch.object(verification_execute, "task_command", return_value=[sys.executable, "-c", "pass"]), \
                patch.object(verification_execute, "profile", return_value={"locks": ["fixture"], "workers": 1}), \
                patch.object(verification_execute, "unscoped", return_value=False):
            code = Executor(self.queue, directory, (batch.file.fileno(),)).run()
        self.assertEqual(code, 0)
        self.assertEqual(signal.getsignal(signal.SIGTERM), previous)
        with self.queue.locked():
            self.assertEqual(reservations(self.queue, execution.lock_file), [], "normal exit leaked reservation")
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "passed")
        self.assertEqual(receipt["exit_code"], 0)

    def test_sigterm_stops_running_child_in_process_and_unresolvable_request_stays_unverified(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "inproc-stop-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:stop", "arguments": ["fixture:stop"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:stop"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        ready = self.root / "inproc-ready"
        stage_script = (
            "import os, time\nfrom pathlib import Path\n"
            f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
            "while True: time.sleep(0.05)\n"
        )
        import verification_advisories
        import verification_execute
        real_run = subprocess.run
        git_ok = subprocess.CompletedProcess(["git"], 0, stdout="d" * 40 + "\n")
        fake_git = lambda cmd, *a, **kw: git_ok if cmd and cmd[0] == "git" else real_run(cmd, *a, **kw)
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())), \
                patch.object(subprocess, "run", side_effect=fake_git), \
                patch.object(verification_advisories, "source_stamp", return_value={}), \
                patch.object(verification_execute, "resolve_request", side_effect=ValueError("bad request")):
            code = Executor(self.queue, directory, (batch.file.fileno(),)).run()
        self.assertEqual(code, 1)
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "unverified")
        self.assertEqual(receipt["exit_code"], 2)
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())):
            executor = Executor(self.queue, directory, (batch.file.fileno(),))
            def stop_once_ready(_consumers):
                if ready.exists():
                    executor.stopping.set()
                    return False
                return True
            spec = {"locks": ["fixture"], "workers": 1}
            with Reservation(self.queue, execution.lock_file, batch.entry["ticket"], "fixture", spec, 1) as cap, \
                    patch.object(executor, "interested", side_effect=stop_once_ready):
                code = executor.run_command([sys.executable, "-c", stage_script], directory / "stop.log",
                                            [req_ticket], reservation=cap)
        self.assertEqual(code, 130)
        with self.assertRaises(ProcessLookupError):
            os.kill(int(ready.read_text().strip()), 0)

    def test_sigterm_handler_is_lock_free_while_stopping_condition_is_held(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "lock-free-sigterm-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:lockfree", "arguments": ["fixture:lockfree"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:lockfree"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        import verification_advisories
        import verification_execute
        real_run = subprocess.run
        git_ok = subprocess.CompletedProcess(["git"], 0, stdout="d" * 40 + "\n")
        fake_git = lambda cmd, *a, **kw: git_ok if cmd and cmd[0] == "git" else real_run(cmd, *a, **kw)
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())):
            executor = Executor(self.queue, directory, (batch.file.fileno(),))
            observed = {}

            def invoke_handler_under_event_lock(_source):
                handler = signal.getsignal(signal.SIGTERM)
                with executor.stopping._cond:
                    handler(signal.SIGTERM, None)
                    observed["event_set_in_handler"] = executor.stopping.is_set()
                    observed["signal_recorded"] = executor._terminated_signal
                    observed["interested_while_locked"] = executor.interested([req_ticket])
                observed["checkpoint_stopping"] = executor.is_stopping()
                observed["event_set_after_checkpoint"] = executor.stopping.is_set()
                return {}

            with patch.object(subprocess, "run", side_effect=fake_git), \
                    patch.object(verification_advisories, "source_stamp", side_effect=invoke_handler_under_event_lock), \
                    patch.object(verification_execute, "resolve_request", side_effect=AssertionError("resolved after SIGTERM")):
                code = executor.run()
        self.assertEqual(code, 128 + signal.SIGTERM)
        self.assertFalse(observed["event_set_in_handler"], "SIGTERM handler acquired/set threading.Event")
        self.assertEqual(observed["signal_recorded"], signal.SIGTERM)
        self.assertFalse(observed["interested_while_locked"], "interested() did not observe lock-free signal state")
        self.assertTrue(observed["checkpoint_stopping"])
        self.assertTrue(observed["event_set_after_checkpoint"])
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "unverified")
        self.assertEqual(receipt["exit_code"], 2)

    def test_supervisor_publishes_unverified_and_releases_lease_when_executor_returns_143(self):
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "sup-143-batch"
        directory.mkdir()
        batch_ticket = "fixture-sup-batch"
        batch_path = self.queue.root / f"{batch_ticket}.lease"
        batch_file = batch_path.open("x+")
        execution.lock_file(batch_file)
        batch_entry = {
            "kind": "batch", "ticket": batch_ticket, "pid": os.getpid(), "name": "verification batch",
            "phase": "capture", "lease_fd": 200, "source": str(self.root), "workers": 1,
            "state": "running", "queued_at": 0.0, "started_at": 0.0, "batch_id": directory.name,
            "members": [req_ticket], "directory": str(directory),
        }
        lifetime.Capability(batch_path, batch_file, batch_entry).write()
        stage = {"kind": "task", "name": "fixture:sup143", "arguments": ["fixture:sup143"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": batch_entry,
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:sup143"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        driver = (
            "import importlib.util, json, sys\n"
            "from pathlib import Path\n"
            "from unittest.mock import patch\n"
            "import verification_batch\n"
            f"spec = importlib.util.spec_from_file_location('exec_mod', {str(SCRIPT)!r})\n"
            "mod = importlib.util.module_from_spec(spec)\n"
            "spec.loader.exec_module(mod)\n"
            f"queue = mod.Queue(Path({str(self.queue.root)!r}), Path({str(self.queue.history)!r}))\n"
            f"commit = 'c' * 40\n"
            "real_popen = verification_batch.subprocess.Popen\n"
            "def fake_popen(_cmd, **kw):\n"
            "    return real_popen([sys.executable, '-c', 'import sys; sys.exit(143)'], **kw)\n"
            "with patch.object(verification_batch, 'capture_source', return_value=(0, commit)), \\\n"
            "        patch.object(verification_batch.subprocess, 'Popen', side_effect=fake_popen), \\\n"
            "        patch.object(verification_batch, 'prune'):\n"
            f"    sys.exit(verification_batch.supervise(queue, Path({str(directory)!r}), {batch_file.fileno()}))\n"
        )
        proc = subprocess.Popen(
            [sys.executable, "-c", driver],
            env={**os.environ, "PYTHONPATH": str(SCRIPT.parent)},
            pass_fds=(batch_file.fileno(),),
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        batch_file.close()
        out, _ = proc.communicate()
        self.assertEqual(proc.returncode, 2, out)
        finished = json.loads((directory / "finished.json").read_text())
        self.assertEqual(finished["status"], "unverified")
        self.assertEqual(finished["exit_code"], 2)
        receipt = json.loads((directory / f"{req_ticket}.json").read_text())
        self.assertEqual(receipt["status"], "unverified")
        self.assertEqual(receipt["exit_code"], 2)
        with self.queue.locked():
            self.assertNotIn(batch_ticket, [e["ticket"] for e in self.queue.entries()],
                             "supervisor leaked batch lease after executor exited 143")

    def test_start_stage_failure_releases_reservation_before_submit(self):
        batch = self.capability("lease")
        req = self.capability("lease")
        req_ticket = req.entry["ticket"]
        directory = self.root / "submit-fail-batch"
        directory.mkdir()
        stage = {"kind": "task", "name": "fixture:fail", "arguments": ["fixture:fail"],
                 "options": [], "flags": [], "packages": []}
        plan = {
            "batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": [req_ticket], "source": str(self.root)},
            "requests": [{"ticket": req_ticket, "order": 1, "source": str(self.root),
                          "queued_at": 0.0, "compatibility": {},
                          "plan": {"names": ["fixture:fail"], "stages": [stage]}}],
        }
        (directory / "plan.json").write_text(json.dumps(plan))
        import verification_execute

        class BrokenPool:
            def submit(self, *_args, **_kwargs):
                raise RuntimeError("pool submit failed")

        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40,
                        PW_TEST_EXECUTION_FD=str(batch.file.fileno())), \
                patch.object(verification_execute, "profile", return_value={"locks": ["fixture"], "workers": 1}):
            executor = Executor(self.queue, directory, (batch.file.fileno(),))
            active = set()
            with self.assertRaisesRegex(RuntimeError, "pool submit failed"):
                executor.start_stage([(plan["requests"][0], stage, ["task"], 0)], "stage-001", BrokenPool(), active)
        self.assertEqual(active, set())
        with self.queue.locked():
            self.assertEqual(reservations(self.queue, execution.lock_file), [])


    def test_stage_spawn_is_unaffected_by_a_descriptor_it_does_not_own_closing(self):
        batch = self.capability("lease")
        directory = self.root / "foreign-descriptor-batch"
        directory.mkdir()
        plan = {"batch": {"ticket": batch.entry["ticket"], "workers": 1, "members": ["request"]},
                "requests": [{"ticket": "request", "order": 1}]}
        (directory / "plan.json").write_text(json.dumps(plan))
        # The environment names a descriptor this process never received; another thread's file holds the number.
        with (self.root / "transient").open("w") as transient:
            foreign = fcntl.fcntl(transient.fileno(), fcntl.F_DUPFD, 300)
        open_foreign = [foreign]
        self.addCleanup(lambda: [os.close(fd) for fd in open_foreign])
        spawn = subprocess.Popen

        def owner_closes_before_spawn(*args, **kwargs):
            # The barrier: that thread closes its file after the stage chose its descriptors, before the fork.
            while open_foreign:
                os.close(open_foreign.pop())
            return spawn(*args, **kwargs)
        child = "import os\nfor key in ('PW_TEST_EXECUTION_FD', 'PW_TEST_RESOURCE_FD'): os.fstat(int(os.environ[key]))\n"
        log = directory / "stage.log"
        with patch.dict(os.environ, PW_SOURCE_SNAPSHOT_COMMIT="c" * 40, PW_TEST_EXECUTION_FD=str(batch.file.fileno()),
                        PW_TEST_RESOURCE_FD=str(foreign)):
            executor = Executor(self.queue, directory, (batch.file.fileno(),))
            with patch.object(executor, "interested", return_value=True), \
                    patch.object(verification_execute.subprocess, "Popen", side_effect=owner_closes_before_spawn):
                code = executor.run_command([sys.executable, "-c", child], log, ["request"])
        self.assertEqual(open_foreign, [])
        self.assertEqual(code, 0, log.read_text())
        with self.queue.locked():
            self.assertEqual(reservations(self.queue, execution.lock_file), [])


class HolderIdentityTests(unittest.TestCase):
    def test_recycled_pid_never_receives_a_signal(self):
        with patch.object(custody.os, "pidfd_open", return_value=123, create=True), \
                patch.object(custody.os, "close"), patch.object(custody, "birth", return_value="replacement"), \
                patch.object(custody, "holds") as holds, patch.object(custody.os, "kill") as kill, \
                patch.object(custody.signal, "pidfd_send_signal", create=True) as send:
            self.assertFalse(custody.signal_holder(12345, "original", Path("unused"), (1, 2), signal.SIGTERM))
            holds.assert_not_called()
            kill.assert_not_called()
            send.assert_not_called()

    def test_same_pid_without_the_capability_never_receives_a_signal(self):
        with patch.object(custody.os, "pidfd_open", return_value=123, create=True), \
                patch.object(custody.os, "close"), patch.object(custody, "birth", return_value="original"), \
                patch.object(custody, "holds", return_value=False), patch.object(custody.os, "kill") as kill, \
                patch.object(custody.signal, "pidfd_send_signal", create=True) as send:
            self.assertFalse(custody.signal_holder(12345, "original", Path("unused"), (1, 2), signal.SIGTERM))
            kill.assert_not_called()
            send.assert_not_called()
