"""Unit tests and negative controls for Linux distribution and updates drivers (PR #3125)."""
from __future__ import annotations

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases.native_package import distribution as package_distribution
from scripts.linux_release.installed_cases import packages


class InstalledPackagesDistributionTests(unittest.TestCase):
    def _binding(self, path: Path, family: str = "deb") -> dict:
        path.chmod(0o600)
        return {
            "source_commit": "a" * 40,
            "artifact": {
                "id": path.name,
                "installation": family,
                "architecture": "amd64",
                "source_commit": "a" * 40,
                "identity": {"kind": "file", "sha256": hashlib.sha256(path.read_bytes()).hexdigest()},
            },
            "launcher": {"path": "/usr/bin/painted-wolf-code"},
            "install_root": "/opt/painted-wolf-code",
            "case_inputs": {"native_packages": {"format_version": 1, "current_package": str(path)}},
        }

    def test_all_nine_slice_d_cases_are_registered(self):
        expected = {
            ("distribution", "signature-and-tamper-refusal"),
            ("distribution", "interrupted-publication"),
            ("distribution", "rotation-and-withdrawal"),
            ("distribution", "installation-owner-source-build-fallback"),
            ("updates", "source-and-channel-identity"),
            ("updates", "running-app-upgrade"),
            ("updates", "interrupted-upgrade"),
            ("updates", "holds-stale-and-unavailable-source"),
            ("updates", "newer-data-rollback-refusal"),
        }
        self.assertEqual(package_distribution.CASES, expected)

    def test_unwired_app_upgrade_and_rollback_cases_fail_closed_to_unverified(self):
        """Decision 081: running-app-upgrade, interrupted-upgrade, and newer-data-rollback-refusal
        must remain unverified until real previous + candidate painted-wolf-code packages run."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_distribution, "require_owned_guest"):
                for case in ("running-app-upgrade", "interrupted-upgrade", "newer-data-rollback-refusal"):
                    result = packages.execute(self._binding(pkg), "updates", case, root / "evidence")
                    self.assertEqual(result["status"], "unverified", msg=f"{case} must not claim pass")

    def test_installation_owner_case_verifies_owner_and_keeps_fallback_unverified(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            replies = [(0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""),
                       (0, b"painted-wolf-code\n", b"")]
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "command", side_effect=replies):
                result = packages.execute(
                    self._binding(pkg), "distribution", "installation-owner-source-build-fallback", root / "evidence",
                )
            self.assertEqual(result["status"], "unverified")
            doc = json.loads(
                (root / "evidence/distribution/installation-owner-source-build-fallback/execution.json").read_text(),
            )
            self.assertIn("no admitted Nix source-build producer receipt", doc["observations"]["reason"])

    def test_negative_control_wrong_installation_owner_fails_not_unverified(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            replies = [(0, b"other-package: /usr/bin/painted-wolf-code\n", b""),
                       (0, b"painted-wolf-code\n", b"")]
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "command", side_effect=replies):
                result = packages.execute(
                    self._binding(pkg), "distribution", "installation-owner-source-build-fallback", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")

    def test_missing_tools_retains_unverified(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution.shutil, "which", return_value=None):
                result = packages.execute(
                    self._binding(pkg), "distribution", "signature-and-tamper-refusal", root / "evidence",
                )
            self.assertEqual(result["status"], "unverified")

    def test_signature_and_tamper_refusal_passes_with_specific_pkgmgr_refusals(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

            @contextmanager
            def fake_serve(work: Path):
                (work / "origin").mkdir(exist_ok=True)
                yield "https://127.0.0.1:44443", work / "tls.crt"

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                (directory / "rehearsal-secret.asc").write_text("secret")
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture_{version}-1_amd64.deb"
                p.write_bytes(f"deb-{version}".encode())
                return p, "amd64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                target = destination / source.name
                target.write_bytes(source.read_bytes())
                return {
                    "family": family, "channel": channel, "version": version,
                    "packages": [{"file": source.name, "sha256": hashlib.sha256(source.read_bytes()).hexdigest()}],
                    "catalog": str(catalog),
                }

            def fake_admit(family, receipt, destination, catalog, rehearsal=True):
                if not rehearsal:
                    raise ValueError("production refuses rehearsal fixture")
                if str(catalog) != receipt["catalog"]:
                    raise ValueError("wrong key signature")
                target = destination / receipt["packages"][0]["file"]
                if not target.is_file():
                    raise ValueError("missing object")
                if hashlib.sha256(target.read_bytes()).hexdigest() != receipt["packages"][0]["sha256"]:
                    raise ValueError("tampered bytes")

            def fake_publish(family, receipt, destination, store, origin, catalog, previous, operation="publish"):
                gen = "gen-1"
                gdir = store / "generations" / gen
                gdir.mkdir(parents=True, exist_ok=True)
                fname = receipt["packages"][0]["file"]
                data = (destination / fname).read_bytes()
                (gdir / fname).write_bytes(data)
                if family == "deb":
                    cdir = store / "channels" / "deb" / "preview"
                    cdir.mkdir(parents=True, exist_ok=True)
                    (cdir / fname).write_bytes(data)
                return {"generation": gen}

            def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                if "wrong-key" in str(catalog):
                    raise package_distribution.PackageManagerRefusal(
                        100, ["apt-get"], detail="NO_PUBKEY: GPG signature error")
                if package_path is not None and package_path.read_bytes() != f"deb-{version}".encode():
                    raise subprocess.CalledProcessError(100, ["apt-get"], stderr=b"Hash Sum mismatch")
                val = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                val.parent.mkdir(parents=True, exist_ok=True)
                val.write_text(version + "\n")

            with patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": "scrub-me"}), \
                    patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "serve", side_effect=fake_serve), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_admit", side_effect=fake_admit), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=fake_install):
                result = packages.execute(
                    self._binding(pkg), "distribution", "signature-and-tamper-refusal", root / "evidence",
                )
                self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)
            self.assertEqual(result["status"], "passed")

    def test_negative_control_unrelated_pkgmgr_error_is_not_credited_as_refusal(self):
        """An unrelated non-zero exit (e.g. sudo/permission error) must FAIL, never credit a refusal."""
        with self.assertRaises(package_distribution.CaseFailed):
            package_distribution._require_pkgmgr_refusal(
                lambda: (_ for _ in ()).throw(
                    subprocess.CalledProcessError(1, ["sudo"], stderr=b"sudo: a password is required"),
                ),
                package_distribution.SIGNATURE_REFUSAL_TOKENS,
                "wrong-key install",
            )
        for msg in (b"error: permission denied", b"sudo: error: a password is required"):
            with self.assertRaises(package_distribution.CaseFailed):
                package_distribution._require_pkgmgr_refusal(
                    lambda m=msg: (_ for _ in ()).throw(subprocess.CalledProcessError(1, ["pacman"], stderr=m)),
                    package_distribution.UNAVAILABLE_REFUSAL_TOKENS,
                    "unavailable source refresh",
                )
        matched = package_distribution._require_pkgmgr_refusal(
            lambda: (_ for _ in ()).throw(
                subprocess.CalledProcessError(1, ["pacman"], stderr=b"failed to synchronize all databases"),
            ),
            package_distribution.UNAVAILABLE_REFUSAL_TOKENS,
            "unavailable source refresh",
        )
        self.assertTrue(matched["matched_refusal"])
        size_refusal = package_distribution._require_pkgmgr_refusal(
            lambda: (_ for _ in ()).throw(
                subprocess.CalledProcessError(
                    100,
                    ["apt-get"],
                    stderr=b"E: Failed to fetch https://127.0.0.1:38151/pkg.deb  File has unexpected size (1120 != 1112)",
                ),
            ),
            package_distribution.TAMPER_REFUSAL_TOKENS,
            "tampered package-manager install",
        )
        self.assertTrue(size_refusal["matched_refusal"])
        with self.assertRaises(package_distribution.CaseFailed):
            package_distribution._require_pkgmgr_refusal(
                lambda: (_ for _ in ()).throw(
                    subprocess.CalledProcessError(
                        100,
                        ["apt-get"],
                        stderr=b"E: Failed to fetch https://127.0.0.1:38151/pkg.deb  Connection refused",
                    ),
                ),
                package_distribution.TAMPER_REFUSAL_TOKENS,
                "tampered package-manager install",
            )
        self.assertTrue(matched["matched_refusal"])

    def test_pacman_client_hold_builds_matching_repo_config_and_keyring(self):
        """Directly test _pacman_client_hold without mocking it out (Decision 081)."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            channel = root / "channels/pacman/preview/x86_64"
            channel.mkdir(parents=True)
            catalog = root / "trust.json"
            catalog.write_text("{}")
            payload = root / "usr/share" / package_distribution.PACKAGE / "value"
            payload.parent.mkdir(parents=True)
            payload.write_text("0.0.1\n")
            key_home = root / "ephemeral-gpg"
            key_home.mkdir()
            recorded_cmds = []

            @contextmanager
            def fake_keyring(public, fp):
                yield key_home

            def fake_run(cmd, **kwargs):
                recorded_cmds.append(cmd)
                return subprocess.CompletedProcess(cmd, 0, b"", b"")

            with patch.object(package_distribution, "selection", return_value=({"fingerprint": "A" * 40}, root / "pub.asc")), \
                    patch.object(package_distribution, "keyring", side_effect=fake_keyring), \
                    patch.object(package_distribution, "gpg_run"), \
                    patch.object(package_distribution, "restore_owner"), \
                    patch.object(package_distribution.subprocess, "run", side_effect=fake_run):
                preserved = package_distribution._pacman_client_hold(root, channel, catalog)
            self.assertTrue(preserved)
            conf_text = (root / "pacman-hold.conf").read_text(encoding="utf-8")
            self.assertIn(f"IgnorePkg = {package_distribution.PACKAGE}", conf_text)
            self.assertIn("[painted-wolf-code-preview]", conf_text)
            self.assertNotIn("[paintedwolf-preview]", conf_text)
            self.assertEqual(len(recorded_cmds), 1)
            cmd = recorded_cmds[0]
            self.assertIn(str(root / "db"), cmd)
            self.assertIn(str(root / "cache"), cmd)
            self.assertIn(str(root / "hooks"), cmd)
            self.assertIn(str(key_home), cmd)
            self.assertIn("-Syu", cmd)

            # Negative control: if pacman upgraded payload despite IgnorePkg, returns False.
            def fake_broken_upgrade(cmd, **kwargs):
                payload.write_text("0.0.2\n")
                return subprocess.CompletedProcess(cmd, 0, b"", b"")

            with patch.object(package_distribution, "selection", return_value=({"fingerprint": "A" * 40}, root / "pub.asc")), \
                    patch.object(package_distribution, "keyring", side_effect=fake_keyring), \
                    patch.object(package_distribution, "gpg_run"), \
                    patch.object(package_distribution, "restore_owner"), \
                    patch.object(package_distribution.subprocess, "run", side_effect=fake_broken_upgrade):
                self.assertFalse(package_distribution._pacman_client_hold(root, channel, catalog))

    def test_source_and_channel_identity_verifies_repo_and_holds_unverified_for_app_observation(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.pkg.tar.zst"
            pkg.write_bytes(b"package")

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                (directory / "rehearsal-secret.asc").write_text("secret")
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture-{version}-1-x86_64.pkg.tar.zst"
                p.write_bytes(b"pkg")
                return p, "x86_64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                return {"family": family, "channel": channel, "version": version, "packages": [{"file": source.name}]}

            def fake_admit(family, receipt, destination, catalog, rehearsal=True):
                if receipt["channel"] != "preview":
                    raise ValueError("channel mismatch")

            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "selection", return_value=({"fingerprint": "F" * 40}, root / "pub.asc")), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_admit", side_effect=fake_admit), \
                    patch.object(package_distribution, "pacman_configuration", return_value=f"{package_distribution.ORIGIN_PLACEHOLDER}/preview"), \
                    patch.object(package_distribution, "publish_pacman", side_effect=ValueError("insecure origin")), \
                    patch.object(package_distribution, "admit_pacman", side_effect=ValueError("wrong fp")):
                res = packages.execute(self._binding(pkg, family="pacman"), "updates", "source-and-channel-identity", root / "ev-ok")
            self.assertEqual(res["status"], "unverified")
            doc = json.loads((root / "ev-ok/updates/source-and-channel-identity/execution.json").read_text())
            self.assertIn("installed source panel needs a verified native repository candidate", doc["observations"]["reason"])

            # Negative control: admitting wrong channel MUST fail, not unverified.
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "selection", return_value=({"fingerprint": "F" * 40}, root / "pub.asc")), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_admit", return_value=None):
                res_fail = packages.execute(self._binding(pkg, family="pacman"), "updates", "source-and-channel-identity", root / "ev-fail")
            self.assertEqual(res_fail["status"], "failed")

    def test_interrupted_publication_and_rotation_withdrawal_positive_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

            @contextmanager
            def fake_serve(work: Path):
                (work / "origin").mkdir(exist_ok=True)
                yield "https://127.0.0.1:44443", work / "tls.crt"

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                (directory / "rehearsal-secret.asc").write_text("secret")
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture_{version}-1_amd64.deb"
                p.write_bytes(f"deb-{version}".encode())
                return p, "amd64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                (destination / source.name).write_bytes(source.read_bytes())
                return {"family": family, "channel": channel, "version": version, "packages": [{"file": source.name}]}

            def fake_publish(family, receipt, destination, store, origin, catalog, previous, operation="publish"):
                import sys
                pub_mod = sys.modules[package_distribution.publish_native.__module__]
                if previous == "0" * 64:
                    raise ValueError("stale activation")
                if operation == "publish" and previous == "withdrawn-gen":
                    raise ValueError("withdrawn reoffer or unexplicit rotation")
                record = {"generation": "withdrawn-gen" if operation == "withdraw" else f"gen-{receipt['version']}-{operation}"}
                pointer = store / "channels" / family / receipt["channel"] / "current.json"
                pointer.parent.mkdir(parents=True, exist_ok=True)
                pub_mod.replace(pointer, (json.dumps(record) + "\n").encode("utf-8"))
                return record

            def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                if "rotation-key" not in str(catalog) and version == "0.0.3":
                    raise subprocess.CalledProcessError(100, ["apt-get"], stderr=b"NO_PUBKEY: signature error")
                val = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                val.parent.mkdir(parents=True, exist_ok=True)
                val.write_text(version + "\n")

            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "serve", side_effect=fake_serve), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=fake_install), \
                    patch.object(package_distribution, "rehearse_setup_upgrade"):
                res_int = packages.execute(self._binding(pkg), "distribution", "interrupted-publication", root / "ev-int")
                res_rot = packages.execute(self._binding(pkg), "distribution", "rotation-and-withdrawal", root / "ev-rot")
            self.assertEqual(res_int["status"], "passed")
            self.assertEqual(res_rot["status"], "passed")

            # Negative control: admitting old key after signing rotation MUST fail.
            def fake_install_broken_old_key(family, install_root, uri, cert, catalog, version, package_path=None):
                val = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                val.parent.mkdir(parents=True, exist_ok=True)
                val.write_text(version + "\n")

            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "serve", side_effect=fake_serve), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=fake_install_broken_old_key), \
                    patch.object(package_distribution, "rehearse_setup_upgrade"):
                res_rot_fail = packages.execute(self._binding(pkg), "distribution", "rotation-and-withdrawal", root / "ev-rot-fail")
            self.assertEqual(res_rot_fail["status"], "failed")

    def test_rpm_and_deb_configured_holds_positive_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg_rpm = root / "selected.rpm"
            pkg_rpm.write_bytes(b"package")

            @contextmanager
            def fake_serve(work: Path):
                (work / "origin").mkdir(exist_ok=True)
                yield "https://127.0.0.1:44443", work / "tls.crt"

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture-{version}-1.x86_64.rpm"
                p.write_bytes(f"rpm-{version}".encode())
                return p, "amd64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                (destination / source.name).write_bytes(source.read_bytes())
                return {"family": family, "channel": channel, "version": version, "packages": [{"file": source.name}]}

            def fake_publish(family, receipt, destination, store, origin, catalog, previous, operation="publish"):
                if previous == "0" * 64:
                    raise ValueError("stale activation")
                return {"generation": receipt["version"]}

            def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                if "127.0.0.1:1" in str(uri):
                    raise subprocess.CalledProcessError(1, ["dnf"], stderr=b"Failed to download metadata")
                install_root.mkdir(parents=True, exist_ok=True)
                (install_root / "dnf.conf").write_text("[main]\ngpgcheck=1\n")
                val = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                val.parent.mkdir(parents=True, exist_ok=True)
                val.write_text(version + "\n")

            seen_hold_confs = []

            def fake_dnf_hold(cmd, **kwargs):
                conf_path = Path(cmd[cmd.index("--config") + 1])
                seen_hold_confs.append(conf_path.read_text(encoding="utf-8"))
                return subprocess.CompletedProcess(cmd, 0, b"", b"")

            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "serve", side_effect=fake_serve), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=fake_install), \
                    patch.object(package_distribution, "restore_owner"), \
                    patch.object(package_distribution.subprocess, "run", side_effect=fake_dnf_hold):
                res_rpm = packages.execute(self._binding(pkg_rpm, family="rpm"), "updates", "holds-stale-and-unavailable-source", root / "ev-rpm")
            self.assertEqual(res_rpm["status"], "passed")
            self.assertEqual(len(seen_hold_confs), 1)
            self.assertIn(f"excludepkgs={package_distribution.PACKAGE}", seen_hold_confs[0])

    def test_deb_hold_restores_source_uri_clears_cached_lists_and_enforces_hold(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg_deb = root / "selected.deb"
            pkg_deb.write_bytes(b"package")
            pub_key = root / "rehearsal-public.asc"
            pub_key.write_text("public-key", encoding="utf-8")

            @contextmanager
            def fake_serve(work: Path):
                (work / "origin").mkdir(exist_ok=True)
                yield "https://127.0.0.1:44443", work / "tls.crt"

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture_{version}-1_amd64.deb"
                p.write_bytes(f"deb-{version}".encode())
                return p, "amd64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                (destination / source.name).write_bytes(source.read_bytes())
                return {"family": family, "channel": channel, "version": version, "packages": [{"file": source.name}]}

            def fake_publish(family, receipt, destination, store, origin, catalog, previous, operation="publish"):
                if previous == "0" * 64:
                    raise ValueError("stale activation")
                return {"generation": receipt["version"]}

            def make_fake_install(state: dict):
                def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                    state["hold_root"] = install_root
                    sources = install_root / "etc/apt/sources.list.d/fixture.sources"
                    sources.parent.mkdir(parents=True, exist_ok=True)
                    sources.write_text(f"Types: deb\nURIs: {uri}/\n", encoding="utf-8")
                    if "127.0.0.1:1" in str(uri):
                        raise subprocess.CalledProcessError(100, ["apt-get"], stderr=b"Failed to fetch")
                    lists_dir = install_root / "var/lib/apt/lists"
                    (lists_dir / "partial").mkdir(parents=True, exist_ok=True)
                    if version == "0.0.1":
                        (lists_dir / "127.0.0.1_InRelease").write_text("stale-0.0.1-index\n", encoding="utf-8")
                    val = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                    val.parent.mkdir(parents=True, exist_ok=True)
                    val.write_text(version + "\n", encoding="utf-8")
                return fake_install

            # Positive control: deb hold restores live source URI, clears cached list files
            # (preserving subdirectories), runs apt-get update with Error-Mode=any & Retries=0,
            # holds 0.0.1 across upgrade, then unholds and upgrades to 0.0.2.
            pos_state: dict = {"cmds": [], "inputs": [], "sources_at_update": None,
                               "stale_exists_at_update": None, "partial_exists_at_update": None}

            def fake_deb_run(cmd, **kwargs):
                pos_state["cmds"].append(cmd)
                pos_state["inputs"].append(kwargs.get("input"))
                if "apt-get" in cmd and "update" in cmd:
                    hold_root = pos_state["hold_root"]
                    pos_state["sources_at_update"] = (
                        hold_root / "etc/apt/sources.list.d/fixture.sources"
                    ).read_text(encoding="utf-8")
                    pos_state["stale_exists_at_update"] = (
                        hold_root / "var/lib/apt/lists/127.0.0.1_InRelease"
                    ).exists()
                    pos_state["partial_exists_at_update"] = (
                        hold_root / "var/lib/apt/lists/partial"
                    ).is_dir()
                return subprocess.CompletedProcess(cmd, 0, b"", b"")

            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "serve", side_effect=fake_serve), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "selection", return_value=({"fingerprint": "B" * 40}, pub_key)), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=make_fake_install(pos_state)), \
                    patch.object(package_distribution, "restore_owner"), \
                    patch.object(package_distribution.subprocess, "run", side_effect=fake_deb_run):
                res_deb = packages.execute(
                    self._binding(pkg_deb, family="deb"),
                    "updates", "holds-stale-and-unavailable-source", root / "ev-deb",
                )
            self.assertEqual(res_deb["status"], "passed")
            self.assertIsNotNone(pos_state["sources_at_update"])
            self.assertIn("URIs: https://127.0.0.1:44443/channels/deb/preview/", pos_state["sources_at_update"])
            self.assertIn(f"Signed-By: {pub_key}", pos_state["sources_at_update"])
            self.assertNotIn("127.0.0.1:1/unavailable", pos_state["sources_at_update"])
            self.assertFalse(pos_state["stale_exists_at_update"])
            self.assertTrue(pos_state["partial_exists_at_update"])
            self.assertEqual(pos_state["inputs"][0], f"{package_distribution.PACKAGE} hold\n")
            self.assertEqual(pos_state["inputs"][-1], f"{package_distribution.PACKAGE} install\n")
            update_cmd = next(c for c in pos_state["cmds"] if "apt-get" in c and "update" in c)
            self.assertIn("Acquire::Retries=0", update_cmd)
            self.assertIn("APT::Update::Error-Mode=any", update_cmd)

            # Negative control: if apt-get upgrade advances payload to 0.0.2 despite dpkg hold,
            # the case MUST fail.
            neg_state: dict = {}

            def fake_deb_broken_hold(cmd, **kwargs):
                if "apt-get" in cmd and "upgrade" in cmd:
                    val = neg_state["hold_root"] / "usr/share" / package_distribution.PACKAGE / "value"
                    val.write_text("0.0.2\n", encoding="utf-8")
                return subprocess.CompletedProcess(cmd, 0, b"", b"")

            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "serve", side_effect=fake_serve), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "selection", return_value=({"fingerprint": "B" * 40}, pub_key)), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=make_fake_install(neg_state)), \
                    patch.object(package_distribution, "restore_owner"), \
                    patch.object(package_distribution.subprocess, "run", side_effect=fake_deb_broken_hold):
                res_deb_fail = packages.execute(
                    self._binding(pkg_deb, family="deb"),
                    "updates", "holds-stale-and-unavailable-source", root / "ev-deb-fail",
                )
            self.assertEqual(res_deb_fail["status"], "failed")

    def test_negative_control_admitting_tampered_package_fails_case(self):
        """If the package manager accepts a wrong key or tampered package, the case MUST fail."""
        with self.assertRaises(package_distribution.CaseFailed):
            package_distribution._require_pkgmgr_refusal(
                lambda: None,
                package_distribution.TAMPER_REFUSAL_TOKENS,
                "tampered package install",
            )

    def test_pacman_holds_uses_real_client_side_ignorepkg_and_negative_control_fails(self):
        """Decision 081 finding #3: pacman hold must use client-side IgnorePkg and fail if broken."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.pkg.tar.zst"
            pkg.write_bytes(b"package")

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture-{version}-1-x86_64.pkg.tar.zst"
                p.write_bytes(f"pkg-{version}".encode())
                return p, "x86_64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                target = destination / source.name
                target.write_bytes(source.read_bytes())
                return {"family": family, "channel": channel, "version": version,
                        "packages": [{"file": source.name, "sha256": hashlib.sha256(source.read_bytes()).hexdigest()}]}

            def fake_publish(family, receipt, destination, store, origin, catalog, previous, operation="publish"):
                if previous == "0" * 64:
                    raise ValueError("stale activation refused")
                return {"generation": receipt["version"]}

            def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                if "missing-pacman" in str(uri):
                    raise subprocess.CalledProcessError(1, ["pacman"], stderr=b"failed to synchronize all databases")
                val = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                val.parent.mkdir(parents=True, exist_ok=True)
                val.write_text(version + "\n")

            # Positive control: client-side IgnorePkg hold preserves 0.0.1
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=fake_install), \
                    patch.object(package_distribution, "_pacman_client_hold", return_value=True) as hold_call:
                res_pass = packages.execute(
                    self._binding(pkg, family="pacman"),
                    "updates", "holds-stale-and-unavailable-source", root / "ev-pass",
                )
            self.assertEqual(res_pass["status"], "passed")
            hold_call.assert_called_once()

            # Negative control: broken hold (returns False) MUST fail the case
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_publish", side_effect=fake_publish), \
                    patch.object(package_distribution, "_install", side_effect=fake_install), \
                    patch.object(package_distribution, "_pacman_client_hold", return_value=False):
                res_fail = packages.execute(
                    self._binding(pkg, family="pacman"),
                    "updates", "holds-stale-and-unavailable-source", root / "ev-fail",
                )
            self.assertEqual(res_fail["status"], "failed")

    def test_served_package_path_and_apt_update_error_mode_regressions(self):
        store = Path("/tmp/origin")
        self.assertEqual(
            package_distribution._served_package_path("deb", store, "gen-1", "amd64", "pool/main/p/pkg.deb"),
            store / "channels" / "deb" / "preview" / "pool/main/p/pkg.deb",
        )
        self.assertEqual(
            package_distribution._served_package_path("rpm", store, "gen-1", "amd64", "packages/pkg.rpm"),
            store / "generations" / "gen-1" / "packages/pkg.rpm",
        )
        self.assertEqual(
            package_distribution._served_package_path("pacman", store, "gen-1", "x86_64", "pool/pkg.pkg.tar.zst"),
            store / "channels" / "pacman" / "preview" / "x86_64" / "pkg.pkg.tar.zst",
        )

        # Verify repository_installation.apt passes Error-Mode=any and Retries=0 to apt-get update
        from linux_release import repository_installation

        seen_cmds = []

        def fake_run(cmd, **kwargs):
            seen_cmds.append(cmd)
            return subprocess.CompletedProcess(cmd, 0, b"", b"")

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "apt-root"
            pub = Path(tmp) / "pub.asc"
            pub.write_text("key", encoding="utf-8")
            val = root / "usr/share/paintedwolf-repository-fixture/value"
            val.parent.mkdir(parents=True, exist_ok=True)
            val.write_text("0.0.1\n", encoding="utf-8")
            stale_list = root / "var/lib/apt/lists/127.0.0.1_InRelease"
            stale_list.parent.mkdir(parents=True, exist_ok=True)
            stale_list.write_text("stale-0.0.1-index\n", encoding="utf-8")
            with (
                patch.object(repository_installation, "selection", return_value=({"fingerprint": "0" * 40}, pub)),
                patch.object(repository_installation, "restore_owner"),
                patch.object(
                    repository_installation.subprocess,
                    "check_output",
                    side_effect=["amd64\n", "paintedwolf-repository-fixture 0.0.1-1"],
                ),
                patch.object(repository_installation.subprocess, "run", side_effect=fake_run),
            ):
                repository_installation.apt(
                    root,
                    "https://127.0.0.1:44443/channels/deb/preview",
                    None,
                    Path(tmp) / "trust.json",
                    "paintedwolf-repository-fixture",
                    "0.0.1",
                )
            self.assertFalse(stale_list.exists())
        update_cmd = seen_cmds[0]
        self.assertIn("APT::Update::Error-Mode=any", update_cmd)
        self.assertIn("Acquire::Retries=0", update_cmd)
        self.assertEqual(update_cmd[-1], "update")


if __name__ == "__main__":
    unittest.main()
