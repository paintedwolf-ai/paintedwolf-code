"""Read WW04 watch outcomes and command handoffs from sidecar receipts."""
from __future__ import annotations

import json
import re
from typing import Any


def _is_helpful_watch_condition_rejection(outcome: str, payload_text: str) -> bool:
    if outcome != "rejected":
        return False
    if "WATCH_CONDITION_INVALID" in payload_text:
        return True
    lowered = payload_text.lower()
    return "TOOL_ARGS_INVALID" in payload_text and any(
        token in lowered for token in ("watch_match", "conditions", "kind")
    )


def _is_accepted_wait_result(outcome: str, parsed: dict[str, Any]) -> bool:
    return outcome == "completed" and parsed.get("status") in {"parked", "satisfied", "completed"}


def _messages_after_wait_release(
    messages: list[Any],
    *,
    wait_call_id: str,
    pre_release_count: int,
) -> list[Any]:
    if wait_call_id:
        last_wait_idx = -1
        for idx, msg in enumerate(messages):
            if not isinstance(msg, dict):
                continue
            if msg.get("tool_call_id") == wait_call_id:
                last_wait_idx = idx
                continue
            for tc in msg.get("tool_calls") or ():
                if isinstance(tc, dict) and tc.get("id") == wait_call_id:
                    last_wait_idx = idx
                    break
        if last_wait_idx >= 0:
            return messages[last_wait_idx + 1:]
    if pre_release_count > 0:
        return messages[pre_release_count:] if pre_release_count < len(messages) else []
    return list(messages)


# Successful wait outcomes for watch_match from lycaon/internal/await/outcome.go.
WATCH_MATCH_SUCCESS_OUTCOMES = frozenset({"satisfied", "matched", "completed"})
_WATCH_MATCH_WAIT_ENDED_RE = re.compile(r"^Wait ended: watch_match \(([a-z0-9_]+)\)$", re.MULTILINE)


def _message_text(msg: Any) -> str:
    if isinstance(msg, dict):
        content = msg.get("content")
        if isinstance(content, str):
            return content
        if isinstance(content, list):
            parts = [
                str(block.get("text") or "")
                for block in content
                if isinstance(block, dict) and isinstance(block.get("text"), str)
            ]
            if parts:
                return "\n".join(parts)
    return json.dumps(msg, default=str)


def _settled_watch_message(
    messages: list[Any],
    *,
    wait_call_id: str = "",
    pre_release_count: int = 0,
    watch_handle: str,
    cmd_handle: str,
) -> str:
    post_release = _messages_after_wait_release(
        messages,
        wait_call_id=wait_call_id,
        pre_release_count=pre_release_count,
    )
    if not post_release:
        return ""
    watch_pattern = (
        re.compile(rf"(?<![A-Za-z0-9_-]){re.escape(watch_handle)}(?![A-Za-z0-9_-])")
        if watch_handle
        else None
    )
    for msg in post_release:
        text = _message_text(msg)
        if not watch_pattern or not watch_pattern.search(text):
            continue
        match = _WATCH_MATCH_WAIT_ENDED_RE.search(text)
        if match and match.group(1) in WATCH_MATCH_SUCCESS_OUTCOMES:
            return text
    return ""


def _has_two_distinct_bg_jobs(bg_jobs: list[Any]) -> bool:
    handles = {
        str(j.get("handle") or "").strip()
        for j in bg_jobs
        if isinstance(j, dict) and str(j.get("handle") or "").strip()
    }
    return len(handles) >= 2
