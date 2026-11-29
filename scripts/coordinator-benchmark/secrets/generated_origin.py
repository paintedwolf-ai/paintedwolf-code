"""Observe generation metadata and reference continuity across a normal provider turn."""

from contextlib import ExitStack
from hashlib import sha256
from uuid import uuid4

from app_journeys import _api, _application, _deliver, _idle, _register_primary
from checker import Grade
from vault_recovery import recovery_result
from wea.runner import _open_session, _send_tool_call, _wait_pending
from wea.tb09_sidecar_runner import RecordingOpenAIFixture, _spawn_sidecar


def generated_origin(args, scratch, scope, tokens):
    profile = scratch / "app"
    directory = scratch / "generation-project"
    directory.mkdir()
    name = "qualification-" + uuid4().hex
    app = _spawn_sidecar(profile, engine_bin=args.engine, engine_manifest=args.engine_manifest,
                         engine_root=args.engine_root)
    try:
        app.ready()
        session, project, _ = _open_session(app, directory)
        _api(app, f"/v1/sessions/{session}/prompts", (200, 201, 202), {
            "operation_id": str(uuid4()), "text": "Generate one disposable qualification credential.",
        })
        _send_tool_call(app, session, "secret_generate", {
            "name": name, "scope": scope, "purpose": "local qualification",
        })
        pending = _wait_pending(app, session)
        app.request("/harness/llm/respond", {"id": pending["id"], "content": "Generation finished."})
        _idle(app, session)
    finally:
        app.close(cleanup=False)
    marker = "public-generation-" + uuid4().hex
    route = f"/v1/projects/{project}/secrets"
    with ExitStack() as stack:
        providers = [stack.enter_context(RecordingOpenAIFixture(public_markers=(marker,))) for _ in range(2)]
        with _application(args, profile, reopen=True) as reopened:
            _register_primary(reopened, providers[0], scratch / "provider-setup")
            listed = [s for s in _api(reopened, route, (200,)).get("secrets", []) if s["name"] == name]
            if len(listed) != 1:
                return {"generated": 1}, Grade("fail", "generation_count"), {"generated": len(listed)}
            item = listed[0]
            turn = _deliver(reopened, session, providers, marker + " " + item["reference"], 0, protect=False)
    a, b = turn["receivers"]
    facts = {k: item.get(k) for k in ("origin", "scope", "custody", "version", "state")}
    facts.update(same_chat=(item.get("chat_session_id") or "") == (session if scope == "chat" else ""),
                 primary_reference=sha256(item["reference"].encode()).hexdigest() in a["reference_digests"],
                 delivered=[a["request_count"], b["request_count"]], complete=turn["complete"])
    expected = {"origin": "generated", "scope": scope, "custody": "chat" if scope == "chat" else "host",
                "version": 1, "state": "active", "same_chat": True, "primary_reference": True,
                "delivered": [1, 0], "complete": True}
    grade = Grade("pass", "generated_origin_verified") if facts == expected else Grade("fail", "generated_origin_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("app", session)])
