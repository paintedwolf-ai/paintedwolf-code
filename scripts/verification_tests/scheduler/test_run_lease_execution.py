import contextlib
import errno
import fcntl
import io
import itertools
import os
from pathlib import Path
import resource
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import artifact_paths
from artifact_paths import run_root
from verification_lifecycle import run_lease


class OperationTempExecution(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve() / "runs"
        for patcher in (mock.patch.object(run_lease, "mount_points", return_value=[]),
                        mock.patch.object(run_lease, "HOLDERS_EXIT_SECONDS", 0)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_an_operation_that_exits_takes_its_temp_with_it(self):
        with run_lease.operation_temp("stage", self.root) as (temp, _):
            (temp / "go-build1" / "b001").mkdir(parents=True)
            (temp / "go-build1" / "b001" / "pkg.test").write_bytes(b"binary")
        self.assertEqual(list(self.root.iterdir()), [self.root / ".collection.lock"])

    def test_a_killed_descendant_releases_its_temp_to_the_next_collection(self):
        with run_lease.operation_temp("stage", self.root) as (temp, lease):
            run = temp.resolve().parent
            holder = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"], pass_fds=(lease,))
            self.addCleanup(holder.kill)
            (temp / "go-build1").mkdir()
        self.assertTrue((temp / "go-build1").exists(), "temp was removed under a live descendant")
        run_lease.prune(self.root)
        self.assertTrue(temp.exists(), "collection removed a held run")
        holder.kill()
        holder.wait()
        run_lease.prune(self.root)
        self.assertFalse(run.exists())
        self.assertFalse(temp.exists() or temp.is_symlink())

    def test_a_starting_run_keeps_what_another_runs_application_put_beside_the_runs(self):
        with run_lease.operation_temp("stage", self.root):
            placed = self.root / ".application-folder"
            placed.mkdir()
            with run_lease.operation_temp("stage", self.root):
                self.assertTrue(placed.is_dir(), "a starting run removed a folder in use")
            (placed / "tree").write_text("work")
        self.assertEqual((placed / "tree").read_text(), "work")

    def test_a_folder_written_to_while_it_is_removed_goes_with_the_next_run(self):
        rmdir = Path.rmdir

        def written_first(path):
            if path.parent == self.root:
                (path / "late").write_text("written by a process that outlived its run")
            rmdir(path)

        with mock.patch.object(Path, "rmdir", written_first), contextlib.redirect_stderr(io.StringIO()):
            with run_lease.operation_temp("stage", self.root) as (temp, _):
                run = temp.resolve().parent
        self.assertTrue((run / "late").exists())
        with run_lease.operation_temp("stage", self.root):
            self.assertFalse(run.exists(), "a removal that stopped at its last step was never retried")

    def test_configured_temp_root_keeps_physical_unix_socket_paths_within_limit_and_cleans_run(self):
        # Match a 26-byte configured TMPDIR (e.g. /var/scratch/pw-runner/tmp); the compact
        # lease path keeps physical AF_UNIX socket paths well under 104/108-byte sun_path limits.
        base = Path(tempfile.mkdtemp(dir="/tmp", prefix="pw-vol-")).resolve()
        self.addCleanup(lambda: shutil.rmtree(base, ignore_errors=True))
        configured = base / "configured-tmp"
        configured.mkdir()
        configured_root = run_root({"TMPDIR": str(configured)})
        with run_lease.operation_temp("stage", configured_root) as (temp, _):
            self.assertEqual(temp.resolve(strict=True), temp)
            self.assertEqual(temp.parent.parent, configured_root.resolve())
            sock_dir = temp / "pw-chooser-bus-12345678"
            sock_dir.mkdir()
            sock_path = sock_dir / "bus"
            self.assertLess(len(str(sock_path)), 104)
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as listener:
                listener.bind(str(sock_path))
                self.assertTrue(sock_path.is_socket())
        self.assertFalse(temp.parent.exists())

    def test_a_mac_that_nobody_gave_a_temp_folder_leaves_room_for_a_tools_sockets(self):
        default = "/private/var/folders/xx/0123456789abcdefghij0123456789/T"
        with mock.patch.object(artifact_paths.sys, "platform", "darwin"), \
                mock.patch.object(artifact_paths.os, "confstr", return_value=default):
            root = run_root({"TMPDIR": default})
            self.assertEqual(run_root({"TMPDIR": "/Volumes/tests"}).parent, Path("/Volumes/tests").resolve())
        socket_path = root / "s.12345678" / "t" / "fixture-12345678" / "pgp-12345678" / "S.gpg-agent.browser"
        self.assertLess(len(str(socket_path)), 104)

    def test_operation_environment_points_go_and_temp_into_the_run_and_keeps_the_host_temp(self):
        run = Path("/runs/stage.lease.x/tmp")
        environment = run_lease.temp_environment({"TMPDIR": "/host", "GOTMPDIR": "/configured"}, run)
        self.assertEqual((environment["TMPDIR"], environment["GOTMPDIR"], environment["PW_HOST_TMPDIR"]),
                         (str(run), str(run), "/host"))
        nested = run_lease.temp_environment(environment, Path("/runs/run.lease.y/tmp"))
        self.assertEqual(nested["PW_HOST_TMPDIR"], "/host")
        for env in ({"TMPDIR": "/host"}, environment, nested):
            self.assertEqual(run_root(env).parent, Path("/host").resolve())


class TestRunPruneExecution(unittest.TestCase):
    def setUp(self):
        self.lease = run_lease
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()

    def run_dir(self, name):
        run = self.root / name
        (run / "tmp" / "mounts" / "primary").mkdir(parents=True)
        (run / ".lease").write_text("")
        return run

    def prune(self, *candidate):
        report = io.StringIO()
        with contextlib.redirect_stderr(report):
            self.lease.prune(self.root, *candidate)
        return report.getvalue()

    def without_mounts(self):
        patcher = mock.patch.object(self.lease, "mount_points", return_value=[])
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_a_root_named_through_a_link_accepts_its_resolved_children_only(self):
        self.without_mounts()
        alias = Path(tempfile.mkdtemp()) / "alias"
        self.addCleanup(alias.parent.rmdir)
        alias.symlink_to(self.root)
        self.addCleanup(alias.unlink)
        run = self.run_dir("go-test.lease.linked")
        self.lease.prune(alias, run)
        self.assertFalse(run.exists())
        nested = self.run_dir("go-test.lease.outer") / "go-test.lease.inner"
        nested.mkdir()
        for candidate in (nested, alias.parent / "go-test.lease.elsewhere"):
            with self.subTest(candidate=candidate), self.assertRaisesRegex(ValueError, "immediate child"):
                self.lease.prune(alias, candidate)

    def test_unleased_runs_are_removed_silently(self):
        self.without_mounts()
        run = self.run_dir("go-test.lease.a")
        self.assertEqual(self.prune(), "")
        self.assertFalse(run.exists())

    def test_a_held_lease_keeps_its_run_and_its_mount(self):
        run = self.run_dir("go-test.lease.held")
        with open(run / ".lease") as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            with mock.patch.object(self.lease, "mount_points") as table, mock.patch.object(
                self.lease, "force_unmount"
            ) as unmount:
                self.assertEqual(self.prune(), "")
        table.assert_not_called()
        unmount.assert_not_called()
        self.assertTrue(run.exists())

    def test_a_timed_out_removal_is_reported_and_keeps_only_its_run(self):
        self.without_mounts()
        stuck = self.run_dir("go-test.lease.stuck")
        other = self.run_dir("go-test.lease.other")
        failing = os.lstat(stuck / "tmp" / "mounts" / "primary")
        real_chmod = os.chmod

        def chmod(path, mode, **arguments):
            if os.path.samestat(os.lstat(path, **arguments), failing):
                raise TimeoutError(60, "Operation timed out", str(path))
            real_chmod(path, mode, **arguments)

        with mock.patch.object(self.lease.os, "chmod", chmod):
            report = self.prune()
        self.assertIn(f"keeping {stuck}", report)
        self.assertIn("Operation timed out", report)
        self.assertTrue(stuck.exists())
        self.assertFalse(other.exists())

    def test_a_partial_removal_is_retried_by_the_next_prune(self):
        self.without_mounts()
        run = self.run_dir("go-test.lease.partial")
        with mock.patch.object(self.lease.os, "rmdir", side_effect=OSError("busy")):
            self.assertIn(f"keeping {run}", self.prune())
        self.assertTrue((run / ".lease").exists())
        self.assertEqual(self.prune(), "")
        self.assertFalse(run.exists())

    def test_removing_a_named_run_reports_instead_of_raising(self):
        self.without_mounts()
        run = self.run_dir("go-test.lease.named")
        with mock.patch.object(self.lease.os, "chmod", side_effect=TimeoutError("timed out")):
            self.assertIn(f"keeping {run}", self.prune(run))
        self.assertTrue(run.exists())

    def test_an_unreadable_mount_table_keeps_every_run(self):
        run = self.run_dir("go-test.lease.unknown")
        failure = subprocess.TimeoutExpired("/sbin/mount", 15)
        with mock.patch.object(self.lease, "mount_points", side_effect=failure):
            self.assertIn(f"keeping {run}", self.prune())
        self.assertTrue(run.exists())

    def test_a_left_mount_is_detached_deepest_first_before_removal(self):
        run = self.run_dir("go-test.lease.killed")
        outer = str(run / "tmp" / "mounts")
        inner = str(run / "tmp" / "mounts" / "primary")
        unrelated = "/elsewhere"
        tables = iter([[unrelated, outer, inner], [unrelated]])
        with mock.patch.object(self.lease, "mount_points", lambda: next(tables)), mock.patch.object(
            self.lease, "force_unmount"
        ) as unmount:
            self.assertEqual(self.prune(), "")
        self.assertEqual([call.args[0] for call in unmount.call_args_list], [inner, outer])
        self.assertFalse(run.exists())

    def test_a_mount_that_stays_keeps_its_run_without_touching_it(self):
        run = self.run_dir("go-test.lease.dead")
        other = self.run_dir("go-test.lease.other")
        mount = str(run / "tmp" / "mounts" / "primary")
        mounted = os.lstat(mount)
        real_chmod = os.chmod

        def chmod(path, mode, **arguments):
            self.assertFalse(
                os.path.samestat(os.lstat(path, **arguments), mounted), "must not touch a mount it could not detach"
            )
            real_chmod(path, mode, **arguments)

        with mock.patch.object(self.lease, "mount_points", return_value=[mount]), mock.patch.object(
            self.lease, "force_unmount"
        ), mock.patch.object(self.lease.os, "chmod", chmod):
            report = self.prune()
        self.assertIn(f"keeping {run}", report)
        self.assertIn(mount, report)
        self.assertTrue((run / ".lease").exists())
        self.assertFalse(other.exists())

    def test_a_sibling_sharing_the_name_prefix_is_not_detached(self):
        run = self.run_dir("go-test.lease.a")
        sibling_mount = str(self.root / "go-test.lease.ab" / "mount")
        with mock.patch.object(self.lease, "mount_points", return_value=[sibling_mount]), mock.patch.object(
            self.lease, "force_unmount"
        ) as unmount:
            self.assertEqual(self.prune(run), "")
        unmount.assert_not_called()
        self.assertFalse(run.exists())

    def test_a_symlinked_root_still_matches_the_kernels_resolved_path(self):
        run = self.run_dir("go-test.lease.linked")
        link = self.root.parent / f"{self.root.name}-link"
        link.symlink_to(self.root)
        self.addCleanup(link.unlink)
        mount = str(run / "tmp" / "mounts" / "primary")
        tables = iter([[mount], []])
        with mock.patch.object(self.lease, "mount_points", lambda: next(tables)), mock.patch.object(
            self.lease, "force_unmount"
        ) as unmount:
            self.lease.remove_released(link / run.name)
        unmount.assert_called_once_with(mount)
        self.assertFalse(run.exists())


class MountHelperExecution(unittest.TestCase):
    MOUNT = "/run root/tmp/mount"

    def setUp(self):
        self.lease = run_lease

    def platform(self, name):
        patcher = mock.patch.object(self.lease.sys, "platform", name)
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_macos_mount_table_keeps_paths_with_spaces(self):
        self.platform("darwin")
        listing = mock.Mock(stdout=b"/dev/disk3 on / (apfs)\n127.0.0.1:/views/a on /tmp/a b/mnt (nfs, nodev)\nnoise\n")
        with mock.patch.object(self.lease.subprocess, "run", return_value=listing):
            self.assertEqual(self.lease.mount_points(), ["/", "/tmp/a b/mnt"])

    def test_linux_mount_table_decodes_escaped_paths(self):
        self.platform("linux")
        table = (
            b"25 1 0:23 / / rw - ext4 /dev/sda rw\n"
            b"36 25 0:30 / /tmp/a\\040b/mnt rw,nosuid - fuse.view view rw\n"
        )
        with mock.patch("builtins.open", mock.mock_open(read_data=table)):
            self.assertEqual(self.lease.mount_points(), ["/", "/tmp/a b/mnt"])

    def helpers(self, *behaviours):
        return mock.patch.object(self.lease.subprocess, "Popen", side_effect=behaviours)

    def test_force_unmount_stops_once_the_mount_is_gone(self):
        self.platform("darwin")
        with self.helpers(mock.Mock()) as popen, mock.patch.object(self.lease, "mount_points", return_value=[]):
            self.lease.force_unmount(self.MOUNT)
        self.assertEqual(popen.call_args.args[0], ["/sbin/umount", "-f", self.MOUNT])

    def test_force_unmount_kills_a_stuck_helper_without_awaiting_it_and_falls_back(self):
        self.platform("darwin")
        stuck = mock.Mock()
        stuck.wait.side_effect = subprocess.TimeoutExpired("umount", 15)
        with self.helpers(stuck, mock.Mock()) as popen, mock.patch.object(
            self.lease, "mount_points", side_effect=[[self.MOUNT], []]
        ):
            self.lease.force_unmount(self.MOUNT)
        stuck.kill.assert_called_once_with()
        self.assertEqual(stuck.wait.call_count, 1)
        self.assertEqual(popen.call_args.args[0], ["/usr/sbin/diskutil", "unmount", "force", self.MOUNT])

    def test_force_unmount_on_linux_tries_the_next_helper_when_one_is_missing(self):
        self.platform("linux")
        with self.helpers(FileNotFoundError("fusermount3"), mock.Mock()) as popen, mock.patch.object(
            self.lease, "mount_points", return_value=[]
        ):
            self.lease.force_unmount(self.MOUNT)
        self.assertEqual(popen.call_args.args[0], ["umount", "-l", self.MOUNT])


@unittest.skipIf(os.name == "nt", "test-run leases require POSIX file locks")
class PruneExecution(unittest.TestCase):
    def setUp(self):
        self.helper = run_lease
        temp = tempfile.TemporaryDirectory(prefix="test-run-lease-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)

    def run_dir(self, name: str) -> Path:
        path = self.root / name
        (path / "tmp" / "runtime" / "dead").mkdir(parents=True)
        (path / "tmp" / "runtime" / "dead" / "served").write_text("exported")
        (path / ".lease").touch()
        return path

    def held_run_dir(self, name: str) -> Path:
        path = self.run_dir(name)
        lease = (path / ".lease").open("r+")
        self.addCleanup(lease.close)
        self.helper.fcntl.flock(lease, self.helper.fcntl.LOCK_EX)
        return path

    def prune(self, *candidate: Path) -> str:
        errors = io.StringIO()
        with contextlib.redirect_stderr(errors):
            self.helper.prune(self.root, *candidate)
        return errors.getvalue()

    def chmod_times_out(self, failing: Path):
        chmod, held = os.chmod, os.lstat(failing)

        def fake(path, mode, **arguments):
            if os.path.samestat(os.lstat(path, **arguments), held):
                raise TimeoutError(errno.ETIMEDOUT, "Operation timed out", str(failing))
            chmod(path, mode, **arguments)

        return mock.patch.object(self.helper.os, "chmod", fake)

    def test_unremovable_stale_entry_spares_the_run_and_stays_retryable(self):
        stuck = self.run_dir("go-test.lease.stuck")
        stale = self.run_dir("go-test.lease.stale")
        live = self.held_run_dir("go-test.lease.live")

        with self.chmod_times_out(stuck / "tmp" / "runtime" / "dead"):
            report = self.prune()

        self.assertFalse(stale.exists())
        self.assertTrue((live / ".lease").exists())
        self.assertTrue((stuck / ".lease").exists())
        self.assertIn(str(stuck), report)
        self.assertIn("Operation timed out", report)

        self.assertEqual(self.prune(), "")
        self.assertFalse(stuck.exists())
        self.assertTrue((live / "tmp" / "runtime" / "dead" / "served").exists())

    def test_removing_the_own_run_does_not_raise_when_removal_fails(self):
        stuck = self.run_dir("go-test.lease.own")

        with self.chmod_times_out(stuck / "tmp" / "runtime" / "dead"):
            report = self.prune(stuck)

        self.assertTrue((stuck / ".lease").exists())
        self.assertIn(str(stuck), report)

    def test_a_failed_final_rmdir_restores_the_lease_for_the_next_prune(self):
        run = self.run_dir("go-test.lease.final-rmdir")
        real_rmdir = Path.rmdir
        failed_once = False

        def fail_top_rmdir(path):
            nonlocal failed_once
            if path == run and not failed_once:
                failed_once = True
                raise OSError(errno.ENOTEMPTY, "Directory not empty", str(path))
            return real_rmdir(path)

        with mock.patch.object(Path, "rmdir", fail_top_rmdir):
            report = self.prune(run)
        self.assertIn(f"keeping {run}", report)
        self.assertTrue((run / ".lease").exists())
        self.assertEqual(self.prune(run), "")
        self.assertFalse(run.exists())

    def test_folders_too_deep_to_spell_and_closed_to_their_owner_are_removed(self):
        run = self.root / "stale"
        run.mkdir()
        (run / ".lease").touch()
        self.addCleanup(self.remove_from_the_top, run)
        held = os.open(run, os.O_RDONLY)
        name = "d" * 20
        for _ in range(sys.getrecursionlimit() + 100):
            os.mkdir(name, dir_fd=held)
            below = os.open(name, os.O_RDONLY, dir_fd=held)
            os.close(held)
            held = below
        os.mkdir("closed", dir_fd=held)
        os.mkdir("closed/content", dir_fd=held)
        os.chmod("closed", 0o600, dir_fd=held)
        os.close(held)
        few, most = resource.getrlimit(resource.RLIMIT_NOFILE)
        resource.setrlimit(resource.RLIMIT_NOFILE, (held + 32, most))
        self.addCleanup(resource.setrlimit, resource.RLIMIT_NOFILE, (few, most))
        self.assertEqual(self.prune(), "")
        self.assertFalse(run.exists())

    def remove_from_the_top(self, top: Path):
        """Remove a chain of folders by moving each one up, however deep it is."""
        for step in itertools.count():
            if not top.exists():
                return
            top.chmod(0o700)
            below = self.root / f"below-{step}"
            for child in top.iterdir():
                child.chmod(0o700)
                child.rename(below)
            top.rmdir()
            top = below

    def test_a_folder_that_cannot_be_opened_keeps_its_run(self):
        run, other = self.run_dir("go-test.lease.shut"), self.run_dir("go-test.lease.other")
        shut, real_open = run / "tmp" / "runtime" / "dead", os.open
        held = os.lstat(shut)

        def fake(path, flags, *mode, **arguments):
            if path == shut.name and os.path.samestat(os.lstat(path, **arguments), held):
                raise PermissionError(errno.EACCES, "Permission denied", path)
            return real_open(path, flags, *mode, **arguments)

        with mock.patch.object(self.helper.os, "open", fake):
            report = self.prune()
        self.assertIn(str(shut), report)
        self.assertTrue((shut / "served").exists())
        self.assertFalse(other.exists())

    def test_mount_on_or_inside_a_stale_run_is_never_changed_or_crossed(self):
        for place in (".", "tmp/runtime/dead"):
            with self.subTest(place=place):
                self.check_mount_stays(place)

    def check_mount_stays(self, place: str):
        mounted_run = self.run_dir(f"go-test.lease.mounted-{len(place)}")
        stale = self.run_dir("go-test.lease.stale")
        mount = mounted_run / place
        mount.chmod(0o500)
        self.addCleanup(lambda p=mount: p.exists() and p.chmod(0o700))
        lstat, held = os.lstat, os.lstat(mount)

        def fake(path, **arguments):
            status = lstat(path, **arguments)
            if not os.path.samestat(status, held):
                return status
            fields = list(status)
            fields[stat.ST_DEV] = status.st_dev + 1
            return os.stat_result(fields)

        with mock.patch.object(self.helper, "mount_points", return_value=[]), mock.patch.object(self.helper.os, "lstat", fake):
            report = self.prune()

        self.assertIn(str(mount), report)
        self.assertEqual(stat.S_IMODE(lstat(mount).st_mode), 0o500)
        self.assertTrue((mounted_run / "tmp" / "runtime" / "dead" / "served").exists())
        self.assertTrue((mounted_run / ".lease").exists())
        self.assertFalse(stale.exists())

    def test_a_mount_that_appears_after_the_look_at_its_name_is_not_emptied(self):
        run, other = self.run_dir("go-test.lease.late"), self.run_dir("go-test.lease.other")
        late = run / "tmp" / "runtime" / "dead"
        held, mount_of, fstat = os.lstat(late), run_lease.mount_of, os.fstat

        def another_disk(descriptor):
            status = fstat(descriptor)
            if not os.path.samestat(status, held):
                return status
            fields = list(status)
            fields[stat.ST_DEV] = status.st_dev + 1
            return os.stat_result(fields)

        def another_mount(descriptor):
            device, mount = mount_of(descriptor)
            return device, mount + ("another" if os.path.samestat(fstat(descriptor), held) else "")

        for name, change in {
            "another disk": mock.patch.object(self.helper.os, "fstat", another_disk),
            "the same disk": mock.patch.object(self.helper, "mount_of", another_mount),
        }.items():
            with self.subTest(name), mock.patch.object(self.helper, "mount_points", return_value=[]), change:
                report = self.prune()
                self.assertIn(str(late), report)
                self.assertTrue((late / "served").exists())
                self.assertFalse(other.exists())

    def test_a_folder_moved_away_while_it_is_emptied_leaves_its_new_neighbours(self):
        run = self.run_dir("go-test.lease.moved")
        moved = run / "tmp" / "runtime" / "dead"
        held, scandir, visits = os.lstat(moved), os.scandir, itertools.count(1)
        with tempfile.TemporaryDirectory(prefix="test-run-lease-", dir=self.root.parent) as outside:
            neighbour = Path(outside) / moved.name
            neighbour.mkdir()

            def fake(folder):
                # Looked at first, emptied second.
                if os.path.samestat(os.stat(folder), held) and next(visits) == 2:
                    moved.rename(Path(outside) / "elsewhere")
                return scandir(folder)

            with mock.patch.object(self.helper, "mount_points", return_value=[]), mock.patch.object(
                self.helper.os, "scandir", fake
            ):
                report = self.prune()
            self.assertIn("folder moved", report)
            self.assertTrue(neighbour.exists())
        self.assertTrue((run / ".lease").exists())


if __name__ == "__main__":
    unittest.main()
