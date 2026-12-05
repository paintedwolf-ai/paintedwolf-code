"""Unit tests for external-files/unicode-and-uri-paths and recovery/credential-preservation installed drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop, desktop_unicode_recovery as drv
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "painted-wolf-code.deb", "installation": "deb", "sha256": "a" * 64},
}


def _read_execution(root: Path, capability: str, case: str) -> dict:
    return json.loads((root / capability / case / "execution.json").read_text(encoding="utf-8"))


class _FakeApp:
    def __init__(self, _binding, *, private_api_available: bool = True, responder=None, streams=None):
        self.observations = {
            "capture_complete": True,
            "private_api_available": private_api_available,
        }
        self._responder = responder or (lambda method, path, body=None: {"status": 200, "body": {}})
        self._streams = streams or {}

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def request(self, method: str, path: str, body=None):
        return self._responder(method, path, body)

    def stop(self):
        pass

    def streams(self) -> dict[str, bytes]:
        return dict(self._streams)


class InstalledDesktopUnicodeRecoveryTests(unittest.TestCase):
    def test_unicode_and_uri_paths_positive_and_negative_controls(self):
        uuid1 = "11111111-1111-4111-8111-111111111111"
        uuid2 = "22222222-2222-4222-8222-222222222222"

        # Positive control: exact Unicode + %20 path persisted and identical UUID survives restart.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                patch.object(drv, "_confirm_open_project_if_prompted", return_value=True), \
                patch.object(drv, "project_for_owned_root", side_effect=[uuid1, uuid1]):
            root = Path(tmp)
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "external-files", "unicode-and-uri-paths")["observations"]
            self.assertEqual(obs["dirname"], drv.UNICODE_FIXTURE_DIRNAME)
            self.assertEqual(obs["project_id_before_restart"], uuid1)
            self.assertEqual(obs["project_id_after_restart"], uuid1)

        # Negative control 1: broken app fails to persist Unicode path in store.db -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                patch.object(drv, "_confirm_open_project_if_prompted", return_value=False), \
                patch.object(drv, "_poll_project_for_root", return_value=None):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(Path(tmp), "external-files", "unicode-and-uri-paths")["observations"]["reason"],
                "unicode-path-not-persisted-in-store",
            )

        # Negative control 2: broken app loses/corrupts project across restart -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                patch.object(drv, "_confirm_open_project_if_prompted", return_value=False), \
                patch.object(drv, "_poll_project_for_root", side_effect=[uuid1, uuid2]):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(Path(tmp), "external-files", "unicode-and-uri-paths")["observations"]["reason"],
                "unicode-path-did-not-survive-restart",
            )

        # Negative control 3: `pw open` fails non-zero -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 1}):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "failed")

        # Precondition unavailable -> unverified.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", side_effect=CaseUnavailable("no-desktop")):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "unverified")

    def test_credential_preservation_positive_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            profile_dir = root / "profile"
            profile_dir.mkdir(mode=0o700)
            vault = profile_dir / "credential-vault.age"
            vault.write_bytes(b"age-encryption.org/v1\nciphertext-only\n")
            vault.chmod(0o600)
            store = profile_dir / "store.db"
            store.write_bytes(b"SQLite format 3\x00no-secrets-here")

            stored = {"configured": False, "secret": None}

            def good_responder(method, path, body=None):
                if path == "/health":
                    return {"status": 200, "body": {"ok": True}}
                if method == "PUT" and path.endswith("/credential"):
                    stored["configured"] = True
                    stored["secret"] = body["api_key"]
                    return {"status": 204, "body": {}}
                if method == "DELETE" and path.endswith("/credential"):
                    stored["configured"] = False
                    return {"status": 204, "body": {}}
                if method == "GET" and path == "/v1/providers":
                    return {"status": 200, "body": {"providers": [{"id": "openai", "configured": stored["configured"]}]}}
                return {"status": 404, "body": {}}

            # Positive control: encrypted vault survives restart with 0 plaintext leaks.
            with patch.object(drv, "_profile_dir", return_value=profile_dir), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, responder=good_responder)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}):
                result = desktop.execute(BINDING, "recovery", "credential-preservation", root / "ev-pass")
                self.assertEqual(result["status"], "passed")
                obs = _read_execution(root / "ev-pass", "recovery", "credential-preservation")["observations"]
                self.assertEqual(obs["plaintext_leaks"], 0)
                self.assertFalse(stored["configured"], "synthetic credential must be cleaned up after test")

            # Negative control 1: broken app loses credential across restart -> failed.
            launch_idx = {"n": 0}

            def losing_app(b):
                launch_idx["n"] += 1
                is_second = launch_idx["n"] >= 2

                def resp(method, path, body=None):
                    if path == "/health":
                        return {"status": 200, "body": {}}
                    if method == "PUT":
                        return {"status": 204, "body": {}}
                    if method == "GET" and path == "/v1/providers":
                        return {"status": 200, "body": {"providers": [{"id": "openai", "configured": not is_second}]}}
                    return {"status": 204, "body": {}}

                return _FakeApp(b, responder=resp)

            with patch.object(drv, "_profile_dir", return_value=profile_dir), \
                    patch.object(drv, "InstalledApp", side_effect=losing_app), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}):
                result = desktop.execute(BINDING, "recovery", "credential-preservation", root / "ev-lost")
                self.assertEqual(result["status"], "failed")
                self.assertEqual(
                    _read_execution(root / "ev-lost", "recovery", "credential-preservation")["observations"]["reason"],
                    "credential-not-preserved-across-restart",
                )

            # Negative control 2: broken app leaks plaintext secret into store.db -> failed.
            def leaking_responder(method, path, body=None):
                if method == "PUT" and body:
                    store.write_bytes(b"SQLite format 3\x00" + body["api_key"].encode("utf-8"))
                    return {"status": 204, "body": {}}
                if method == "GET" and path == "/v1/providers":
                    return {"status": 200, "body": {"providers": [{"id": "openai", "configured": True}]}}
                return {"status": 200, "body": {}}

            with patch.object(drv, "_profile_dir", return_value=profile_dir), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, responder=leaking_responder)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}):
                result = desktop.execute(BINDING, "recovery", "credential-preservation", root / "ev-leak")
                self.assertEqual(result["status"], "failed")
                self.assertEqual(
                    _read_execution(root / "ev-leak", "recovery", "credential-preservation")["observations"]["reason"],
                    "credential-plaintext-leak",
                )
            store.write_bytes(b"SQLite format 3\x00no-secrets-here")

            # Negative control 3: world-readable vault (0o644) -> failed.
            vault.chmod(0o644)
            with patch.object(drv, "_profile_dir", return_value=profile_dir), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, responder=good_responder)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}):
                result = desktop.execute(BINDING, "recovery", "credential-preservation", root / "ev-perm")
                self.assertEqual(result["status"], "failed")
                self.assertEqual(
                    _read_execution(root / "ev-perm", "recovery", "credential-preservation")["observations"]["reason"],
                    "credential-vault-unsafe-permissions",
                )
            vault.chmod(0o600)

            # Precondition unavailable: private_api_available=False -> honest unverified.
            with patch.object(drv, "_profile_dir", return_value=profile_dir), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)):
                result = desktop.execute(BINDING, "recovery", "credential-preservation", root / "ev-unv")
                self.assertEqual(result["status"], "unverified")


if __name__ == "__main__":
    unittest.main()
