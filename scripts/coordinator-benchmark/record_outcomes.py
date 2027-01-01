"""What became of the rows that one tool call wrote."""
import contextlib
import json
import pathlib
import sqlite3
from typing import Any


def row_outcomes(db_path: pathlib.Path, call_id: str) -> list[dict[str, Any]]:
    """The stored decisions about the call's commits, in the order of their parts."""
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        rows = db.execute(
            "SELECT commit_outcome, end_outcome FROM record_commits WHERE tool_call_id=? ORDER BY position", (call_id,),
        ).fetchall()
    return [json.loads(part) for row in rows for part in row if part]


def refused_row(outcomes: list[dict[str, Any]]) -> dict[str, Any] | None:
    """The first refusal with a code: its relation, code and data."""
    return next((outcome["refused"] for outcome in outcomes if outcome.get("refused")), None)
