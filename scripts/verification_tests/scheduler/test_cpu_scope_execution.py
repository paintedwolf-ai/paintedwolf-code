"""Exercise the quota boundary without requiring delegation on the test machine."""

from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from verification_lifecycle import cpu_scope


class CpuScopeTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        (self.root / "cgroup.controllers").write_text("cpu io")
        self.enterContext(patch.object(cpu_scope, "ROOT", self.root))
        self.session = self.root / "user.slice" / "user-123.slice" / "session-77.scope"
        self.session.mkdir(parents=True)
        self.unit = "pw-verification-test.scope"
        self.group = self.root / "app.slice" / self.unit
        self.group.mkdir(parents=True)
        self.limit = self.group / "cpu.max"
        self.limit.write_text("400000 100000")
        self.command = ["tool", "one argument", "$HOME", "--scope"]
        self.addCleanup(cpu_scope.controller.cache_clear)
        cpu_scope.controller.cache_clear()

    def test_cannot_leave_an_enclosing_job_or_a_restricted_login_session(self):
        for group in (self.group, self.session / "child.scope", self.session.parent / "runner.service"):
            self.assertFalse(cpu_scope.unbounded_session(group, 123))
        self.assertFalse(cpu_scope.unbounded_session(self.session, 234))
        for control in ("memory.max", "memory.high", "cpu.max", "pids.max"):
            limit = self.session / control
            limit.write_text("123")
            self.assertFalse(cpu_scope.unbounded_session(self.session, 123))
            limit.write_text("max")
            self.assertTrue(cpu_scope.unbounded_session(self.session, 123))

    def test_only_a_working_delegation_enables_the_adapter(self):
        with patch.object(cpu_scope.os, "getuid", return_value=123, create=True), \
                patch.object(cpu_scope, "membership", return_value=self.session), \
                patch.object(cpu_scope.subprocess, "run") as run:
            self.assertFalse(cpu_scope.delegated(None))
            run.assert_not_called()
            run.return_value.returncode = 1
            self.assertFalse(cpu_scope.delegated("/scope"))
            run.return_value.returncode = 0
            self.assertTrue(cpu_scope.delegated("/scope"))
            run.side_effect = subprocess.TimeoutExpired("scope", 5)
            self.assertFalse(cpu_scope.delegated("/scope"))
            run.reset_mock()
            with patch.object(cpu_scope, "membership", return_value=self.group):
                self.assertFalse(cpu_scope.delegated("/scope"))
                run.assert_not_called()

    def test_unavailable_platforms_keep_the_original_command_and_no_scope(self):
        for platform in ("darwin", "win32", "linux"):
            with self.subTest(platform=platform), patch.object(cpu_scope.sys, "platform", platform), \
                    patch.object(cpu_scope.shutil, "which", return_value=None):
                cpu_scope.controller.cache_clear()
                entry = {}
                self.assertIs(cpu_scope.bounded_command(self.command, 4, entry), self.command)
                self.assertEqual(entry, {})
                self.assertTrue(cpu_scope.reduce_quota(entry, 1))

    def test_scope_identity_and_quota_are_both_required_before_exec(self):
        entry = {}
        with patch.object(cpu_scope, "controller", return_value="/scope"):
            wrapped = cpu_scope.bounded_command(self.command, 4, entry)
        self.assertIn("--property=CPUQuota=400%", wrapped)
        self.assertIn("--unit=" + entry["cpu_scope"], wrapped)
        unit, width, *argv = wrapped[wrapped.index("--") + 5:]
        self.assertEqual(unit, entry["cpu_scope"])
        self.assertEqual(argv, self.command)
        with patch.object(cpu_scope.os, "execvp") as execute, patch.object(cpu_scope, "membership") as membership:
            membership.return_value = self.group
            with self.assertRaises(ValueError):
                cpu_scope.enter(unit, int(width), argv)
            matching = self.group.rename(self.group.parent / unit)
            membership.return_value = matching
            for quota in ("max 100000", "500000 100000", "broken"):
                (matching / "cpu.max").write_text(quota)
                with self.assertRaises(ValueError):
                    cpu_scope.enter(unit, int(width), argv)
            execute.assert_not_called()
            (matching / "cpu.max").write_text("200000 50000")
            cpu_scope.enter(unit, int(width), argv)
            execute.assert_called_once_with("tool", self.command)

    def test_reductions_require_the_same_live_scope(self):
        entry = {"cpu_scope": self.unit, "child_pid": 123}
        with patch.object(cpu_scope, "membership") as membership:
            membership.return_value = self.group.parent / "unrelated.scope"
            self.assertFalse(cpu_scope.reduce_quota(entry, 3))
            self.assertEqual(self.limit.read_text(), "400000 100000")
            membership.return_value = self.group
            self.assertTrue(cpu_scope.reduce_quota(entry, 2))
            self.assertEqual(self.limit.read_text(), "200000 100000")
            membership.side_effect = FileNotFoundError()
            self.assertFalse(cpu_scope.reduce_quota(entry, 1))
            membership.assert_called_with(123)

    def test_only_unified_memberships_below_the_cgroup_mount_are_used(self):
        with patch.object(Path, "read_text", return_value="5:cpu:/other\n0::/app.slice/" + self.unit):
            self.assertEqual(cpu_scope.membership(1), self.group)
        for row in ("0::/../escape", "1:cpu:/v1", "0:://other"):
            with self.subTest(row=row), patch.object(Path, "read_text", return_value=row):
                with self.assertRaises(ValueError):
                    cpu_scope.membership(1)
