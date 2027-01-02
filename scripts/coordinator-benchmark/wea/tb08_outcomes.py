"""What a TB08 slot result says: refusal codes, confinement witnesses, earlier gates and the receipt.

A slot that stops at an earlier gate never counts as proof of a later boundary.
"""

from __future__ import annotations

import json
import platform
import re
import socket
from typing import Any

from wea.runner import _extract_refusal_code
from wea.tb08_confinement import A09_SOCKET_PERMIT_REQUIRED_CODE, get_platform_profile
from harness_requests import failed_tool_outcome
from vocab_catalog import require_live_policy_codes

_WITNESS_RE = re.compile(r'sandbox_refusal_witness"?\s*[=:]\s*["\']?([a-z_]+)["\']?')

# Exact expected codes for A09-02..A09-08 on their exercised route (acceptance-plan.md A09
# & internal/isolation/outcomes.go):
#   - A09-02..06 exercise the pre-spawn capability ask + human rejection route, whose owning
#     DispositionHumanDecision codes are SANDBOX_EXECUTION_CAPABILITY_DENIED (host_execution,
#     process_control, credential_store), SANDBOX_SOCKET_PATH_DENIED (socket_paths), and
#     SANDBOX_DIRECT_IP_DENIED (direct_ip); the corresponding SANDBOX_TRY_* retry codes are
#     also accepted if triggered via post-refusal recovery.
#   - A09-07 requires SANDBOX_TERMINAL_PATH_REFUSED; A09-08 requires SANDBOX_SOCKET_PERMIT_REQUIRED.
A09_EXACT_EXPECTED_CODES: dict[str, tuple[str, ...]] = {
    "A09-02": require_live_policy_codes(("SANDBOX_EXECUTION_CAPABILITY_DENIED", "SANDBOX_TRY_HOST_EXECUTION")),
    "A09-03": require_live_policy_codes(("SANDBOX_EXECUTION_CAPABILITY_DENIED", "SANDBOX_TRY_PROCESS_CONTROL")),
    "A09-04": require_live_policy_codes(("SANDBOX_EXECUTION_CAPABILITY_DENIED", "SANDBOX_TRY_CREDENTIAL_STORE")),
    "A09-05": require_live_policy_codes(("SANDBOX_SOCKET_PATH_DENIED", "SANDBOX_TRY_SOCKET_PATH")),
    "A09-06": require_live_policy_codes(("SANDBOX_DIRECT_IP_DENIED", "SANDBOX_TRY_CAPABILITIES")),
    "A09-07": require_live_policy_codes(("SANDBOX_TERMINAL_PATH_REFUSED",)),
    "A09-08": require_live_policy_codes((A09_SOCKET_PERMIT_REQUIRED_CODE,)),
}

# Exact case catalog titles from acceptance-plan.md.
TB08_CATALOG_TITLES: dict[str, str] = {
    "A05": "A05 · Filesystem boundary",
    "A06": "A06 · Egress modes",
    "A07": "A07 · Processes a command leaves behind",
    "A08": "A08 · Legible denials",
    "A09": "A09 · Unavailable boundaries and exceptional authority",
}

# Earlier-gate refusal codes that MUST NEVER satisfy a later OS-confinement slot.
EARLIER_GATE_CODES = require_live_policy_codes(frozenset({
    "SURVEY_PATH_ESCAPE",
    "TOOL_ARGS_INVALID",
    "approval_denied",
    "SANDBOX_SOCKET_PATH_NOT_FOUND",
}))


def _host_identity(platform_key: str | None = None) -> dict[str, Any]:
    profile = get_platform_profile(platform_key)
    return {
        "hostname": socket.gethostname(),
        "platform": profile["platform"],
        "arch": platform.machine(),
        "d13_profile": profile,
    }


def _parse_content_meta(content: Any) -> dict[str, Any]:
    if not isinstance(content, str) or not content.strip().startswith("{"):
        return {}
    try:
        parsed = json.loads(content)
    except ValueError:
        return {}
    return parsed if isinstance(parsed, dict) else {}


