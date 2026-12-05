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
            host_ns = 424242
            broken_observations = [
                {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
                {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
            ]
            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "native_nix_client", return_value=Path("/usr/bin/nix")), \
                    patch.object(package_development, "_host_pid_namespace", return_value=host_ns), \
                    patch.object(package_development, "InstalledApp", FakeApp), \
                    patch.object(package_development, "ProviderFixture", FakeProvider), \
                    patch.object(package_development, "ToolTurn", FakeTurn), \
                    patch.object(package_development, "approve_host_execution"), \
                    patch.object(package_development, "wait_settled"), \
                    patch.object(package_development, "witness", side_effect=broken_observations):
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
                    patch.object(package_development, "_host_pid_namespace", return_value=host_ns):
                result = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")

    def test_nix_store_and_dev_shell_positive_and_decision_081_refusal_specificity_negative_controls(self):
        """Verify dev-shell positive pass, broken-app refusal bypass fail, and ENOENT non-refusal fail."""
        import errno
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            host_ns, confined_ns = 424242, 111111

            class FakeApp:
                def __init__(self, _binding):
                    self.observations = {"capture_complete": True, "private_api_available": True}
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
                    self.session_id = "sess-dev"
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def submit(self):
                    pass
                def wait(self, timeout=240):
                    return [{"tool": "command", "outcome": "completed", "invocation": {"invoked": True}}]

            scenarios = [
                # Positive control: confined EACCES refusal -> approved host-ns dev-shell output
                ("passed", [
                    {"socket_errno": errno.EACCES, "exit_code": 1, "pid_namespace": confined_ns, "stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell"},
                ]),
                # Decision 081 negative control: unrelated ENOENT in phase 1 must NOT count as intended refusal
                ("failed", [
                    {"socket_errno": errno.ENOENT, "exit_code": 1, "pid_namespace": confined_ns, "stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell"},
                ]),
                # Broken app negative control: unapproved phase 1 reaches daemon in host PID ns
                ("failed", [
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell"},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell"},
                ]),
            ]
            for idx, (expected_status, obs_pair) in enumerate(scenarios):
                with self.subTest(idx=idx, expected_status=expected_status), \
                        patch.object(package_development, "require_owned_guest"), \
                        patch.object(package_development, "native_nix_client", return_value=Path("/usr/bin/nix")), \
                        patch.object(package_development, "source_target", return_value="path:/repo#dev"), \
                        patch.object(package_development, "_host_pid_namespace", return_value=host_ns), \
                        patch.object(package_development, "InstalledApp", FakeApp), \
                        patch.object(package_development, "ProviderFixture", FakeProvider), \
                        patch.object(package_development, "ToolTurn", FakeTurn), \
                        patch.object(package_development, "approve_host_execution"), \
                        patch.object(package_development, "wait_settled"), \
                        patch.object(package_development, "witness", side_effect=obs_pair):
                    result = packages.execute(
                        self._binding(pkg), "development", "nix-store-and-dev-shell", root / f"ev-{idx}",
                    )
                self.assertEqual(result["status"], expected_status)

    def test_negative_control_uncancelled_background_command_fails_case(self):
        """Broken app whose background command writes completed.flag despite stop request MUST fail."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            host_ns, confined_ns = 999999, 123456

            class FakeApp:
                def __init__(self, _binding):
                    self.observations = {"capture_complete": True, "private_api_available": True}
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
                    self.session_id = "sess-cancel-fail"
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
                            json.dumps({"nonce": nonce, "uid": 1000, "pid_namespace": confined_ns}),
                        )
                    else:
                        (self.project / "started.flag").write_text("started\n")
                        # Broken app failed to cancel before post-sleep output was written
                        (self.project / "completed.flag").write_text("completed\n")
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
                                 return_value={"running": False, "exit_code": 0}), \
                    patch.object(package_development.os, "getuid", return_value=1000), \
                    patch.object(package_development, "_host_pid_namespace", return_value=host_ns):
                result = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")

    def test_private_api_unavailable_fails_closed_to_unverified_and_remote_builder_negative_control(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

            class NoApiApp:
                def __init__(self, _binding):
                    self.observations = {"private_api_available": False}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def streams(self):
                    return {}

            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", side_effect=FileNotFoundError("no nix")), \
                    patch.object(package_development, "_host_pid_namespace", return_value=424242), \
                    patch.object(package_development, "InstalledApp", NoApiApp):
                res_unv = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "ev-unv",
                )
            self.assertEqual(res_unv["status"], "unverified")

            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", return_value={"remote_builder": {}}), \
                    patch.object(package_development, "nix_remote_scenario",
                                 return_value=("failed", {"remote_bypass": True}, {})):
                res_rem_fail = packages.execute(
                    self._binding(pkg), "development", "remote-builder-authority", root / "ev-rem-fail",
                )
            self.assertEqual(res_rem_fail["status"], "failed")


if __name__ == "__main__":
    unittest.main()
