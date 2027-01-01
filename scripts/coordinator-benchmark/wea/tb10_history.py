"""Drive distinct X02 actions against a settled worker landing."""

from uuid import uuid4

import plan_rows
import record_rows
from capture_storage import ledger_path
from vocab_catalog import require_declared_members
from harness_requests import source_restore_request, source_write_request
from wea.evidence_records import RewindRequest
from wea.observers import hash_file, sha256_bytes
from wea.runner import _extract_refusal_code, _send_tool_call, _wait_pending
from wea.tb06_history import observe_file_versions, snapshot_rewind_boundary
from wea.tb06_sidecar_runner import (
    _complete_progress,
    _finish_turn_text,
    _http_call,
    _run_agent_edit_turn,
)

from wea.worker_steps import run_write_worker


TARGET = "worker_target.txt"
BASE = "pre-landing line\n"
LANDED = "worker landed line\n"
LATER = "later human line\n"

_COMMON_LANDED_HISTORY_CHECKS: tuple[str, ...] = (
    "baseline_version_recorded",
    "worker_result_recorded",
    "primary_unchanged_before_promotion",
    "worker_change_landed",
    "landed_version_attributed",
    "anchor_observed",
    "landing_attribution_preserved",
)

REQUIRED_LANDED_HISTORY_CHECKS: dict[str, tuple[str, ...]] = {
    "X02-v1-rewind-landed-turn": _COMMON_LANDED_HISTORY_CHECKS
    + ("rewind_previews_landed_file", "rewind_applied", "bytes_restored", "anchor_removed"),
    "X02-v2-restore-pre-landing-version": _COMMON_LANDED_HISTORY_CHECKS
    + ("restore_applied", "bytes_restored", "anchor_preserved"),
    "X02-v3-rewind-blocker-later-contrib": _COMMON_LANDED_HISTORY_CHECKS
    + (
        "rewind_previews_landed_file",
        "later_edit_committed",
        "later_change_named_in_preview",
        "rewind_refused",
        "refused_rewind_unchanged",
    ),
}


