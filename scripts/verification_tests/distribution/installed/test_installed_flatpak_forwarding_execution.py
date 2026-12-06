"""Unit and negative-control tests for external-files/flatpak-file-forwarding driver."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_flatpak
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-1.1.0-rc1-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0-rc1"},
    "package_kind": "deb",
    "arch": "x86_64",
    "version": "1.1.0-rc1",
}


class _FakeApp:
    def __init__(self, *, health_status: int = 200, capture_complete: bool = True, output_limit: bool = False):
        self.health_status = health_status
        self.observations = {
            "session": {"display": ":99", "xdg_runtime_dir": "/run/user/1000"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def request(self, method: str, path: str) -> dict:
        if method == "GET" and path == "/health":
            return {"status": self.health_status}
        raise AssertionError(f"unexpected request {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class FlatpakFileForwardingTests(unittest.TestCase):
    def test_find_flatpak_editor_entries_parses_file_forwarding_desktop_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            app_dir = Path(tmp)
            (app_dir / "code.desktop").write_text(
                "[Desktop Entry]\nType=Application\n"
                "Exec=/usr/bin/flatpak run --command=code --file-forwarding com.visualstudio.code @@u %U @@\n",
                encoding="utf-8",
            )
            (app_dir / "plain.desktop").write_text(
                "[Desktop Entry]\nType=Application\nExec=/usr/bin/vim %F\n",
                encoding="utf-8",
            )
            (app_dir / "no-forwarding.desktop").write_text(
                "[Desktop Entry]\nType=Application\nExec=flatpak run org.example.NoForward %U\n",
                encoding="utf-8",
            )
            entries = desktop_flatpak._find_flatpak_editor_entries([app_dir])
        self.assertEqual(len(entries), 1)
        self.assertEqual(entries[0]["app_id"], "com.visualstudio.code")
        self.assertTrue(entries[0]["has_file_forwarding_flag"])
        self.assertTrue(entries[0]["has_at_markers"])

    def test_validate_exported_path_accepts_valid_and_rejects_malformed(self):
        original = Path("/tmp/notes-flatpak.txt")
        exported, doc_id = desktop_flatpak._validate_exported_path(
            b"/run/user/1000/doc/Ab_c-1/notes-flatpak.txt\n", original, 1000
        )
        self.assertEqual(exported, Path("/run/user/1000/doc/Ab_c-1/notes-flatpak.txt"))
        self.assertEqual(doc_id, "Ab_c-1")

        for bad in (
            b"",
            b"/run/user/1000/doc/abc/notes-flatpak.txt\n/second\n",
            b"relative/doc/abc/notes-flatpak.txt\n",
            b"/run/user/1000/doc/../notes-flatpak.txt\n",
            b"/run/user/2000/doc/abc/notes-flatpak.txt\n",
            b"/run/user/1000/doc/abc/other.txt\n",
            b"/run/user/1000/doc/bad id/notes-flatpak.txt\n",
            b"/run/user/1000/doc/abc/sub/notes-flatpak.txt\n",
        ):
            with self.subTest(bad=bad), self.assertRaises(CaseFailed):
                desktop_flatpak._validate_exported_path(bad, original, 1000)

    def test_export_and_verify_portal_document_roundtrip_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            probe = Path(tmp) / "notes-flatpak.txt"
            probe.write_text("pw-flatpak-marker-1234\n", encoding="utf-8")
            fake_exported = Path(tmp) / "exported-notes-flatpak.txt"
            fake_exported.write_text("pw-flatpak-marker-1234\n", encoding="utf-8")

            calls: list[list[str]] = []

            def fake_run(cmd, **kwargs):
                calls.append(cmd)
                if cmd[1] == "document-export":
                    return SimpleNamespace(
                        returncode=0,
                        stdout=b"/run/user/1000/doc/doc42/notes-flatpak.txt\n",
                        stderr=b"",
                    )
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

            with (
                mock.patch.object(desktop_flatpak.subprocess, "run", side_effect=fake_run),
                mock.patch.object(
                    desktop_flatpak,
                    "_validate_exported_path",
                    return_value=(fake_exported, "doc42"),
                ),
            ):
                receipt = desktop_flatpak._export_and_verify_portal_document(
                    "/usr/bin/flatpak", "com.visualstudio.code", probe, "pw-flatpak-marker-1234", {}, 1000
                )
            self.assertEqual(receipt["doc_id"], "doc42")
            self.assertTrue(receipt["content_verified"])
            self.assertEqual(calls[1], ["/usr/bin/flatpak", "document-unexport", "--doc-id", "doc42"])

            # Portal unavailable stderr -> CaseUnavailable
            with mock.patch.object(
                desktop_flatpak.subprocess,
                "run",
                return_value=SimpleNamespace(
                    returncode=1,
                    stdout=b"",
                    stderr=b"error: Can't talk to org.freedesktop.portal.Documents: No such service",
                ),
            ):
                with self.assertRaises(CaseUnavailable):
                    desktop_flatpak._export_and_verify_portal_document(
                        "/usr/bin/flatpak", "com.visualstudio.code", probe, "pw-flatpak-marker-1234", {}, 1000
                    )

            # Timeout -> CaseUnavailable
            with mock.patch.object(
                desktop_flatpak.subprocess,
                "run",
                side_effect=subprocess.TimeoutExpired("flatpak", 10),
            ):
                with self.assertRaises(CaseUnavailable):
                    desktop_flatpak._export_and_verify_portal_document(
                        "/usr/bin/flatpak", "com.visualstudio.code", probe, "pw-flatpak-marker-1234", {}, 1000
                    )

            # Content mismatch -> CaseFailed AND still runs document-unexport!
            fake_exported.write_text("wrong-content\n", encoding="utf-8")
            unexport_calls: list[list[str]] = []

            def fake_run_mismatch(cmd, **kwargs):
                if cmd[1] == "document-unexport":
                    unexport_calls.append(cmd)
                    return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
                return SimpleNamespace(
                    returncode=0,
                    stdout=b"/run/user/1000/doc/doc99/notes-flatpak.txt\n",
                    stderr=b"",
                )

            with (
                mock.patch.object(desktop_flatpak.subprocess, "run", side_effect=fake_run_mismatch),
                mock.patch.object(
                    desktop_flatpak,
                    "_validate_exported_path",
                    return_value=(fake_exported, "doc99"),
                ),
            ):
                with self.assertRaises(CaseFailed):
                    desktop_flatpak._export_and_verify_portal_document(
                        "/usr/bin/flatpak", "com.visualstudio.code", probe, "pw-flatpak-marker-1234", {}, 1000
                    )
            self.assertEqual(unexport_calls, [["/usr/bin/flatpak", "document-unexport", "--doc-id", "doc99"]])

            # Non-zero document-unexport -> CaseFailed
            fake_exported.write_text("pw-flatpak-marker-1234\n", encoding="utf-8")

            def fake_run_bad_unexport(cmd, **kwargs):
                if cmd[1] == "document-unexport":
                    return SimpleNamespace(returncode=1, stdout=b"", stderr=b"failed")
                return SimpleNamespace(
                    returncode=0,
                    stdout=b"/run/user/1000/doc/doc99/notes-flatpak.txt\n",
                    stderr=b"",
                )

            with (
                mock.patch.object(desktop_flatpak.subprocess, "run", side_effect=fake_run_bad_unexport),
                mock.patch.object(
                    desktop_flatpak,
                    "_validate_exported_path",
                    return_value=(fake_exported, "doc99"),
                ),
            ):
                with self.assertRaises(CaseFailed):
                    desktop_flatpak._export_and_verify_portal_document(
                        "/usr/bin/flatpak", "com.visualstudio.code", probe, "pw-flatpak-marker-1234", {}, 1000
                    )

    def test_execute_missing_flatpak_or_editor_returns_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(desktop_flatpak.shutil, "which", return_value=None):
                res = desktop_flatpak.execute_flatpak_file_forwarding(BINDING, Path(tmp))
            self.assertEqual(res["status"], "unverified")
            doc = json.loads(
                (Path(tmp) / "external-files" / "flatpak-file-forwarding" / "execution.json").read_text()
            )
            self.assertEqual(doc["observations"]["reason"], "flatpak-binary-unavailable")

        with tempfile.TemporaryDirectory() as tmp:
            with (
                mock.patch.object(desktop_flatpak.shutil, "which", return_value="/usr/bin/flatpak"),
                mock.patch.object(desktop_flatpak, "_find_flatpak_editor_entries", return_value=[]),
            ):
                res = desktop_flatpak.execute_flatpak_file_forwarding(BINDING, Path(tmp))
            self.assertEqual(res["status"], "unverified")
            doc = json.loads(
                (Path(tmp) / "external-files" / "flatpak-file-forwarding" / "execution.json").read_text()
            )
            self.assertEqual(doc["observations"]["reason"], "flatpak-editor-desktop-entry-unavailable")

    def test_execute_happy_path_honestly_returns_unverified_and_broken_app_fails_closed(self):
        editor = {
            "desktop_file": "/var/lib/flatpak/exports/share/applications/com.visualstudio.code.desktop",
            "app_id": "com.visualstudio.code",
            "exec": "flatpak run --file-forwarding com.visualstudio.code @@u %U @@",
            "has_file_forwarding_flag": True,
            "has_at_markers": True,
        }

        def run_case(app: _FakeApp, portal_side_effect=None) -> tuple[dict, dict]:
            with tempfile.TemporaryDirectory() as tmp:
                with (
                    mock.patch.object(desktop_flatpak.shutil, "which", return_value="/usr/bin/flatpak"),
                    mock.patch.object(desktop_flatpak, "_find_flatpak_editor_entries", return_value=[editor]),
                    mock.patch.object(desktop_flatpak, "InstalledApp", return_value=app),
                    mock.patch.object(desktop_flatpak, "interactive_window", return_value={"window": "ok"}),
                    mock.patch.object(
                        desktop_flatpak,
                        "session_environment",
                        return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"},
                    ),
                    mock.patch.object(
                        desktop_flatpak,
                        "_export_and_verify_portal_document",
                        side_effect=portal_side_effect,
                        return_value={"app_id": "com.visualstudio.code", "doc_id": "doc42", "content_verified": True},
                    ),
                ):
                    res = desktop_flatpak.execute_flatpak_file_forwarding(BINDING, Path(tmp))
                    doc = json.loads(
                        (Path(tmp) / "external-files" / "flatpak-file-forwarding" / "execution.json").read_text()
                    )
                    return res, doc["observations"]

        # Happy path: never false-positive 'passed' until UI launch observation is wired.
        app = _FakeApp()
        res, obs = run_case(app)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["sub_assertions"]["installed_app_launch_and_health"], "passed")
        self.assertEqual(obs["sub_assertions"]["flatpak_document_portal_roundtrip"], "passed")
        self.assertIn("unverified", obs["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"])
        self.assertTrue(app.stopped)

        # Broken app: unhealthy engine -> failed
        res, obs = run_case(_FakeApp(health_status=503))
        self.assertEqual(res["status"], "failed")
        self.assertEqual(obs["sub_assertions"]["installed_app_launch_and_health"], "failed")

        # Broken app: incomplete capture -> failed
        res, obs = run_case(_FakeApp(capture_complete=False))
        self.assertEqual(res["status"], "failed")
        self.assertEqual(obs["reason"], "installed-app-capture-incomplete-or-output-limit")

        # Broken portal contract -> failed
        res, obs = run_case(_FakeApp(), portal_side_effect=CaseFailed("malformed doc_id"))
        self.assertEqual(res["status"], "failed")
        self.assertEqual(obs["error_type"], "CaseFailed")

    def test_desktop_dispatcher_routes_flatpak_case(self):
        sentinel = {"status": "unverified", "case": "flatpak-file-forwarding"}
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(
                desktop,
                "execute_flatpak_file_forwarding",
                return_value=sentinel,
            ) as mocked:
                out = desktop.execute(BINDING, "external-files", "flatpak-file-forwarding", Path(tmp))
        self.assertEqual(out, sentinel)
        mocked.assert_called_once()
