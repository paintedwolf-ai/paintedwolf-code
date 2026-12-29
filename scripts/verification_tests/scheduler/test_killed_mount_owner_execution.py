"""A real process killed while holding a real view mount inside its run: teardown settles it alone."""

import fcntl
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

from artifact_paths import run_root
from verification_health import owner_identity
from verification_lifecycle import custody, run_lease
from verification_lifecycle import terminal as lifetime

SCRIPTS = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("killed_owner_execution", SCRIPTS / "test-execution.py")
execution = importlib.util.module_from_spec(spec)
spec.loader.exec_module(execution)
HOLDER = "./internal/layeredfs/adapter/platform/testdata/mountholder"


def mount_facility_absent():
    if sys.platform == "linux":
        return None if os.path.exists("/dev/fuse") and shutil.which("fusermount3") else "no FUSE device or helper"
    if sys.platform == "darwin":
        return None
    return "no mounted adapter on this platform"


def wait_until(done, timeout=15.0, describe=None):
    deadline = time.monotonic() + timeout
    while not done():
        if time.monotonic() >= deadline:
            state = describe() if describe is not None else "condition not met"
            raise AssertionError(f"timed out after {timeout:.1f}s: {state}")
        time.sleep(0.02)


def alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


@unittest.skipIf(mount_facility_absent(), mount_facility_absent())
class KilledMountOwnerTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tools = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.tools.cleanup)
        cls.binary = Path(cls.tools.name) / "mountholder"
        subprocess.run(["go", "build", "-o", str(cls.binary), HOLDER], cwd=SCRIPTS.parent / "lycaon", check=True)

    def setUp(self):
        # Fixtures live in the real run root, so even a killed fixture is settled like any run.
        self.run_root = run_root(os.environ)
        self.run_root.mkdir(mode=0o700, exist_ok=True)
        self.state = tempfile.TemporaryDirectory()
        self.addCleanup(self.state.cleanup)
        self.queue = execution.Queue(Path(self.state.name) / "queue", Path(self.state.name) / "history")
        self.sequence = 0

    def run_directory(self):
        with (self.run_root / ".collection.lock").open("a") as collection:
            fcntl.flock(collection, fcntl.LOCK_EX)
            run = Path(os.path.realpath(tempfile.mkdtemp(prefix="go-test.lease.", dir=self.run_root)))
            lease = (run / ".lease").open("w")
        execution.lock_file(lease)
        (run / "tmp").mkdir()
        self.addCleanup(run_lease.prune, self.run_root, run)
        return run, lease

    def holder(self, run, inherited, wedge):
        """Start a holder through a producer that exits, as a digest's descendants outlive it."""
        self.sequence += 1
        ready, stop = run / f"ready-{self.sequence}", run / f"stop-{self.sequence}"
        environment = {**os.environ, "TMPDIR": str(run / "tmp"), **({"MOUNTHOLDER_WEDGE": "1"} if wedge else {})}
        command = [str(self.binary), str(run / "tmp" / "v"), str(ready), str(stop)]
        producer = ("import subprocess,sys,time\nfrom pathlib import Path\n"
                    f"helper = subprocess.Popen({command!r},pass_fds={inherited!r},start_new_session=True,"
                    "stdout=subprocess.DEVNULL,stderr=subprocess.PIPE)\n"
                    f"ready = Path({str(ready)!r})\n"
                    "deadline = time.monotonic() + 15.0\n"
                    "while not ready.exists():\n"
                    "    if helper.poll() is not None:\n"
                    "        err = helper.stderr.read().decode(errors='replace') if helper.stderr else ''\n"
                    "        sys.stderr.write(f'mountholder exited early rc={helper.returncode}: {err}\\n')\n"
                    "        sys.exit(2)\n"
                    "    if time.monotonic() >= deadline:\n"
                    "        helper.kill()\n"
                    "        helper.wait()\n"
                    "        sys.stderr.write('mountholder timed out waiting for ready file\\n')\n"
                    "        sys.exit(3)\n"
                    "    time.sleep(.01)\n")
        child = subprocess.Popen([sys.executable, "-c", producer], pass_fds=inherited, env=environment,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True, start_new_session=True)
        try:
            _, stderr = child.communicate(timeout=20.0)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(child.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            _, stderr = child.communicate(timeout=5.0)
            self.fail(f"holder producer timed out; ready_exists={ready.exists()} stderr={stderr!r}")
        self.assertEqual(child.returncode, 0, f"holder producer failed rc={child.returncode}: {stderr!r}")
        report = json.loads(ready.read_text())
        self.addCleanup(self.settle_fixture, report, stop)
        return child, report, stop

    def settle_fixture(self, report, stop):
        """A failed test still ends what it started, by its exact identity."""
        if stop.parent.exists():
            stop.touch()
        if report["mount"] in run_lease.mount_points() and sys.platform == "linux":
            for connection in run_lease.fuse_connections(report["mount"]):
                if not alive(report["pid"]) or run_lease.thread_group_dying(report["pid"]):
                    run_lease.abort_connection(connection)
        deadline = time.monotonic() + 15.0
        while report["mount"] in run_lease.mount_points():
            if time.monotonic() >= deadline:
                raise AssertionError(
                    f"settle_fixture timed out waiting for unmount of {report['mount']!r}; alive={alive(report['pid'])}"
                )
            if not alive(report["pid"]) or sys.platform == "darwin":
                run_lease.force_unmount(report["mount"])
            time.sleep(0.05)
        # Its lease stays held until it exits, and collection leaves a held run alone.
        deadline = time.monotonic() + 15.0
        while alive(report["pid"]):
            if time.monotonic() >= deadline:
                raise AssertionError(f"settle_fixture timed out waiting for pid {report['pid']} to exit")
            time.sleep(0.05)

    def capability(self, run):
        path = self.queue.root / f"fixture-{run.name}.resource"
        file = path.open("x+")
        execution.lock_file(file)
        entry = {"ticket": path.stem, "kind": "invocation", "state": "running", "name": "fixture",
                 "pid": os.getpid(), "owner_identity": owner_identity(os.getpid()), "batch": "shared",
                 "locks": ["fixture"], "shared_locks": [], "workers": 1}
        capability = lifetime.Capability(path, file, entry)
        capability.write()
        self.addCleanup(lambda: capability.file.close())
        return capability

    def wait_wedged(self, report):
        if sys.platform != "linux":
            return
        connection = run_lease.fuse_connections(report["mount"])[0]
        waiting = run_lease.FUSE_CONNECTIONS / connection.device / "waiting"
        wait_until(lambda: int(waiting.read_text()) >= 2)

    def outside_mount(self):
        """A live owner's mount in another leased run, whose connection must keep answering."""
        run, lease = self.run_directory()
        self.addCleanup(lease.close)
        _, report, _ = self.holder(run, (lease.fileno(),), wedge=False)
        return run, report

    def assert_outside_untouched(self, run, report):
        self.assertTrue(run.is_dir())
        self.assertIn(report["mount"], run_lease.mount_points())
        self.assertEqual((Path(report["mount"]) / "f").read_text(), "x")

    def assert_nothing_left(self, run, report):
        wait_until(lambda: not alive(report["pid"]))
        token = f"view-holder-{report['pid']}"
        self.assertEqual([point for point in run_lease.mount_points() if token in point], [])
        self.assertFalse(run.exists())
        self.assertEqual(list(Path("/tmp").glob(f"*{token}*")), [])

    def kill_wedged(self, report):
        self.wait_wedged(report)
        os.kill(report["pid"], signal.SIGKILL)
        if sys.platform == "linux":
            wait_until(lambda: run_lease.thread_group_dying(report["pid"]))
            self.assertTrue(alive(report["pid"]), "the wedge this test exists for did not form")

    def test_terminal_settlement_frees_a_killed_owner_with_no_blocked_batch(self):
        outside_run, outside = self.outside_mount()
        run, lease = self.run_directory()
        capability = self.capability(run)
        child, report, _ = self.holder(run, (lease.fileno(), capability.file.fileno()), wedge=True)
        lease.close()
        self.kill_wedged(report)
        if sys.platform == "linux":
            self.assertEqual(custody.lease_holders(capability.path) - {os.getpid()}, {report["pid"]})

        tainted = lifetime.TerminalSettlement(self.queue, capability, child).finish()

        self.assertFalse(tainted)
        self.assertEqual(capability.entry["terminal_settlement"]["state"], "settled")
        self.assert_nothing_left(run, report)
        self.assert_outside_untouched(outside_run, outside)

    def test_the_next_collection_frees_a_killed_owner_with_no_supervisor(self):
        outside_run, outside = self.outside_mount()
        run, lease = self.run_directory()
        _, report, _ = self.holder(run, (lease.fileno(),), wedge=True)
        lease.close()
        self.kill_wedged(report)
        if sys.platform != "linux":
            # Nothing proves another process's death here until it has exited.
            wait_until(lambda: not alive(report["pid"]))

        subprocess.run([sys.executable, str(SCRIPTS / "test-run-lease.py"), "prune", str(self.run_root)], check=True)

        self.assert_nothing_left(run, report)
        self.assert_outside_untouched(outside_run, outside)

    def test_settlement_collects_a_run_whose_server_is_already_dead(self):
        outside_run, outside = self.outside_mount()
        run, lease = self.run_directory()
        capability = self.capability(run)
        child, report, _ = self.holder(run, (lease.fileno(), capability.file.fileno()), wedge=False)
        lease.close()
        os.kill(report["pid"], signal.SIGKILL)
        wait_until(lambda: not alive(report["pid"]))
        self.assertIn(report["mount"], run_lease.mount_points())

        tainted = lifetime.TerminalSettlement(self.queue, capability, child).finish()

        self.assertFalse(tainted)
        self.assert_nothing_left(run, report)
        self.assert_outside_untouched(outside_run, outside)

    def test_a_held_run_with_a_live_owner_is_not_settled(self):
        run, lease = self.run_directory()
        self.addCleanup(lease.close)
        _, report, stop = self.holder(run, (lease.fileno(),), wedge=False)
        run_lease.collect_runs(frozenset())
        self.assert_outside_untouched(run, report)
        self.assertFalse(run_lease.release_stranded_connections(run))
        stop.touch()
        wait_until(lambda: report["mount"] not in run_lease.mount_points())


class StrandedConnectionFactTests(unittest.TestCase):
    @unittest.skipUnless(sys.platform == "linux", "only Linux exposes another process's pending signals")
    def test_a_thread_without_a_pending_kill_is_not_dying(self):
        self.assertFalse(run_lease.thread_group_dying(os.getpid()))

    @unittest.skipUnless(sys.platform == "linux", "only Linux exposes another process's pending signals")
    def test_a_process_with_no_record_has_no_claim(self):
        self.assertTrue(run_lease.thread_group_dying(2 ** 22 + 1))

    @unittest.skipIf(sys.platform == "linux", "Linux proves death from the process itself")
    def test_a_holder_this_process_did_not_kill_is_not_proven_dead(self):
        with tempfile.TemporaryDirectory() as run:
            with mock.patch.object(run_lease, "mount_points") as table:
                self.assertFalse(run_lease.release_stranded_connections(Path(run)))
            table.assert_not_called()

    def test_collection_failure_is_reported_not_raised(self):
        killed = frozenset({123})
        with mock.patch.object(run_lease, "prune", side_effect=OSError("unreadable")) as prune, \
                mock.patch.object(run_lease, "run_root", return_value=Path("/fixture-runs")), \
                mock.patch("sys.stderr", new_callable=io.StringIO) as stderr:
            run_lease.collect_runs(killed)
        prune.assert_called_once_with(Path("/fixture-runs"), killed=killed)
        self.assertTrue(stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
