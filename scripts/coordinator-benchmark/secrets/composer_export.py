"""Observe a protected composer selection at the provider and transcript export."""

from contextlib import ExitStack
from hashlib import sha256
import json
from uuid import uuid4

from app_journeys import _api, _application, _deliver, _idle, _register_primary
from checker import Grade
from sweep import Receiver, encoded_forms, inspect
from vault_recovery import screen_profile
from wea.tb09_sidecar_runner import RecordingOpenAIFixture, _api_call


def composer_export(args, scratch, tokens):
    marker = "public-composer-" + uuid4().hex
    forms = [spelling.decode() for _, spelling in encoded_forms(tokens["A"])]
    with ExitStack() as stack:
        providers = [stack.enter_context(RecordingOpenAIFixture(redact_tokens=forms, public_markers=(marker,)))
                     for _ in range(2)]
        with _application(args, scratch / "app") as app:
            project = _register_primary(app, providers[0], scratch / "project")
            session = _api(app, "/v1/sessions", (200, 201, 202), {"project_id": project, "posture": "build"})["id"]
            _idle(app, session)
            created = _api(app, f"/v1/sessions/{session}/composer-secrets", (201,), {
                "operation_id": str(uuid4()), "name": "composer selection", "purpose": "local qualification",
                "secret_value": tokens["A"],
            })
            reference = created["reference"]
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
            exports = []
            for fmt in ("md", "json"):
                status, body = _api_call(app, f"/v1/sessions/{session}/export?format={fmt}")
                data = b""
                if status == 200:
                    data = body["raw"].encode() if fmt == "md" else json.dumps(body, ensure_ascii=False).encode()
                exports.append(Receiver(fmt, data, marker.encode(), frozenset()))
        export_grade, export_sweep = inspect(scratch, tokens, [], exports, required={"md", "json"})
        profile_grade, profile_sweep = screen_profile(scratch, tokens, "app", session)
    expected = {"origin": "composer_marked", "custody": "person", "scope": "chat", "same_chat": True,
                "primary_received_reference": True, "receiver_counts": [1, 0],
                "no_raw_provider_match": True, "provider_complete": True}
    grade = Grade("pass", "composer_and_exports_verified") if facts == expected else Grade("fail", "composer_contract_mismatch")
    for result in (export_grade, profile_grade):
        if result.verdict == "fail" or (grade.verdict == "pass" and result.verdict != "pass"):
            grade = result
    facts.update(exports=export_sweep, profile=profile_sweep)
    return expected, grade, facts