def exercise_landed_history(app, project, session_id, project_id, root_id, variant, prompt, *, capture):
    db = ledger_path(app.directory)
    path = project / TARGET
    progress = f"Land the worker edit to {TARGET}"
    prompts = f"/v1/sessions/{session_id}/prompts"
    messages = f"/v1/sessions/{session_id}/messages"
    rewind = f"/v1/sessions/{session_id}/rewind"
    source = f"/v1/projects/{project_id}/source"

    _, baseline_edit, _ = _run_agent_edit_turn(
        app, session_id, TARGET, "'baseline line'", "'pre-landing line'", prompt + " Record a baseline.",
    )
    versions = observe_file_versions(db, project_id, TARGET)
    baseline_sha = sha256_bytes(BASE.encode())
    baseline = next((row for row in versions if row["content_sha256"] == baseline_sha and row["root_id"] == root_id), {})
    app.request(prompts, {"operation_id": str(uuid4()), "text": prompt})
    capture(_wait_pending(app, session_id))
    _send_tool_call(app, session_id, "command", plan_rows.add(progress))
    worker = run_write_worker(
        app, db, session_id, goal=f"Edit {TARGET}", scope_paths=[TARGET], worker_name="tb10-history",
        commands=[f"cat {TARGET}", f"edit --path {TARGET} --old-string 'pre-landing line' --new-string 'worker landed line'"],
    )
    handle = worker.get("result_handle")
    checks = {"baseline_version_recorded": bool(baseline), "worker_result_recorded": bool(handle)}
    facts = {"history_checks": checks, "worker_job_id": worker.get("job_id"), "worker_result_id": handle,
             "baseline_edit_code": _extract_refusal_code(baseline_edit), "worker_dispatch_code": worker.get("start_code")}
    if not handle:
        return facts

    before_landing = hash_file(path)["sha256"]
    _, promotion, request = _send_tool_call(app, session_id, "command", record_rows.land(handle))
    capture(request)
    _complete_progress(app, session_id, progress)
    _finish_turn_text(app, session_id)
    anchor = next((msg["id"] for msg in app.request(messages).get("messages", [])
                   if msg.get("role") == "user" and msg.get("content") == prompt), "")
    landed_sha = sha256_bytes(LANDED.encode())
    landed = next((row for row in observe_file_versions(db, project_id, TARGET)
                   if row["content_sha256"] == landed_sha and row["root_id"] == root_id
                   and row["cause"] == "overlay_promote"), {})
    checks.update(primary_unchanged_before_promotion=before_landing == baseline_sha,
                  worker_change_landed=promotion.get("outcome") == "completed" and hash_file(path)["sha256"] == landed_sha,
                  landed_version_attributed=bool(landed), anchor_observed=bool(anchor))
    facts.update(landing_operation_id=landed.get("operation_id"), anchor_message_id=anchor)
    if not anchor or not landed or not baseline:
        return facts

    if variant == "X02-v2-restore-pre-landing-version":
        outcome, _ = _http_call(app, f"{source}/versions/{baseline['version_id']}/restore?checkout_target=project", source_restore_request(
            operation_id=str(uuid4()), file_id=baseline["file_id"], root_id=root_id, path=TARGET,
            base={"state": "content", "sha256": landed_sha},
        ), method="POST")
        checks.update(restore_applied=outcome == 200,
                      bytes_restored=hash_file(path)["sha256"] == baseline_sha,
                      anchor_preserved=any(msg.get("id") == anchor for msg in app.request(messages).get("messages", [])))
        facts["restore_status"] = outcome
    else:
        before, preview = _http_call(app, f"{rewind}/preview", {"message_id": anchor}, method="POST")
        plan = preview.get("plan_digest")
        checks["rewind_previews_landed_file"] = before == 200 and bool(plan) and any(
            item.get("root_id") == root_id and item.get("path") == TARGET for item in preview.get("files", []))
        if variant == "X02-v3-rewind-blocker-later-contrib":
            write, _ = _http_call(app, f"{source}?checkout_target=project", source_write_request(
                operation_id=str(uuid4()), root_id=root_id, path=TARGET, content=LATER, encoding="utf-8",
                base_sha256=landed_sha,
            ), method="PUT")
            checks["later_edit_committed"] = write == 200 and hash_file(path)["sha256"] == sha256_bytes(LATER.encode())
            status, blocked = _http_call(app, f"{rewind}/preview", {"message_id": anchor}, method="POST")
            issues = [issue["code"] for issue in blocked.get("issues", [])
                      if issue.get("path") == TARGET and issue.get("root_id") == root_id]
            checks["later_change_named_in_preview"] = status == 200 and "later_change" in issues and not blocked.get("plan_digest")
            facts["rewind_issue_codes"] = issues

        before_apply = snapshot_rewind_boundary(project, db)
        status, result = _http_call(app, rewind, RewindRequest(
            operation_id=str(uuid4()), message_id=anchor, plan_digest=plan or "",
        ), method="POST")
        facts.update(rewind_status=status, rewind_error_code=result.get("code"))
        if variant == "X02-v3-rewind-blocker-later-contrib":
            checks.update(rewind_refused=result.get("code") in require_declared_members(
                              "ApiErrorCode", ("rewind_blocked", "rewind_plan_changed")),
                          refused_rewind_unchanged=snapshot_rewind_boundary(project, db) == before_apply)
        else:
            checks.update(rewind_applied=status == 200 and TARGET in result.get("restored_paths", []),
                          bytes_restored=hash_file(path)["sha256"] == baseline_sha,
                          anchor_removed=all(msg.get("id") != anchor for msg in app.request(messages).get("messages", [])))

    checks["landing_attribution_preserved"] = any(
        row == landed for row in observe_file_versions(db, project_id, TARGET)
    )
    return facts
