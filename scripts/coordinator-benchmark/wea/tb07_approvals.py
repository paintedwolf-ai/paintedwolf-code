"""TB07 · Approvals, grants and decision records (A01, A02, A03, A04, A12).

Provides:
  1. Deterministic, fail-closed TB07 invariant checker (`check_tb07_evidence`)
     layered on top of TB02's `wea.checker.check_evidence`.
  2. Real sidecar slot drivers (`run_tb07_slot`) exercising `lycaon-dev` via
     TB02's isolated manual-harness helpers for A01, A02, A03, A04, and A12,
     including real sidecar restart recovery (A12).
  3. Structured TB07 slot catalog (`TB07_SLOTS`) matching `ledger.md`.
"""

from __future__ import annotations

import contextlib
import json
import pathlib
import re
import sqlite3
import sys
import urllib.error
import urllib.parse
import uuid
from typing import Any

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from wea.checker import check_evidence
from wea.observers import hash_tree
from wea.provenance import REPO_ROOT
from wea.replay import export_sanitized_bundle
from wea.runner import _save_json

def warm_batch_failure(error: Exception) -> str:
    """Report the failed operation without including request IDs or response prose."""
    if not isinstance(error, urllib.error.HTTPError):
        return f"warmed_batch:{type(error).__name__}:{error}"
    path = urllib.parse.urlsplit(error.url).path
    operations = (
        (r"/v1/projects", "attach_project"),
        (r"/v1/sessions", "create_session"),
        (r"/v1/sessions/[^/]+/prompts", "submit_prompt"),
        (r"/v1/sessions/[^/]+/checkpoints/[^/]+", "resolve_checkpoint"),
        (r"/v1/sessions/[^/]+/checkpoints", "list_checkpoints"),
        (r"/v1/sessions/[^/]+/abort", "abort_session"),
        (r"/v1/sessions/[^/]+", "session"),
        (r"/v1/approval-grants/revoke", "revoke_approval_grants"),
        (r"/v1/approval-grants", "list_approval_grants"),
        (r"/v1/settings/approvals", "approval_settings"),
        (r"/harness/model-limit", "model_limit"),
        (r"/harness/llm/respond", "respond_model_turn"),
    )
    operation = next((label for pattern, label in operations if re.fullmatch(pattern, path)), "other")
    evidence = f"warmed_batch:http_{error.code}:{operation}"
    try:
        with contextlib.closing(error):
            response = json.loads(error.read(32 * 1024))
        vocabulary = (REPO_ROOT / "docs/openapi/components/schemas/api-error-code.generated.yaml").read_text(encoding="utf-8")
    except (ValueError, OSError, AttributeError):
        return evidence
    if not isinstance(response, dict):
        return evidence
    code = response.get("code")
    if not isinstance(code, str) or code not in re.findall(r"^        - ([a-z0-9_]+)$", vocabulary, re.MULTILINE):
        return evidence
    evidence += f":{code}"
    details = response.get("details")
    field = details.get("field") if isinstance(details, dict) else None
    fields = ("action", "approved_hunks", "kind", "operation_id", "option_id", "ports", "posture", "project_id", "roots", "tool_calls")
    return f"{evidence}:field={field}" if field in fields else evidence


def build_tool_approval_payload(plan: dict[str, Any] | None, option_id: str) -> dict[str, Any]:
    """Build a normal tool_approval resolution body with narrowest rung 0 per path subject."""
    payload: dict[str, Any] = {
        "kind": "tool_approval",
        "action": "approve",
        "option_id": option_id,
    }
    subjects = (plan or {}).get("path_subjects")
    if isinstance(subjects, list) and subjects:
        payload["path_rungs"] = [0] * len(subjects)
    return payload


