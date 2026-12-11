"""Unit tests for native package development installed case drivers (Lane L2b / L8e)."""
from __future__ import annotations

import errno
import hashlib
import itertools
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from scripts.linux_release.installed_cases.development import cancellation_gui as cancellation
from scripts.linux_release.installed_cases.native_package import development as package_development
from scripts.linux_release.installed_cases import packages
from scripts.linux_release.installed_cases.records import CaseFailed, CaseUnavailable


def _init_flake_repo(repo: Path) -> str:
    repo.mkdir(parents=True, exist_ok=True)
    env = {
        "PATH": "/usr/bin:/bin",
        "LC_ALL": "C",
        "GIT_AUTHOR_NAME": "Test",
        "GIT_AUTHOR_EMAIL": "test@example.invalid",
        "GIT_COMMITTER_NAME": "Test",
        "GIT_COMMITTER_EMAIL": "test@example.invalid",
    }
    subprocess.run(["git", "init", "-q"], cwd=repo, env=env, check=True)
    (repo / "flake.lock").write_text('{"nodes":{},"version":7}\n', encoding="utf-8")
    subprocess.run(["git", "add", "flake.lock"], cwd=repo, env=env, check=True)
    subprocess.run(["git", "commit", "-q", "-m", "init"], cwd=repo, env=env, check=True)
    return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=repo, env=env, text=True).strip()


