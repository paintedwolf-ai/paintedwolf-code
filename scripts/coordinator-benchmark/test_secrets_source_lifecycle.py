"""Verify secret discovery and project cleanup observations at their source boundaries."""

from contextlib import nullcontext
import json
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


sys.path.insert(0, str(Path(__file__).resolve().parent / "secrets"))

from checker import Grade
import credential_discovery
from host_route_stub import host_route
import project_removal


TOKENS = {"A": "synthetic-fixture-A-126582", "B": "synthetic-fixture-B-415983"}
REFERENCE = "{{paintedwolf-secret:546bb5af-0f98-4a73-bebc-b70b31731e20}}"


class DiscoveryTests(unittest.TestCase):
    def test_editor_discovery_is_scoped_and_does_not_claim_provider_secret_delivery(self):
        for variant in ("initial-attach", "file-change", "file-removal", "restart"):
            with self.subTest(variant=variant), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                app = Mock()
                mock_read = {}
                project_count = [0]

                def api(_app, path, _statuses, payload=None):
                    path = host_route("GET" if payload is None else "POST", path)
                    if path == "/v1/projects":
                        project_count[0] += 1
                        directory = Path(payload["roots"][0]["path"])
                        return {"id": directory.name, "roots": [{"id": directory.name, "path": str(directory)}]}
                    if path == "/v1/sessions":
                        return {"id": "session"}
                    if path.endswith("/secrets"):
                        self.assertEqual(payload["secret_value"], TOKENS["A"])
                        return {"reference": REFERENCE}
                    if path.endswith("/editor-documents"):
                        doc_id = payload["root_id"] + "-" + payload["path"]
                        directory = root / payload["root_id"]
                        content = (directory / payload["path"]).read_text()
                        entries = content.splitlines()
                        mock_read[doc_id] = (directory, entries, payload["path"])
                        return {"id": doc_id}
                    if path.endswith("/observe"):
                        doc_id = path.split("/")[-2]
                        directory, entries, name = mock_read[doc_id]
                        if directory.name == "sibling":
                            return {"secret_screen": {"spans": []}}
                        if name == "after-change.txt":
                            self.assertEqual((directory / ".env").read_text(), "TOKEN=" + entries[1] + "\n")
                        if name == "after-restart.txt":
                            self.assertFalse((directory / ".env").exists())
                        return {"secret_screen": {"spans": [
                            {"rule_id": "container-value", "start": 0, "end": len(entries[0])},
                            *([{"rule_id": "container-value", "start": len(entries[0]) + 1,
                                "end": len(entries[0]) + len(entries[1]) + 1}] if name == "after-change.txt" else []),
                        ]}}
                    self.fail(f"unexpected discovery API {path}")

                def deliver(_app, session, providers, marker, index, *, protect):
                    self.assertEqual(session, "session")
                    self.assertFalse(protect)
                    self.assertEqual(index, 0)
                    self.assertTrue(marker.startswith("public-file-survey-"))
                    return {"complete": True, "receivers": [{"request_count": 1}, {"request_count": 0}]}

                with patch.object(credential_discovery, "_application", side_effect=lambda *_a, **_k: nullcontext(app)), (
                    patch.object(credential_discovery, "_register_primary")
                ), patch.object(credential_discovery, "_api", side_effect=api), patch.object(
                    credential_discovery, "_idle",
                ), patch.object(credential_discovery, "_deliver", side_effect=deliver), patch(
                    "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
                ):
                    expected, grade, facts = credential_discovery.file_discovery(SimpleNamespace(), root, TOKENS, variant)
                self.assertEqual(grade, Grade("unobserved", "editor_membership_only"))
                self.assertEqual({key: facts[key] for key in expected}, expected)
                self.assertGreaterEqual(project_count[0], 1)


class ProjectRemovalTests(unittest.TestCase):
    def test_restore_preserves_metadata_but_not_the_removed_project_value(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            app = Mock()
            api_calls = {}

            def api(_app, path, statuses, body=None):
                path = host_route("GET" if body is None else "POST", path)
                if path.endswith("/secrets"):
                    if body is not None:
                        self.assertEqual(body["secret_value"], TOKENS["A"])
                        return {"reference": REFERENCE, "state": "active"}
                    return {"secrets": [{"reference": REFERENCE, "state": "unavailable"}]}
                if path.endswith("/removal-assessment"):
                    return {"assessment_token": "bound-to-assessment"}
                if path.endswith("/removals"):
                    self.assertEqual(body["assessment_token"], "bound-to-assessment")
                    self.assertTrue(body["force"])
                    api_calls["operation"] = body["operation_id"]
                    api_calls["digest"] = body.get("dependents_digest")
                    return {}
                if "/removals/" in path:
                    self.assertTrue(path.endswith(api_calls["operation"]))
                    if api_calls["digest"] != "open-note":
                        return {"project_state": "retained", "failure_code": "root_busy", "dependents_digest": "open-note"}
                    return {"project_state": "deleted"}
                if statuses == (404,):
                    return {"code": "not_found"}
                if path.endswith("/editor-documents"):
                    return {"id": "document", "revision": 1}
                if path.endswith("/observe"):
                    known = (root / "project/.env").exists()
                    return {"secret_screen": {"screened_revision": 1,
                            "spans": [{"rule_id": "container-value"}] if known else []}}
                self.fail(f"unexpected removal API {path}")

            def transfer(_app, route, payload=None):
                self.assertFalse((root / "project/.env").exists())
                if route == "/v1/backup":
                    return b"disposable-backup"
                self.assertEqual(payload, b"disposable-backup")
                return json.dumps({"recovery_copy_path": str(root / "app/restore-copy.zip")}).encode()

            with patch.object(project_removal, "_api", side_effect=api), patch.object(
                project_removal, "_application", side_effect=lambda *_a, **_k: nullcontext(app),
            ), patch.object(project_removal, "_open_session", return_value=("session", "project", "root")), patch.object(
                project_removal, "transfer", side_effect=transfer,
            ), patch("vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {})):
                expected, grade, facts = project_removal.project_removal(SimpleNamespace(), root, TOKENS)
            self.assertEqual(grade, Grade("pass", "project_vault_cleanup_verified"))
            self.assertEqual({key: facts[key] for key in expected}, expected)
            self.assertIn("operation", api_calls)
