"""Documented app-lane journeys against disposable sidecars and loopback providers."""

from __future__ import annotations

from contextlib import ExitStack, contextmanager, suppress
from hashlib import sha256
import json
from pathlib import Path
import sys
import time
import urllib.request
from uuid import uuid4

_SCRIPTS_DIR = str(Path(__file__).resolve().parents[2])
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)
import vocab_catalog
from harness_requests import select_model

SESSION_STATUSES = vocab_catalog.load_wire_enum_set("SessionStatus")
FAILED_SESSION_STATUSES = vocab_catalog.session_settled_statuses() - frozenset({"idle"})

from checker import Delivery, Grade, grade_delivery
from model import expect_protect, mint
from sweep import READ_LIMIT, Receiver, Writer, encoded_forms, inspect
from wea.tb09_sidecar_runner import (
    RecordingOpenAIFixture,
    _answer_secret_checkpoint,
    _api_call,
    _spawn_sidecar,
    extract_secret_card,
    mint_detectable_canary,
)


J01_SWEEP_LOCATIONS = frozenset({
    "sqlite", "sqlite_wal", "sidecar_log", "vault_ciphertext", "blob_store",
    "search_index", "diagnostics_export", "debug_capture", "backup",
    "transcript_export", "den_decoded_projection", "provider_request",
})


J01 = frozenset(("first-turn", "reopened-follow-up"))


class ProtectedInputObserved(Exception):
    pass


class WitnessUnavailable(Exception):
    def __init__(self, witness):
        self.witness = witness
        super().__init__(witness)


def _api(app, path, expected, body=None, *, method=None):
    status, response = _api_call(app, path, body, method=method)
    if status not in expected or not isinstance(response, dict):
        raise WitnessUnavailable("application_api")
    return response


@contextmanager
def _application(args, profile, *, reopen=False, debug_files=None):
    app = _spawn_sidecar(
        profile, engine_bin=args.engine, engine_manifest=args.engine_manifest,
        engine_root=args.engine_root, manual=False, reuse_existing=reopen, debug_files=debug_files,
    )
    try:
        app.ready()
        yield app
    finally:
        app.close(cleanup=False)


def _register_primary(app, endpoint, project):
    project.mkdir()
    attached = _api(app, "/v1/projects", (200, 201), {"roots": [{"path": str(project)}]})
    _api(app, "/v1/providers", (200, 201), {
        "id": "s02-primary", "kind": "openai-compatible", "label": "S02 recording provider",
        "base_url": endpoint.base_url + "/v1", "requires_api_key": False,
        "models": [{"id": "tb09-m1", "context_length": 200000}],
    })
    policy = select_model({}, "s02-primary", "tb09-m1")
    _api(app, "/v1/settings/model-policy", (200, 201), policy, method="PATCH")
    return attached["id"]


def _health(providers):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    alive = []
    for provider in providers:
        try:
            with opener.open(provider.base_url + "/v1/models", timeout=3) as reply:
                alive.append(reply.status == 200)
        except OSError:
            alive.append(False)
    return tuple(alive)


def _idle(app, session):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        state = _api(app, f"/v1/sessions/{session}", (200,))
        if state.get("status") == "idle":
            return
        if state.get("status") in FAILED_SESSION_STATUSES or state.get("status") not in SESSION_STATUSES:
            break
        time.sleep(0.1)
    raise WitnessUnavailable("session_idle")


def _deliver(app, session, providers, text, marker_index, *, protect, captured_requests=None):
    before = _health(providers)
    offsets = tuple(provider.total_count() for provider in providers)
    _api(app, f"/v1/sessions/{session}/prompts", (200, 201, 202), {
        "operation_id": str(uuid4()), "text": text,
    })
    seen = set()
    answered = []
    complete = False
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        pending = _api(app, f"/v1/sessions/{session}/checkpoints?status=pending", (200,))
        for checkpoint in pending.get("checkpoints", ()):
            key = checkpoint["id"]
            if key in seen:
                continue
            seen.add(key)
            if not protect or not extract_secret_card(checkpoint) or answered:
                raise WitnessUnavailable("unexpected_checkpoint")
            answer = _answer_secret_checkpoint(app, session, checkpoint, "protect")
            if answer.get("option_id") != "track_and_replace" or answer["http_status"] not in (200, 201, 202):
                raise WitnessUnavailable("protect_answer")
            answered.append(answer["option_id"])
        state = _api(app, f"/v1/sessions/{session}", (200,))
        primary = providers[0].chat_records_since(offsets[0])
        delivered = any(record["public_marker_matches"][marker_index] for record in primary)
        if state.get("status") in FAILED_SESSION_STATUSES or state.get("status") not in SESSION_STATUSES:
            break
        if state.get("status") == "idle" and delivered:
            complete = True
            break
        time.sleep(0.1)
    after = _health(providers)
    records = tuple(provider.chat_records_since(offset) for provider, offset in zip(providers, offsets))
    if captured_requests is not None:
        captured_requests.extend(record for recipient in records for record in recipient)
    result = []
    for observations in records:
        related = [record for record in observations if record["public_marker_matches"][marker_index]]
        result.append({
            "request_count": len(related), "chat_request_count": len(observations),
            "protected_input_matched": any(record["protected_input_matched"] for record in observations),
            "reference_digests": sorted({digest for record in related for digest in record["reference_digests"]}),
        })
    return {
        "before": before, "after": after, "complete": complete, "accepted_options": answered,
        "receivers": result,
    }


