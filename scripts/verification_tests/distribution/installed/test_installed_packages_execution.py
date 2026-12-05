"""Native lifecycle admission and restoration are exercised without host mutations."""
import hashlib
from contextlib import nullcontext
from pathlib import Path
import tempfile
import sys
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases import packages
from scripts.linux_release.installed_cases.package_native import (
    command, conffiles_command, current_package, operations, purge_operation,
)
from scripts.linux_release.installed_cases.package_payload import Entry
from scripts.linux_release.installed_cases.records import CaseUnavailable


class InstalledPackagesTests(unittest.TestCase):
    def binding(self, path):
        path.chmod(0o600)
        return {"source_commit": "a" * 40, "artifact": {"id": path.name, "installation": "deb",
                "architecture": "amd64", "source_commit": "a" * 40,
                "identity": {"kind": "file", "sha256": hashlib.sha256(path.read_bytes()).hexdigest()}},
                "launcher": {"path": "/usr/bin/painted-wolf-code"}, "install_root": "/opt/painted-wolf-code",
                "case_inputs": {"native_packages": {"format_version": 1, "current_package": str(path)}}}

    def test_native_command_retains_exit_status_and_separate_streams(self):
        result = command([sys.executable, "-c", "import sys;print('out');print('err',file=sys.stderr);sys.exit(3)"])
        self.assertEqual(result, (3, b"out\n", b"err\n"))

    def test_selected_fixture_rejects_changed_bytes_symlinks_and_unknown_fields(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary).resolve() / "selected.deb"
            path.write_bytes(b"package")
            binding = self.binding(path)
            self.assertEqual(current_package(binding), path)
            path.write_bytes(b"changed")
            with self.assertRaises(ValueError):
                current_package(binding)
            binding = self.binding(path)
            binding["case_inputs"]["native_packages"]["command"] = "arbitrary"
            with self.assertRaises(CaseUnavailable):
                current_package(binding)

    def test_mutations_have_fixed_noninteractive_commands_and_owner_grammar(self):
        for family in ("deb", "rpm", "pacman"):
            for command in operations(family, Path("/selected"), "painted-wolf-code"):
                self.assertEqual(command[:2], ["sudo", "-n"])
        self.assertEqual(purge_operation("deb", "painted-wolf-code"), ["sudo", "-n", "dpkg", "--purge", "painted-wolf-code"])
        self.assertIsNone(purge_operation("rpm", "painted-wolf-code"))
        self.assertEqual(conffiles_command("deb", "painted-wolf-code"), ["dpkg-query", "-W", "-f=${Conffiles}\n", "painted-wolf-code"])
        self.assertIsNone(conffiles_command("pacman", "painted-wolf-code"))
        with self.assertRaises(ValueError):
            operations("deb", Path("/selected"), "--all")

    def test_failed_removal_restores_and_rebinds_before_reporting(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary).resolve() / "selected.deb"
            path.write_bytes(b"package")
            binding = self.binding(path)
            replies = [(0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""),
                       (0, b"painted-wolf-code\n", b""), (0, b"", b""),
                       (1, b"", b"remove failed"), (0, b"", b"")]
            with patch.object(packages, "native_lock", return_value=nullcontext()), patch.object(packages, "require_owned_guest"), patch.object(packages, "command", side_effect=replies) as run, \
                    patch.object(packages, "inspect", return_value={}), patch.object(packages, "bind", return_value={"payload": {"status": "passed"}}) as rebind:
                result = packages.execute(binding, "installation", "package-ownership-and-removal", Path(temporary).resolve()/"evidence")
            self.assertEqual(result["status"], "failed")
            self.assertEqual(run.call_args.args[0][:4], ["sudo", "-n", "dpkg", "--install"])
            rebind.assert_called_once()
            self.assertEqual(binding["payload"]["status"], "passed")
            self.assertIn("native_packages", binding["case_inputs"])

    def test_deb_conffiles_and_apparmor_profile_helpers(self):
        self.assertEqual(
            packages.parse_deb_conffiles("\n /etc/apparmor.d/painted-wolf-code 0123456789abcdef\n"),
            {"etc/apparmor.d/painted-wolf-code"},
        )
        with self.assertRaises(ValueError):
            packages.parse_deb_conffiles("etc/apparmor.d/painted-wolf-code 0123456789abcdef\n")
        with tempfile.TemporaryDirectory() as temporary:
            profiles = Path(temporary) / "profiles"
            self.assertIsNone(packages.apparmor_profile_loaded(profiles))
            profiles.write_text("other-profile (enforce)\n")
            self.assertFalse(packages.apparmor_profile_loaded(profiles))
            profiles.write_text("other-profile (enforce)\npainted-wolf-code (enforce)\n")
            self.assertTrue(packages.apparmor_profile_loaded(profiles))

    def test_deb_remove_preserves_conffile_and_purge_cleans_it_for_unmodified_and_modified_files(self):
        entries = {
            "opt/painted-wolf-code/bin/pw": Entry("opt/painted-wolf-code/bin/pw", 0o755, 0, 0, "file"),
            "etc/apparmor.d/painted-wolf-code": Entry("etc/apparmor.d/painted-wolf-code", 0o644, 0, 0, "file"),
        }
        for modified in (False, True):
            with self.subTest(modified=modified), tempfile.TemporaryDirectory() as temporary:
                base = Path(temporary).resolve()
                root, profiles = base / "root", base / "profiles"
                profiles.write_text("unrelated (enforce)\n")
                payload = root / "opt/painted-wolf-code/bin/pw"
                conffile = root / "etc/apparmor.d/painted-wolf-code"
                payload.parent.mkdir(parents=True)
                conffile.parent.mkdir(parents=True)
                payload.write_bytes(b"ELF")
                conffile.write_text("# user edit\n" if modified else "# default\n")
                package = base / "selected.deb"
                package.write_bytes(b"package")
                binding = self.binding(package)

                def fake_command(args):
                    if args[:2] == ["dpkg-query", "-S"]:
                        return 0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""
                    if args[:2] == ["dpkg-deb", "-f"]:
                        return 0, b"painted-wolf-code\n", b""
                    if args[:2] == ["dpkg-query", "-W"]:
                        return 0, b" /etc/apparmor.d/painted-wolf-code abcdef\n", b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--remove"]:
                        payload.unlink()
                        return 0, b"", b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--purge"]:
                        conffile.unlink()
                        return 0, b"", b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--install"]:
                        return 0, b"", b""
                    raise AssertionError(f"unexpected command: {args}")

                with patch.object(packages, "require_owned_guest"), \
                        patch.object(packages, "command", side_effect=fake_command), \
                        patch.object(packages, "inspect", return_value=entries), \
                        patch.object(packages, "bind", return_value={"payload": {"status": "passed"}}):
                    result = packages.removal(binding, "installation", "package-ownership-and-removal",
                                              base / "evidence", root=root, apparmor_profiles=profiles)
                self.assertEqual(result["status"], "passed")
                self.assertEqual(result["observations"]["remaining_payload_paths"], [])
                self.assertEqual(result["observations"]["preserved_conffile_paths"], ["etc/apparmor.d/painted-wolf-code"])
                self.assertFalse(result["observations"]["apparmor_profile_loaded"])
                self.assertEqual(result["observations"]["remaining_after_purge"], [])
                self.assertTrue(result["observations"]["restored"])

    def test_deb_removal_rejects_leftover_payload_loaded_apparmor_or_leftover_purge_conffile(self):
        entries = {
            "opt/painted-wolf-code/bin/pw": Entry("opt/painted-wolf-code/bin/pw", 0o755, 0, 0, "file"),
            "etc/apparmor.d/painted-wolf-code": Entry("etc/apparmor.d/painted-wolf-code", 0o644, 0, 0, "file"),
        }
        for scenario in ("leftover-payload", "loaded-apparmor", "leftover-after-purge"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as temporary:
                base = Path(temporary).resolve()
                root, profiles = base / "root", base / "profiles"
                profiles.write_text("painted-wolf-code (enforce)\n" if scenario == "loaded-apparmor" else "")
                payload = root / "opt/painted-wolf-code/bin/pw"
                conffile = root / "etc/apparmor.d/painted-wolf-code"
                payload.parent.mkdir(parents=True)
                conffile.parent.mkdir(parents=True)
                payload.write_bytes(b"ELF")
                conffile.write_text("# profile\n")
                package = base / "selected.deb"
                package.write_bytes(b"package")
                binding = self.binding(package)
                seen = []

                def fake_command(args):
                    seen.append(args)
                    if args[:2] == ["dpkg-query", "-S"]:
                        return 0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""
                    if args[:2] == ["dpkg-deb", "-f"]:
                        return 0, b"painted-wolf-code\n", b""
                    if args[:2] == ["dpkg-query", "-W"]:
                        return 0, b" /etc/apparmor.d/painted-wolf-code abcdef\n", b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--remove"]:
                        if scenario != "leftover-payload":
                            payload.unlink()
                        return 0, b"", b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--purge"]:
                        return 0, b"", b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--install"]:
                        return 0, b"", b""
                    raise AssertionError(f"unexpected command: {args}")

                with patch.object(packages, "require_owned_guest"), \
                        patch.object(packages, "command", side_effect=fake_command), \
                        patch.object(packages, "inspect", return_value=entries), \
                        patch.object(packages, "bind", return_value={"payload": {"status": "passed"}}):
                    result = packages.removal(binding, "installation", "package-ownership-and-removal",
                                              base / "evidence", root=root, apparmor_profiles=profiles)
                self.assertEqual(result["status"], "failed")
                if scenario == "leftover-payload":
                    self.assertEqual(result["observations"]["remaining_payload_paths"], ["opt/painted-wolf-code/bin/pw"])
                    self.assertFalse(any("--purge" in cmd for cmd in seen))
                elif scenario == "loaded-apparmor":
                    self.assertTrue(result["observations"]["apparmor_profile_loaded"])
                    self.assertFalse(any("--purge" in cmd for cmd in seen))
                else:
                    self.assertEqual(result["observations"]["remaining_after_purge"], ["etc/apparmor.d/painted-wolf-code"])

    def test_deb_conffiles_query_failure_refuses_and_rpm_removal_passes_without_purge(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary).resolve()
            package = base / "selected.deb"
            package.write_bytes(b"package")
            binding = self.binding(package)
            replies = [(0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""),
                       (0, b"painted-wolf-code\n", b""), (1, b"", b"dpkg-query failed")]
            with patch.object(packages, "require_owned_guest"), \
                    patch.object(packages, "command", side_effect=replies), \
                    self.assertRaisesRegex(ValueError, "declared Debian conffiles"):
                packages.removal(binding, "installation", "package-ownership-and-removal", base / "evidence")

            rpm_pkg = base / "selected.rpm"
            rpm_pkg.write_bytes(b"rpm")
            rpm_binding = self.binding(rpm_pkg)
            rpm_binding["artifact"]["installation"] = "rpm"
            rpm_replies = [(0, b"painted-wolf-code\n", b""), (0, b"painted-wolf-code\n", b""),
                           (0, b"", b""), (0, b"", b"")]
            with patch.object(packages, "require_owned_guest"), \
                    patch.object(packages, "command", side_effect=rpm_replies), \
                    patch.object(packages, "inspect", return_value={"usr/bin/pw": Entry("usr/bin/pw", 0o755, 0, 0, "file")}), \
                    patch.object(packages, "bind", return_value={"payload": {"status": "passed"}}):
                result = packages.removal(rpm_binding, "installation", "package-ownership-and-removal",
                                          base / "evidence", root=base / "empty-root")
            self.assertEqual(result["status"], "passed")
            self.assertNotIn("purge", result["observations"])

    def test_missing_driver_never_claims_an_interaction(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary).resolve()/"selected.deb"
            path.write_bytes(b"package")
            result = packages.execute(self.binding(path), "updates", "interrupted-upgrade", Path(temporary).resolve()/"evidence")
            self.assertEqual(result["status"], "unverified")
