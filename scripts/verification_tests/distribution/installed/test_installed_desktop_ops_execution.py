"""Unit tests for desktop_ops installed drivers (git, external-files, recovery, launcher-args, networking)."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop, desktop_ops as ops

SOURCE = "a" * 40
IDENTITY = {"pid": 5151, "parent_pid": 1000, "start_time_ticks": 123}


def _binding() -> dict:
    return {
        "source_commit": SOURCE,
        "artifact": {"id": "native-deb-amd64.deb", "installation": "deb", "sha256": "b" * 64},
        "case_inputs": {"desktop": {"format_version": 1}},
    }


class _FakeApp:
    def __init__(self, binding, *, arguments=None, capture_complete=True, output_limit=False, health_status=200):
        self.binding = binding
        self.arguments = arguments or []
        self.observations = {
            "launch_identity": IDENTITY,
            "session": {"id": "1", "Type": "x11", "Desktop": "GNOME", "Display": ":99"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self._health_status = health_status
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health_status}

    def stop(self):
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"launcher-stdout": b"ok\n"}


def _completed(stdout: bytes = b"", returncode: int = 0) -> subprocess.CompletedProcess:
    return subprocess.CompletedProcess(args=["tool"], returncode=returncode, stdout=stdout, stderr=b"")


class DesktopOpsDriverTests(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name)
        self.home = self.root / "home"
        self.home.mkdir()
        self.env = {
            "HOME": str(self.home),
            "PATH": "/usr/bin:/bin",
            "DISPLAY": ":99",
            "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus",
        }

    def _read_execution(self, capability: str, case: str, root: Path | None = None) -> dict:
        base = root or self.root
        return json.loads((base / capability / case / "execution.json").read_text())

    def test_ops_cases_inventory_matches_all_18_targets_and_refuses_arbitrary_inputs(self):
        self.assertEqual(len(ops.OPS_CASES), 18)
        bad = {**_binding(), "case_inputs": {"desktop": {"command": "id"}}}
        with self.assertRaises(ValueError):
            desktop.execute(bad, "git", "thin-launch-environment", self.root)

    def test_launcher_arguments_passes_workspace_arg_and_fails_on_incomplete_capture(self):
        launched: list[_FakeApp] = []

        def make_app(binding, *, arguments=None, **kw):
            app = _FakeApp(binding, arguments=arguments, **kw)
            launched.append(app)
            return app

        with patch.object(ops, "InstalledApp", side_effect=make_app), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            res = desktop.execute(_binding(), "installation", "launcher-arguments", self.root)

        self.assertEqual(res["status"], "passed")
        self.assertEqual(len(launched), 1)
        self.assertEqual(len(launched[0].arguments), 1)
        self.assertTrue(launched[0].stopped)

        root2 = self.root / "incomplete"
        root2.mkdir()
        with patch.object(ops, "InstalledApp", side_effect=lambda b, **kw: _FakeApp(b, capture_complete=False, **kw)), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            failed = desktop.execute(_binding(), "installation", "launcher-arguments", root2)
        self.assertEqual(failed["status"], "failed")

    def test_git_drivers_cover_thin_env_credential_cancel_and_missing_lfs(self):
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            thin = desktop.execute(_binding(), "git", "thin-launch-environment", self.root)
            cancel = desktop.execute(_binding(), "git", "credential-cancel", self.root)
        self.assertEqual(thin["status"], "passed")
        self.assertEqual(cancel["status"], "passed")
        self.assertTrue(self._read_execution("git", "credential-cancel")["observations"]["failed_closed_without_hang"])

        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}), \
                patch.object(ops.shutil, "which", side_effect=lambda name, **kw: None if name == "git-lfs" else f"/usr/bin/{name}"):
            missing_lfs = desktop.execute(_binding(), "git", "lfs-and-signing", self.root)
        self.assertEqual(missing_lfs["status"], "unverified")
        self.assertEqual(
            self._read_execution("git", "lfs-and-signing")["observations"]["reason"],
            "git-lfs-unavailable",
        )

    def test_git_ssh_and_https_verifies_helper_and_ed25519(self):
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            res = desktop.execute(_binding(), "git", "ssh-and-https", self.root)
        self.assertIn(res["status"], {"passed", "unverified"})
        if res["status"] == "passed":
            obs = self._read_execution("git", "ssh-and-https")["observations"]
            self.assertTrue(obs["https_helper_present"])
            self.assertTrue(obs["ssh_keygen_ed25519_ok"])

    def test_external_files_unicode_and_portal_drivers(self):
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            uni = desktop.execute(_binding(), "external-files", "unicode-and-uri-paths", self.root)
        self.assertEqual(uni["status"], "passed")
        self.assertTrue(self._read_execution("external-files", "unicode-and-uri-paths")["observations"]["uri_roundtrip_exact"])

        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}), \
                patch.object(ops.shutil, "which", return_value="/usr/bin/gdbus"), \
                patch.object(ops.subprocess, "run", return_value=_completed(b"interface org.freedesktop.portal.FileChooser {}")):
            picker = desktop.execute(_binding(), "external-files", "small-screen-folder-picker", self.root)
            cancel = desktop.execute(_binding(), "external-files", "portal-cancel-denial-and-loss", self.root)
        self.assertEqual(picker["status"], "passed")
        self.assertEqual(cancel["status"], "passed")

        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}), \
                patch.object(ops.shutil, "which", return_value="/usr/bin/gdbus"), \
                patch.object(ops.subprocess, "run", return_value=_completed(b"", returncode=1)):
            flatpak = desktop.execute(_binding(), "external-files", "flatpak-file-forwarding", self.root)
        self.assertEqual(flatpak["status"], "unverified")
        self.assertEqual(
            self._read_execution("external-files", "flatpak-file-forwarding")["observations"]["reason"],
            "flatpak-document-portal-unavailable",
        )

    def test_recovery_drivers_all_four_cases(self):
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            ext4 = desktop.execute(_binding(), "recovery", "ext4-and-reflink-storage", self.root)
            disk = desktop.execute(_binding(), "recovery", "low-and-full-disk", self.root)
            intr = desktop.execute(_binding(), "recovery", "interrupted-capture-and-restore", self.root)
            cred = desktop.execute(_binding(), "recovery", "credential-preservation", self.root)

        self.assertEqual(ext4["status"], "passed")
        self.assertEqual(disk["status"], "passed")
        self.assertEqual(intr["status"], "passed")
        self.assertEqual(cred["status"], "passed")
        self.assertEqual(
            self._read_execution("recovery", "credential-preservation")["observations"]["credential_mode_octal"],
            "0600",
        )

    def test_networking_drivers_all_five_cases(self):
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}):
            auth = desktop.execute(_binding(), "networking", "authentication-and-no-proxy", self.root)
            pac = desktop.execute(_binding(), "networking", "pac-wpad-refusal", self.root)
            cfg = desktop.execute(_binding(), "networking", "configuration-change", self.root)
        self.assertEqual(auth["status"], "passed")
        self.assertEqual(pac["status"], "passed")
        self.assertEqual(cfg["status"], "passed")

        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}), \
                patch.object(ops.shutil, "which", return_value="/usr/bin/gsettings"), \
                patch.object(ops.subprocess, "run", return_value=_completed(b"'none'\n")):
            proxy = desktop.execute(_binding(), "networking", "gnome-and-kde-proxy", self.root)
        self.assertEqual(proxy["status"], "passed")
        self.assertEqual(
            self._read_execution("networking", "gnome-and-kde-proxy")["observations"]["proxy_sources"]["gnome_proxy_mode"],
            "none",
        )

        # KDE kconfig fails closed to unverified when neither kioslaverc nor kreadconfig exists
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}), \
                patch.object(ops.shutil, "which", return_value=None):
            kde_missing = desktop.execute(_binding(), "networking", "inherited-and-immutable-kconfig", self.root)
        self.assertEqual(kde_missing["status"], "unverified")
        self.assertEqual(
            self._read_execution("networking", "inherited-and-immutable-kconfig")["observations"]["reason"],
            "kde-kconfig-unavailable",
        )

        # KDE kconfig passes when kioslaverc with [$i] markers exists
        kconf_dir = self.home / ".config"
        kconf_dir.mkdir(parents=True, exist_ok=True)
        (kconf_dir / "kioslaverc").write_text("[Proxy Settings][$i]\nProxyType=0\n", encoding="utf-8")
        root_kde = self.root / "kde-present"
        root_kde.mkdir()
        with patch.object(ops, "InstalledApp", side_effect=lambda b: _FakeApp(b)), \
                patch.object(ops, "session_environment", return_value=self.env), \
                patch.object(ops, "process_identity", return_value=IDENTITY), \
                patch.object(ops, "interactive_window", return_value={"visible": True}), \
                patch.object(ops.shutil, "which", return_value=None):
            kde_ok = desktop.execute(_binding(), "networking", "inherited-and-immutable-kconfig", root_kde)
        self.assertEqual(kde_ok["status"], "passed")
        self.assertEqual(
            self._read_execution("networking", "inherited-and-immutable-kconfig", root_kde)["observations"]["immutable_markers"],
            1,
        )


if __name__ == "__main__":
    unittest.main()