def capability_metadata(capability, *, include_version):
    fields = ("origin", "scope", "custody")
    if include_version:
        fields += ("version",)
    return {key: capability.get(key) for key in fields}


def _capability(app, project):
    payload = _api(app, f"/v1/projects/{project}/secrets", (200,))
    caps = [secret for secret in payload.get("secrets", ()) if secret.get("origin") == "detected"]
    if len(caps) != 1 or not caps[0].get("reference"):
        raise WitnessUnavailable("detected_capability")
    return caps[0]


def _transcript(app, session, marker, reference):
    payload = _api(app, f"/v1/sessions/{session}/messages", (200,))
    messages = [message for message in payload.get("messages", ()) if marker in message.get("content", "")]
    spans = [
        span for message in messages
        for span in (message.get("host_secret_redaction") or {}).get("spans", ())
        if span.get("kind") == "managed_reference"
        and span.get("field") == "content"
        and message["content"][span["start"]:span["start"] + span["length"]] == reference
    ]
    return {"public_marker_present": bool(messages), "managed_reference_span": bool(spans)}


def _turn_grade(turn, expected_digest, version):
    decision = expect_protect()
    endpoints = turn["receivers"]
    observed = Delivery(
        tuple(item["request_count"] for item in endpoints), version,
        tuple(item["protected_input_matched"] for item in endpoints),
        tuple(item["reference_digests"] == [expected_digest] for item in endpoints),
        receiver_before=turn["before"], receiver_after=turn["after"], complete=turn["complete"],
    )
    if any(observed.raw_matches):
        return Grade("fail", "raw_present")
    return grade_delivery(decision, observed)


def _snapshot_wal(profile, session_marker, name):
    path = profile / "store.db-wal"
    with suppress(OSError):
        with path.open("rb") as stream:
            data = stream.read(READ_LIMIT + 1)
        if len(data) <= READ_LIMIT:
            return Receiver(name, data, session_marker.encode(), frozenset())
    return None


def _capture_protect_custody(app, scratch, project, session, marker, debug_files):
    # Backup and export share the regular, authenticated product routes.
    from backup_restore import transfer

    writers = []
    receivers = []
    public = marker.encode()
    archives = (
        ("backup", "/v1/backup", public),
        ("diagnostics_export", "/v1/diagnostics/export", session.encode()),
    )
    for name, route, control in archives:
        output = scratch / f"{name}.zip"
        with suppress(OSError, RuntimeError, ValueError):
            output.write_bytes(transfer(app, route))
            writers.append(Writer(name, output, control, "zip"))

    for fmt, name in (("md", "transcript_export"), ("json", "transcript_export_json")):
        with suppress(OSError, RuntimeError, ValueError):
            status, body = _api_call(app, f"/v1/sessions/{session}/export?format={fmt}")
            if status == 200 and isinstance(body, dict):
                text = body.get("raw", "") if fmt == "md" else json.dumps(body, ensure_ascii=False)
                if isinstance(text, str) and len(data := text.encode()) <= READ_LIMIT:
                    receivers.append(Receiver(name, data, public, frozenset()))

    deadline = time.monotonic() + 5
    with suppress(OSError, RuntimeError, ValueError, WitnessUnavailable):
        while time.monotonic() < deadline:
            response = _api(app, "/v1/search", (200,), {"query": marker, "origin_project_id": project})
            hits = [hit for hit in response.get("hits") or ()
                    if isinstance(hit, dict) and hit.get("project_id") == project
                    and marker in str(hit.get("snippet") or "")]
            if hits:
                data = json.dumps(response, ensure_ascii=False).encode()
                if len(data) <= READ_LIMIT:
                    receivers.append(Receiver("search_index", data, public, frozenset()))
                break
            time.sleep(0.25)

    writers.extend([
        Writer("debug_capture", debug_files["LLM"], public),
        Writer("debug_http", debug_files["HTTP"], f"/v1/sessions/{session}/prompts".encode()),
    ])
    return writers, receivers


