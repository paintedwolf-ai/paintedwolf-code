"""What became of the rows that one tool call wrote."""
import contextlib
import json
import pathlib
import sqlite3
from typing import Any


def _parts(db_path: pathlib.Path, call_id: str) -> list[tuple[list[dict[str, Any]], dict[str, Any]]]:
    """Each decided part of the call's commits: what it asked for and what was decided."""
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        rows = db.execute(
            "SELECT commit_requests, commit_outcome, end_requests, end_outcome FROM record_commits "
            "WHERE tool_call_id=? ORDER BY position", (call_id,),
        ).fetchall()
    return [(json.loads(asked or "[]"), json.loads(outcome))
            for row in rows for asked, outcome in (row[:2], row[2:]) if outcome]


def row_outcomes(db_path: pathlib.Path, call_id: str) -> list[dict[str, Any]]:
    """The stored decisions about the call's commits, in the order of their parts."""
    return [outcome for _, outcome in _parts(db_path, call_id)]


def refused_row(outcomes: list[dict[str, Any]]) -> dict[str, Any] | None:
    """The first refusal with a code: its relation, code and data."""
    return next((outcome["refused"] for outcome in outcomes if outcome.get("refused")), None)


def refused_writes(db_path: pathlib.Path, call_id: str) -> list[dict[str, Any]]:
    """Every refusal of the call with the text columns of the rows it was about; JSON columns are decoded."""
    refusals = []
    for asked, outcome in _parts(db_path, call_id):
        if outcome.get("refused"):
            refusals.append({**outcome["refused"], "rows": [
                {column: _decoded(value.get("s", "")) for column, value in (request.get("values") or {}).items()}
                for request in asked
            ]})
    return refusals


def _decoded(text: str) -> Any:
    if text[:1] not in ("[", "{"):
        return text
    try:
        return json.loads(text)
    except ValueError:
        return text
