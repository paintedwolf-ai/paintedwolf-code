"""Inspect the completed command's durable invocation in a sealed Nix rehearsal."""
import re

from ..profile_observer import _database, identifier
from ..records import CaseFailed


def command_receipt(app, project_id: str, session_id: str, call_id: str) -> dict:
    if not isinstance(call_id, str) or not re.fullmatch(r"[A-Za-z0-9_.:-]{1,128}", call_id):
        raise CaseFailed("Nix command result has no bounded tool call ID")
    with _database(app) as connection:
        physical = connection.execute(
            "SELECT type,sql FROM sqlite_schema WHERE name='invocation_receipts'"
        ).fetchone()
        if not physical or physical[0] != "table" or not re.match(r"CREATE TABLE\b", physical[1], re.I):
            raise CaseFailed("Nix command receipt table is unavailable")
        rows = connection.execute(
            "SELECT id,status,invoked FROM invocation_receipts "
            "WHERE project_id=? AND session_id=? AND tool_call_id=? AND tool_name='command' LIMIT 2",
            (identifier(project_id), identifier(session_id), call_id),
        ).fetchall()
    if len(rows) != 1 or rows[0][1:] != ("completed", 1):
        raise CaseFailed("Nix turn has no unique completed command invocation")
    return {"receipt_id": identifier(rows[0][0]), "invoked": True}
