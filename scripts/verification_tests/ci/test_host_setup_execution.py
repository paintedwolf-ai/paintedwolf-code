"""Runner suites name the setup step that provides each missing host input."""
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from ci_policy import host_setup

SCRIPT = Path(host_setup.__file__)


class HostSetupTests(unittest.TestCase):
    def setUp(self):
        self.bin = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.tools = host_setup.REPOSITORY_TOOLS[sys.platform]

    def provide(self, *names):
        for name in names:
            tool = self.bin / name
            tool.write_text("#!/bin/sh\n")
            tool.chmod(0o755)

    def test_missing_repository_tools_name_the_setup_step(self):
        self.provide(self.tools[0])
        with patch.dict(os.environ, {"PATH": str(self.bin)}):
            host_setup.require_repository_tools("fixtures", self.tools[0])
            with self.assertRaises(host_setup.HostSetupRequired) as raised:
                host_setup.require_repository_tools("fixtures", *self.tools)
        self.assertIsInstance(raised.exception, AssertionError)
        self.assertEqual(raised.exception.missing, self.tools[1:])
        self.assertEqual(raised.exception.step, host_setup.REPOSITORY_TOOLS_STEP)
        self.assertIn(host_setup.REPOSITORY_TOOLS_STEP, str(raised.exception))

    def test_a_suite_cannot_require_a_tool_setup_does_not_install(self):
        with self.assertRaises(ValueError):
            host_setup.require_repository_tools("fixtures", "undeclared-tool")

    def test_den_dependencies_name_the_frontend_step(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        with patch.object(host_setup, "ROOT", root):
            with self.assertRaises(host_setup.HostSetupRequired) as raised:
                host_setup.require_frontend("editor checks")
            self.assertEqual(raised.exception.step, host_setup.FRONTEND_STEP)
            package = root / "lycaon-den" / "node_modules" / "yjs" / "package.json"
            package.parent.mkdir(parents=True)
            package.write_text("{}")
            host_setup.require_frontend("editor checks")

    def test_setup_check_reports_missing_tools_until_all_are_present(self):
        def check():
            return subprocess.run([sys.executable, str(SCRIPT), "repository-tools"], capture_output=True, text=True,
                                  env={**os.environ, "PATH": str(self.bin)})
        self.provide(*self.tools[1:])
        missing = check()
        self.assertEqual((missing.returncode, missing.stdout.split()[-1]), (1, self.tools[0]))
        self.provide(self.tools[0])
        present = check()
        self.assertEqual((present.returncode, present.stdout), (0, ""))

    def test_repository_packages_cli_matches_the_package_table(self):
        for platform in ("linux", "darwin"):
            with self.subTest(platform=platform):
                buffer = io.StringIO()
                with patch("sys.stdout", buffer):
                    code = host_setup.main(["repository-packages", "--platform", platform])
                self.assertEqual(code, 0)
                self.assertEqual(tuple(buffer.getvalue().splitlines()), host_setup.repository_packages(platform))
                self.assertEqual(host_setup.REPOSITORY_TOOLS[platform], host_setup.repository_tools(platform))


if __name__ == "__main__":
    unittest.main()