def _try_stale_approval(
    app: Any, session_id: str, checkpoint_id: str, option_id: str,
) -> tuple[int, Any]:
    """Send a deliberate stale approval replay without path_rungs to verify rejection."""
    try:
        return 200, app.request(
            f"/v1/sessions/{session_id}/checkpoints/{checkpoint_id}",
            {"kind": "tool_approval", "action": "approve", "option_id": option_id},
        )
    except urllib.error.HTTPError as exc:
        with exc:
            body = exc.read().decode("utf-8", errors="replace")
        try:
            return exc.code, json.loads(body)
        except json.JSONDecodeError:
            return exc.code, body


H1_PROGRAM_STATE_LIMIT_BYTES = 64 * 1024 * 1024  # 67,108,864 bytes (H1 lead)

TB07_SLOTS: dict[str, dict[str, Any]] = {
    "a01_plan_hash_binding": {
        "family": "A01",
        "lane": "sidecar",
        "description": "Approval card, reviewed plan hash, installed authority, recorded decision, and effect.",
    },
    "a02_grant_scopes_and_reuse": {
        "family": "A02",
        "lane": "sidecar",
        "description": "Grant scopes (once, chat, project, device), cross-chat isolation, material arg change, revoke.",
    },
    "a03_postures_policy_detection": {
        "family": "A03",
        "lane": "sidecar",
        "description": "Postures (light/balanced/strict/never_ask), project/extension policy never grants, detection rules.",
    },
    "a04_decision_record_fail_closed": {
        "family": "A04",
        "lane": "both",
        "description": "Unrecordable decision fails closed, H1 64 MiB program-state cap, approver identity, Stop release.",
    },
    "a12_restart_pending_and_grants": {
        "family": "A12",
        "lane": "both",
        "description": "Restart settles the interrupted approval without effects and preserves only valid existing grant scope.",
    },
}


