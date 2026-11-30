"""Observe the editor and settings acquisition contracts with bounded fixtures."""

from contextlib import nullcontext
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch


sys.path.insert(0, str(Path(__file__).resolve().parent))

import acquisition
from checker import Grade


VALUE = "qualification-synthetic-27164"
REFERENCE = "{{paintedwolf-secret:546bb5af-0f98-4a73-bebc-b70b31731e20}}"
BASE = "/v1/projects/project"
DOC = BASE + "/editor-documents/document"


class AcquisitionTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.app = Mock()
        self.app.wait_for.side_effect = self.check_editor_observation
        self.enterContext(patch.object(acquisition, "_open_session", return_value=("session", "project", "root")))
        self.enterContext(patch.object(acquisition, "_application", return_value=nullcontext(self.app)))

    def check_editor_observation(self, observe, _, session, **_options):
        self.assertEqual(session, "session")
        self.assertTrue(observe())

    def test_settings_metadata_and_writer_activity(self):
        profile = self.root / "app"
        (profile / "config").mkdir(parents=True)
        (profile / "sidecar.log").write_text("session")
        (profile / "config/credential-vault.age").write_text("age-encryption.org/v1")
        args = Mock()
        metadata = {"origin": "settings_entered", "scope": "project", "custody": "person",
                    "version": 1, "reference": REFERENCE}

        for altered in (False, True):
            with self.subTest(altered=altered), tempfile.TemporaryDirectory(dir=self.root) as temp:
                case = Path(temp)
                (case / "app/config").mkdir(parents=True)
                (case / "app/sidecar.log").write_text("session")
                (case / "app/config/credential-vault.age").write_text("age-encryption.org/v1")
                received = []

                def request(app, route, _, body=None):
                    self.assertIs(app, self.app)
                    self.assertEqual(route, BASE + "/secrets")
                    if body is not None:
                        self.assertEqual(body["secret_value"], VALUE)
                        created = dict(metadata, name=body["name"])
                        (case / "app/store.db").write_text(body["name"])
                        received.append(created)
                        return created
                    return {"secrets": [dict(received[0], version=2 if altered else 1)]}

                with patch.object(acquisition, "_spawn_sidecar", return_value=self.app), patch.object(
                    acquisition, "_api", side_effect=request,
                ):
                    _, grade, facts = acquisition.settings_enter(args, case, VALUE)
                expected = Grade("fail", "settings_metadata_mismatch") if altered else Grade("pass", "clean")
                self.assertEqual(grade, expected)
                self.assertTrue(facts["same_reference"])
                self.assertEqual(facts["sweep_grade"]["verdict"], "pass")
        self.assertEqual(self.app.close.call_count, 2)

    def test_duplicate_mark_checks_current_unicode_span_and_does_not_mint(self):
        original_mark = []
        metadata = {"origin": "file_marked", "scope": "project", "custody": "file", "reference": REFERENCE}

        def request(_app, route, expected, body=None):
            if route == BASE + "/editor-documents":
                self.assertEqual(body["path"], "public-note.txt")
                return {"id": "document", "revision": 5}
            if route == DOC + "/secret-spans/mark":
                location = body["range"]
                contents = (self.root / "project/public-note.txt").read_text()
                self.assertEqual(contents[location["start"]:location["end"]], "été-" + VALUE + "-雪")
                self.assertEqual(location["revision"], 5)
                if not original_mark:
                    original_mark.append(body)
                    return metadata
                self.assertNotEqual(body["operation_id"], original_mark[0]["operation_id"])
                self.assertEqual(expected, (400,))
                return {"code": "already_protected"}
            if route == DOC + "/observe":
                location = original_mark[0]["range"]
                span = {"state": "tracked", "reference": REFERENCE, "start": location["start"], "end": location["end"]}
                return {"secret_screen": {"screened_revision": 5, "spans": [span]}}
            if route == DOC + "/secret-spans/preview":
                self.assertEqual(body, original_mark[0]["range"])
                return {"eligible": False, "reason": "already_protected"}
            if route == BASE + "/secrets":
                return {"secrets": [metadata]}
            self.fail(f"unhandled acquisition route {route}")

        with patch.object(acquisition, "_api", side_effect=request):
            expected, grade, facts = acquisition.file_mark(Mock(), self.root, VALUE, "already-protected")
        self.assertEqual(grade, Grade("pass", "editor_mark_verified"))
        self.assertEqual(facts, expected)
        self.assertTrue(facts["exact_tracked_range"])

    def test_stale_mark_requires_the_specific_revision_conflict(self):
        for code in ("editor_revision_conflict", "different_conflict"):
            with self.subTest(code=code), tempfile.TemporaryDirectory(dir=self.root) as temp:
                case = Path(temp)

                def request(_app, route, expected, body=None, *, method=None):
                    if route == BASE + "/secrets":
                        return {"reference": REFERENCE} if body else {"secrets": [{"reference": REFERENCE}]}
                    if route == BASE + "/editor-documents":
                        return {"id": "document", "revision": 5}
                    if route == DOC:
                        self.assertEqual(method, "PUT")
                        self.assertEqual(body["expected_revision"], 5)
                        return {"revision": 6}
                    if route == DOC + "/secret-spans/mark":
                        self.assertEqual(expected, (409,))
                        self.assertEqual(body["range"]["revision"], 5)
                        return {"code": code}
                    self.fail(f"unhandled acquisition route {route}")

                with patch.object(acquisition, "_api", side_effect=request), patch(
                    "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
                ):
                    _, grade, facts = acquisition.changed_editor_revision(Mock(), case, {"A": VALUE})
                self.assertEqual(grade.verdict, "pass" if code == "editor_revision_conflict" else "fail")
                self.assertTrue(facts["disk_preserved"])
                self.assertEqual(facts["refused"], code == "editor_revision_conflict")