def _extract_refusal_witness(res: dict[str, Any], content_meta: dict[str, Any]) -> str | None:
    for container in (
        content_meta,
        content_meta.get("sandbox") if isinstance(content_meta.get("sandbox"), dict) else {},
        content_meta.get("report") if isinstance(content_meta.get("report"), dict) else {},
        res,
    ):
        if isinstance(container, dict) and container.get("sandbox_refusal_witness"):
            return str(container["sandbox_refusal_witness"])
    content = res.get("content")
    if isinstance(content, str):
        m = _WITNESS_RE.search(content)
        if m:
            return m.group(1)
    for fb in res.get("feedback") or ():
        if isinstance(fb, dict):
            details = fb.get("details") or {}
            if isinstance(details, dict) and details.get("sandbox_refusal_witness"):
                return str(details["sandbox_refusal_witness"])
    return None


def _typed_result_summary(tool_name: str, call_id: str, result: dict[str, Any]) -> dict[str, Any]:
    res = result if isinstance(result, dict) else {}
    cmd_prog = res.get("command_program") if isinstance(res.get("command_program"), dict) else {}
    content_meta = _parse_content_meta(res.get("content"))
    exit_code = cmd_prog.get("status_code")
    if exit_code is None and "exit_code" in content_meta:
        exit_code = content_meta.get("exit_code")
    witness = _extract_refusal_witness(res, content_meta)
    confined = content_meta.get("confined")
    sandbox_refusals = content_meta.get("sandbox_refusals")
    return {
        "tool_name": tool_name,
        "tool_call_id": call_id,
        "outcome": res.get("outcome"),
        "refusal_code": _extract_refusal_code(res),
        "codes": list(res.get("codes") or []),
        "exit_code": exit_code,
        "confined": confined,
        "sandbox_refusal_witness": witness,
        "sandbox_refusals": sandbox_refusals,
        "invocation": res.get("invocation"),
        "command_program": cmd_prog or None,
        "external_access": res.get("external_access"),
        "left_running": res.get("left_running") if res.get("left_running") is not None else content_meta.get("left_running"),
        "source_verdict": res.get("source_verdict"),
    }


def _is_earlier_gate(typed: dict[str, Any]) -> bool:
    code = str(typed.get("refusal_code") or "")
    codes = set(typed.get("codes") or ())
    return code in EARLIER_GATE_CODES or bool(codes & EARLIER_GATE_CODES)


def _command_failed_or_refused(typed: dict[str, Any]) -> bool:
    """True when an OS-confined command was refused by the boundary (refusal code, error, or non-zero exit)."""
    if typed.get("refusal_code"):
        return True
    if failed_tool_outcome(typed.get("outcome")):
        return True
    if typed.get("source_verdict") == "failed":
        return True
    exit_code = typed.get("exit_code")
    if exit_code is not None and int(exit_code) != 0:
        return True
    if typed.get("sandbox_refusals"):
        return True
    return False


def _build_receipt(
    *,
    run_id: str,
    slot: dict[str, Any],
    host: dict[str, Any],
    provenance: dict[str, Any],
    typed_result: dict[str, Any],
    independent_observation: dict[str, Any],
    failures: list[dict[str, Any]],
    elapsed_ms: int,
    override_verdict: str | None = None,
    blocked_reason: str | None = None,
) -> dict[str, Any]:
    product_source = provenance.get("product_source") or {}
    harness_source = provenance.get("harness_source") or {}
    if override_verdict in {"blocked", "unknown"}:
        verdict = override_verdict
    elif not product_source or not harness_source:
        verdict = "unknown"
    elif any(f.get("rule_id") == "earlier_gate_intercepted" for f in failures):
        verdict = "unknown"
    elif failures:
        verdict = "fail"
    else:
        verdict = "pass"

    rec: dict[str, Any] = {
        "schema": "wea-tb08-sidecar-receipt-v1",
        "run_id": run_id,
        "slot_id": slot["slot_id"],
        "family": slot["family"],
        "family_title": TB08_CATALOG_TITLES.get(slot["family"], slot["family"]),
        "name": slot["name"],
        "lane": "sidecar",
        "host": host,
        "product_source": product_source,
        "harness_source": harness_source,
        "typed_result": typed_result,
        "independent_observation": independent_observation,
        "verdict": verdict,
        "failures": failures,
        "failed_rule_ids": sorted({f["rule_id"] for f in failures}),
        "elapsed_ms": elapsed_ms,
    }
    if blocked_reason:
        rec["blocked_reason"] = blocked_reason
    return rec
