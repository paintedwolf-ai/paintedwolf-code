"""Pinned search references share verified inputs across local and hosted checks."""

import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest import mock

from ci_policy import search_reference as reference
from ci_policy import runner_tests


def release_fixture(kind=tarfile.REGTYPE, extra=False):
    data = io.BytesIO()
    target = "fixture"
    with tarfile.open(fileobj=data, mode="w:gz") as bundle:
        member = tarfile.TarInfo(f"ripgrep-{reference.VERSION}-{target}/rg")
        member.type = kind
        member.linkname = "../outside"
        content = b"verified executable"
        member.size = len(content) if kind == tarfile.REGTYPE else 0
        bundle.addfile(member, io.BytesIO(content) if member.size else None)
        if extra:
            member = tarfile.TarInfo("../outside")
            member.size = 6
            bundle.addfile(member, io.BytesIO(b"unused"))
    archive = data.getvalue()
    return archive, reference.Release(target, hashlib.sha256(archive).hexdigest())


class SearchReferenceInputsTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.destination = self.root / "reference with spaces"

    def install(self, archive, release):
        fetch = mock.Mock(side_effect=lambda url, path: path.write_bytes(archive))
        binary = reference.ensure(self.destination, release, fetch)
        return binary, fetch

    def test_installs_exact_member_and_reuses_verified_archive(self):
        archive, release = release_fixture(extra=True)
        binary, fetch = self.install(archive, release)
        self.assertEqual(binary.read_bytes(), b"verified executable")
        self.assertEqual(binary.stat().st_mode & 0o777, 0o755)
        self.assertFalse((self.root / "outside").exists())
        self.assertEqual((self.destination / "release.tar.gz").read_bytes(), archive)
        fetch.assert_called_once()
        forbidden_fetch = mock.Mock(side_effect=AssertionError("cache refetched"))
        self.assertEqual(reference.ensure(self.destination, release, forbidden_fetch), binary)
        forbidden_fetch.assert_not_called()

    def test_bad_digest_is_refused_before_archive_parsing(self):
        with mock.patch.object(reference.tarfile, "open") as unpack:
            with self.assertRaises(ValueError):
                self.install(b"untrusted bytes", reference.Release("fixture", "0" * 64))
        unpack.assert_not_called()
        self.assertEqual(list(self.root.iterdir()), [])

    def test_links_and_directories_never_supply_the_executable(self):
        for kind in (tarfile.SYMTYPE, tarfile.LNKTYPE, tarfile.DIRTYPE):
            with self.subTest(kind=kind):
                archive, release = release_fixture(kind)
                with self.assertRaises(ValueError):
                    self.install(archive, release)
                self.assertFalse(self.destination.exists())

    def test_cache_tampering_is_refused_without_replacing_files(self):
        archive, release = release_fixture()
        binary, _ = self.install(archive, release)
        binary.write_bytes(b"changed")
        with self.assertRaises(ValueError):
            reference.ensure(self.destination, release)
        self.assertEqual(binary.read_bytes(), b"changed")
        self.assertEqual((self.destination / "release.tar.gz").read_bytes(), archive)

    def test_unknown_destination_and_symlinks_remain_untouched(self):
        archive, release = release_fixture()
        self.destination.mkdir()
        retained = self.destination / "keep"
        retained.write_bytes(b"owned elsewhere")
        with self.assertRaises(ValueError):
            self.install(archive, release)
        self.assertEqual(retained.read_bytes(), b"owned elsewhere")
        link = self.root / "link"
        link.symlink_to(self.destination, target_is_directory=True)
        with self.assertRaises(ValueError):
            reference.ensure(link, release)
        self.assertTrue(link.is_symlink())

    def test_archive_and_member_sizes_are_bounded(self):
        archive, release = release_fixture()
        with mock.patch.object(reference, "MAX_ARCHIVE_BYTES", len(archive) - 1):
            with self.assertRaises(ValueError):
                self.install(archive, release)
        with mock.patch.object(reference, "MAX_BINARY_BYTES", 1):
            with self.assertRaises(ValueError):
                self.install(archive, release)
        self.assertFalse(self.destination.exists())

    def test_corrupt_cache_archive_is_not_repaired_implicitly(self):
        archive, release = release_fixture()
        binary, _ = self.install(archive, release)
        (self.destination / "release.tar.gz").write_bytes(b"wrong archive")
        with self.assertRaises(ValueError):
            reference.ensure(self.destination, release)
        self.assertEqual(binary.read_bytes(), b"verified executable")

    def test_supported_platforms_resolve_declared_pins(self):
        for system, machine in reference.PINS:
            with self.subTest(system=system, machine=machine):
                with mock.patch.object(reference.platform, "system", return_value=system), mock.patch.object(reference.platform, "machine", return_value=machine):
                    self.assertEqual(reference.host_release(), reference.Release(*reference.PINS[system, machine]))
        with mock.patch.object(reference.platform, "system", return_value="unknown"):
            with self.assertRaises(ValueError):
                reference.host_release()

    def test_download_keeps_paths_literal(self):
        destination = self.root / "output; literal archive"
        with mock.patch.object(reference, "download_file") as fetch:
            reference.download("https://example.test/fixed-release", destination)
        args, kwargs = fetch.call_args
        self.assertEqual(args, ("https://example.test/fixed-release", destination))
        self.assertEqual(kwargs["max_bytes"], reference.MAX_ARCHIVE_BYTES)
        self.assertTrue(kwargs["https_only"])

    def test_cli_requires_one_destination_and_uses_the_host_pin(self):
        with self.assertRaises(ValueError):
            reference.main([])
        with self.assertRaises(ValueError):
            reference.main(["one", "two"])
        release = reference.Release("fixture", "0" * 64)
        with mock.patch.object(reference, "host_release", return_value=release), mock.patch.object(reference, "ensure", return_value=self.destination / "rg") as ensure, mock.patch("builtins.print"):
            reference.main([str(self.destination)])
        ensure.assert_called_once_with(str(self.destination), release)


