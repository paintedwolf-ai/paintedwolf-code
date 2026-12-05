"""Unit tests for native package development installed case drivers (Lane L2b)."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases import package_development, packages
from scripts.linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class InstalledPackagesDevelopmentTests(unittest.TestCase):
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

    def test_all_four_development_cases_are_registered(self):
        self.assertEqual(
            package_development.CASES,
            {
                "nix-store-and-dev-shell",
                "daemon-authority-and-attribution",
                "remote-builder-authority",
                "cancellation-and-no-silent-escalation",
            },
        )

    def test_missing_nix_host_precondition_fails_closed_to_unverified(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "NIX_CLIENT_CANDIDATES", ()), \
                    patch.object(package_development.shutil, "which", return_value=None):
                for case in ("nix-store-and-dev-shell", "daemon-authority-and-attribution"):
                    result = packages.execute(self._binding(pkg), "development", case, root / "evidence")
                    self.assertEqual(result["status"], "unverified")
                    doc = json.loads((root / "evidence/development" / case / "execution.json").read_text())
                    self.assertIn("host Nix client is not installed", doc["observations"]["reason"])

    def test_remote_builder_without_provisioned_fixture_fails_closed_to_unverified(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", side_effect=FileNotFoundError("no fixture")):
                result = packages.execute(
                    self._binding(pkg), "development", "remote-builder-authority", root / "evidence",
                )
            self.assertEqual(result["status"], "unverified")
            doc = json.loads((root / "evidence/development/remote-builder-authority/execution.json").read_text())
            self.assertIn("independent SSH Nix builder fixture is not provisioned", doc["observations"]["reason"])

    def test_remote_builder_delegates_to_nix_remote_when_provisioned(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", return_value={"remote_builder": {}}), \
                    patch.object(package_development, "nix_remote_scenario",
                                 return_value=("passed", {"remote": True}, {})) as scenario:
                result = packages.execute(
                    self._binding(pkg), "development", "remote-builder-authority", root / "evidence",
                )
            self.assertEqual(result["status"], "passed")
            scenario.assert_called_once()

    def test_writable_nix_client_fails_contract_as_failed(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            bad_nix = root / "nix"
            bad_nix.write_text("#!/bin/sh\n")
            bad_nix.chmod(0o777)
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "NIX_CLIENT_CANDIDATES", (bad_nix,)):
                result = packages.execute(
                    self._binding(pkg), "development", "daemon-authority-and-attribution", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")
            doc = json.loads(
                (root / "evidence/development/daemon-authority-and-attribution/execution.json").read_text(),
            )
            self.assertIn("non-writable physical executable", doc["observations"]["error"])

    def test_cancellation_delegates_to_nix_cancellation_when_fixture_present(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", return_value={"cancellation": {}}), \
                    patch.object(package_development, "nix_cancellation_scenario",
                                 return_value=("passed", {"cancelled": True}, {})) as scenario:
                result = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "evidence",
                )
            self.assertEqual(result["status"], "passed")
            scenario.assert_called_once()

    def test_contract_violation_retains_failed_and_precondition_retains_unverified(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "_exercise_cancellation_and_no_silent_escalation",
                                 side_effect=CaseFailed("silent escalation detected")):
                res_fail = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "evidence-fail",
                )
            self.assertEqual(res_fail["status"], "failed")
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "_exercise_cancellation_and_no_silent_escalation",
                                 side_effect=CaseUnavailable("desktop session unavailable")):
                res_unv = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "evidence-unv",
                )
            self.assertEqual(res_unv["status"], "unverified")


if __name__ == "__main__":
    unittest.main()