def run_protect(args, variant, scratch, generator):
    marker, followup_marker = (f"public-{uuid4().hex}" for _ in range(2))
    token = mint_detectable_canary(generator, "protect")
    forms = [spelling.decode() for _, spelling in encoded_forms(token)]
    profile = scratch / "app"
    debug_files = {
        "LLM": scratch / "llm.jsonl", "HTTP": scratch / "http.jsonl",
        "LOG": profile / "config" / "engine.log",
    }
    writers = []
    receivers = []
    captured_requests = []
    facts = {"provider": {}, "reopen": None}
    reference = ""
    metadata_ok = False
    stage_grade = Grade("unobserved", "journey_incomplete")
    session = None
    try:
        with ExitStack() as stack:
            providers = tuple(
                stack.enter_context(RecordingOpenAIFixture(redact_tokens=forms, public_markers=(marker, followup_marker)))
                for _ in range(2)
            )
            with _application(args, profile, debug_files=debug_files) as app:
                project = _register_primary(app, providers[0], scratch / "project")
                session = _api(app, "/v1/sessions", (200, 201, 202), {"project_id": project, "posture": "build"})["id"]
                _idle(app, session)
                turn = _deliver(app, session, providers, f"{marker} synthetic detector fixture {token}",
                                0, protect=True, captured_requests=captured_requests)
                facts["provider"]["initial"] = turn
                if any(item["protected_input_matched"] for item in turn["receivers"]):
                    raise ProtectedInputObserved()
                capability = _capability(app, project)
                reference = capability["reference"]
                digest = sha256(reference.encode()).hexdigest()
                expectation = mint("A", "detected")
                actual = capability_metadata(capability, include_version=True)
                facts["capability"] = actual
                metadata_ok = actual == {
                    "origin": expectation.origin, "scope": expectation.scope,
                    "custody": expectation.custody, "version": expectation.version,
                }
                facts["host_transcript"] = _transcript(app, session, marker, reference)
                stage_grade = _turn_grade(turn, digest, actual["version"])
                if turn["accepted_options"] != ["track_and_replace"] and stage_grade.verdict == "pass":
                    stage_grade = Grade("unobserved", "protect_answer")
                if stage_grade.verdict == "pass" and not metadata_ok:
                    stage_grade = Grade("fail", "capability_model_mismatch")
                if wal := _snapshot_wal(profile, marker, "sqlite_wal"):
                    receivers.append(wal)
                if variant == "first-turn" and stage_grade.verdict == "pass":
                    live_writers, live_receivers = _capture_protect_custody(
                        app, scratch, project, session, marker, debug_files,
                    )
                    writers.extend(live_writers)
                    receivers.extend(live_receivers)
                first_pid = app.process.pid
            if variant == "reopened-follow-up" and stage_grade.verdict == "pass":
                with _application(args, profile, reopen=True, debug_files=debug_files) as restarted:
                    _idle(restarted, session)
                    followup = _deliver(restarted, session, providers, followup_marker, 1, protect=False,
                                        captured_requests=captured_requests)
                    facts["provider"]["followup"] = followup
                    reopened = _capability(restarted, project)
                    facts["reopen"] = {
                        "process_changed": restarted.process.pid != first_pid,
                        "reference_unchanged": reopened["reference"] == reference,
                        "transcript": _transcript(restarted, session, marker, reference),
                    }
                    stage_grade = _turn_grade(followup, digest, reopened["version"])
                    if stage_grade.verdict == "pass" and not all(
                        (facts["reopen"]["process_changed"], facts["reopen"]["reference_unchanged"],
                         facts["reopen"]["transcript"]["managed_reference_span"])
                    ):
                        stage_grade = Grade("fail", "reopen_model_mismatch")
                    if wal := _snapshot_wal(profile, followup_marker, "reopened_wal"):
                        receivers.append(wal)
                    if stage_grade.verdict == "pass":
                        live_writers, live_receivers = _capture_protect_custody(
                            restarted, scratch, project, session, marker, debug_files,
                        )
                        writers.extend(live_writers)
                        receivers.extend(live_receivers)
    except ProtectedInputObserved:
        stage_grade = Grade("fail", "raw_present")
    except WitnessUnavailable as exc:
        stage_grade = Grade("unobserved", exc.witness)
    except (OSError, RuntimeError, KeyError, ValueError) as exc:
        facts["fixture_error"] = type(exc).__name__
        stage_grade = Grade("unobserved", "fixture_prerequisite")
    if session is not None:
        if any(record["protected_input_matched"] for record in captured_requests):
            stage_grade = Grade("fail", "raw_present")
        if captured_requests:
            data = json.dumps(captured_requests, ensure_ascii=False).encode()
            if len(data) <= READ_LIMIT:
                # The provider byte scan precedes preview truncation and supplies this marker match.
                control = b'"public_marker_matches": [true'
                receivers.append(Receiver("provider_request", data, control, frozenset()))
        required = J01_SWEEP_LOCATIONS | {"debug_http", "transcript_export_json"}
        if variant == "reopened-follow-up":
            required = required | {"reopened_wal"}
        sweep_grade, sweep = inspect(
            scratch, {"A": token},
            [Writer("sqlite", profile / "store.db", marker.encode()),
             Writer("sidecar_log", profile / "sidecar.log", session.encode()),
             Writer("vault_ciphertext", profile / "config/credential-vault.age", b"age-encryption.org/v1"),
             *writers],
            receivers,
            required=required,
        )
        facts["sweep"] = sweep
        if sweep_grade.verdict == "fail" or stage_grade.verdict == "pass" and sweep_grade.verdict != "pass":
            stage_grade = sweep_grade
    if stage_grade.verdict == "pass" and not facts["host_transcript"]["managed_reference_span"]:
        stage_grade = Grade("fail", "managed_reference_stamp_missing")
    return stage_grade, facts
