"""Answer a protected workflow request in a disposable chat."""

from contextlib import ExitStack, closing
from hashlib import sha256
import json
import sqlite3
import threading
import urllib.request
from uuid import uuid4

import record_rows

from app_journeys import capability_metadata, _api, _application, _deliver, _idle, _register_primary
from checker import Grade
from sweep import encoded_forms
from vault_recovery import recovery_result
from wea.runner import _open_session, _send_tool_call, _wait_pending
from wea.tb09_sidecar_runner import RecordingOpenAIFixture, _api_call, _spawn_sidecar


def _open_question(store, session):
    """The run, the question and the declared scope of the secret that the chat asks for."""
    with closing(sqlite3.connect(store.as_uri() + "?mode=ro", uri=True)) as db:
        (run, ask), = db.execute("SELECT id, json_extract(vars_json, '$.coordinator_ask') FROM workflow_runs "
                                 "WHERE session_id=? AND json_extract(vars_json, '$.coordinator_ask.state')='pending'", (session,))
    ask = json.loads(ask)
    return run, ask["id"], (ask.get("secret") or {}).get("scope")


def protected_answer(args, scratch, tokens):
    directory = scratch / "project"
    directory.mkdir()
    marker = "public-ask-" + uuid4().hex
    forms = [v for _, v in encoded_forms(tokens["A"])]
    app = _spawn_sidecar(scratch / "app", engine_bin=args.engine, engine_manifest=args.engine_manifest,
                         engine_root=args.engine_root)
    events = bytearray()
    complete = threading.Event()
    try:
        app.ready()
        session, project, _ = _open_session(app, directory)
        request = urllib.request.Request(app.url + "/v1/events?project_id=" + project,
                                         headers={"Authorization": "Bearer " + app.token})
        with urllib.request.urlopen(request, timeout=45) as stream:
            if stream.readline().strip() != b": connected":
                raise ValueError("event subscription unavailable")

            def observe():
                for line in stream:
                    if len(events) + len(line) > 8 * 1024 * 1024:
                        return
                    events.extend(line)
                    if complete.is_set():
                        return

            reader = threading.Thread(target=observe, daemon=True)
            reader.start()
            _api(app, f"/v1/sessions/{session}/prompts", (200, 201, 202), {
                "operation_id": str(uuid4()), "text": "Ask for a disposable qualification value.",
            })
            _send_tool_call(app, session, "command", record_rows.ask_secret(marker, marker, "local qualification"))
            run, phase, declared_scope = _open_question(scratch / "app/store.db", session)
            route = f"/v1/workflow-runs/{run}/feedback/{phase}"
            revision = _api(app, f"/v1/workflow-runs/{run}", (200,))["revision"]
            status, refusal = _api_call(app, route, {"expected_revision": revision, "response": "public text control"})
            answered = _api(app, route + "/secret", (200,), {"expected_revision": revision, "secret_value": tokens["A"]})
            pending_turn = _wait_pending(app, session)
            app.request("/harness/llm/respond", {"id": pending_turn["id"], "content": "Answer received."})
            _idle(app, session)
            complete.set()
            app.process.terminate()
            app.process.wait(timeout=15)
            reader.join(timeout=5)
    finally:
        app.close(cleanup=False)
    with sqlite3.connect((scratch / "app/store.db").as_uri() + "?mode=ro", uri=True) as store:
        variables = store.execute("SELECT vars_json FROM workflow_runs WHERE id=?", (run,)).fetchone()[0]
        messages = store.execute("SELECT content,tool_result_json FROM messages WHERE session_id=?", (session,)).fetchall()
    with ExitStack() as stack:
        providers = [stack.enter_context(RecordingOpenAIFixture(
            public_markers=(marker,), redact_tokens=[v.decode() for v in forms])) for _ in range(2)]
        with _application(args, scratch / "app", reopen=True) as reopened:
            _register_primary(reopened, providers[0], scratch / "provider")
            items = _api(reopened, f"/v1/projects/{project}/secrets", (200,))["secrets"]
            item, = (i for i in items if i["name"] == marker)
            ref = item["reference"]
            turn = _deliver(reopened, session, providers, marker + " " + ref, 0, protect=False)
    actual = capability_metadata(item, include_version=False)
    message_bytes = json.dumps(messages, ensure_ascii=False).encode()
    facts = dict(actual, generic_refused=status >= 400 and refusal.get("code") == "not_choice_phase",
                 declared_scope=declared_scope == "chat", same_chat=item.get("chat_session_id") == session,
                 projected_variables=ref in variables, projected_messages=ref.encode() in message_bytes,
                 drained_events=not reader.is_alive() and session.encode() in events and phase.encode() in events,
                 clean=not any(v in data for v in forms for data in
                               [message_bytes, variables.encode(), bytes(events), json.dumps(answered).encode()]),
                 provider_reference=sha256(ref.encode()).hexdigest() in turn["receivers"][0]["reference_digests"],
                 provider_clean=all(not r["protected_input_matched"] for r in turn["receivers"]))
    expected = dict.fromkeys(facts, True)
    expected.update(origin="ask_user_response", scope="chat", custody="person")
    grade = Grade("pass", "protected_answer_verified") if facts == expected else Grade("fail", "protected_answer_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("app", session)])
