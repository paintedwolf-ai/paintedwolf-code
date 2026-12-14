"""Portable high file-descriptor allocation under low and high RLIMIT_NOFILE bounds."""

import errno
import os
import tempfile
import unittest
from unittest.mock import patch

if os.name != "nt":
    import resource
    from verification_tests.scheduler import high_fd


@unittest.skipIf(os.name == "nt", "requires POSIX fcntl and resource limits")
class HighFdAllocationTests(unittest.TestCase):
    def test_candidates_clamp_below_darwin_soft_limit_256(self):
        candidates = high_fd.high_fd_candidates(400, 256)
        self.assertEqual(candidates[0], 240)
        self.assertEqual(candidates[-1], 32)
        self.assertTrue(all(32 <= fd < 256 for fd in candidates))
        self.assertEqual(high_fd.high_fd_candidates(300, 256)[0], 240)

    def test_candidates_keep_preferred_when_soft_limit_allows_it(self):
        candidates = high_fd.high_fd_candidates(300, 1024)
        self.assertEqual(candidates[0], 300)
        self.assertEqual(candidates[-1], 32)
        self.assertEqual(high_fd.high_fd_candidates(400, resource.RLIM_INFINITY), (400,))

    def test_dup_high_fd_under_simulated_256_limit_preserves_process_limits(self):
        before = resource.getrlimit(resource.RLIMIT_NOFILE)
        with tempfile.TemporaryFile() as handle:
            with patch.object(high_fd.resource, "getrlimit", return_value=(256, before[1])):
                allocated = high_fd.dup_high_fd(handle.fileno(), preferred=400)
                self.addCleanup(os.close, allocated)
            self.assertGreaterEqual(allocated, 240)
            self.assertLess(allocated, 256)
            self.assertNotEqual(allocated, handle.fileno())
        self.assertEqual(resource.getrlimit(resource.RLIMIT_NOFILE), before)

    def test_dup_high_fd_steps_down_when_top_range_is_exhausted(self):
        attempts = []

        def fake_fcntl(_fd, _cmd, minimum):
            attempts.append(minimum)
            if minimum >= 240:
                raise OSError(errno.EMFILE, "too many open files")
            return minimum

        with patch.object(high_fd.resource, "getrlimit", return_value=(256, 256)), \
                patch.object(high_fd.fcntl, "fcntl", side_effect=fake_fcntl):
            allocated = high_fd.dup_high_fd(3, preferred=400)
        self.assertEqual(allocated, 224)
        self.assertEqual(attempts, [240, 224])

    def test_dup_high_fd_propagates_non_limit_errors_and_exhaustion(self):
        with patch.object(high_fd.resource, "getrlimit", return_value=(256, 256)), \
                patch.object(high_fd.fcntl, "fcntl", side_effect=OSError(errno.EBADF, "bad fd")):
            with self.assertRaises(OSError) as bad_fd:
                high_fd.dup_high_fd(999, preferred=400)
            self.assertEqual(bad_fd.exception.errno, errno.EBADF)

        with patch.object(high_fd.resource, "getrlimit", return_value=(256, 256)), \
                patch.object(high_fd.fcntl, "fcntl", side_effect=OSError(errno.EMFILE, "exhausted")):
            with self.assertRaises(OSError) as exhausted:
                high_fd.dup_high_fd(3, preferred=400)
            self.assertEqual(exhausted.exception.errno, errno.EMFILE)
