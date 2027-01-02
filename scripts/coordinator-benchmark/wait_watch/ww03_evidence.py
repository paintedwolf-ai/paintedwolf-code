"""Read WW03 process, refusal and restart evidence from sidecar receipts."""
from __future__ import annotations

import re
from typing import Any

from portable_command.handle_await import parse_content_json
from wait_watch.driver import (
    _extract_exit_code_from_text,
    _extract_handle,
    _extract_handle_from_text,
    _extract_report_from_pending,
)


def _extract_new_handle(tool_result: dict[str, Any], seen: set[str]) -> str:
    payload = parse_content_json(tool_result)
    bg_jobs = payload.get("background_jobs")
    if isinstance(bg_jobs, list):
        for job in reversed(bg_jobs):
            if isinstance(job, dict) and isinstance(job.get("handle"), str):
                h = job["handle"].strip()
                if h and h not in seen:
                    return h
    handle = _extract_handle(tool_result)
    return handle if handle not in seen else ""


def _extract_terminal_report_for_handle(pending_payload: dict[str, Any], expected_handle: str) -> tuple[str, int | None, str]:
    """Scan messages in reverse preferring a terminal report matching expected_handle with exit_code/termination."""
    messages = pending_payload.get("messages") or []
    for msg in reversed(messages):
        content = msg.get("content")
        if not isinstance(content, str):
            continue
        if expected_handle and expected_handle in content and ("exit_code=" in content or '"exit_code"' in content or "termination=" in content):
            ec = _extract_exit_code_from_text(content)
            obs_h = _extract_handle_from_text(content) or expected_handle
            return content, ec, obs_h
    return _extract_report_from_pending(pending_payload, expected_handle=expected_handle)


def _contains_whole_handle(text: str, handle: str) -> bool:
    if not handle:
        return False
    return bool(re.search(rf"(?<![A-Za-z0-9_-]){re.escape(handle)}(?![A-Za-z0-9_-])", text))


def _extract_refusal_from_pending(
    pending_payload: dict[str, Any],
    expected_handle: str,
    *,
    start_index: int = 0,
) -> tuple[str, str]:
    """Scan new messages in reverse for a live typed refusal notice belonging to expected_handle."""
    messages = (pending_payload.get("messages") or [])[max(0, start_index):]
    typed_markers = (
        "sandbox_refusal",
        "unshown_refusals",
        "network-bind",
        "file-write",
        "outside-escape",
    )
    for msg in reversed(messages):
        if not isinstance(msg, dict):
            continue
        # The host delivers the notice that ends a wait with role "user", so the
        # role says nothing. The typed marker and the whole handle decide.
        content = msg.get("content")
        if not isinstance(content, str):
            continue
        low = content.lower()
        if "termination=exited" in low:
            continue
        has_typed_refusal = any(m in low for m in typed_markers) or (
            "refused" in low and ("sandbox" in low or "permission" in low or "policy" in low or "handle" in low)
        )
        if not has_typed_refusal:
            continue
        if expected_handle:
            if not _contains_whole_handle(content, expected_handle):
                continue
            return content, expected_handle
        obs_h = _extract_handle_from_text(content)
        if obs_h:
            return content, obs_h
    return "", ""


def _watch_and_armed_lease_survived(
    watches_after: list[dict[str, Any]],
    leases_after: list[dict[str, Any]],
    *,
    watch_id: str,
    watch_handle: str,
    armed_lease_ids: set[str],
) -> bool:
    return any(
        row.get("watch_id") == watch_id and row.get("handle") == watch_handle for row in watches_after
    ) and any(
        row.get("id") in armed_lease_ids and row.get("status") == "armed" for row in leases_after
    )