class VerificationPythonInputsTest(unittest.TestCase):
    def test_discovery_and_coverage_share_one_suite_declaration(self):
        suite = {"start": "scripts/fixture", "pattern": "contract_*.py"}
        with mock.patch.object(runner_tests.coverage_policy, "python_suites", return_value={"test:runner": suite}):
            arguments = runner_tests.discovery_arguments(["-k", "chosen"])
        self.assertEqual(arguments, ["unittest", "discover", "-s", str(runner_tests.SCRIPTS / "fixture"),
                                     "-p", "contract_*.py", "-k", "chosen"])

    def test_measured_discovery_keeps_its_interpreter_and_propagates_failure(self):
        packages = Path("/fixture/packages")
        with mock.patch.object(runner_tests.python_tools, "prepared", return_value=packages), \
                mock.patch.object(runner_tests.python_tools, "suite_has", return_value=True), \
                mock.patch.object(runner_tests.subprocess, "call", return_value=1) as run, \
                self.assertRaises(SystemExit) as failed:
            runner_tests.main(["-k", "chosen case"])
        self.assertEqual(failed.exception.code, 1)
        self.assertEqual(run.call_args.args[0][0], sys.executable)
        self.assertEqual(run.call_args.args[0][-2:], ["-k", "chosen case"])

    def test_missing_preparation_fails_before_discovery(self):
        with mock.patch.object(runner_tests.python_tools, "prepared", side_effect=ValueError("not prepared")), mock.patch.object(runner_tests.subprocess, "call") as run:
            with self.assertRaisesRegex(SystemExit, r"run \./task setup-dev -- --ci-inputs analysis"):
                runner_tests.main([])
        run.assert_not_called()

    def test_unsupported_interpreter_fails_before_dependency_loading(self):
        with mock.patch.object(runner_tests.sys, "version_info", (3, 10)), mock.patch.object(runner_tests.python_tools, "prepared") as prepare:
            with self.assertRaises(SystemExit):
                runner_tests.main([])
        prepare.assert_not_called()


