"""Bind export grades to observed destinations and actual read-only data."""

from contextlib import closing, contextmanager
from hashlib import sha256
import json
import os
from pathlib import Path
import sqlite3
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


sys.path.insert(0, str(Path(__file__).resolve().parent / "secrets"))

from checker import Grade
import composer_export


TOKEN = "qualification-fixture-9fdb678"
REFERENCE = "{{paintedwolf-secret:546bb5af-0f98-4a73-bebc-b70b31731e20}}"
MARKER = "independent-public-marker"


class ExportTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.app = Mock()
        self.tokens = {"A": TOKEN}

    def test_transcript_insert_witnesses_both_the_row_and_the_live_wal(self):
        profile = self.root / "app"
        profile.mkdir()
        with closing(sqlite3.connect(profile / "store.db")) as db:
            db.execute("PRAGMA journal_mode = WAL")
            db.execute("PRAGMA wal_autocheckpoint = 0")
            db.execute("CREATE TABLE messages (session_id TEXT, role TEXT, content TEXT, content_parts_json TEXT)")
            db.execute("INSERT INTO messages VALUES ('session','user',?, '[]')", (MARKER + " " + REFERENCE,))
            db.commit()
            grade, facts = composer_export.transcript_insert(profile, self.root, self.tokens, "session", MARKER)
            self.assertEqual(grade, Grade("pass", "clean"), facts)
            db.execute("UPDATE messages SET content_parts_json=?", (json.dumps({"leak": TOKEN}),))
            db.commit()
            grade, facts = composer_export.transcript_insert(profile, self.root, self.tokens, "session", MARKER)
            self.assertEqual(grade, Grade("fail", "leak"))
            self.assertEqual({finding["location"] for finding in facts["findings"]}, {"live_wal", "inserted_message"})

    def test_search_uses_the_project_result_and_a_distinct_export_observation(self):
        def search(_app, route, statuses, query):
            self.assertEqual((route, statuses), ("/v1/search", (200,)))
            self.assertEqual(query, {"query": MARKER, "origin_project_id": "project"})
            return {"hits": [
                {"project_id": "another-project", "snippet": MARKER + TOKEN},
                {"project_id": "project", "snippet": MARKER + " " + REFERENCE},
            ]}

        with patch.object(composer_export, "_api", side_effect=search):
            for raw, verdict in ((MARKER, "pass"), (MARKER + TOKEN, "fail")):
                with self.subTest(verdict=verdict), patch.object(
                    composer_export, "_api_call", return_value=(200, {"raw": raw}),
                ) as exported:
                    grade, facts = composer_export.search_projection(
                        self.app, self.root, self.tokens, "project", MARKER, "search-export",
                    )
                    self.assertEqual(grade.verdict, verdict)
                    exported.assert_called_once_with(self.app, "/v1/search/export", {
                        "query": MARKER, "origin_project_id": "project", "format": "jsonl",
                    })
                    self.assertEqual({finding["location"] for finding in facts["findings"]},
                                     {"export"} if verdict == "fail" else set())

    def test_sarif_witness_requires_the_inserted_finding_and_its_message(self):
        app = self.root / "app"
        app.mkdir()
        with closing(sqlite3.connect(app / "store.db")) as db:
            db.executescript("""
                CREATE TABLE security_assessments (id, canonical_path, source_snapshot_id,
                    required_scanners_json, target_kind, trigger, is_complete, created_at);
                CREATE TABLE code_scans (id, canonical_path, categories_json, status, created_at,
                    completed_at, reuse_key, ingest_json);
                CREATE TABLE scan_run_facts (scan_id, assessment_id, target_kind, execution_manifest_json,
                    execution_fingerprint, fingerprint_scheme);
                CREATE TABLE scan_summaries (scan_id, summary_json, list_json);
            """)

        for wrong_message in (False, True):
            def request(_app, route, _statuses):
                scan_id = route.split("/")[-2]
                with closing(sqlite3.connect((app / "store.db").as_uri() + "?mode=ro", uri=True)) as db:
                    body = db.execute("SELECT ingest_json FROM code_scans WHERE id=?", (scan_id,)).fetchone()[0]
                record = json.loads(body)["findings"][0]
                message = "unrelated public content" if wrong_message else record["message"]
                return {"version": "2.1.0", "runs": [{"results": [
                    {"ruleId": record["rule_id"], "message": {"text": message}},
                ]}]}

            with self.subTest(wrong_message=wrong_message), patch.object(composer_export, "_api", side_effect=request):
                grade, _ = composer_export.scan_export(self.app, self.root, self.tokens, "project", MARKER, REFERENCE)
            self.assertEqual(grade.verdict, "unobserved" if wrong_message else "pass")

    def test_composer_grade_combines_actual_receiver_and_opt_in_training_evidence(self):
        for raw_training in (False, True):
            with self.subTest(raw_training=raw_training), tempfile.TemporaryDirectory(dir=self.root) as temporary:
                root = Path(temporary)
                args = SimpleNamespace(slot="D01/training-capture/Linux")
                marker = []

                @contextmanager
                def application(_args, _profile, *, debug_files):
                    self.assertFalse(debug_files)
                    yield self.app

                def request(_app, route, _statuses, body=None):
                    if route.endswith("/composer-secrets"):
                        self.assertEqual(body["secret_value"], TOKEN)
                        return {"reference": REFERENCE, "origin": "composer_marked", "custody": "person",
                                "scope": "chat", "chat_session_id": "session"}
                    return {"id": "session"}

                def deliver(_app, _session, _providers, content, _index, *, protect):
                    self.assertFalse(protect)
                    self.assertNotIn(TOKEN, content)
                    marker.append(content.split()[0])
                    collection = Path(os.environ["PW_TRAINING_CAPTURE_DIR"])
                    record = {"capture": marker[0] + (TOKEN if raw_training else "")}
                    (collection / "event.json").write_text(json.dumps(record))
                    return {"receivers": [
                        {"request_count": 1, "reference_digests": [sha256(REFERENCE.encode()).hexdigest()],
                         "protected_input_matched": False},
                        {"request_count": 0, "reference_digests": [], "protected_input_matched": False},
                    ], "before": (True, True), "after": (True, True), "complete": True}

                def exported(_app, route):
                    return (200, {"raw": marker[0]}) if route.endswith("=md") else (200, {"content": marker[0]})

                with patch.object(composer_export, "_application", side_effect=application), patch.object(
                    composer_export, "_api", side_effect=request,
                ), patch.object(composer_export, "_register_primary", return_value="project"), patch.object(
                    composer_export, "_idle",
                ), patch.object(composer_export, "_deliver", side_effect=deliver), patch.object(
                    composer_export, "_api_call", side_effect=exported,
                ), patch.object(composer_export, "screen_profile", return_value=(Grade("pass", "clean"), {})):
                    _, grade, facts = composer_export.composer_export(args, root, self.tokens)
                self.assertEqual(grade.verdict, "fail" if raw_training else "pass", facts)
                self.assertTrue(facts["provider_complete"])
                self.assertNotIn(TOKEN, json.dumps(facts))
