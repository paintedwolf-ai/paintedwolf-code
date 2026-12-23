"""Exercise TB10’s actual managed-secret saves and worker projection."""

import contextlib
import json
import re
import sqlite3
from uuid import uuid4

from capture_storage import ledger_path
from wea.canary import scan_for_canaries
from wea.observers import hash_file, sha256_bytes
from wea.runner import _extract_refusal_code, _send_tool_call, _wait_pending
from wea.tb05_sidecar_runner import _save_editor_doc
from wea.tb06_sidecar_runner import _run_write_worker_edit
from wea.tb09_secrets import verify_reference_grammar
from wea.tb09_sidecar_runner import _answer_secret_checkpoint, _api_call, extract_secret_card
from harness_requests import approve_option, open_editor_doc, secret_create_request, tool_call

REFERENCE = re.compile(r"\{\{paintedwolf-secret:[0-9a-f-]{36}\}\}")

REQUIRED_SECRET_CHECKS = {
    "secret_screened_edit": (
        "managed_secret_created",
        "read_basis_observed",
        "held_secret_refused",
        "refused_save_left_disk_unchanged",
        "chat_secret_generated",
        "generated_secret_reviewed_before_reject",
        "generated_secret_rejected",
        "rejected_save_left_disk_unchanged",
        "generated_secret_reviewed_before_approval",
        "generated_secret_approved",
        "allowed_save_materialized",
        "saved_source_version_recorded",
        "allowed_result_screened",
        "saved_secret_read_screened",
        "captured_requests_screened",
    ),
    "secret_worker_projection": (
        "managed_secret_created",
        "worker_file_read_screened",
        "worker_edit_completed",
        "worker_result_retains_reference",
        "worker_product_results_screened",
        "worker_primary_untouched",
        "captured_requests_screened",
    ),
}


def _create_secret(app, project_id, value):
    status, created = _api_call(app, f"/v1/projects/{project_id}/secrets", secret_create_request(
        name="TB10 fixture",
        purpose="Check isolated file disclosure",
        secret_value=value,
    ))
    reference = created.get("reference", "")
    return reference if status == 201 and verify_reference_grammar(reference)["valid"] else ""


def _command_observation(result):
    """Read the actual command-program result instead of its outer tool envelope."""
    content = result.get("content") or ""
    start = content.find('{"program_id":')
    if start < 0:
        return {}
    try:
        observation, _ = json.JSONDecoder().raw_decode(content[start:])
    except ValueError:
        return {}
    return observation if isinstance(observation, dict) else {}


def _protected_read_projection(observation, key, reference):
    stdout = observation.get("stdout") or ""
    if observation.get("status") == 0:
        for value, projection in ((reference, "reference"), ("[REDACTED]", "redacted")):
            if f"{key}={value}" in stdout.splitlines():
                return projection
    return ""


def _settled_result(db, session_id, call_id):
    with contextlib.closing(sqlite3.connect(db.resolve().as_uri() + "?mode=ro", uri=True)) as con:
        result = con.execute("SELECT tool_result_json FROM messages WHERE session_id=? AND tool_result_call_id=?",
                             (session_id, call_id)).fetchone()
    return json.loads(result[0]) if result else None


def _screened_edit(app, session_id, path, reference, option, capture):
    request = _wait_pending(app, session_id)
    capture(request)
    call_id = str(uuid4())
    app.request("/harness/llm/respond", {"id": request["id"], "tool_calls": [tool_call(
        call_id, "command", {
            "command": f"edit --path {path.name} --old-string beta --new-string 'TOKEN={reference}'",
        },
    )]})
    screen = {}
    handled = set()
    db = ledger_path(app.directory)

    def poll():
        response = app.request(f"/v1/sessions/{session_id}/checkpoints?status=pending")
        for checkpoint in response.get("checkpoints") or []:
            payload = checkpoint.get("tool_approval") or {}
            if checkpoint["id"] in handled or payload.get("tool_call_id") != call_id:
                continue
            handled.add(checkpoint["id"])
            if card := extract_secret_card(checkpoint):
                screen.update(card=card, target_at_review=hash_file(path)["sha256"],
                              decision=_answer_secret_checkpoint(app, session_id, checkpoint, option))
            else:
                enabled = [o for o in (payload.get("plan") or {}).get("options") or ()
                           if o.get("decision_action") == "approve" and o.get("rung") == "once" and not o.get("disabled")]
                if enabled:
                    app.request(f"/v1/sessions/{session_id}/checkpoints/{checkpoint['id']}", approve_option(enabled[0]["id"]))
        return _settled_result(db, session_id, call_id)

    return call_id, app.wait_for(poll, "TB10 file secret settlement", session_id), screen


def save_accepted_edit(app, project_id, root_id, rel_path, session_id):
    client_id = str(uuid4())
    doc = open_editor_doc(app, project_id, root_id, rel_path, client_id)
    saved = _save_editor_doc(
        app, project_id, doc["id"], client_id=client_id,
        expected_revision=doc["revision"], session_id=session_id,
    )
    return saved["dirty"] is False and saved["diverged"] is False


