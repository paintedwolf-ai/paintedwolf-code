"""Read WW03 process, refusal and restart evidence from sidecar receipts."""
from __future__ import annotations

from typing import Any

from command_results import parse_content_json
from wait_watch.driver import _extract_handle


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
