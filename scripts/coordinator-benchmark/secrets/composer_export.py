"""Observe a protected composer selection at the provider and transcript export."""

from contextlib import ExitStack
from hashlib import sha256
import json
import os
import sqlite3
import time
from unittest.mock import patch
from uuid import uuid4

from app_journeys import _api, _application, _deliver, _idle, _register_primary
from checker import Grade
from capture_exports import CaptureWitness
from sweep import Receiver, Writer, encoded_forms, inspect
from vault_recovery import screen_profile
from wea.tb09_sidecar_runner import RecordingOpenAIFixture, _api_call
from harness_requests import secret_create_request


def transcript_insert(profile, scratch, tokens, session, marker):
    database = profile / "store.db"
    with sqlite3.connect(database.as_uri() + "?mode=ro", uri=True) as store:
        rows = store.execute("SELECT content, content_parts_json FROM messages WHERE session_id=? AND role='user'",
                             (session,)).fetchall()
    row = Receiver("inserted_message", json.dumps(rows, ensure_ascii=False).encode(), marker.encode(), frozenset())
    wal = Writer("live_wal", profile / "store.db-wal", marker.encode())
    return inspect(scratch, tokens, [wal], [row], required={wal.name, row.name})


def scan_export(app, scratch, tokens, project, marker, reference):
    scan_id = str(uuid4())
    finding = {"rule_id": "qualification.public-note", "level": "info", "message": marker + " " + reference,
               "locations": [{"uri": "public-note.txt", "start_line": 1}],
               "tool": {"name": "qualification", "driver_id": "qualification"}}
    database = (scratch / "app" / "store.db").as_uri() + "?mode=rw"
    root = str((scratch / "project").resolve())
    summary = json.dumps({"id": scan_id, "canonical_path": root, "status": "complete"})
    with sqlite3.connect(database, uri=True) as store:
        store.execute("PRAGMA foreign_keys=ON")
        store.execute("""INSERT INTO security_assessments (id, canonical_path, source_snapshot_id,
            required_scanners_json, target_kind, trigger, is_complete, created_at)
            VALUES (?, ?, ?, '["qualification"]', 'full', 'manual', 1, CURRENT_TIMESTAMP)""", (scan_id, root, scan_id))
        store.execute("""INSERT INTO code_scans
            (id, canonical_path, categories_json, status, created_at, completed_at, reuse_key, ingest_json)
            VALUES (?, ?, '["sast"]', 'complete', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, ?, ?)""",
                      (scan_id, root, scan_id, json.dumps({"findings": [finding]})))
        store.execute("""INSERT INTO scan_run_facts (scan_id, assessment_id, target_kind, execution_manifest_json,
            execution_fingerprint, fingerprint_scheme) VALUES (?, ?, 'full', '{}', ?, 'qualification')""",
                      (scan_id, scan_id, scan_id))
        store.execute("INSERT INTO scan_summaries (scan_id, summary_json, list_json) VALUES (?, ?, ?)",
                      (scan_id, summary, summary))
    report = _api(app, f"/v1/projects/{project}/scans/{scan_id}/sarif", (200,))
    messages = [result["message"]["text"] for run in report.get("runs", [])
                for result in run.get("results", []) if result.get("ruleId") == finding["rule_id"]]
    valid = report.get("version") == "2.1.0" and messages == [finding["message"]]
    body = json.dumps(report, ensure_ascii=False).encode() if valid else b""
    return inspect(scratch, tokens, [], [Receiver("sarif", body, marker.encode(), frozenset())], required={"sarif"})


def search_projection(app, scratch, tokens, project, marker, variant):
    query = {"query": marker, "origin_project_id": project}
    deadline = time.monotonic() + 15
    matched = []
    while time.monotonic() < deadline:
        reply = _api(app, "/v1/search", (200,), query)
        matched = [hit for hit in reply.get("hits", [])
                   if hit.get("project_id") == project and marker in hit.get("snippet", "")]
        if matched:
            break
        time.sleep(0.25)
    data = json.dumps(matched, ensure_ascii=False).encode() if matched else b""
    observations = [Receiver("index_hit", data, marker.encode(), frozenset())]
    if variant == "search-export":
        status, document = _api_call(app, "/v1/search/export", dict(query, format="jsonl"))
        data = b""
        if status == 200:
            records = document.get("raw", "") if isinstance(document, dict) else ""
            data = (records if records else json.dumps(document, ensure_ascii=False)).encode()
        observations.append(Receiver("export", data, marker.encode(), frozenset()))
    return inspect(scratch, tokens, [], observations, required={r.name for r in observations})


