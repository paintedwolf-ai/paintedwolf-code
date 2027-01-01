"""Observe an installed ambient workflow and its finished, run-bound progress item."""
from __future__ import annotations

import json
import time
import uuid

from .profile_observer import _database, identifier


def snapshot(app, session, project, label):
    identifier(session)
    identifier(project)
    with _database(app) as db:
        run = db.execute("""SELECT id,current_phase,revision,workflow_version FROM workflow_runs
            WHERE project_id=? AND session_id=? AND workflow_id='implement' AND parent_run_id IS NULL
            AND status='running' AND attach_policy='session_create' LIMIT 2""", (project, session)).fetchall()
        items = db.execute("""SELECT p.workflow_run_id,i.item_id,i.state,p.document_version
            FROM session_progress AS p JOIN session_progress_items AS i USING(session_id)
            WHERE p.session_id=? AND i.label=? LIMIT 2""", (session, label)).fetchall()
    if len(run) > 1 or len(items) > 1:
        raise ValueError("installed workflow or fixture progress row is ambiguous")
    state = dict(zip(("id", "phase", "revision", "version"), run[0])) if run else {}
    state["progress"] = dict(zip(("run_id", "id", "state", "version"), items[0])) if items else {}
    return state


def completed_call(turn, tool, arguments, previous):
    with _database(turn.app) as db:
        rows = db.execute("""SELECT tool_result_call_id,json_extract(tool_result_json,'$.outcome'),
            json_extract(tool_result_json,'$.tool_args') FROM messages
            WHERE session_id=? AND role='tool' AND length(CAST(tool_result_json AS BLOB)) <= 1048576
            AND json_extract(tool_result_json,'$.tool')=? LIMIT 33""", (turn.session_id, tool)).fetchall()
    if len(rows) >= 33:
        raise ValueError("installed workflow result count exceeded the fixture bound")
    fresh = [(call_id, outcome) for call_id, outcome, raw in rows
             if call_id and call_id not in previous and raw and json.loads(raw) == arguments]
    if len(fresh) > 1:
        raise ValueError("installed workflow fixture produced multiple matching invocations")
    return dict(zip(("id", "outcome"), fresh[0])) if fresh else {}


def submit_step(turn, provider, tool, args, used, idle):
    provider.calls = [{"name": tool, "arguments": args}]
    turn.submit()
    deadline = time.monotonic() + 75
    while time.monotonic() < deadline:
        row = completed_call(turn, tool, args, used)
        if row:
            used.add(row["id"])
            row["idle"], _ = idle(turn.app, turn.observations["project_id"], turn.session_id)
            return row
        time.sleep(0.2)
    raise ValueError(f"installed workflow {tool} had no matching durable result")


def plan_change(statement):
    return {"command": f"""sqlite3 "$db/records.db" <<'SQL'\n{statement};\nSQL"""}


def verify(turn, provider, label, before, idle):
    project = turn.observations["project_id"]
    used = set()
    observations = {"before_chat": before, "steps": []}
    def read():
        return snapshot(turn.app, turn.session_id, project, label)
    oriented = read()
    observations["after_chat"] = oriented
    token = uuid.uuid4().hex
    path = turn.workspace / "workflow-check.txt"
    path.write_text(token + "\n", encoding="ascii")
    seed = submit_step(turn, provider, "command", plan_change(f"INSERT INTO plan(label) VALUES ('{label}')"), used, idle)
    pending = read()
    observations.update(pending=pending)
    observations["steps"].append(seed)
    item = pending.get("progress") or {}
    if item.get("state") != "pending" or item.get("run_id") != oriented.get("id"):
        return False, observations
    readback = submit_step(turn, provider, "command", {"command": "cat workflow-check.txt"}, used, idle)
    observations["steps"].append(readback)
    with _database(turn.app) as db:
        got = db.execute("""SELECT json_extract(tool_result_json,'$.content') FROM messages
            WHERE session_id=? AND tool_result_call_id=? AND length(CAST(tool_result_json AS BLOB))<=1048576""",
            (turn.session_id, readback["id"])).fetchone()
    observations["read_exact_marker"] = bool(got and token in (got[0] or ""))
    row = int(item["id"].removeprefix("p"))
    done = submit_step(turn, provider, "command", plan_change(f"UPDATE plan SET state = 'done' WHERE id = {row}"), used, idle)
    observations["steps"].append(done)
    finished = read()
    observations["finished"] = finished
    final = finished["progress"]
    passed = (before.get("phase") == "boot" and oriented.get("phase") == "work"
              and before["id"] == oriented["id"] == finished.get("id")
              and before["revision"] < oriented["revision"] and item["run_id"] == final.get("run_id")
              and item["id"] == final.get("id") and final.get("state") == "done"
              and final["version"] > item["version"] and observations["read_exact_marker"]
              and all(row["outcome"] == "completed" and row["idle"] for row in observations["steps"]))
    return passed, observations
