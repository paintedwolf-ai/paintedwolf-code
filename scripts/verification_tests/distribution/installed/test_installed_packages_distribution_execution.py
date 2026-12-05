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

from scripts.linux_release.installed_cases import package_distribution, packages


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
            self.assertIn("source-build fallback exercise is not yet implemented", doc["observations"]["reason"])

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
                (gdir / fname).write_bytes((destination / fname).read_bytes())
                return {"generation": gen}

            def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                if "wrong-key" in str(catalog):
                    raise subprocess.CalledProcessError(100, ["apt-get"], stderr=b"NO_PUBKEY: GPG signature error")
                if package_path is not None and b"tampered" in package_path.read_bytes():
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
        """An unrelated non-zero exit (e.g. sudo/setup failure) must FAIL, never credit a refusal."""
        with self.assertRaises(package_distribution.CaseFailed):
            package_distribution._require_pkgmgr_refusal(
                lambda: (_ for _ in ()).throw(
                    subprocess.CalledProcessError(1, ["sudo"], stderr=b"sudo: a password is required"),
                ),
                package_distribution.SIGNATURE_REFUSAL_TOKENS,
                "wrong-key install",
            )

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


if __name__ == "__main__":
    unittest.main()