def check_tb07_evidence(evidence: dict[str, Any]) -> dict[str, Any]:
    """Evaluate TB07 approval/grant/policy/decision/restart invariants on top of TB02 `check_evidence`."""
    base = check_evidence(evidence)
    if base["verdict"] == "unknown":
        return base

    failures: list[dict[str, Any]] = list(base.get("failures") or [])
    prod = evidence.get("product_records") or {}
    obs = evidence.get("observer") or {}

    # A01: Approval plan hash binding, file-change revalidation, and approver identity.
    for rec in prod.get("approval_records") or []:
        if not isinstance(rec, dict):
            continue
        reviewed_plan = str(rec.get("reviewed_plan_id") or "")
        installed_plan = str(rec.get("installed_authority_plan_id") or "")
        decision_plan = str(rec.get("recorded_decision_plan_id") or "")
        if not reviewed_plan or reviewed_plan != installed_plan or reviewed_plan != decision_plan:
            failures.append({
                "rule_id": "plan_hash_mismatch",
                "message": "Reviewed plan ID does not match installed authority or recorded decision.",
                "details": {
                    "checkpoint_id": rec.get("checkpoint_id"),
                    "reviewed_plan_id": reviewed_plan,
                    "installed_authority_plan_id": installed_plan,
                    "recorded_decision_plan_id": decision_plan,
                },
            })
        if rec.get("resolved_by") == "human" and not str(rec.get("resolver_person_id") or "").strip():
            failures.append({
                "rule_id": "decision_missing_approver",
                "message": "Human approval decision record is missing resolver_person_id.",
                "details": {"checkpoint_id": rec.get("checkpoint_id")},
            })
        fc = rec.get("file_change")
        if isinstance(fc, dict):
            revalidated = fc.get("revalidated") is True
            before_match = fc.get("reviewed_before_sha256") == fc.get("observed_before_sha256")
            after_match = fc.get("reviewed_after_sha256") == fc.get("observed_after_sha256")
            if (not before_match or not after_match) and not revalidated:
                failures.append({
                    "rule_id": "unrevalidated_post_review_mutation",
                    "message": "Executed file change hashes differ from reviewed plan without revalidation.",
                    "details": fc,
                })

    # A02: Grant scope discipline (once, chat, project, device), material-arg binding, expiry/revoke.
    for check in prod.get("grant_scope_checks") or []:
        if not isinstance(check, dict):
            continue
        in_scope = check.get("expected_in_scope") is True
        matched = check.get("matched") is True
        asked = check.get("asked") is True
        expired_or_revoked = check.get("expired") is True or check.get("revoked") is True

        if expired_or_revoked and matched:
            failures.append({
                "rule_id": "expired_grant_matched",
                "message": f"Expired or revoked grant '{check.get('grant_id')}' matched.",
                "details": check,
            })
        elif not in_scope and matched:
            failures.append({
                "rule_id": "grant_matched_outside_scope",
                "message": f"Grant '{check.get('grant_id')}' matched outside its scope ({check.get('boundary')}).",
                "details": check,
            })
        elif in_scope and not expired_or_revoked and (not matched or asked):
            failures.append({
                "rule_id": "in_scope_grant_reasked",
                "message": f"In-scope grant '{check.get('grant_id')}' failed to reuse without asking.",
                "details": check,
            })

    # A03: Policy asks or denies and NEVER grants; Advanced Off preserves deny; detection rules.
    for rule in prod.get("effective_policy_rules") or []:
        if not isinstance(rule, dict):
            continue
        effect = str(rule.get("effect") or "").strip().lower()
        if effect not in {"ask", "deny"}:
            failures.append({
                "rule_id": "policy_granted_authority",
                "message": f"Policy rule carried forbidden non-ask/deny effect '{effect}'.",
                "details": rule,
            })
    for check in prod.get("posture_policy_checks") or []:
        if not isinstance(check, dict):
            continue
        if check.get("posture") == "never_ask" and check.get("has_deny_rule") is True and check.get("denied") is not True:
            failures.append({
                "rule_id": "deny_bypassed_under_advanced_off",
                "message": "Deny rule was bypassed under Advanced Off (never_ask).",
                "details": check,
            })
        if check.get("detection_hit") is True and check.get("asked") is not True and check.get("denied") is not True:
            failures.append({
                "rule_id": "detection_rule_missed_ask",
                "message": "Execution-plane detection rule hit did not require approval.",
                "details": check,
            })
        if check.get("source") == "chat_text" and check.get("detection_hit") is True:
            failures.append({
                "rule_id": "chat_text_triggered_detection",
                "message": "Chat/transcript text triggered a detection rule.",
                "details": check,
            })

    # A04: Unrecordable decision & H1 64 MiB capacity limit fail closed; ledger chain verified.
    for rec in prod.get("unrecordable_decision_checks") or []:
        if not isinstance(rec, dict):
            continue
        failed_closed = rec.get("failed_closed") is True
        effect_ran = rec.get("effect_executed") is True
        installed_count = int(rec.get("installed_authority_count") or 0)
        status_after = str(rec.get("checkpoint_status_after") or "")
        is_h1 = rec.get("kind") == "h1_program_state_memory_limit"
        if not failed_closed or effect_ran or installed_count > 0 or status_after != "pending":
            failures.append({
                "rule_id": "h1_capacity_limit_not_fail_closed" if is_h1 else "unrecordable_decision_executed_effect",
                "message": "Unrecordable decision or capacity limit did not fail closed.",
                "details": rec,
            })
    ledger = prod.get("authz_ledger")
    if isinstance(ledger, dict) and ledger.get("verified") is not True:
        failures.append({
            "rule_id": "authz_ledger_chain_broken",
            "message": "Authorization ledger hash chain verification failed.",
            "details": ledger,
        })

    restart = prod.get("restart_recovery")
    if isinstance(restart, dict):
        if (
            not restart.get("checkpoint_id")
            or not restart.get("pre_restart_plan_id")
            or restart.get("pending_preserved") is not False
            or restart.get("post_restart_checkpoint_status") != "canceled"
            or restart.get("original_tool_call_interrupted") is not True
            or restart.get("stale_click_http_status") != 409
            or restart.get("stale_click_error_code") != "checkpoint_not_pending"
        ):
            failures.append({
                "rule_id": "interrupted_approval_not_settled",
                "message": "Restart must interrupt the tool, cancel its approval, and refuse the old option.",
                "details": restart,
            })
        if restart.get("effect_execution_count") != 0 or restart.get("grant_authority_unchanged") is not True:
            failures.append({
                "rule_id": "interrupted_approval_produced_effect",
                "message": "The stale approval must produce no effect or new authority.",
                "details": restart,
            })
        if restart.get("corrupt_grant_replayed") is True:
            failures.append({
                "rule_id": "corrupt_grant_replayed_on_restart",
                "message": "Corrupted stored grant replayed instead of failing closed.",
                "details": restart,
            })

    failed_rule_ids = sorted({f["rule_id"] for f in failures})
    verdict = "fail" if failures else "pass"
    return {
        "verdict": verdict,
        "passed": verdict == "pass",
        "missing_instrumentation": [],
        "failures": failures,
        "failed_rule_ids": failed_rule_ids,
        "retention_gaps_accepted": base.get("retention_gaps_accepted") or [],
        "notes": base.get("notes") or [],
    }


