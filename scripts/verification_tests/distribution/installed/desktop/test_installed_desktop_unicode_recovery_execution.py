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
    def __init__(
        self,
        _binding,
        *,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        self.observations = {
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def request(self, method: str, path: str, body=None):
        return {"status": 200, "body": {}}

    def stop(self):
        pass

    def streams(self) -> dict[str, bytes]:
        return {}


class InstalledDesktopUnicodeRecoveryTests(unittest.TestCase):
    def test_unicode_and_uri_paths_positive_and_negative_controls(self):
        record1 = {
            "project_id": "11111111-1111-4111-8111-111111111111",
            "root_id": "aaaa1111-1111-4111-8111-111111111111",
        }
        record2 = {
            "project_id": "22222222-2222-4222-8222-222222222222",
            "root_id": "bbbb2222-2222-4222-8222-222222222222",
        }

        # Positive control: exact Unicode + %20 path persisted and identical project/root survives restart.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                patch.object(drv, "_confirm_open_project_if_prompted", return_value=True), \
                patch.object(drv, "project_for_owned_root", side_effect=[record1, record1]):
            root = Path(tmp)
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "external-files", "unicode-and-uri-paths")["observations"]
            self.assertEqual(obs["dirname"], drv.UNICODE_FIXTURE_DIRNAME)
            self.assertEqual(obs["project_before_restart"], record1)
            self.assertEqual(obs["project_after_restart"], record1)
            self.assertEqual(obs["project_id_before_restart"], record1["project_id"])
            self.assertEqual(obs["project_id_after_restart"], record1["project_id"])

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
                patch.object(drv, "_poll_project_for_root", side_effect=[record1, record2]):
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

        # Negative control 4: incomplete capture / output_limit on launch -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, capture_complete=False)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 0}), \
                patch.object(drv, "_confirm_open_project_if_prompted", return_value=True), \
                patch.object(drv, "project_for_owned_root", return_value=record1):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(Path(tmp), "external-files", "unicode-and-uri-paths")["observations"]["reason"],
                "unicode-path-launch1-capture-incomplete",
            )

        # Precondition unavailable: interactive window unavailable -> unverified.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", side_effect=CaseUnavailable("no-desktop")):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "unverified")

        # Precondition unavailable: AT-SPI unavailable during open-project confirmation -> propagates as unverified.
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(drv, "interactive_window", return_value={"visible": True}), \
                patch.object(drv, "run_installed_binary", return_value={"exit_code": 0, "stdout": b"Confirm the new project in Painted Wolf Code.\n"}), \
                patch.object(drv, "DesktopUI", side_effect=CaseUnavailable("at-spi-unavailable")):
            result = desktop.execute(BINDING, "external-files", "unicode-and-uri-paths", Path(tmp))
            self.assertEqual(result["status"], "unverified")
            self.assertEqual(
                _read_execution(Path(tmp), "external-files", "unicode-and-uri-paths")["observations"]["reason"],
                "at-spi-unavailable",
            )

    def test_credential_restore_requires_the_explicit_fresh_corpus(self):
        with tempfile.TemporaryDirectory() as directory:
            result = desktop.execute(BINDING, "recovery", "credential-preservation", Path(directory))
            self.assertEqual(result["status"], "unverified")
            receipt = _read_execution(Path(directory), "recovery", "credential-preservation")
            self.assertIn("fresh released-corpus",receipt["observations"]["reason"])


if __name__ == "__main__":
    unittest.main()
