"""Read WW04 watch outcomes and command handoffs from sidecar receipts."""
from __future__ import annotations

from typing import Any


# Successful wait outcomes for watch_match from lycaon/internal/await/outcome.go.


def _has_two_distinct_bg_jobs(bg_jobs: list[Any]) -> bool:
    handles = {
        str(j.get("handle") or "").strip()
        for j in bg_jobs
        if isinstance(j, dict) and str(j.get("handle") or "").strip()
    }
    return len(handles) >= 2