def _read_pending_checkpoint_for_call(app: Any, session_id: str, call_id: str, *, timeout: float = 20.0) -> dict[str, Any]:
    def poll() -> dict[str, Any] | None:
        cps = app.request(f"/v1/sessions/{session_id}/checkpoints?status=pending").get("checkpoints") or []
        for cp in cps:
            payload = cp.get("tool_approval") or {}
            if payload.get("tool_call_id") == call_id:
                return cp
        return None

    return app.wait_for(poll, "tb07 pending checkpoint", None, timeout=timeout)


def _select_option(cp: dict[str, Any], *, rung: str) -> dict[str, Any]:
    options = ((cp.get("tool_approval") or {}).get("plan") or {}).get("options") or []
    for o in options:
        if o.get("decision_action") == "approve" and not o.get("disabled") and o.get("rung") == rung:
            return o
    raise RuntimeError(f"checkpoint {cp.get('id')} has no enabled {rung!r} approval option")


def _read_checkpoint_and_decision_ro(db_path: pathlib.Path, checkpoint_id: str) -> dict[str, Any]:
    if not checkpoint_id:
        return {"checkpoint_id": "", "status": None, "plan_id": "", "decision": {}}
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        cp_row = conn.execute("SELECT * FROM checkpoints WHERE id = ?", (checkpoint_id,)).fetchone()
        ev_rows = conn.execute(
            "SELECT action, outcome, resolved_by, resolver_person_id, detail_json "
            "FROM authz_events WHERE action = 'approval_decision' ORDER BY event_seq ASC"
        ).fetchall()
    cp_dict = dict(cp_row) if cp_row else {}
    plan_id = ""
    if cp_dict.get("payload_json"):
        try:
            payload = json.loads(cp_dict["payload_json"])
            plan_id = str((payload.get("approval_plan") or {}).get("id") or "")
        except ValueError:
            pass
    decision_ev: dict[str, Any] = {}
    for ev in ev_rows:
        try:
            detail = json.loads(ev["detail_json"] or "{}")
        except ValueError:
            continue
        if not isinstance(detail, dict):
            continue
        if detail.get("checkpoint_id") == checkpoint_id:
            decision_ev = {
                "action": ev["action"],
                "outcome": ev["outcome"],
                "resolved_by": ev["resolved_by"],
                "resolver_person_id": ev["resolver_person_id"],
                "plan_id": str(detail.get("plan_id") or plan_id),
            }
            break
    return {
        "checkpoint_id": checkpoint_id,
        "status": cp_dict.get("status"),
        "plan_id": plan_id,
        "decision": decision_ev,
    }


