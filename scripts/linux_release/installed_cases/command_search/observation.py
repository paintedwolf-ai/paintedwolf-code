"""Narrow observations from the installed app's owned, read-only GUI profile."""
from __future__ import annotations

import json

from ..profile_observer import _database, fixture_call_ids, identifier, invocations, rows, sessions_for_project


def payload(content: str) -> dict:
    """Decode host output, including leading read attribution and command labels."""
    if not isinstance(content, str):
        return {}
    index = content.find("{")
    if index < 0:
        return {}
    try:
        result = json.loads(content[index:])
    except ValueError:
        return {}
    return result if isinstance(result, dict) else {}


def command_stdout(result: dict) -> str:
    obj = payload(result.get("content", ""))
    stdout = obj.get("stdout")
    program = result.get("command_program") or {}
    if (obj.get("state") != "completed" or not isinstance(stdout, str)
            or obj.get("program_id") != program.get("id") or obj.get("status") != program.get("status_code")):
        raise ValueError("installed command did not return its matching terminal program")
    streams = [s for s in obj.get("outputs", []) if s.get("stream") == "stdout"]
    if stdout or streams:
        if (len(streams) != 1 or streams[0].get("complete") is not True or streams[0].get("truncated") is not False
                or streams[0].get("total_bytes") != len(stdout.encode())):
            raise ValueError("command output missing or incomplete")
    return stdout


def worker_binding(app, project_id: str, parent: str) -> dict | None:
    # The fixture owns a fresh project and delegates exactly once.
    with _database(app) as db:
        found = rows(db.execute("""
            SELECT w.id,w.child_session_id,s.status,w.scope_mode,s.parent_session_id
            FROM workers w JOIN sessions s ON s.id=w.child_session_id AND s.project_id=w.project_id
            WHERE w.project_id=? AND w.session_id=? AND w.agent_type='repo-researcher'
            LIMIT 2""", (identifier(project_id), identifier(parent))))
    if not found:
        return None
    if len(found) != 1 or found[0][1] == parent:
        raise ValueError("ambiguous installed worker identity")
    wid, child, status, scope, parent_session = found[0]
    if scope != "read" or parent_session != parent:
        raise ValueError("not a read-scoped child of the installed coordinator")
    return {"worker": identifier(wid), "session": identifier(child), "status": status, "scope": scope}


def settled(turn) -> bool:
    sessions = sessions_for_project(turn.app, turn.observations["project_id"])
    return any(s["id"] == turn.session_id and s["status"] == "idle" for s in sessions)


def _receipt(app, session: str, row: dict, args: dict) -> dict:
    """Only retain invocation identity and status for this exact fixture call."""
    if row["tool_call_id"] not in fixture_call_ids(app, session, row["tool"], args):
        raise ValueError("installed host invoked different fixture arguments")
    with _database(app) as db:
        data = db.execute("""
            SELECT json_extract(tool_result_json,'$.invocation.id','$.invocation.tool',
                   '$.invocation.tool_call_id','$.invocation.status','$.invocation.invoked',
                   '$.command_program.id','$.command_program.parent_receipt_id',
                   '$.command_program.state','$.command_program.status_code','$.command_program.stop_code'),
                   json_array_length(tool_result_json,'$.command_program.activities'),
                   NOT EXISTS (SELECT 1 FROM json_each(tool_result_json,'$.command_program.outputs')
                     WHERE json_extract(value,'$.stream') = 'stdout'
                       AND (json_extract(value,'$.total_bytes') IS NOT 0
                         OR json_extract(value,'$.complete') IS NOT 1 OR json_extract(value,'$.truncated') IS NOT 0))
            FROM messages WHERE session_id=? AND id=? AND role='tool'
            AND length(CAST(tool_result_json AS BLOB))<=1048576
            AND json_extract(tool_result_json,'$.tool_call_id')=?
            AND json_extract(tool_result_json,'$.tool')=?""",
            (identifier(session), identifier(row["message_id"]), row["tool_call_id"], row["tool"])).fetchone()
    if not data:
        raise ValueError("fixture receipt was not bound to the observed message")
    iid, name, call, state, invoked, pid, parent, phase, code, stop = json.loads(data[0])
    if not iid or name != row["tool"] or call != row["tool_call_id"] or type(invoked) is not bool:
        raise ValueError("invalid installed invocation identity")
    result = dict(row, invocation=dict(id=iid, tool=name, tool_call_id=call, status=state, invoked=invoked))
    if pid:
        if parent != iid:
            raise ValueError("foreign command program")
        result["command_program"] = dict(id=pid, parent_receipt_id=parent, state=phase,
                                         status_code=code, stop_code=stop, activity_count=data[1] or 0,
                                         stdout_absent=data[2] == 1)
    return result


def next_result(turn, call: dict, before: set[str]) -> dict | None:
    seen = invocations(turn.app, turn.session_id, [call["name"]], include_result=True)
    fresh = [r for r in seen if r["message_id"] not in before]
    if not fresh or not settled(turn):
        return None
    if len(fresh) != 1:
        raise ValueError("ambiguous installed fixture results")
    return _receipt(turn.app, turn.session_id, fresh[0], call["arguments"])
