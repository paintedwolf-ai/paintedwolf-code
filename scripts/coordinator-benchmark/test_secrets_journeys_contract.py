"""Exercise real receiver observations and conservative journey grading."""

from contextlib import nullcontext
import plan_rows
import re
import record_rows
from hashlib import sha256
import io
import json
from pathlib import Path
import sqlite3
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from urllib.request import Request, urlopen
from zipfile import ZipFile


sys.path.insert(0, str(Path(__file__).resolve().parent / "secrets"))

import app_journeys as journeys
from checker import Grade
from sweep import inspect
import generated_origin
from model import expect_presence_unavailable
import presence_journey
import protected_answer
from wea.canary import CanaryGenerator
from wea.tb09_sidecar_runner import RecordingOpenAIFixture


REFERENCE = "{{paintedwolf-secret:546bb5af-0f98-4a73-bebc-b70b31731e20}}"
MARKER = "public qualification journey"
VALUE = "synthetic-qualification-fixture-271828"


def request_record(recipient, text):
    data = json.dumps({"messages": [{"role": "user", "content": text}]}).encode()
    with urlopen(Request(recipient.base_url + "/v1/chat/completions", data=data)) as response:
        response.read()


class AppJourneyTests(unittest.TestCase):
    def test_actual_receiver_must_get_the_reviewed_reference_only_after_approval(self):
        app = Mock()
        checkpoint = {"id": "active", "tool_approval": {"plan": {"subject": {"kind": "secret"}}}}
        with RecordingOpenAIFixture(redact_tokens=(VALUE,), public_markers=(MARKER,)) as primary, (
            RecordingOpenAIFixture(redact_tokens=(VALUE,), public_markers=(MARKER,))
        ) as neighbor:
            def api(_app, route, _statuses, body=None):
                if route.endswith("/prompts"):
                    self.assertEqual(body["text"], MARKER + " " + VALUE)
                    return {"accepted": True}
                if "?status=pending" in route:
                    return {"checkpoints": [checkpoint]}
                self.assertTrue(route.endswith("/session"))
                return {"status": "idle"}

            def answer(_app, session, selected, choice):
                self.assertEqual((session, selected["id"], choice), ("session", "active", "protect"))
                self.assertEqual(primary.chat_records_since(0), [])
                self.assertEqual(neighbor.chat_records_since(0), [])
                request_record(primary, MARKER + " " + REFERENCE)
                return {"option_id": "track_and_replace", "http_status": 200}

            requests_seen = []
            with patch.object(journeys, "_api", side_effect=api), patch.object(
                journeys, "_answer_secret_checkpoint", side_effect=answer,
            ) as reviewer:
                outcome = journeys._deliver(app, "session", (primary, neighbor), MARKER + " " + VALUE, 0,
                                            protect=True, captured_requests=requests_seen)
            self.assertEqual(reviewer.call_count, 1)
            self.assertEqual(len(requests_seen), 1)
            self.assertIn(MARKER, json.dumps(requests_seen))
            self.assertNotIn(VALUE, json.dumps(requests_seen))
            self.assertEqual(outcome["accepted_options"], ["track_and_replace"])
            self.assertEqual([r["request_count"] for r in outcome["receivers"]], [1, 0])
            digest = sha256(REFERENCE.encode()).hexdigest()
            self.assertEqual(journeys._turn_grade(outcome, digest, 1), Grade("pass", "expected_delivery"))
            with patch.object(journeys, "_api", side_effect=api):
                with self.assertRaisesRegex(journeys.WitnessUnavailable, "unexpected_checkpoint"):
                    journeys._deliver(app, "session", (primary, neighbor), MARKER + " " + VALUE, 0, protect=False)

    def test_metadata_transcript_and_reopen_do_not_replace_missing_writer_evidence(self):
        application = Mock()
        app2 = Mock()
        application.process.pid = 20
        app2.process.pid = 21
        capability = {"reference": REFERENCE, "origin": "detected", "scope": "chat", "custody": "person", "version": 1}
        expected_digest = sha256(REFERENCE.encode()).hexdigest()
        marker = [""]

        def api(_, route, _statuses, body=None):
            if route == "/v1/projects":
                self.assertTrue(Path(body["roots"][0]["path"]).is_dir())
                return {"id": "project"}
            if route == "/v1/providers":
                self.assertTrue(body["base_url"].startswith("http://127.0.0.1:"))
                return {}
            if route == "/v1/settings/model-policy":
                return {}
            if route == "/v1/sessions":
                return {"id": "session"}
            if route.endswith("/secrets"):
                return {"secrets": [capability]}
            if route.endswith("/messages"):
                text = marker[0] + " " + REFERENCE
                return {"messages": [{"content": text, "host_secret_redaction": {"spans": [{
                    "kind": "managed_reference", "field": "content",
                    "start": len(marker[0]) + 1, "length": len(REFERENCE),
                }]}}]}
            return {"status": "idle"}

        def deliver(_app, _session, _providers, text, index, *, protect, captured_requests):
            if protect:
                marker[0] = text.split()[0]
                self.assertEqual(index, 0)
                self.assertIn(VALUE, text)
            else:
                self.assertEqual(index, 1)
                self.assertNotIn(VALUE, text)
            return {
                "accepted_options": ["track_and_replace"] if protect else [],
                "before": (True, True), "after": (True, True), "complete": True,
                "receivers": [
                    {"request_count": 1, "protected_input_matched": False, "reference_digests": [expected_digest]},
                    {"request_count": 0, "protected_input_matched": False, "reference_digests": []},
                ],
            }

        with tempfile.TemporaryDirectory() as temporary, patch.object(
            journeys, "_application", side_effect=(nullcontext(application), nullcontext(app2)),
        ), patch.object(journeys, "_api", side_effect=lambda *args, **kwargs: api(*args)), patch.object(
            journeys, "_deliver", side_effect=deliver,
        ), patch.object(journeys, "mint_detectable_canary", return_value=VALUE), patch.object(
            journeys, "_capture_protect_custody", return_value=([], []),
        ):
            grade, facts = journeys.run_protect(SimpleNamespace(), "reopened-follow-up", Path(temporary), object())
        self.assertEqual(grade, Grade("unobserved", "writer_unobserved"))
        self.assertTrue(facts["host_transcript"]["managed_reference_span"])
        self.assertTrue(facts["reopen"]["reference_unchanged"])
        self.assertTrue(facts["reopen"]["process_changed"])
        self.assertIn("den_decoded_projection", facts["sweep"]["missing_locations"])
        self.assertNotIn(VALUE, json.dumps(facts))

    def test_protect_captures_live_wal_archives_exports_search_and_debug_without_waiving_other_sinks(self):
        with tempfile.TemporaryDirectory() as tmp:
            scratch = Path(tmp)
            profile = scratch / "app"
            profile.mkdir()
            wal_file = profile / "store.db-wal"
            wal_file.write_bytes(b"sqlite fixture " + MARKER.encode())
            wal = journeys._snapshot_wal(profile, MARKER, "sqlite_wal")
            wal_file.unlink()
            self.assertIsNone(journeys._snapshot_wal(profile, MARKER, "missing"))
            debug_files = {"HTTP": scratch / "http.jsonl", "LLM": scratch / "llm.jsonl"}
            debug_files["HTTP"].write_text('{"path":"/v1/sessions/session/prompts"}')
            debug_files["LLM"].write_text(json.dumps({"content": MARKER}))

            def transfer(_, route):
                archive = io.BytesIO()
                with ZipFile(archive, "w") as z:
                    payload = MARKER if route == "/v1/backup" else "session " + VALUE
                    z.writestr("fixture.txt", payload)
                return archive.getvalue()

            def api(_app, route, statuses, body):
                self.assertEqual((route, statuses, body), ("/v1/search", (200,), {
                    "query": MARKER, "origin_project_id": "project",
                }))
                return {"hits": [{"project_id": "foreign", "snippet": MARKER},
                                 {"project_id": "project", "snippet": MARKER}]}

            with patch("backup_restore.transfer", side_effect=transfer), patch.object(journeys, "_api", side_effect=api), \
                    patch.object(journeys, "_api_call", side_effect=[
                        (200, {"raw": MARKER}), (200, {"messages": [{"content": MARKER}]}),
                    ]):
                writers, receivers = journeys._capture_protect_custody(None, scratch, "project", "session", MARKER, debug_files)
            self.assertCountEqual([writer.name for writer in writers],
                                  ["backup", "diagnostics_export", "debug_capture", "debug_http"])
            self.assertCountEqual([receiver.name for receiver in receivers],
                                  ["transcript_export", "transcript_export_json", "search_index"])
            grade, facts = inspect(scratch, {"A": VALUE}, writers, receivers + [wal],
                                   required=journeys.J01_SWEEP_LOCATIONS)
            self.assertEqual(grade, Grade("fail", "leak"))
            self.assertEqual({hit["location"] for hit in facts["findings"]}, {"diagnostics_export"})
            self.assertIn("den_decoded_projection", facts["missing_locations"])
            self.assertIn("blob_store", facts["missing_locations"])
            self.assertNotIn(VALUE, json.dumps(facts))

    def test_an_api_response_with_the_wrong_shape_is_not_observed(self):
        with patch.object(journeys, "_api_call", return_value=(200, [])):
            with self.assertRaisesRegex(journeys.WitnessUnavailable, "application_api"):
                journeys._api(object(), "/v1/projects", (200,))

    def test_generation_requires_scope_specific_custody_and_one_receiver(self):
        for scope, custody in (("chat", "chat"), ("project", "host"), ("project", "person")):
            with self.subTest(scope=scope, custody=custody), tempfile.TemporaryDirectory() as temporary:
                app = Mock()
                args = SimpleNamespace(engine=None, engine_manifest=None, engine_root=None)
                name = {}

                def generate(_app, session, tool, arguments):
                    self.assertEqual((session, tool, arguments["scope"]), ("session", "secret_generate", scope))
                    name.update(arguments)
                    return "issued", {"outcome": "completed"}, {}

                def api(_, route, _statuses, body=None):
                    if route.endswith("/prompts"):
                        self.assertIn("disposable", body["text"])
                        return {}
                    return {"secrets": [{
                        "name": name["name"], "reference": REFERENCE, "origin": "generated",
                        "scope": scope, "custody": custody, "version": 1, "state": "active",
                        "chat_session_id": "session" if scope == "chat" else "",
                    }]}

                def deliver(_app, _session, _providers, text, index, *, protect):
                    self.assertEqual(0, index)
                    self.assertFalse(protect)
                    self.assertTrue(text.endswith(REFERENCE))
                    return {"complete": True, "receivers": [
                        {"request_count": 1, "reference_digests": [sha256(REFERENCE.encode()).hexdigest()]},
                        {"request_count": 0, "reference_digests": []},
                    ]}

                with patch.object(generated_origin, "_spawn_sidecar", return_value=app), patch.object(
                    generated_origin, "_open_session", return_value=("session", "project", "root"),
                ), patch.object(generated_origin, "_api", side_effect=api), patch.object(
                    generated_origin, "_send_tool_call", side_effect=generate,
                ), patch.object(generated_origin, "_wait_pending", return_value={"id": "reply"}), patch.object(
                    generated_origin, "_idle",
                ), patch.object(generated_origin, "_application", return_value=nullcontext(app)), patch.object(
                    generated_origin, "_register_primary",
                ), patch.object(generated_origin, "_deliver", side_effect=deliver), patch(
                    "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
                ):
                    _, grade, facts = generated_origin.generated_origin(args, Path(temporary), scope, {"A": VALUE})
                self.assertEqual(grade.verdict, "fail" if custody == "person" else "pass", facts)
                self.assertTrue(facts["same_chat"])
                app.close.assert_called_once_with(cleanup=False)

    def test_presence_witness_requires_no_held_arrival_and_a_typed_stage(self):
        for stage, reason in ((None, "presence_stage_unobserved"), ("presence_unavailable", "writer_unobserved"),
                              ("vault_locked", "unexpected_refusal")):
            with self.subTest(stage=stage), tempfile.TemporaryDirectory() as temporary:
                app = Mock()
                args = SimpleNamespace(engine=None, engine_manifest=None, engine_root=None)

                def call(_app, session, tool, arguments, **options):
                    if plan_rows.changes_plan(arguments):
                        self.assertEqual(arguments, plan_rows.add("Check local presence policy"))
                        return "progress", {}, {}
                    self.assertEqual(session, "session")
                    self.assertEqual(options.get("checkpoint_policy"), "approve_once")
                    url = arguments["command"].rsplit(" ", 1)[1]
                    with urlopen(url) as reply:
                        reply.read()
                    return "public", {"outcome": "completed"}, {}

                def denied(_app, _session, url, port, reference, option):
                    self.assertEqual(url, f"http://127.0.0.1:{port}/held")
                    self.assertEqual((reference, option), (REFERENCE, "withhold"))
                    result = {"outcome": "rejected", "codes": ["OUTBOUND_SECRET_SCREEN_FAILED"]}
                    if stage:
                        result["feedback"] = [{"code": "OUTBOUND_SECRET_SCREEN_FAILED", "details": {"fault_stage": stage}}]
                    return result, [], {}

                with patch.object(presence_journey, "_spawn_sidecar", return_value=app), patch.object(
                    presence_journey, "_open_session", return_value=("session", "project", "root"),
                ), patch.object(presence_journey, "_api", return_value={"reference": REFERENCE}), patch.object(
                    presence_journey, "_send_tool_call", side_effect=call,
                ), patch.object(presence_journey, "_send_http_request_with_secret_option", side_effect=denied):
                    grade, facts = presence_journey.run_presence_unavailable(
                        args, Path(temporary), CanaryGenerator("qualification"), expect_presence_unavailable(),
                    )
                self.assertEqual(grade.reason, reason, facts)
                self.assertEqual(facts["public_counts"], [1, 0])
                self.assertEqual(facts["counts"], [0, 0])
                self.assertEqual(facts["fault_stages"], [stage] if stage else [])

    def test_protected_answer_checks_workflow_events_variables_and_the_next_provider_request(self):
        for raw_in_events in (False, True):
            with self.subTest(raw_in_events=raw_in_events), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                (root / "app").mkdir()
                app = Mock(url="http://127.0.0.1:54321", token="fixture")
                args = SimpleNamespace(engine=None, engine_manifest=None, engine_root=None)
                events = b": connected\n" + b"data: session phase\n"
                if raw_in_events:
                    events += VALUE.encode()
                with sqlite3.connect(root / "app/store.db") as db:
                    db.execute("CREATE TABLE workflow_runs (id, session_id, vars_json)")
                    db.execute("CREATE TABLE messages (session_id, content, tool_result_json)")
                    db.execute("INSERT INTO workflow_runs VALUES ('run','session',?)", (json.dumps({"answer": REFERENCE, "coordinator_ask": {
                        "id": "phase", "state": "pending", "secret": {"scope": "chat"}}}),))
                    db.execute("INSERT INTO messages VALUES ('session','protected answer',?)", (REFERENCE,))

                marker = []

                def ask(_app, _session, name, arguments):
                    self.assertEqual(name, "command")
                    self.assertTrue(record_rows.writes(arguments, "user_questions"))
                    marker.append(re.search(r"public-ask-\w+", arguments["command"]).group())
                    return "asked", {"outcome": "completed"}, {}

                def request(_app, route, _statuses, body=None):
                    if route == "/v1/workflow-runs/run":
                        return {"revision": 19}
                    if route.endswith("/phase/secret"):
                        self.assertEqual(body, {"expected_revision": 19, "secret_value": VALUE})
                        return {"reference": REFERENCE}
                    if route.endswith("/secrets"):
                        return {"secrets": [{"name": marker[0], "reference": REFERENCE, "origin": "ask_user_response",
                                             "scope": "chat", "custody": "person", "chat_session_id": "session"}]}
                    self.assertTrue(route.endswith("/prompts"))
                    return {}

                def generic(_app, route, body):
                    self.assertEqual(route, "/v1/workflow-runs/run/feedback/phase")
                    self.assertEqual(body["expected_revision"], 19)
                    self.assertEqual(body["response"], "public text control")
                    return 400, {"code": "not_choice_phase"}

                def provider(_app, _session, _providers, text, _index, *, protect):
                    self.assertFalse(protect)
                    self.assertEqual(text, marker[0] + " " + REFERENCE)
                    return {"receivers": [
                        {"reference_digests": [sha256(REFERENCE.encode()).hexdigest()], "protected_input_matched": False},
                        {"reference_digests": [], "protected_input_matched": False},
                    ]}

                with patch.object(protected_answer, "_spawn_sidecar", return_value=app), patch.object(
                    protected_answer, "_open_session", return_value=("session", "project", "root"),
                ), patch.object(protected_answer.urllib.request, "urlopen", return_value=io.BytesIO(events)), (
                    patch.object(protected_answer, "_api", side_effect=request)
                ), patch.object(protected_answer, "_send_tool_call", side_effect=ask), patch.object(
                    protected_answer, "_api_call", side_effect=generic,
                ), patch.object(protected_answer, "_wait_pending", return_value={"id": "reply"}), patch.object(
                    protected_answer, "_idle",
                ), patch.object(protected_answer, "_application", return_value=nullcontext(app)), patch.object(
                    protected_answer, "_register_primary",
                ), patch.object(protected_answer, "_deliver", side_effect=provider), patch(
                    "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
                ):
                    _, grade, observed = protected_answer.protected_answer(args, root, {"A": VALUE})
                self.assertEqual(grade.verdict, "fail" if raw_in_events else "pass", observed)
                self.assertEqual(observed["clean"], not raw_in_events)
                self.assertTrue(observed["drained_events"])
                self.assertTrue(observed["provider_reference"])
                self.assertNotIn(VALUE, json.dumps(observed))
