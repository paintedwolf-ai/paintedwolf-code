"""Native lifecycle admission and restoration are exercised without host mutations."""
import hashlib
import json
from contextlib import nullcontext
from pathlib import Path
import tempfile
import sys
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases import packages
from scripts.linux_release.installed_cases.native_package.native import (
    command, conffiles_command, current_package, operations, purge_operation,
)
from scripts.linux_release.installed_cases.native_package.payload import Entry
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
        md5 = "0123456789abcdef0123456789abcdef"
        self.assertEqual(
            packages.parse_deb_conffiles(
                f"\n /etc/apparmor.d/painted-wolf-code {md5}\n"
                f" /etc/my app/custom.conf {md5} obsolete\n"
                " /etc/new app/fresh.conf newconffile\n"
            ),
            {"etc/apparmor.d/painted-wolf-code", "etc/my app/custom.conf", "etc/new app/fresh.conf"},
        )
        for bad in (f"etc/apparmor.d/painted-wolf-code {md5}\n",
                    "/etc/apparmor.d/painted-wolf-code\n",
                    "/etc/apparmor.d/painted-wolf-code notamd5\n"):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                packages.parse_deb_conffiles(bad)
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            apparmor, mod_enabled, lsm = base / "apparmor", base / "enabled", base / "lsm"
            # Masked securityfs (apparmor_dir absent, no kernel disabled fact) -> unobservable
            self.assertEqual(packages.apparmor_profile_observation(apparmor, mod_enabled, lsm), ("unobservable", None))
            # Explicit disabled via /sys/module/apparmor/parameters/enabled == "N" -> inapplicable
            mod_enabled.write_text("N\n")
            self.assertEqual(packages.apparmor_profile_observation(apparmor, mod_enabled, lsm), ("inapplicable", None))
            # Enabled via module ("Y") but profiles absent -> unobservable
            mod_enabled.write_text("Y\n")
            self.assertEqual(packages.apparmor_profile_observation(apparmor, mod_enabled, lsm), ("unobservable", None))
            # Explicit disabled via /sys/kernel/security/lsm excluding apparmor -> inapplicable
            lsm.write_text("capability,yama,selinux\n")
            self.assertEqual(packages.apparmor_profile_observation(apparmor, mod_enabled, lsm), ("inapplicable", None))
            # Readable profiles -> unloaded / loaded with matched profile line
            apparmor.mkdir()
            profiles = apparmor / "profiles"
            profiles.write_text("other-profile (enforce)\n")
            self.assertEqual(packages.apparmor_profile_observation(apparmor, mod_enabled, lsm), ("unloaded", None))
            profiles.write_text("other-profile (enforce)\npainted-wolf-code (enforce)\n")
            self.assertEqual(packages.apparmor_profile_observation(apparmor, mod_enabled, lsm),
                             ("loaded", "painted-wolf-code (enforce)"))

    def test_deb_remove_preserves_conffile_and_purge_cleans_it_for_unmodified_and_modified_files(self):
        md5 = "0123456789abcdef0123456789abcdef"
        entries = {
            "opt/painted-wolf-code/bin/pw": Entry("opt/painted-wolf-code/bin/pw", 0o755, 0, 0, "file"),
            "etc/apparmor.d/painted-wolf-code": Entry("etc/apparmor.d/painted-wolf-code", 0o644, 0, 0, "file"),
        }
        for modified, aa_mode, expected_status in (
            (False, "unloaded", "passed"),
            (True, "unloaded", "passed"),
            (False, "inapplicable", "passed"),
            (False, "masked-securityfs", "unverified"),
        ):
            with self.subTest(modified=modified, aa_mode=aa_mode), tempfile.TemporaryDirectory() as temporary:
                base = Path(temporary).resolve()
                root, apparmor, mod_enabled, lsm = base / "root", base / "apparmor", base / "enabled", base / "lsm"
                if aa_mode == "unloaded":
                    apparmor.mkdir()
                    (apparmor / "profiles").write_text("unrelated (enforce)\npainted-wolf-code (enforce)\n")
                elif aa_mode == "inapplicable":
                    mod_enabled.write_text("N\n")
                payload = root / "opt/painted-wolf-code/bin/pw"
                conffile = root / "etc/apparmor.d/painted-wolf-code"
                payload.parent.mkdir(parents=True)
                conffile.parent.mkdir(parents=True)
                payload.write_bytes(b"ELF")
                body = b"# user edit\n" if modified else b"# default\n"
                conffile.write_bytes(body)
                expected_digest = hashlib.sha256(body).hexdigest()
                package = base / "selected.deb"
                package.write_bytes(b"package")
                binding = self.binding(package)

                def fake_command(args):
                    if args[:2] == ["dpkg-query", "-S"]:
                        return 0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""
                    if args[:2] == ["dpkg-deb", "-f"]:
                        return 0, b"painted-wolf-code\n", b""
                    if args[:2] == ["dpkg-query", "-W"]:
                        return 0, f" /etc/apparmor.d/painted-wolf-code {md5}\n".encode(), b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--remove"]:
                        payload.unlink()
                        if aa_mode == "unloaded":
                            (apparmor / "profiles").write_text("unrelated (enforce)\n")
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
                    result = packages.removal(
                        binding, "installation", "package-ownership-and-removal",
                        base / "evidence", root=root, apparmor_root=apparmor,
                        apparmor_module_enabled=mod_enabled, apparmor_lsm_list=lsm,
                    )
                obs = json.loads((base / "evidence/installation/package-ownership-and-removal/execution.json").read_text())["observations"]
                self.assertEqual(result["status"], expected_status)
                self.assertEqual(obs["remaining_payload_paths"], [])
                self.assertEqual(obs["pre_remove_conffiles"],
                                 {"etc/apparmor.d/painted-wolf-code": expected_digest})
                self.assertEqual(obs["post_remove_conffiles"],
                                 {"etc/apparmor.d/painted-wolf-code": expected_digest})
                expected_aa_state = "unobservable" if aa_mode == "masked-securityfs" else aa_mode
                self.assertEqual(obs["apparmor_state"], expected_aa_state)
                if aa_mode == "unloaded":
                    self.assertEqual(obs["pre_remove_apparmor_profile"], "painted-wolf-code (enforce)")
                    self.assertIsNone(obs["post_remove_apparmor_profile"])
                self.assertEqual(obs["remaining_after_purge"], [])
                self.assertTrue(obs["restored"])

    def test_deb_removal_rejects_leftover_payload_altered_or_vanished_conffile_loaded_apparmor_or_leftover_purge(self):
        md5 = "0123456789abcdef0123456789abcdef"
        entries = {
            "opt/painted-wolf-code/bin/pw": Entry("opt/painted-wolf-code/bin/pw", 0o755, 0, 0, "file"),
            "etc/apparmor.d/painted-wolf-code": Entry("etc/apparmor.d/painted-wolf-code", 0o644, 0, 0, "file"),
        }
        for scenario in ("leftover-payload", "vanished-conffile", "altered-conffile", "loaded-apparmor", "leftover-after-purge"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as temporary:
                base = Path(temporary).resolve()
                root, apparmor = base / "root", base / "apparmor"
                apparmor.mkdir()
                (apparmor / "profiles").write_text("painted-wolf-code (enforce)\n" if scenario == "loaded-apparmor" else "")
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
                        return 0, f" /etc/apparmor.d/painted-wolf-code {md5}\n".encode(), b""
                    if args[:4] == ["sudo", "-n", "dpkg", "--remove"]:
                        if scenario != "leftover-payload":
                            payload.unlink()
                        if scenario == "vanished-conffile":
                            conffile.unlink()
                        elif scenario == "altered-conffile":
                            conffile.write_text("# tampered\n")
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
                                              base / "evidence", root=root, apparmor_root=apparmor)
                obs = json.loads((base / "evidence/installation/package-ownership-and-removal/execution.json").read_text())["observations"]
                self.assertEqual(result["status"], "failed")
                if scenario == "leftover-after-purge":
                    self.assertEqual(obs["remaining_after_purge"], ["etc/apparmor.d/painted-wolf-code"])
                else:
                    self.assertFalse(any("--purge" in cmd for cmd in seen))
                    if scenario == "leftover-payload":
                        self.assertEqual(obs["remaining_payload_paths"], ["opt/painted-wolf-code/bin/pw"])
                    elif scenario == "loaded-apparmor":
                        self.assertEqual(obs["apparmor_state"], "loaded")
                    else:
                        self.assertNotEqual(obs["post_remove_conffiles"], obs["pre_remove_conffiles"])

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
            obs = json.loads((base / "evidence/installation/package-ownership-and-removal/execution.json").read_text())["observations"]
            self.assertEqual(result["status"], "passed")
            self.assertNotIn("purge", obs)

    def test_apparmor_sudo_fallback_observes_loaded_unloaded_and_fails_honestly(self):
        real_aa = Path("/sys/kernel/security/apparmor")
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary).resolve()
            mod_y = base / "enabled"
            mod_y.write_text("Y\n")
            lsm = base / "lsm"
            lsm.write_text("lockdown,capability,yama,apparmor\n")

            orig_read = Path.read_text

            def deny_profiles(self_path, *args, **kwargs):
                if self_path == real_aa / "profiles":
                    raise PermissionError("EACCES")
                return orig_read(self_path, *args, **kwargs)

            # 1. Negative control: sudo aa-status --json reports profile still loaded -> ("loaded", ...)
            loaded_json = json.dumps({"version": "2", "profiles": {"painted-wolf-code": "enforce", "/usr/bin/man": "enforce"}}).encode()
            with patch.object(Path, "read_text", deny_profiles), \
                    patch.object(packages.subprocess, "run",
                                 return_value=packages.subprocess.CompletedProcess([], 0, loaded_json, b"")) as mock_run:
                state, entry = packages.apparmor_profile_observation(real_aa, mod_y, lsm)
            self.assertEqual((state, entry), ("loaded", "painted-wolf-code (enforce)"))
            self.assertEqual(mock_run.call_args[0][0], ["/usr/bin/sudo", "-n", "/usr/sbin/aa-status", "--json"])

            # 2. Unloaded via sudo aa-status --json -> ("unloaded", None)
            unloaded_json = json.dumps({"version": "2", "profiles": {"/usr/bin/man": "enforce"}}).encode()
            with patch.object(Path, "read_text", deny_profiles), \
                    patch.object(packages.subprocess, "run",
                                 return_value=packages.subprocess.CompletedProcess([], 0, unloaded_json, b"")):
                self.assertEqual(packages.apparmor_profile_observation(real_aa, mod_y, lsm), ("unloaded", None))

            # 3. aa-status fails, fallback to sudo cat /sys/kernel/security/apparmor/profiles -> ("loaded", ...)
            replies = [
                packages.subprocess.CompletedProcess([], 1, b"", b"no aa-status"),
                packages.subprocess.CompletedProcess([], 0, b"painted-wolf-code (complain)\n", b""),
            ]
            with patch.object(Path, "read_text", deny_profiles), \
                    patch.object(packages.subprocess, "run", side_effect=replies):
                self.assertEqual(
                    packages.apparmor_profile_observation(real_aa, mod_y, lsm),
                    ("loaded", "painted-wolf-code (complain)"),
                )

            # 4. Both sudo probes fail -> honest ("unobservable", None), never fakes "unloaded"
            with patch.object(Path, "read_text", deny_profiles), \
                    patch.object(packages.subprocess, "run",
                                 return_value=packages.subprocess.CompletedProcess([], 1, b"", b"sudo: a password is required")):
                self.assertEqual(packages.apparmor_profile_observation(real_aa, mod_y, lsm), ("unobservable", None))

    def test_missing_driver_never_claims_an_interaction(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary).resolve()/"selected.deb"
            path.write_bytes(b"package")
            result = packages.execute(self.binding(path), "updates", "unknown-unimplemented-case", Path(temporary).resolve()/"evidence")
            self.assertEqual(result["status"], "unverified")