class RepositoryToolsInputsTest(unittest.TestCase):
    def run_profile(self, system, *arguments, architecture="x86_64"):
        with tempfile.TemporaryDirectory() as directory:
            tools = Path(directory)
            commands = {
                "uname": "import os,sys; print(os.environ['FIXTURE_ARCH' if sys.argv[1:] == ['-m'] else 'FIXTURE_SYSTEM'])",
                "sudo": "import json,sys; print(json.dumps({'argv':sys.argv[1:]}))",
                "nix": "import json,sys; print(json.dumps({'argv':['nix',*sys.argv[1:]]}))",
                "brew": "import json,os,sys; print(json.dumps({'argv':['brew',*sys.argv[1:]],'auto':os.environ.get('HOMEBREW_NO_AUTO_UPDATE')}))",
            }
            for name, body in commands.items():
                command = tools / name
                command.write_text(f"#!{sys.executable}\n{body}\n")
                command.chmod(0o755)
            environment = {**os.environ, "PATH": str(tools) + os.pathsep + os.environ["PATH"],
                           "FIXTURE_SYSTEM": system, "FIXTURE_ARCH": architecture, "PW_APT_ROOT": str(tools / "apt")}
            result = subprocess.run(["bash", str(runner_tests.SCRIPTS / "ci_policy/provision.sh"),
                                     "repository-tools", *arguments], env=environment, capture_output=True, text=True)
            return result, [json.loads(line) for line in result.stdout.splitlines()]

    def test_linux_preparation_keeps_the_hosted_repository_tool_inventory(self):
        result, calls = self.run_profile("Linux")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([call["argv"][-1] for call in calls[:1]], ["update"])
        install = calls[1]["argv"]
        self.assertIn("--no-install-recommends", install)
        self.assertEqual(set(install[install.index("--") + 1:]), {"apt-utils", "aspell-en", "createrepo-c", "gnupg",
                                                                  "libarchive-tools", "lintian", "makepkg", "minisign",
                                                                  "pacman-package-manager", "rpm", "rpmlint"})

    def test_macos_prepares_openpgp_and_the_signer_without_an_unrelated_homebrew_update(self):
        result, calls = self.run_profile("Darwin")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [{"argv": ["brew", "install", "gnupg", "minisign"], "auto": "1"}])

    def test_unknown_platform_and_extra_arguments_cannot_install_tools(self):
        for system, arguments in [("unknown", []), ("Linux", ["unexpected"])]:
            with self.subTest(system=system, arguments=arguments):
                result, calls = self.run_profile(system, *arguments)
                self.assertEqual(result.returncode, 2)
                self.assertEqual(calls, [])

    def test_signer_preparation_uses_the_repository_locked_nix_inputs(self):
        result, calls = self.run_profile("Linux", "--signer", "/fixture/signer with spaces")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [{"argv": ["nix", "--extra-experimental-features", "nix-command flakes", "build", "--inputs-from", str(runner_tests.SCRIPTS.parent),
                                          "--no-write-lock-file", "nixpkgs#minisign", "--out-link", "/fixture/signer with spaces"]}])

    def test_python_preparation_keeps_pip_with_the_locked_interpreter(self):
        result, calls = self.run_profile("Linux", "--python", "/fixture/python with spaces")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [{"argv": ["nix", "--extra-experimental-features", "nix-command flakes", "build", "--inputs-from", str(runner_tests.SCRIPTS.parent),
            "--no-write-lock-file", "--impure", "--expr",
            'let pkgs = (builtins.getFlake "nixpkgs").legacyPackages.x86_64-linux; in pkgs.python3.withPackages (p: [ p.pip ])',
            "--out-link", "/fixture/python with spaces"]}])

    def test_python_package_set_matches_the_measured_host_platform(self):
        for system, architecture, target in [("Linux", "aarch64", "aarch64-linux"),
                                              ("Darwin", "x86_64", "x86_64-darwin"), ("Darwin", "arm64", "aarch64-darwin")]:
            with self.subTest(system=system, architecture=architecture):
                result, calls = self.run_profile(system, "--python", "/fixture/python", architecture=architecture)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"legacyPackages.{target};", calls[0]["argv"][-3])
        result, calls = self.run_profile("Linux", "--python", "/fixture/python", architecture="unknown")
        self.assertEqual(result.returncode, 2)
        self.assertEqual(calls, [])


if __name__ == "__main__":
    unittest.main()
