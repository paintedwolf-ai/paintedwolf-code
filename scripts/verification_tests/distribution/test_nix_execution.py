"""Managed Nix operations keep source/lock identity and receive only the allowlisted environment."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.build_environment import ALLOWED
from scripts.linux_release import nix
from scripts.linux_release.support_matrix import nix_systems
from verification_tests.ci.workflows import credential_variables

# The fakes read their exit codes from a control file beside them: the build environment carries no test variables.
RECORD = """import json,os,pathlib,sys
here = pathlib.Path(__file__).resolve().parent.parent
control = json.loads((here / 'control.json').read_text()) if (here / 'control.json').exists() else {}
with (here / 'calls.jsonl').open('a') as output:
 output.write(json.dumps({'args':sys.argv[1:], 'environment':sorted(os.environ)})+'\\n')
"""


class NixExecutionTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.calls = self.root / "calls.jsonl"
        binary = self.root / "bin"
        binary.mkdir()
        tool = binary / "nix"
        tool.write_text("#!" + sys.executable + "\n" + RECORD + '''
if 'build' in sys.argv: print(json.dumps([{'drvPath':'/nix/store/fixture.drv','outputs':{'out':'/nix/store/fixture'}}]))
if 'path-info' in sys.argv: print(json.dumps({'/nix/store/fixture':{'references':[],'narHash':'sha256-fixture'}}))
if 'eval' in sys.argv: print('/nix/store/' + sys.argv[-1].split('.')[-3] + '.drv', end='')
sys.exit(int(control.get('copy_exit', 0) if 'copy' in sys.argv else control.get('exit', 0)))
''')
        tool.chmod(0o755)
        entry = binary / "nix-instantiate"
        entry.write_text("#!" + sys.executable + "\n" + RECORD + '''import re
system = re.search(r'"([^"]+)"', sys.argv[sys.argv.index('stdenv') + 1]).group(1)
print('/nix/store/' + control.get('nonflake', system) + '.drv')
sys.exit(int(control.get('nonflake_exit', 0)))
''')
        entry.chmod(0o755)
        (self.root / "flake.lock").write_text('{"version":7}')
        subprocess.run(["git", "init", "-q", str(self.root)], check=True)
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                        "commit", "-q", "--allow-empty", "-m", "fixture"], cwd=self.root, check=True)
        self.control = {}
        self.environment = {"PATH": str(binary) + os.pathsep + os.environ["PATH"],
                            "PW_TEST_ARTIFACT_ROOT": str(self.root / "artifacts"),
                            "PW_ARTIFACT_ROOT": str(self.root / "artifacts"),
                            **{name: "private" for name in credential_variables()}}

    def assert_allowlisted(self, calls):
        """Every Nix call receives every provided allowlisted variable and nothing unlisted."""
        provided = (set(os.environ) | set(self.environment)) & ALLOWED
        # Names the fakes' interpreter sets for itself, whatever it receives.
        own = set(json.loads(subprocess.run([sys.executable, "-c", "import json,os;print(json.dumps(sorted(os.environ)))"],
                                            env={}, text=True, stdout=subprocess.PIPE, check=True).stdout))
        for call in calls:
            received = set(call["environment"])
            self.assertLessEqual(received - own, ALLOWED, call["args"])
            self.assertLessEqual(provided, received, call["args"])

    def invoke(self, operation, archive_dir=None):
        (self.root / "control.json").write_text(json.dumps(self.control))
        with patch.dict(os.environ, self.environment), patch.object(nix.platform, "system", return_value="Linux"), \
                patch.object(nix.platform, "machine", return_value="x86_64"):
            return nix.execute(operation, self.root, archive_dir=archive_dir)

    def reports(self):
        return [json.loads(path.read_text()) for path in (self.root / "artifacts/nix").glob("*.json")]

    def test_fixed_desktop_components_keep_normal_sandbox_and_native_system(self):
        for component in ("desktop-settings-observer", "desktop-shell-check"):
            with self.subTest(component=component), \
                    patch.object(nix.platform, "system", return_value="Linux"), \
                    patch.object(nix.platform, "machine", return_value="x86_64"):
                command = nix.command("build", self.root, component)
                self.assertEqual(command[-1], "git+file://" + str(self.root) + "#legacyPackages.x86_64-linux.qualification." + component)
                self.assertEqual(command[command.index("sandbox") + 1], "true")
                self.assertIn("--no-write-lock-file", command)

    def test_evaluation_keeps_the_lock_and_cannot_receive_publication_credentials(self):
        before = (self.root / "flake.lock").read_bytes()
        self.assertEqual(self.invoke("check"), 0)
        self.assertEqual((self.root / "flake.lock").read_bytes(), before)
        call = json.loads(self.calls.read_text().splitlines()[0])
        self.assertIn("--no-build", call["args"])
        self.assertIn("-L", call["args"])
        self.assertIn("--no-write-lock-file", call["args"])
        self.assert_allowlisted([call])
        report = self.reports()[0]
        self.assertTrue(report["passed"])
        self.assertEqual(len(report["source_tree"]), 40)

    def test_build_retains_closure_and_refuses_unsupported_hosts(self):
        self.assertEqual(self.invoke("build"), 0)
        calls = [json.loads(line) for line in self.calls.read_text().splitlines()]
        self.assertIn("--no-link", calls[0]["args"])
        self.assertIn("-L", calls[0]["args"])
        self.assertIn("--recursive", calls[1]["args"])
        self.assert_allowlisted(calls)
        self.assertEqual(self.reports()[0]["builds"][0]["outputs"]["out"], "/nix/store/fixture")
        self.assertIn("/nix/store/fixture", self.reports()[0]["closure"])
        with patch.object(nix.platform, "system", return_value="Darwin"), self.assertRaises(ValueError):
            nix.command("build", self.root)

    def test_evaluation_requires_the_nonflake_entry_to_select_the_flake_application(self):
        self.assertEqual(self.invoke("check"), 0)
        calls = [json.loads(line)["args"] for line in self.calls.read_text().splitlines()]
        for system in nix_systems().values():
            self.assertIn(["--arg", "stdenv", '{ hostPlatform.system = "%s"; }' % system,
                           str(self.root / "default.nix")], calls)
            self.assertIn("git+file://%s#packages.%s.default.drvPath" % (self.root, system),
                          [call[-1] for call in calls])
        report = self.reports()[0]
        self.assertEqual(report["nonflake"]["aarch64-linux"],
                         {"flake": "/nix/store/aarch64-linux.drv", "nonflake": "/nix/store/aarch64-linux.drv"})
        self.assert_allowlisted([json.loads(line) for line in self.calls.read_text().splitlines()])

    def test_a_divergent_or_failing_nonflake_entry_fails_evaluation(self):
        for variable, value in (("nonflake", "other"), ("nonflake_exit", "37")):
            with self.subTest(variable=variable):
                for path in (self.root / "artifacts/nix").glob("*.json"):
                    path.unlink()
                self.control[variable] = value
                self.assertNotEqual(self.invoke("check"), 0)
                report = self.reports()[0]
                self.assertFalse(report["passed"])
                self.assertEqual(list(report["nonflake"]), ["x86_64-linux"])
                del self.control[variable]

    def test_nonflake_identity_stops_when_the_flake_cannot_evaluate(self):
        with patch.object(nix.subprocess, "run", return_value=subprocess.CompletedProcess([], 9, "")) as run:
            result, identities = nix.nonflake_identity(self.root, {})
        self.assertEqual((result.returncode, identities, run.call_count), (9, {}, 1))

    def test_prepare_provisions_through_the_runner_with_only_allowlisted_variables(self):
        with patch.object(nix.nix_runner, "prepare", return_value=0) as prepare, \
                patch.dict(os.environ, self.environment), \
                patch.object(sys, "argv", ["nix", "check", "--prepare"]):
            self.assertEqual(nix.main(), 0)
        self.assertLessEqual(set(prepare.call_args.args[2]), ALLOWED)
        self.assertLessEqual(set(os.environ) & ALLOWED, set(prepare.call_args.args[2]))
        with patch.object(nix.nix_runner, "prepare") as prepare, \
                patch.object(sys, "argv", ["nix", "build", "--prepare"]):
            self.assertEqual(nix.main(), 1)
        prepare.assert_not_called()

    def test_failures_have_a_failed_report_and_missing_lock_never_runs_nix(self):
        self.control["exit"] = "29"
        self.assertEqual(self.invoke("check"), 29)
        self.assertFalse(self.reports()[0]["passed"])
        self.calls.unlink()
        (self.root / "flake.lock").unlink()
        with self.assertRaises(ValueError):
            self.invoke("check")
        self.assertFalse(self.calls.exists())

    def test_module_fixture_build_uses_checks_and_keeps_native_architecture(self):
        for machine, system in nix_systems().items():
            with self.subTest(machine=machine), patch.object(nix.platform, "system", return_value="Linux"), \
                    patch.object(nix.platform, "machine", return_value=machine):
                command = nix.command("build", self.root, "nixos-module")
                self.assertEqual(command[-1], "git+file://" + str(self.root) + "#legacyPackages." + system + ".qualification.nixos-module")
                self.assertIn("--no-write-lock-file", command)

    def test_finalized_scanner_has_a_fixed_native_component_selection(self):
        with patch.object(nix.platform, "system", return_value="Linux"), \
                patch.object(nix.platform, "machine", return_value="x86_64"):
            command = nix.command("build", self.root, "scanner-finalized")
            self.assertEqual(command[-1], "git+file://" + str(self.root) + "#legacyPackages.x86_64-linux.qualification.scanner-finalized")
            self.assertIn("sandbox", command)
            self.assertIn("true", command)

    def test_archive_exports_only_after_build_and_keeps_credentials_out(self):
        with tempfile.TemporaryDirectory() as parent:
            archive = Path(parent) / "closure"
            self.assertEqual(self.invoke("build", archive), 0)
            calls = [json.loads(line) for line in self.calls.read_text().splitlines()]
            self.assertEqual(calls[-1]["args"][-4:], ["copy", "--to", archive.resolve().as_uri(), "/nix/store/fixture"])
            self.assert_allowlisted(calls)
            self.assertEqual(self.reports()[0]["archive"]["publication"], "nonrelease")
            with self.assertRaises(ValueError):
                self.invoke("build", archive)

    def test_archive_failure_is_failed_and_unsafe_destinations_never_run_nix(self):
        with tempfile.TemporaryDirectory() as parent:
            archive = Path(parent) / "closure"
            self.control["copy_exit"] = "31"
            self.assertEqual(self.invoke("build", archive), 31)
            self.assertFalse(self.reports()[0]["passed"])
        self.calls.unlink()
        for path in (self.root / "archive", Path("/nix/store/fixture-new-archive")):
            with self.subTest(path=path), self.assertRaises(ValueError):
                self.invoke("build", path)
        with self.assertRaises(ValueError):
            self.invoke("check", self.root / "archive")
        self.assertFalse(self.calls.exists())