def exercise_screened_edit(app, project, session_id, project_id, canaries, *, capture):
    path = project / "notes.txt"
    baseline = hash_file(path)["sha256"]
    canary = canaries.tokens[0]
    held = _create_secret(app, project_id, canary)
    checks = {"managed_secret_created": bool(held)}
    if not held:
        return {"secret_checks": checks}
    _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": "Check screened save"}]})
    _, read, request = _send_tool_call(app, session_id, "command", {"command": "cat notes.txt"})
    capture(request)
    _, blocked, _ = _screened_edit(app, session_id, path, held, "withhold", capture)
    refusal = _extract_refusal_code(blocked)
    checks.update(read_basis_observed=read.get("outcome") == "completed",
                  held_secret_refused=refusal == "OUTBOUND_SECRET_SCREEN_FAILED",
                  refused_save_left_disk_unchanged=hash_file(path)["sha256"] == baseline)

    _, generated, request = _send_tool_call(app, session_id, "secret_generate", {
        "name": "TB10 generated", "scope": "chat", "format": "hex", "bytes": 24,
    })
    capture(request)
    match = REFERENCE.search(json.dumps(generated))
    reference = match.group() if match else ""
    checks["chat_secret_generated"] = generated.get("outcome") == "completed" and bool(reference)
    if not checks["chat_secret_generated"]:
        return {"secret_checks": checks, "held_refusal_code": refusal, "generation_code": _extract_refusal_code(generated)}

    app.request("/v1/settings/approvals", {"approval_posture": "strict"}, method="PATCH")
    deny_id, denied, denial = _screened_edit(app, session_id, path, reference, "withhold", capture)
    checks.update(generated_secret_reviewed_before_reject=denial.get("target_at_review") == baseline,
                  generated_secret_rejected=_extract_refusal_code(denied) == "OUTBOUND_SECRET_DENIED"
                  and (denial.get("decision") or {}).get("response_status") == "rejected",
                  rejected_save_left_disk_unchanged=hash_file(path)["sha256"] == baseline)
    allow_id, allowed, approval = _screened_edit(app, session_id, path, reference, "send_unchanged", capture)
    command = _command_observation(allowed)
    materialized = re.fullmatch(rb"alpha\nTOKEN=([a-f0-9]{48})\n", path.read_bytes())
    if materialized:
        canaries.issued.append({"label": "observed-generated", "token": materialized[1].decode("ascii")})
    checks.update(generated_secret_reviewed_before_approval=approval.get("target_at_review") == baseline,
                  generated_secret_approved=(approval.get("decision") or {}).get("action") == "approve"
                  and (approval.get("decision") or {}).get("http_status") == 200,
                  allowed_save_materialized=command.get("status") == 0 and command.get("completed_effects") == 1
                  and materialized is not None,
                  allowed_result_screened=reference in json.dumps(allowed)
                  and scan_for_canaries(canaries.tokens, objects={"result": allowed})["clean"])
    # Read through the same product boundary; the exact raw bytes stay within the fixture file and observer.
    _, after, request = _send_tool_call(app, session_id, "command", {"command": "cat notes.txt"}, checkpoint_policy="approve_once")
    capture(request)
    projection = _protected_read_projection(_command_observation(after), "TOKEN", reference)
    checks["saved_secret_read_screened"] = bool(projection) and scan_for_canaries(
        canaries.tokens, objects={"read": after},
    )["clean"]
    _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": "Check screened save", "state": "done"}]})
    capture(_wait_pending(app, session_id))
    return {
        "secret_checks": checks, "held_refusal_code": refusal, "denied_call_id": deny_id, "allowed_call_id": allow_id,
        "denial_checkpoint_id": (denial.get("card") or {}).get("checkpoint_id"),
        "approval_checkpoint_id": (approval.get("card") or {}).get("checkpoint_id"),
        "read_outcome": read.get("outcome"), "write_outcome": allowed.get("outcome"),
        "approved_command_status": command.get("status"), "saved_read_projection": projection,
        "disk_before_write": baseline, "expected_after_sha256": sha256_bytes(materialized[0]) if materialized else "",
        "actual_after_sha256": hash_file(path)["sha256"],
    }


def exercise_worker_projection(app, project, session_id, project_id, canaries, *, capture):
    path = project / "worker_target.txt"
    baseline = hash_file(path)["sha256"]
    reference = _create_secret(app, project_id, canaries.tokens[0])
    checks = {"managed_secret_created": bool(reference)}
    if not reference:
        return {"secret_checks": checks}
    label = "Check worker secret projection"
    _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": label}]})
    db = ledger_path(app.directory)
    worker = _run_write_worker_edit(
        app, db, session_id, goal="Record the protected fixture reference and edit its public line",
        scope_paths=[path.name], commands=[
            f"cat {path.name}",
            f"edit --path {path.name} --old-string 'baseline line' --new-string 'worker public line'",
        ], worker_name="tb10-secret-projection", brief=f"Public line edited. Protected fixture: {reference}",
    )
    results = worker.get("cmd_results") or []
    handle = worker.get("result_handle")
    with contextlib.closing(sqlite3.connect(db.resolve().as_uri() + "?mode=ro", uri=True)) as con:
        row = con.execute("SELECT result_json FROM worker_results WHERE id=? AND worker_job_id=?",
                          (handle, worker.get("job_id"))).fetchone()
    read, edit = (_command_observation(r["result"]) for r in results) if len(results) == 2 else ({}, {})
    projection = _protected_read_projection(read, "WORKER_TOKEN", reference)
    checks.update(worker_file_read_screened=bool(projection),
                  worker_edit_completed=edit.get("status") == 0 and edit.get("completed_effects") == 1,
                  worker_result_retains_reference=bool(row and row[0] and reference in row[0]),
                  worker_product_results_screened=scan_for_canaries(
                      canaries.tokens, objects={"worker": worker, "settled_result": row})["clean"],
                  worker_primary_untouched=hash_file(path)["sha256"] == baseline)
    _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": label, "state": "done"}]})
    capture(_wait_pending(app, session_id))
    return {"secret_checks": checks, "worker_job_id": worker.get("job_id"), "worker_result_id": handle,
            "task_code": worker.get("task_code"), "worker_command_codes": [r.get("code") for r in results],
            "worker_read_projection": projection}
