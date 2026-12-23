"""Portable high file-descriptor allocation under low and high RLIMIT_NOFILE bounds."""

import errno
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

if os.name != "nt":
    import resource
    from verification_tests.scheduler import high_fd

SCRIPTS_DIR = Path(__file__).resolve().parents[2]


@unittest.skipIf(os.name == "nt", "requires POSIX fcntl and resource limits")
class HighFdAllocationTests(unittest.TestCase):
    def test_high_fd_floor_stays_below_soft_limit_and_rejects_tiny_limits(self):
        for preferred in (300, 400):
            floor = high_fd.high_fd_floor(preferred, 256)
            self.assertGreaterEqual(floor, 64)
            self.assertLess(floor, 256)
        self.assertEqual(high_fd.high_fd_floor(300, 1024), 300)
        self.assertEqual(high_fd.high_fd_floor(400, resource.RLIM_INFINITY), 400)
        with self.assertRaises(RuntimeError):
            high_fd.high_fd_floor(400, 64)

    def test_dup_high_fd_preserves_identity_and_limits_in_process(self):
        before = resource.getrlimit(resource.RLIMIT_NOFILE)
        with tempfile.TemporaryFile() as handle:
            allocated = high_fd.dup_high_fd(handle.fileno(), preferred=400)
            try:
                self.assertGreaterEqual(allocated, 64)
                if before[0] != resource.RLIM_INFINITY and before[0] > 0:
                    self.assertLess(allocated, before[0])
                self.assertNotEqual(allocated, handle.fileno())
                self.assertTrue(os.path.sameopenfile(handle.fileno(), allocated))
            finally:
                os.close(allocated)
            with self.assertRaises(OSError) as closed_error:
                os.fstat(allocated)
            self.assertEqual(closed_error.exception.errno, errno.EBADF)
            os.fstat(handle.fileno())
        self.assertEqual(resource.getrlimit(resource.RLIMIT_NOFILE), before)

    def test_dup_high_fd_under_real_256_soft_limit_in_isolated_child(self):
        parent_before = resource.getrlimit(resource.RLIMIT_NOFILE)
        child = (
            "import errno, os, resource, sys, tempfile\n"
            f"sys.path.insert(0, {str(SCRIPTS_DIR)!r})\n"
            "from verification_tests.scheduler.high_fd import dup_high_fd\n"
            "soft, hard = resource.getrlimit(resource.RLIMIT_NOFILE)\n"
            "if soft == resource.RLIM_INFINITY or soft > 256:\n"
            "    resource.setrlimit(resource.RLIMIT_NOFILE, (256, hard))\n"
            "limit_after = resource.getrlimit(resource.RLIMIT_NOFILE)\n"
            "assert limit_after[0] <= 256, limit_after\n"
            "with tempfile.TemporaryFile() as handle:\n"
            "    allocated = dup_high_fd(handle.fileno(), preferred=400)\n"
            "    try:\n"
            "        assert 64 <= allocated < limit_after[0], (allocated, limit_after)\n"
            "        assert allocated != handle.fileno()\n"
            "        assert os.path.sameopenfile(handle.fileno(), allocated)\n"
            "    finally:\n"
            "        os.close(allocated)\n"
            "    try:\n"
            "        os.fstat(allocated)\n"
            "    except OSError as error:\n"
            "        assert error.errno == errno.EBADF, error\n"
            "    else:\n"
            "        raise AssertionError('duplicated descriptor stayed open after close')\n"
            "    os.fstat(handle.fileno())\n"
            "assert resource.getrlimit(resource.RLIMIT_NOFILE) == limit_after\n"
        )
        result = subprocess.run([sys.executable, "-c", child], capture_output=True, text=True, check=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(resource.getrlimit(resource.RLIMIT_NOFILE), parent_before)
