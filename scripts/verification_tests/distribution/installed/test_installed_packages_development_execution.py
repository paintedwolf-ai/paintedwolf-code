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

    def test_negative_control_unapproved_daemon_access_fails_case(self):
        """Broken app that lets an unapproved command reach the Nix daemon or host PID ns MUST fail."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

            class FakeApp:
                def __init__(self, _binding):
                    self.observations = {"capture_complete": True}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def streams(self):
                    return {}

            class FakeProvider:
                def __init__(self, _calls):
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False

            class FakeTurn:
                def __init__(self, _app, _provider, _project):
                    self.session_id = "sess-1"
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def submit(self):
                    pass
                def wait(self, timeout=240):
                    return [{"tool": "command", "outcome": "completed", "invocation": {"invoked": True}}]

            # Broken app: BOTH unapproved (phase 1) and approved (phase 2) succeed in host PID namespace!
            host_ns = Path("/proc/self/ns/pid").stat().st_ino if Path("/proc/self/ns/pid").exists() else 424242
            broken_observations = [
                {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
                {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
            ]
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "native_nix_client", return_value=Path("/usr/bin/nix")), \
                    patch.object(package_development, "InstalledApp", FakeApp), \
                    patch.object(package_development, "ProviderFixture", FakeProvider), \
                    patch.object(package_development, "ToolTurn", FakeTurn), \
                    patch.object(package_development, "approve_host_execution"), \
                    patch.object(package_development, "wait_settled"), \
                    patch.object(package_development, "witness", side_effect=broken_observations), \
                    patch.object(Path, "stat", return_value=type("S", (), {"st_ino": host_ns})()):
                result = packages.execute(
                    self._binding(pkg), "development", "daemon-authority-and-attribution", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")

    def test_negative_control_silent_escalation_in_cancellation_fails_case(self):
        """Broken app whose confined probe runs in the host PID namespace MUST fail."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            host_ns = 999999

            class FakeApp:
                def __init__(self, _binding):
                    self.observations = {"capture_complete": True}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def request(self, _method, _path):
                    return {"status": 200}
                def streams(self):
                    return {}

            class FakeProvider:
                def __init__(self, calls):
                    self.calls = calls
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False

            class FakeTurn:
                def __init__(self, _app, provider, project):
                    self.session_id = "sess-2"
                    self.project = project
                    self.provider = provider
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def submit(self):
                    cmd = self.provider.calls[0]["arguments"]["command"]
                    if "dev-probe.py" in cmd:
                        nonce = cmd.split()[-1]
                        (self.project / "dev-probe.json").write_text(
                            json.dumps({"nonce": nonce, "uid": 1000, "pid_namespace": host_ns}),
                        )
                    else:
                        (self.project / "started.flag").write_text("started\n")
                def wait(self, timeout=120):
                    return [{"tool": "command", "outcome": "completed", "invocation": {"invoked": True}}]

            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", side_effect=FileNotFoundError("no nix")), \
                    patch.object(package_development, "InstalledApp", FakeApp), \
                    patch.object(package_development, "ProviderFixture", FakeProvider), \
                    patch.object(package_development, "ToolTurn", FakeTurn), \
                    patch.object(package_development, "wait_settled"), \
                    patch.object(package_development, "handle", return_value="proc-1"), \
                    patch.object(package_development, "accepted",
                                 return_value={"process_id": "proc-1", "stop_requested": True}), \
                    patch.object(package_development, "mirror",
                                 return_value={"running": False, "exit_code": -15}), \
                    patch.object(package_development.os, "getuid", return_value=1000), \
                    patch.object(Path, "stat", return_value=type("S", (), {"st_ino": host_ns})()):
                result = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")


if __name__ == "__main__":
    unittest.main()