def composer_export(args, scratch, tokens):
    marker = "publiccomposer" + uuid4().hex
    forms = [spelling.decode() for _, spelling in encoded_forms(tokens["A"])]
    variant = args.slot.split("/")[1]
    capture = CaptureWitness(scratch, variant, marker)
    collection = scratch / "training"
    with ExitStack() as stack:
        if variant == "training-capture":
            collection.mkdir(mode=0o700)
            stack.enter_context(patch.dict(os.environ, {
                "PW_TRAINING_CAPTURE_DIR": str(collection), "PW_TRAINING_EPOCH": "qualification",
                "PW_TRAINING_STUDENTS": json.dumps([{"provider": "s02-primary", "model": "tb09-m1"}]),
            }))
        providers = [stack.enter_context(RecordingOpenAIFixture(redact_tokens=forms, public_markers=(marker,)))
                     for _ in range(2)]
        with _application(args, scratch / "app", debug_files=capture.files) as app:
            project = _register_primary(app, providers[0], scratch / "project")
            session = _api(app, "/v1/sessions", (200, 201, 202), {"project_id": project, "posture": "build"})["id"]
            _idle(app, session)
            created = _api(app, f"/v1/sessions/{session}/composer-secrets", (201,), secret_create_request(
                name="composer selection",
                purpose="local qualification",
                secret_value=tokens["A"],
            ))
            reference = created["reference"]
            capture.subscribe(stack, app, project)
            turn = _deliver(app, session, providers, marker + " " + reference, 0, protect=False)
            run = turn["receivers"]
            facts = {
                "origin": created.get("origin"), "custody": created.get("custody"), "scope": created.get("scope"),
                "same_chat": created.get("chat_session_id") == session,
                "primary_received_reference": sha256(reference.encode()).hexdigest() in run[0]["reference_digests"],
                "receiver_counts": [r["request_count"] for r in run],
                "no_raw_provider_match": not any(r["protected_input_matched"] for r in run),
                "provider_complete": bool(turn["complete"] and all(turn["before"]) and all(turn["after"])),
            }
            additional = capture.observe(app, project, session, reference, tokens)
            if variant == "transcript-insert":
                additional = transcript_insert(scratch / "app", scratch, tokens, session, marker)
            if variant in ("index", "search-export"):
                additional = search_projection(app, scratch, tokens, project, marker, variant)
            if variant == "sarif-export":
                additional = scan_export(app, scratch, tokens, project, marker, reference)
            exports = []
            for fmt in ("md", "json"):
                status, body = _api_call(app, f"/v1/sessions/{session}/export?format={fmt}")
                data = b""
                if status == 200:
                    data = body["raw"].encode() if fmt == "md" else json.dumps(body, ensure_ascii=False).encode()
                exports.append(Receiver(fmt, data, marker.encode(), frozenset()))
        if variant == "training-capture":
            documents = [json.loads(path.read_text()) for path in collection.glob("*.json")]
            data = json.dumps(documents, ensure_ascii=False).encode()
            records = Receiver("training_records", data, marker.encode(), frozenset())
            additional = inspect(scratch, tokens, [], [records], required={records.name})
        export_grade, export_sweep = inspect(scratch, tokens, [], exports, required={"md", "json"})
        profile_grade, profile_sweep = screen_profile(scratch, tokens, "app", session)
    expected = {"origin": "composer_marked", "custody": "person", "scope": "chat", "same_chat": True,
                "primary_received_reference": True, "receiver_counts": [1, 0],
                "no_raw_provider_match": True, "provider_complete": True}
    grade = Grade("pass", "composer_and_exports_verified") if facts == expected else Grade("fail", "composer_contract_mismatch")
    grades = [export_grade, profile_grade]
    if additional is not None:
        grades.append(additional[0])
        facts[variant] = additional[1]
    for result in grades:
        if result.verdict == "fail" or (grade.verdict == "pass" and result.verdict != "pass"):
            grade = result
    facts.update(exports=export_sweep, profile=profile_sweep)
    return expected, grade, facts
