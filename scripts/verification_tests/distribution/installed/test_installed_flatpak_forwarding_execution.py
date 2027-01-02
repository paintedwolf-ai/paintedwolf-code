"""Unit and negative-control tests for external-files/flatpak-file-forwarding driver."""
from __future__ import annotations

from linux_release.installed_cases.flatpak import editor as flatpak_editor_ui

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
        self.binding = BINDING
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
    def test_scrolls_the_selected_offscreen_control_before_activating_it(self):
        ui = mock.MagicMock()
        ui.app.process.poll.return_value = None
        ui.windows.return_value = [("identity", object())]
        other, selected = mock.MagicMock(), mock.MagicMock()
        other.name, selected.name = "Other", "External editor"
        other.getRole.return_value = selected.getRole.return_value = 1
        ui.descendants.return_value = [other, selected]
        ui.visible.side_effect = [False, True, True]
        selected.queryAction.return_value.nActions = 1
        selected.queryAction.return_value.doAction.return_value = True
        label = flatpak_editor_ui._wait_and_activate(
            ui, {1}, lambda name: name == "External editor", description="External editor"
        )
        self.assertEqual(label, "External editor")
        selected.queryComponent.return_value.scrollTo.assert_called_once_with(ui.api.SCROLL_ANYWHERE)
        other.queryComponent.assert_not_called()

    def test_find_flatpak_editor_entries_parses_file_forwarding_desktop_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            app_dir = Path(tmp)
            (app_dir / "com.visualstudio.code.desktop").write_text(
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
        self.assertTrue(entries[0]["catalog_supported"])
        self.assertEqual(entries[0]["preset"], "vscode")
        self.assertEqual(entries[0]["display_name"], "VS Code")

    def test_select_flatpak_editor_prefers_unshadowed_catalog_editor(self):
        entries = [
            {
                "desktop_file": "/var/lib/flatpak/exports/share/applications/org.mozilla.firefox.desktop",
                "desktop_id": "org.mozilla.firefox.desktop",
                "app_id": "org.mozilla.firefox",
                "catalog_supported": False,
            },
            {
                "desktop_file": "/var/lib/flatpak/exports/share/applications/com.visualstudio.code.desktop",
                "desktop_id": "com.visualstudio.code.desktop",
                "app_id": "com.visualstudio.code",
                "catalog_supported": True,
                "preset": "vscode",
                "display_name": "VS Code",
                "linux_cli": "code",
            },
            {
                "desktop_file": "/var/lib/flatpak/exports/share/applications/org.gnome.TextEditor.desktop",
                "desktop_id": "org.gnome.TextEditor.desktop",
                "app_id": "org.gnome.TextEditor",
                "catalog_supported": True,
                "preset": "gnome-text-editor",
                "display_name": "GNOME Text Editor",
                "linux_cli": "gnome-text-editor",
            },
        ]
        # Native `code` CLI shadows VS Code Flatpak, so GNOME Text Editor must be preferred.
        with mock.patch.object(
            desktop_flatpak.shutil,
            "which",
            side_effect=lambda cmd, path=None: "/usr/bin/code" if cmd == "code" else None,
        ):
            chosen = desktop_flatpak._select_flatpak_editor(entries)
        self.assertEqual(chosen["app_id"], "org.gnome.TextEditor")
        self.assertTrue(chosen["catalog_supported"])
        self.assertFalse(chosen["shadowed_by_native_cli"])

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

    def test_list_portal_documents_and_flatpak_instances_parsing(self):
        with mock.patch.object(
            desktop_flatpak.subprocess,
            "run",
            return_value=SimpleNamespace(
                returncode=0,
                stdout=b"doc123\t/tmp/proj/notes-flatpak.txt\nbad line\n",
                stderr=b"",
            ),
        ) as command:
            docs = desktop_flatpak._list_portal_documents("/usr/bin/flatpak", "org.gnome.TextEditor", {})
        self.assertEqual(command.call_args.args[0], ["/usr/bin/flatpak", "documents", "--columns=id,origin", "org.gnome.TextEditor"])
        self.assertEqual(docs, {"doc123": "/tmp/proj/notes-flatpak.txt"})

        with mock.patch.object(
            desktop_flatpak.subprocess,
            "run",
            return_value=SimpleNamespace(
                returncode=1,
                stdout=b"",
                stderr=b"error: Can't talk to org.freedesktop.portal.Documents",
            ),
        ):
            with self.assertRaises(CaseUnavailable):
                desktop_flatpak._list_portal_documents("/usr/bin/flatpak", "org.gnome.TextEditor", {})

        with mock.patch.object(
            desktop_flatpak.subprocess,
            "run",
            return_value=SimpleNamespace(
                returncode=0,
                stdout=b"11111\t4200\t4205\torg.gnome.TextEditor\n22222\t5000\t5001\torg.other.App\n",
                stderr=b"",
            ),
        ):
            instances = desktop_flatpak._list_flatpak_instances("/usr/bin/flatpak", "org.gnome.TextEditor", {})
        self.assertEqual(
            instances,
            [{"instance_id": "11111", "pid": 4200, "child_pid": 4205, "application": "org.gnome.TextEditor"}],
        )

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

    def test_exercise_installed_app_flatpak_editor_ui_happy_path_and_negative_controls(self):
        editor = {
            "desktop_file": "/var/lib/flatpak/exports/share/applications/org.gnome.TextEditor.desktop",
            "desktop_id": "org.gnome.TextEditor.desktop",
            "app_id": "org.gnome.TextEditor",
            "preset": "gnome-text-editor",
            "display_name": "GNOME Text Editor",
            "linux_cli": "gnome-text-editor",
            "catalog_supported": True,
            "shadowed_by_native_cli": False,
        }

        # Non-catalog or shadowed editor -> honest CaseUnavailable
        with self.assertRaises(CaseUnavailable):
            desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                _FakeApp(), "/usr/bin/flatpak", {**editor, "catalog_supported": False}, {}, 1000
            )
        with self.assertRaises(CaseUnavailable):
            desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                _FakeApp(), "/usr/bin/flatpak", {**editor, "shadowed_by_native_cli": True}, {}, 1000
            )

        # Happy path: UI opens fixture -> portal doc appears -> confined instance + AT-SPI marker verified -> cleanup
        captured_project: list[Path] = []
        kill_calls: list[str] = []
        killed_instances: set[str] = set()
        unexport_calls: list[str] = []

        def fake_trigger(app, project_dir, fixture_name, display_name, *, timeout=30.0):
            captured_project.append(project_dir)
            return {"project_id": "proj-1", "editor_menu_item": display_name, "used_direct_open_in": False, "actions": []}

        def fake_list_docs(flatpak_bin, app_id, env):
            if not captured_project:
                return {}
            return {"doc77": str(captured_project[0] / "notes-flatpak.txt")}

        def fake_list_instances(flatpak_bin, app_id, env):
            if not captured_project or "inst-99" in killed_instances:
                return []
            return [{"instance_id": "inst-99", "pid": 4200, "child_pid": 4205, "application": app_id}]

        def fake_validate(raw_stdout, original, uid):
            return original, "doc77"

        kill_editor = desktop_flatpak._kill_flatpak_instance
        with (
            mock.patch.object(desktop_flatpak, "_select_external_editor_via_ui", return_value={"selected_editor_label": "GNOME Text Editor", "actions": []}),
            mock.patch.object(desktop_flatpak, "_trigger_open_fixture_in_editor_via_ui", side_effect=fake_trigger),
            mock.patch.object(desktop_flatpak, "_list_portal_documents", side_effect=fake_list_docs),
            mock.patch.object(desktop_flatpak, "_list_flatpak_instances", side_effect=fake_list_instances),
            mock.patch.object(desktop_flatpak, "_validate_exported_path", side_effect=fake_validate),
            mock.patch.object(
                desktop_flatpak,
                "_inspect_flatpak_editor_atspi",
                return_value={
                    "title_matched": True,
                    "marker_matched": True,
                    "observed_titles": ["notes-flatpak.txt — Text Editor"],
                    "matched_app_names": ["gnome-text-editor"],
                },
            ),
            mock.patch.object(
                desktop_flatpak,
                "_kill_flatpak_instance",
                side_effect=lambda _bin, inst, _env: (kill_calls.append(inst), killed_instances.add(inst), 0)[2],
            ),
            mock.patch.object(
                desktop_flatpak,
                "_unexport_portal_document",
                side_effect=lambda _bin, doc_id, _env: (unexport_calls.append(doc_id), 0)[1],
            ),
        ):
            receipt = desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                _FakeApp(), "/usr/bin/flatpak", editor, {}, 1000, timeout=2.0
            )
            captured_project.clear()
            killed_instances.clear()
            with (
                mock.patch.object(desktop_flatpak, "_kill_flatpak_instance", wraps=kill_editor),
                mock.patch.object(desktop_flatpak.subprocess, "run", side_effect=subprocess.TimeoutExpired("flatpak kill", 10)),
                self.assertRaisesRegex(CaseFailed, "editor shutdown timed out"),
            ):
                desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                    _FakeApp(), "/usr/bin/flatpak", editor, {}, 1000, timeout=2.0
                )
        self.assertEqual(receipt["doc_id"], "doc77")
        self.assertTrue(receipt["portal_content_verified"])
        self.assertTrue(receipt["editor_atspi"]["marker_matched"])
        self.assertEqual(kill_calls, ["inst-99"])
        self.assertEqual(unexport_calls, ["doc77", "doc77"])

        # A concurrently launched editor without the fixture marker must remain running.
        captured_project.clear()
        kill_calls.clear()
        unexport_calls.clear()
        clock = [0.0]

        def fake_monotonic():
            clock[0] += 0.5
            return clock[0]

        with (
            mock.patch.object(desktop_flatpak, "_select_external_editor_via_ui", return_value={"selected_editor_label": "GNOME Text Editor", "actions": []}),
            mock.patch.object(desktop_flatpak, "_trigger_open_fixture_in_editor_via_ui", side_effect=fake_trigger),
            mock.patch.object(desktop_flatpak, "_list_portal_documents", side_effect=fake_list_docs),
            mock.patch.object(desktop_flatpak, "_list_flatpak_instances", side_effect=fake_list_instances),
            mock.patch.object(desktop_flatpak, "_validate_exported_path", side_effect=fake_validate),
            mock.patch.object(
                desktop_flatpak,
                "_inspect_flatpak_editor_atspi",
                return_value={
                    "title_matched": False,
                    "marker_matched": False,
                    "observed_titles": ["Untitled Document"],
                    "matched_app_names": ["gnome-text-editor"],
                },
            ),
            mock.patch.object(
                desktop_flatpak,
                "_kill_flatpak_instance",
                side_effect=lambda _bin, inst, _env: (kill_calls.append(inst), killed_instances.add(inst), 0)[2],
            ),
            mock.patch.object(
                desktop_flatpak,
                "_unexport_portal_document",
                side_effect=lambda _bin, doc_id, _env: (unexport_calls.append(doc_id), 0)[1],
            ),
            mock.patch.object(desktop_flatpak.time, "monotonic", side_effect=fake_monotonic),
            mock.patch.object(desktop_flatpak.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed):
                desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                    _FakeApp(), "/usr/bin/flatpak", editor, {}, 1000, timeout=1.0
                )
        self.assertEqual(kill_calls, [])
        self.assertEqual(unexport_calls, ["doc77"])

        # Negative control: document-unexport returns non-zero after UI open -> CaseFailed
        captured_project.clear()
        with (
            mock.patch.object(desktop_flatpak, "_select_external_editor_via_ui", return_value={"selected_editor_label": "GNOME Text Editor", "actions": []}),
            mock.patch.object(desktop_flatpak, "_trigger_open_fixture_in_editor_via_ui", side_effect=fake_trigger),
            mock.patch.object(desktop_flatpak, "_list_portal_documents", side_effect=fake_list_docs),
            mock.patch.object(desktop_flatpak, "_list_flatpak_instances", side_effect=fake_list_instances),
            mock.patch.object(desktop_flatpak, "_validate_exported_path", side_effect=fake_validate),
            mock.patch.object(
                desktop_flatpak,
                "_inspect_flatpak_editor_atspi",
                return_value={"title_matched": True, "marker_matched": True, "observed_titles": [], "matched_app_names": []},
            ),
            mock.patch.object(desktop_flatpak, "_kill_flatpak_instance", return_value=0),
            mock.patch.object(desktop_flatpak, "_unexport_portal_document", return_value=1),
        ):
            with self.assertRaises(CaseFailed):
                desktop_flatpak._exercise_installed_app_flatpak_editor_ui(
                    _FakeApp(), "/usr/bin/flatpak", editor, {}, 1000, timeout=2.0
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

    def test_execute_end_to_end_passed_honest_unverified_and_fail_closed(self):
        editor = {
            "desktop_file": "/var/lib/flatpak/exports/share/applications/org.gnome.TextEditor.desktop",
            "desktop_id": "org.gnome.TextEditor.desktop",
            "app_id": "org.gnome.TextEditor",
            "preset": "gnome-text-editor",
            "display_name": "GNOME Text Editor",
            "linux_cli": "gnome-text-editor",
            "catalog_supported": True,
            "shadowed_by_native_cli": False,
            "exec": "flatpak run --file-forwarding org.gnome.TextEditor @@u %U @@",
            "has_file_forwarding_flag": True,
            "has_at_markers": True,
        }

        def run_case(app: _FakeApp, portal_side_effect=None, ui_side_effect=None) -> tuple[dict, dict]:
            with tempfile.TemporaryDirectory() as tmp:
                with (
                    mock.patch.object(
                        desktop_flatpak.shutil,
                        "which",
                        side_effect=lambda cmd, path=None: "/usr/bin/flatpak" if cmd == "flatpak" else None,
                    ),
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
                        return_value={"app_id": "org.gnome.TextEditor", "doc_id": "doc42", "content_verified": True},
                    ),
                    mock.patch.object(
                        desktop_flatpak,
                        "_exercise_installed_app_flatpak_editor_ui",
                        side_effect=ui_side_effect,
                        return_value={
                            "app_id": "org.gnome.TextEditor",
                            "doc_id": "doc77",
                            "portal_content_verified": True,
                            "unexport_rc": 0,
                        },
                    ),
                ):
                    res = desktop_flatpak.execute_flatpak_file_forwarding(BINDING, Path(tmp))
                    doc = json.loads(
                        (Path(tmp) / "external-files" / "flatpak-file-forwarding" / "execution.json").read_text()
                    )
                    return res, doc["observations"]

        # Full 4/4 happy path -> passed!
        app = _FakeApp()
        res, obs = run_case(app)
        self.assertEqual(res["status"], "passed")
        self.assertEqual(obs["sub_assertions"]["installed_app_launch_and_health"], "passed")
        self.assertEqual(obs["sub_assertions"]["flatpak_editor_desktop_entry"], "passed")
        self.assertEqual(obs["sub_assertions"]["flatpak_document_portal_roundtrip"], "passed")
        self.assertEqual(obs["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"], "passed")
        self.assertTrue(app.stopped)

        # Missing UI prerequisite (e.g. AT-SPI or catalog editor unavailable) -> honest unverified!
        res, obs = run_case(_FakeApp(), ui_side_effect=CaseUnavailable("flatpak-editor-not-in-product-catalog:org.example.App"))
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["sub_assertions"]["flatpak_document_portal_roundtrip"], "passed")
        self.assertIn("unverified:", obs["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"])

        # UI forwarding failed -> failed!
        res, obs = run_case(_FakeApp(), ui_side_effect=CaseFailed("editor did not receive marker"))
        self.assertEqual(res["status"], "failed")
        self.assertEqual(obs["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"], "failed")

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
        sentinel = {"status": "passed", "case": "flatpak-file-forwarding"}
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(
                desktop,
                "execute_flatpak_file_forwarding",
                return_value=sentinel,
            ) as mocked:
                out = desktop.execute(BINDING, "external-files", "flatpak-file-forwarding", Path(tmp))
        self.assertEqual(out, sentinel)
        mocked.assert_called_once()