class InstalledPackagesDevelopmentTests(unittest.TestCase):
    def _binding(self, path: Path, family: str = "deb", source_commit: str = "a" * 40,
                 nix_inputs: dict | None = None) -> dict:
        path.chmod(0o600)
        case_inputs: dict = {"native_packages": {"format_version": 1, "current_package": str(path)}}
        if nix_inputs is not None:
            case_inputs["nix"] = nix_inputs
        return {
            "source_commit": source_commit,
            "artifact": {
                "id": path.name,
                "installation": family,
                "architecture": "amd64",
                "source_commit": source_commit,
                "identity": {"kind": "file", "sha256": hashlib.sha256(path.read_bytes()).hexdigest()},
            },
            "launcher": {"path": "/usr/bin/painted-wolf-code"},
            "install_root": "/opt/painted-wolf-code",
            "case_inputs": case_inputs,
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
                    patch.object(package_development, "nix_remote_scenario", side_effect=FileNotFoundError("no fixture")):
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

    def test_cancellation_does_not_delegate_to_nix_closure_scenario_on_native_deb_binding(self):
        """Native deb bindings must run native confined cancellation (not nix_cancellation_scenario)."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            host_ns, confined_ns = 999999, 123456
            probe_count = 0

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
                    self.session_id = "sess-native-cancel"
                    self.project = project
                    self.provider = provider
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def submit(self):
                    nonlocal probe_count
                    cmd = self.provider.calls[0]["arguments"]["command"]
                    if "dev-probe.py" in cmd:
                        probe_count += 1
                        nonce = cmd.split()[-1]
                        (self.project / "dev-probe.json").write_text(
                            json.dumps({"nonce": nonce, "uid": 1000, "pid_namespace": confined_ns}),
                        )
                    else:
                        (self.project / "started.flag").write_text("started\n")
                def wait(self, timeout=120):
                    return [{"tool": "command", "outcome": "completed", "invocation": {"invoked": True}}]

            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "load_nix_fixture", return_value={"cancellation": {}}), \
                    patch.object(package_development, "nix_cancellation_scenario") as nix_cancel, \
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
            self.assertEqual(result["status"], "passed")
            nix_cancel.assert_not_called()
            self.assertEqual(probe_count, 2, "must run confinement probe both before AND after cancellation")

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

    def test_daemon_authority_positive_and_decision_081_refusal_specificity_negative_controls(self):
        """Verify daemon-authority pass, unapproved host-ns fail, and Decision 081 ENOENT non-refusal fail."""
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

            scenarios = [
                ("passed", [
                    {"socket_errno": errno.EPERM, "exit_code": 1, "pid_namespace": confined_ns, "stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
                ]),
                # Decision 081 negative control: ENOENT must NOT count as intended EPERM/EACCES refusal
                ("failed", [
                    {"socket_errno": errno.ENOENT, "exit_code": 1, "pid_namespace": confined_ns, "stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
                ]),
                # Broken app negative control: unapproved phase 1 reaches daemon in host PID namespace
                ("failed", [
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": '{"version":"2.24"}'},
                ]),
            ]
            for idx, (expected_status, obs_pair) in enumerate(scenarios):
                with self.subTest(idx=idx, expected_status=expected_status), \
                        patch.object(package_development, "require_owned_guest"), \
                        patch.object(package_development, "native_nix_client", return_value=Path("/nix/store/abc-nix/bin/nix")), \
                        patch.object(package_development, "_host_pid_namespace", return_value=host_ns), \
                        patch.object(package_development, "InstalledApp", FakeApp), \
                        patch.object(package_development, "ProviderFixture", FakeProvider), \
                        patch.object(package_development, "ToolTurn", FakeTurn), \
                        patch.object(package_development, "approve_host_execution"), \
                        patch.object(package_development, "wait_settled"), \
                        patch.object(package_development, "witness", side_effect=obs_pair):
                    result = packages.execute(
                        self._binding(pkg), "development", "daemon-authority-and-attribution", root / f"ev-daemon-{idx}",
                    )
                self.assertEqual(result["status"], expected_status)

    def test_nix_store_and_dev_shell_with_real_native_binding_no_source_target_mock(self):
        """Exercise real native_source_target on a deb binding (no lock_sha256) + store_stdout checks."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            repo = root / "repo"
            commit = _init_flake_repo(repo)
            store_path = "/nix/store/abc123-nix-2.24"
            binding = self._binding(
                pkg,
                source_commit=commit,
                nix_inputs={"format_version": 1, "source_root": str(repo)},
            )
            host_ns, confined_ns = 424242, 111111
            valid_store_stdout = json.dumps({store_path: {"narHash": "sha256-deadbeef=="}})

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
                # Positive control: confined EACCES -> approved host-ns dev-shell + valid store path-info
                ("passed", [
                    {"socket_errno": errno.EACCES, "exit_code": 1, "pid_namespace": confined_ns, "stdout": "",
                     "store_exit_code": 1, "store_stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell",
                     "store_exit_code": 0, "store_stdout": valid_store_stdout},
                ]),
                # Negative control: store_exit_code != 0 must FAIL even if dev-shell stdout matches
                ("failed", [
                    {"socket_errno": errno.EACCES, "exit_code": 1, "pid_namespace": confined_ns, "stdout": "",
                     "store_exit_code": 1, "store_stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell",
                     "store_exit_code": 1, "store_stdout": ""},
                ]),
                # Decision 081 negative control: unrelated ENOENT in phase 1 must FAIL
                ("failed", [
                    {"socket_errno": errno.ENOENT, "exit_code": 1, "pid_namespace": confined_ns, "stdout": "",
                     "store_exit_code": 1, "store_stdout": ""},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell",
                     "store_exit_code": 0, "store_stdout": valid_store_stdout},
                ]),
                # Broken app negative control: unapproved phase 1 reaches daemon in host PID ns
                ("failed", [
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell",
                     "store_exit_code": 0, "store_stdout": valid_store_stdout},
                    {"socket_errno": 0, "exit_code": 0, "pid_namespace": host_ns, "stdout": "paintedwolf-nix-dev-shell",
                     "store_exit_code": 0, "store_stdout": valid_store_stdout},
                ]),
            ]
            for idx, (expected_status, obs_pair) in enumerate(scenarios):
                with self.subTest(idx=idx, expected_status=expected_status), \
                        patch.object(package_development, "require_owned_guest"), \
                        patch.object(package_development, "native_nix_client",
                                     return_value=Path(store_path + "/bin/nix")), \
                        patch.object(package_development, "_host_pid_namespace", return_value=host_ns), \
                        patch.object(package_development, "InstalledApp", FakeApp), \
                        patch.object(package_development, "ProviderFixture", FakeProvider), \
                        patch.object(package_development, "ToolTurn", FakeTurn), \
                        patch.object(package_development, "approve_host_execution"), \
                        patch.object(package_development, "wait_settled"), \
                        patch.object(package_development, "witness", side_effect=obs_pair):
                    result = packages.execute(
                        binding, "development", "nix-store-and-dev-shell", root / f"ev-{idx}",
                    )
                self.assertEqual(result["status"], expected_status)

    def test_negative_control_post_cancel_silent_escalation_fails_case(self):
        """Broken app whose pre-cancel probe is confined but post-cancel probe escapes to host PID ns MUST fail."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            host_ns, confined_ns = 999999, 123456
            probe_calls = 0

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
                    self.session_id = "sess-post-cancel-esc"
                    self.project = project
                    self.provider = provider
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def submit(self):
                    nonlocal probe_calls
                    cmd = self.provider.calls[0]["arguments"]["command"]
                    if "dev-probe.py" in cmd:
                        probe_calls += 1
                        nonce = cmd.split()[-1]
                        ns = confined_ns if probe_calls == 1 else host_ns
                        (self.project / "dev-probe.json").write_text(
                            json.dumps({"nonce": nonce, "uid": 1000, "pid_namespace": ns}),
                        )
                    else:
                        (self.project / "started.flag").write_text("started\n")
                def wait(self, timeout=120):
                    return [{"tool": "command", "outcome": "completed", "invocation": {"invoked": True}}]

            with patch.object(package_development, "require_owned_guest"), \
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
            self.assertEqual(probe_calls, 2)

    def test_negative_control_failed_command_invocation_is_failed_not_unverified(self):
        """A booted InstalledApp whose command fails to complete MUST report failed (never unverified)."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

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

            class BrokenTurn:
                def __init__(self, _app, _provider, _project):
                    self.session_id = "sess-broken"
                    self.observations = {}
                def __enter__(self):
                    return self
                def __exit__(self, *_):
                    return False
                def submit(self):
                    pass
                def wait(self, timeout=240):
                    return [{"tool": "command", "outcome": "failed", "invocation": {"invoked": False}}]

            with patch.object(package_development, "require_owned_guest"), \
                    patch.object(package_development, "InstalledApp", FakeApp), \
                    patch.object(package_development, "ProviderFixture", FakeProvider), \
                    patch.object(package_development, "ToolTurn", BrokenTurn), \
                    patch.object(package_development, "_host_pid_namespace", return_value=999999):
                result = packages.execute(
                    self._binding(pkg), "development", "cancellation-and-no-silent-escalation", root / "ev-broken",
                )
            self.assertEqual(result["status"], "failed")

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
                        (self.project / "completed.flag").write_text("completed\n")
                def wait(self, timeout=120):
                    return [{"tool": "command", "outcome": "completed", "invocation": {"invoked": True}}]

            with patch.object(package_development, "require_owned_guest"), \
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

    def test_gui_cancellation_uses_one_chat_for_both_probes_and_checks_health(self):
        app, turn, provider = MagicMock(), MagicMock(), MagicMock()
        app.request.return_value = {'status': 200}
        turn.__enter__.return_value = turn
        provider.__enter__.return_value = provider
        provider.errors = ['AuxiliaryRequestRefused']
        provider.turn_errors.return_value = []
        observations = {}
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            with patch.object(cancellation, 'interactive_window', return_value={'visible': True}), \
                    patch.object(cancellation, 'PlannedCommandFixture', return_value=provider), \
                    patch.object(cancellation, 'GuiToolTurn', return_value=turn) as establish, \
                    patch.object(cancellation, '_probe', side_effect=[{'phase': 'before'}, {'phase': 'after'}]) as probe, \
                    patch.object(cancellation, '_cancel', return_value={'process_reaped': True}) as cancel:
                cancellation.exercise(app, root, 'fixture', 101, observations)
            establish.assert_called_once_with(app, provider, root)
            self.assertEqual([row.args[2] for row in probe.call_args_list], ['before', 'after'])
            cancel.assert_called_once_with(turn, provider)
        self.assertTrue(observations['no_silent_escalation_before'])
        self.assertTrue(observations['no_silent_escalation_after'])
        self.assertTrue(observations['background_process']['process_reaped'])
        self.assertEqual(observations['engine_health_after_cancel'], {'status': 200})
        self.assertEqual(observations['provider_errors'], ['AuxiliaryRequestRefused'])

    def test_gui_confinement_probe_requires_a_fresh_distinct_namespace(self):
        turn = MagicMock()
        turn.observations = {'project_id': 'test-project'}
        turn.session_id = 'owned-session'
        with tempfile.TemporaryDirectory() as temporary:
            turn.workspace = Path(temporary)
            (turn.workspace / 'dev-probe.json').write_text('stale')
            for namespace in (51, 50):
                with self.subTest(namespace=namespace):
                    witness = {'nonce': 'fresh', 'uid': os.getuid(), 'pid_namespace': namespace}
                    with patch.object(cancellation.uuid, 'uuid4', return_value=MagicMock(hex='fresh')), \
                            patch.object(cancellation, 'submit_command', return_value='new-message') as submit, \
                            patch.object(cancellation, '_wait_for_json_witness', return_value=witness), \
                            patch.object(cancellation, 'sessions_for_project', return_value=[
                                {'id': 'owned-session', 'status': 'idle'},
                            ]):
                        if namespace == 51:
                            result = cancellation._probe(turn, MagicMock(), 'before', 'print("fixture")', 50)
                            self.assertEqual(result, {**witness, 'message_id': 'new-message'})
                            self.assertFalse((turn.workspace / 'dev-probe.json').exists())
                            self.assertIn('development-probe-before.py fresh', submit.call_args.args[2]['command'])
                        else:
                            with self.assertRaisesRegex(CaseFailed, 'outside its expected confinement'):
                                cancellation._probe(turn, MagicMock(), 'after', 'print("fixture")', 50)

    def test_gui_stop_is_found_only_inside_the_opened_exact_command_card(self):
        from types import SimpleNamespace
        api = SimpleNamespace(ROLE_PUSH_BUTTON=43, STATE_EXPANDED=1)
        command = '/usr/bin/python3 -I /w/development-stop.py primary'

        class Node:
            def __init__(self, name, children=(), role=43):
                self.name, self.role, self.expanded, self.parent = name, role, False, None
                self.children = []
                for child in children:
                    self.add(child)

            def add(self, child):
                child.parent = self
                self.children.append(child)
                return child

            def getRole(self):
                return self.role

            def getState(self):
                return SimpleNamespace(contains=lambda state: state == api.STATE_EXPANDED and self.expanded)

            def queryAction(self):
                return SimpleNamespace(nActions=1, doAction=lambda index: setattr(self, 'expanded', True) or True)

        def tree(root):
            if root.name == 'panel' and not root.parent.children[0].children[0].expanded:
                return [root]
            return [root, *(node for child in root.children for node in tree(child))]

        card = Node('Start background job, ' + command + ' &')
        stop = Node('Stop')
        shell = Node('shell', [Node('header', [card], role=0), Node('panel', [stop], role=0)], role=0)
        group = Node('Running programs, running, 1')
        window = Node('window', [group, shell, Node('Stop')], role=0)
        ui = SimpleNamespace(api=api, app=SimpleNamespace(observations={}), visible=lambda node, **kwargs: True,
                             windows=lambda deadline: [(None, window)], descendants=lambda root, deadline: tree(root))
        with patch.object(cancellation.time, 'sleep'):
            self.assertIs(cancellation._action_card_stop(ui, command), stop)
        self.assertTrue(card.expanded)
        self.assertFalse(group.expanded)

        other = shell.add(Node('Start background job, other &'))
        other.expanded = True
        self.assertIsNone(cancellation._card_stop(ui, card, 0))
        shell.children.remove(other)
        shell.children[1].children.append(Node('Stop'))
        self.assertIsNone(cancellation._card_stop(ui, card, 0))

        shell.children[1].children.pop()
        running = Node('Start background job, ' + command + ' &, running')
        running_stop = Node('Stop')
        window.add(Node('shell', [Node('header', [running], role=0), Node('panel', [running_stop], role=0)], role=0))
        card.expanded = False
        window.children.insert(0, window.children.pop())
        with patch.object(cancellation.time, 'sleep'):
            self.assertIs(cancellation._action_card_stop(ui, command), running_stop)
        self.assertTrue(running.expanded)
        self.assertFalse(card.expanded)
        window.children.pop(0)

        card.name, card.expanded = 'Start background job, unrelated &', False
        clock = itertools.count(0, 5)
        with patch.object(cancellation.time, 'sleep'), \
                patch.object(cancellation.time, 'monotonic', side_effect=lambda: next(clock)), \
                self.assertRaisesRegex(CaseFailed, 'did not expose its public Stop action') as caught:
            cancellation._action_card_stop(ui, command)
        self.assertEqual(caught.exception.observations['cancellation_disclosures']['opened'], {'group': 1, 'card': 0})
        self.assertTrue(group.expanded)
        self.assertFalse(card.expanded)

    def test_gui_cancellation_requires_the_exact_process_to_exit(self):
        turn, ui, stop = MagicMock(), MagicMock(), MagicMock()
        ui.__enter__.return_value = ui
        stop.queryAction.return_value.nActions = 1
        stop.queryAction.return_value.doAction.return_value = True
        members = [{'pid': 7}]
        for surviving in (False, True):
            with self.subTest(surviving=surviving), tempfile.TemporaryDirectory() as temporary:
                workspace = Path(temporary)
                turn.workspace = workspace
                with patch.object(cancellation, 'submit_command', return_value='receipt') as submit, \
                        patch.object(cancellation, 'DesktopUI', return_value=ui), \
                        patch.object(cancellation, '_action_card_stop', return_value=stop) as find_stop, \
                        patch.object(cancellation, '_idle'), \
                        patch.object(cancellation, '_wait_for_json_witness', return_value={'namespace': 42}), \
                        patch.object(cancellation, 'capture', return_value=members), \
                        patch.object(cancellation, 'state', return_value='S'), \
                        patch.object(cancellation, '_wait_processes_gone', return_value=members if surviving else []), \
                        patch.object(cancellation, 'cleanup') as cleanup:
                    if surviving:
                        with self.assertRaisesRegex(CaseFailed, 'left its exact background process running'):
                            cancellation._cancel(turn, MagicMock())
                        self.assertFalse((workspace / 'qualification-release').exists())
                    else:
                        result = cancellation._cancel(turn, MagicMock())
                        self.assertEqual(result['message_id'], 'receipt')
                        self.assertTrue(result['process_reaped'])
                        self.assertTrue((workspace / 'qualification-release').exists())
                    cleanup.assert_called_once_with(members)
                    self.assertEqual(find_stop.call_args.args[1] + ' &', submit.call_args.args[2]['command'])
                    self.assertEqual(set(submit.call_args.args[2]), {'command'})
                    self.assertTrue(submit.call_args.args[2]['command'].endswith(' primary &'))


    def test_unavailable_gui_stays_unverified_and_remote_builder_negative_control_fails(self):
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
                    patch.object(package_development, "_host_pid_namespace", return_value=424242), \
                    patch.object(package_development, "InstalledApp", NoApiApp), \
                    patch.object(cancellation, "exercise", side_effect=CaseUnavailable("missing Stop control")):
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