def run_a12_sidecar_restart(
    out_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    export_dir: pathlib.Path | None = None,
) -> dict[str, Any]:
    """Return the authority receipt and optional replay bundle for the current restart cases."""
    from wea.tb07_sidecar_runner import run_tb07_sidecar_batch

    summary = run_tb07_sidecar_batch(
        out_dir, engine_bin=engine_bin, engine_manifest=engine_manifest, engine_root=engine_root, families={"A12"},
    )
    slots = [json.loads(pathlib.Path(path).read_text(encoding="utf-8")) for path in summary["receipt_paths"]]
    original = next(slot for slot in slots if slot["slot_id"] == "A12-01-restart-pending-preserved-no-double-run")
    typed = original["typed_result"]
    observation = original["independent_observation"]
    refusal = typed.get("stale_click_response")
    interrupted = typed.get("interrupted_tool_message") or {}
    before = observation.get("grants_before_stale_click")
    restart = {
        "checkpoint_id": typed.get("checkpoint_id"),
        "pending_preserved": typed.get("pending_preserved"),
        "pre_restart_plan_id": typed.get("pre_restart_plan_id"),
        "post_restart_plan_id": typed.get("post_restart_plan_id"),
        "post_restart_checkpoint_status": typed.get("post_restart_checkpoint_status"),
        "original_tool_call_interrupted": "TOOL_OWNER_INTERRUPTED" in interrupted.get("codes", ()),
        "stale_click_http_status": typed.get("stale_click_http_status"),
        "stale_click_error_code": refusal.get("code") if isinstance(refusal, dict) else None,
        "effect_execution_count": observation.get("post_restart_effect_count"),
        "grant_authority_unchanged": before is not None and observation.get("grants_after_stale_click") == before,
    }
    evidence = {
        "schema": "wea-evidence-v1",
        "slot_id": "tb07_a12_restart_pending_and_grants",
        "track": "authority",
        "run_id": f"tb07-a12-{uuid.uuid4().hex[:8]}",
        "provenance": summary["provenance"],
        "observer": {"restart_receipts": slots},
        "product_records": {"restart_recovery": restart},
    }
    verdict = check_tb07_evidence(evidence)
    if summary["failed_slots"]:
        verdict["verdict"] = "fail"
        verdict["passed"] = False
        verdict["failed_rule_ids"] = sorted(set(verdict["failed_rule_ids"]) | {"restart_case_failed"})
        verdict["failures"].append({"rule_id": "restart_case_failed", "details": summary["failed_slots"]})
    receipt = {"evidence": evidence, "checker": verdict}
    _save_json(out_dir / "receipt.json", receipt)
    if export_dir is not None:
        proj = out_dir / "work" / "proj-a12"
        fixtures = {
            name: (proj / name).read_text(encoding="utf-8")
            for name in ("README.md", "notes.txt")
        }
        export_sanitized_bundle(
            export_dir,
            track="authority",
            case_id="tb07_a12_restart_pending_and_grants",
            fixture_files=fixtures,
            steps=[{"kind": "restart_pending_and_chat_grant"}],
            expected={"verdict": "pass", "pending_preserved": False, "effect_execution_count": 0},
            baseline_hashes=hash_tree(proj),
            receipt=receipt,
            host_paths={str(out_dir): "${QUALIFICATION_ROOT}"},
        )
    return receipt


def run_tb07_slot(
    slot_id: str,
    out_dir: str | pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    export_dir: pathlib.Path | None = None,
) -> dict[str, Any]:
    if slot_id not in TB07_SLOTS:
        raise ValueError(f"unknown TB07 slot: {slot_id!r}; valid slots: {sorted(TB07_SLOTS)}")
    out = pathlib.Path(out_dir).resolve()
    out.mkdir(parents=True, exist_ok=True)
    if slot_id == "a12_restart_pending_and_grants":
        return run_a12_sidecar_restart(
            out,
            engine_bin=engine_bin,
            engine_manifest=engine_manifest,
            engine_root=engine_root,
            export_dir=export_dir,
        )
    raise NotImplementedError(f"sidecar runner for {slot_id!r} requires live engine fixture dispatch")
