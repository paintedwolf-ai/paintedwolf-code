"""Runner suites name the setup step that provides each missing host input."""
import io
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from ci_policy import host_setup

SCRIPT = Path(host_setup.__file__)
SETUP_DEV = host_setup.ROOT / "scripts" / "setup-dev.sh"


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
        self.assertEqual((missing.returncode, missing.stdout.split()[-1]), (host_setup.MISSING_TOOLS_EXIT_CODE, self.tools[0]))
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


class SetupDevRepositoryToolsTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.bin = self.root / "isolated-bin"
        self.bin.mkdir()
        self.provision_log = self.root / "provision.log"
        self._prepare_workspace()

    def _write_exec(self, path, body):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(body)
        path.chmod(0o755)

    def _prepare_workspace(self):
        scripts = self.root / "scripts"
        (scripts / "ci_policy").mkdir(parents=True)
        shutil.copy2(SETUP_DEV, scripts / "setup-dev.sh")
        shutil.copy2(SCRIPT, scripts / "ci_policy" / "host_setup.py")
        (self.root / "lycaon").mkdir()
        (self.root / "lycaon" / "go.mod").write_text("module example\n\ngo 1.25.0\n")
        (self.root / "lycaon" / "internal" / "platformfloor").mkdir(parents=True)
        (self.root / "lycaon" / "internal" / "platformfloor" / "macos_floor.txt").write_text("14.0\n")
        (self.root / ".bun-version").write_text("1.0.0\n")
        (self.root / ".node-version").write_text("20.0.0\n")
        (self.root / "rust-toolchain.toml").write_text('channel = "1.80.0"\n')
        (self.root / "lycaon-den").mkdir()
        (scripts / "artifact-paths.sh").write_text('PW_BIN_DIR="${ROOT}/bin"\n')
        self._write_exec(scripts / "stage-decide-heads.py", "import sys\nsys.exit(0)\n")
        (scripts / "workflow_lint").mkdir()
        (scripts / "workflow_lint" / "__main__.py").write_text("import sys\nsys.exit(0)\n")
        for rel in ("scripts/lint-go.sh", "scripts/generation/run.sh", "scripts/gitengine-ensure.sh",
                    "scripts/ocrengine-fetch.sh", "scripts/licenses-notices.sh", "task", "bin/task"):
            self._write_exec(self.root / rel, "#!/bin/sh\nexit 0\n")
        for utility in ("awk", "bash", "chmod", "dirname", "sed", "sh", "tr", "uname"):
            resolved = shutil.which(utility)
            if resolved:
                os.symlink(resolved, self.bin / utility)
        os.symlink(sys.executable, self.bin / "python3")
        self._write_exec(self.bin / "go", "#!/bin/sh\necho go1.25.0\n")
        self._write_exec(self.bin / "bun", "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 1.0.0; fi\nexit 0\n")
        self._write_exec(self.bin / "node", "#!/bin/sh\necho v20.0.0\n")
        self._write_exec(self.bin / "rustc", "#!/bin/sh\necho 'rustc 1.80.0'\n")
        self._write_exec(self.bin / "cargo", "#!/bin/sh\nexit 0\n")
        self._write_exec(self.bin / "sw_vers", "#!/bin/sh\necho 15.0\n")
        self._write_exec(self.bin / "xcrun", "#!/bin/sh\necho /usr/bin/clang\n")

    def _run_setup_dev(self):
        env = {"PATH": str(self.bin), "HOME": str(self.root)}
        return subprocess.run([str(self.bin / "bash"), str(self.root / "scripts" / "setup-dev.sh")],
                              env=env, capture_output=True, text=True)

    def test_failed_probe_does_not_trigger_installation(self):
        probe_log = self.root / "probe.log"
        self._write_exec(self.root / "scripts" / "ci_policy" / "host_setup.py",
                         f"import pathlib, sys\n"
                         f"pathlib.Path({str(probe_log)!r}).write_text(' '.join(sys.argv[1:]) + '\\n')\n"
                         f"sys.exit(1)\n")
        self._write_exec(self.root / "scripts" / "ci_policy" / "provision.sh",
                         f"#!/bin/sh\necho \"$*\" >> '{self.provision_log}'\nexit 0\n")
        result = self._run_setup_dev()
        self.assertEqual(probe_log.read_text().splitlines(), ["repository-tools"])
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.provision_log.exists())

    def test_installer_leaving_command_unavailable_fails_setup_with_diagnostics(self):
        tools = host_setup.REPOSITORY_TOOLS[sys.platform]
        for name in tools[1:]:
            self._write_exec(self.bin / name, "#!/bin/sh\nexit 0\n")
        self._write_exec(self.root / "scripts" / "ci_policy" / "provision.sh",
                         f"#!/bin/sh\necho \"$*\" >> '{self.provision_log}'\nexit 0\n")
        result = self._run_setup_dev()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.provision_log.read_text().splitlines(), ["repository-tools"])
        self.assertIn(tools[0], result.stderr)
        self.assertIn(host_setup.REPOSITORY_TOOLS_STEP, result.stderr)

    def test_installer_providing_missing_tools_completes_setup(self):
        tools = host_setup.REPOSITORY_TOOLS[sys.platform]
        for name in tools[1:]:
            self._write_exec(self.bin / name, "#!/bin/sh\nexit 0\n")
        self._write_exec(
            self.root / "scripts" / "ci_policy" / "provision.sh",
            f"#!/bin/sh\necho \"$*\" >> '{self.provision_log}'\n"
            f"printf '#!/bin/sh\\nexit 0\\n' > '{self.bin / tools[0]}'\n"
            f"chmod 755 '{self.bin / tools[0]}'\n",
        )
        result = self._run_setup_dev()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.provision_log.read_text().splitlines(), ["repository-tools"])


if __name__ == "__main__":
    unittest.main()
