"""Typed wire helpers for portable-Python installed qualification scripts."""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

_BENCH_DIR = str(Path(__file__).resolve().parents[2] / "coordinator-benchmark")
if _BENCH_DIR not in sys.path:
    sys.path.insert(0, _BENCH_DIR)
import vocab_catalog

SESSION_PREPARING_CODE = next(
    iter(vocab_catalog.require_declared_members("ApiErrorCode", ("session_preparing",)))
)
SESSION_ACTIVE_STATUSES = vocab_catalog.session_active_statuses()
SESSION_SETTLED_STATUSES = vocab_catalog.session_settled_statuses()
CHECKPOINT_PENDING_STATUSES = vocab_catalog.checkpoint_pending_statuses()

_HANDLE_PREFIX_RE = re.compile(r"^\[[^\]]+\]\s*")


class ApiRequestError(RuntimeError):
    """HTTP error from the Painted Wolf Code API carrying its typed ``code`` field."""

    def __init__(self, method: str, path: str, status_code: int, body: str) -> None:
        super().__init__(f"{method} {path} -> HTTP {status_code}: {body}")
        self.status_code = status_code
        self.body = body
        self.error_code = parse_api_error_code(body)


def parse_api_error_code(body: str) -> str:
    try:
        parsed = json.loads(body)
    except ValueError:
        return ""
    if isinstance(parsed, dict):
        code = parsed.get("code")
        if isinstance(code, str):
            return code
        err = parsed.get("error")
        if isinstance(err, dict) and isinstance(err.get("code"), str):
            return err["code"]
    return ""


def parse_python_tool_result(text: str) -> dict:
    """Parse the structured JSON object emitted by the portable-Python tool."""
    stripped = text.strip()
    if not stripped:
        raise ValueError("empty tool result")
    candidate = _HANDLE_PREFIX_RE.sub("", stripped, count=1).strip()
    try:
        parsed = json.loads(candidate)
        if isinstance(parsed, dict):
            return parsed
    except ValueError:
        pass
    decoder = json.JSONDecoder()
    for line in stripped.splitlines():
        s = line.strip()
        if not s:
            continue
        try:
            obj, end = decoder.raw_decode(s)
        except ValueError:
            continue
        if isinstance(obj, dict) and end == len(s) and "execution_id" in obj:
            return obj
    raise ValueError("tool result did not contain a structured execution payload")
