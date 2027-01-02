"""Read retained findings and tool results across grounding sidecars."""
from __future__ import annotations

import contextlib
import json
import pathlib
import sqlite3
from typing import Any, Mapping

from harness_requests import TOOL_MESSAGE_COLUMNS, TOOL_RESULT_OUTCOMES
from command_results import statement_refusal
from record_outcomes import refused_row, row_outcomes


def query_stored_findings(db_path: pathlib.Path, session_id: str) -> list[dict[str, Any]]:
    if not db_path.is_file():
        return []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        if "findings" not in tables:
            return []
        rows = conn.execute(
            "SELECT id, session_id, agent, summary, ref, body FROM findings WHERE session_id = ? ORDER BY id",
            (session_id,),
        ).fetchall()
        return [dict(r) for r in rows]


def _json_value(raw: str) -> Any:
    try:
        return json.loads(raw)
    except (TypeError, ValueError):
        return None


def _receipt(result: Mapping[str, Any], tool_name: str) -> dict[str, Any] | None:
    codes = result.get("codes", [])
    feedback = result.get("feedback", [])
    outcome = result.get("outcome")
    if not isinstance(codes, list) or not isinstance(feedback, list) or not isinstance(outcome, str) or outcome not in TOOL_RESULT_OUTCOMES:
        return None
    if any(not isinstance(item, dict) for item in feedback):
        return None
    codes = codes + [item.get("code") for item in feedback]
    if any(not isinstance(code, str) or not code or code != code.strip() for code in codes):
        return None
    return {
        "tool_call_id": result["tool_call_id"], "tool_name": tool_name,
        "outcome": outcome, "codes": sorted(set(codes)),
    }


def query_tool_results(
    db_path: pathlib.Path, session_id: str, tool_name: str, call_id: str, *additional_ids: str,
) -> list[dict[str, Any]]:
    """Match caller-supplied outbound IDs, in issue order, to unique tool settlements."""
    requested = (call_id, *additional_ids)
    if not db_path.is_file() or not all(requested) or len(set(requested)) != len(requested):
        return []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        cols = {r[1]: r[2] for r in conn.execute("PRAGMA table_info(messages)")}
        if not TOOL_MESSAGE_COLUMNS.items() <= cols.items():
            return []
        calls = "tool_calls_json" if "tool_calls_json" in cols else "NULL"
        order = "ord, id" if "ord" in cols else "rowid"
        rows = conn.execute(
            f"SELECT id, role, {calls}, tool_result_json FROM messages WHERE session_id = ? ORDER BY {order}",
            (session_id,),
        )
        assistant_rows = set()
        issuers = {}
        receipts = {}
        for row_id, role, calls_raw, result_raw in rows:
            if role == "assistant":
                assistant_rows.add(row_id)
            if role == "assistant" and calls_raw:
                batch = _json_value(calls_raw)
                if not isinstance(batch, list):
                    continue
                for call in batch:
                    if not isinstance(call, dict) or call.get("id") not in requested:
                        continue
                    cid = call["id"]
                    if cid in issuers or cid in receipts or call.get("name") != tool_name:
                        return []
                    issuers[cid] = row_id
            if role != "tool" or not result_raw:
                continue
            result = _json_value(result_raw)
            if not isinstance(result, dict) or result.get("tool_call_id") not in requested:
                continue
            cid = result["tool_call_id"]
            # A reused assistant row can lose its original batch. Named results retain tool identity.
            if cid in receipts or result.get("tool", tool_name if cid in issuers else None) != tool_name:
                return []
            if "assistant_message_id" in result:
                origin = result["assistant_message_id"]
                if not isinstance(origin, str) or origin not in assistant_rows or issuers.get(cid, origin) != origin:
                    return []
            receipt = _receipt(result, tool_name)
            if receipt is None:
                return []
            receipts[cid] = receipt
    return [receipts[cid] for cid in requested] if len(receipts) == len(requested) else []


def query_row_results(
    db_path: pathlib.Path, session_id: str, call_id: str, *additional_ids: str,
) -> list[dict[str, Any]]:
    """The results of commands that wrote rows: a command with a refused row counts as rejected, with the row's code."""
    receipts = query_tool_results(db_path, session_id, "command", call_id, *additional_ids)
    for receipt in receipts:
        receipt["rows"] = row_outcomes(db_path, receipt["tool_call_id"])
        code = statement_refusal(receipt) or (refused_row(receipt["rows"]) or {}).get("code")
        if code:
            receipt.update(outcome="rejected", codes=sorted({*receipt["codes"], code}))
    return receipts
