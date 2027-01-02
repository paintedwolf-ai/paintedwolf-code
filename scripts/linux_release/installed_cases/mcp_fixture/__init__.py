"""Qualify a normal GUI approval and a real credential-free device MCP call."""
from pathlib import Path
import tempfile
import time

from ..app import InstalledApp
from ..profile_observer import wait_session_idle
from ..desktop_ui import interactive_window
from ..desktop_git_transport import _installed_git_binary, _seed_bare_repo, _thin_git_env
from ..git_credentials.review import choose_review, is_local_port_subject, pending_review, program_receipt
from ..products import require_owned_guest
from ..profile_observer import _database, fixture_call_ids, invocations
from ..provider import ProviderFixture
from ..records import CaseFailed, CaseUnavailable
from ..ui_adapter import GuiToolTurn
from .server import ARGS, TOOL, Fixture, device_provider


def settled_operation(turn, provider, fixture, name, arguments, evidence):
    before = fixture_call_ids(turn.app, turn.session_id, name, arguments)
    provider.calls = [{"name": name, "arguments": arguments}]
    turn.submit()
    deadline = time.monotonic() + 90
    selected = None
    call_id = None
    while time.monotonic() < deadline:
        fresh = fixture_call_ids(turn.app, turn.session_id, name, arguments) - before
        if len(fresh) > 1 or (call_id and fresh and fresh != {call_id}):
            raise CaseFailed("installed MCP case observed ambiguous fixture invocations")
        if fresh:
            call_id = next(iter(fresh))
            results = [row for row in invocations(turn.app, turn.session_id, [name], include_result=True)
                       if row["tool_call_id"] == call_id]
            if results:
                break
        if name == "command" and not selected:
            checkpoint = pending_review(turn, call_id)
            if checkpoint:
                if not is_local_port_subject(checkpoint[2]) or "public-refs" in fixture.events:
                    raise CaseFailed("fixture request preceded its exact local_port approval")
                selected = choose_review(turn.app, checkpoint, fixture, arguments["command"], "clean")
                evidence["review"] = selected
                call_id = checkpoint[1]
        time.sleep(0.15)
    else:
        raise CaseUnavailable("installed fixture did not settle its " + name + " invocation")
    row = results[0]
    idle, _ = wait_session_idle(turn.app, turn.observations["project_id"], turn.session_id)
    if name == "command":
        program = program_receipt(turn, call_id, fixture.ref)
        evidence["program"] = program
        response_seen = program["state"] == "completed" and program["status"] == 0 and program["ref_in_stdout"]
    else:
        response_seen = fixture.mcp_marker in row.get("content", "")
    evidence.update(call_id=call_id, message_id=row["message_id"], outcome=row["outcome"],
                    codes=row.get("codes", []), response_observed=response_seen, idle=idle)
    if name == "command" and selected:
        with _database(turn.app) as db:
            stored = db.execute("""SELECT status,resolved_by FROM checkpoints WHERE session_id=? AND id=?
                AND json_extract(payload_json,'$.tool_call_id')=?""", (turn.session_id,selected["id"],call_id)).fetchone()
        selected["settled_status"], selected["resolved_by"] = stored or (None, None)
    return (row["outcome"] == "completed" and idle and evidence["response_observed"] and
            (name != "command" or bool(selected and selected["settled_status"] == "approved"
                                      and selected["resolved_by"] == "human")))


def qualify(binding):
    require_owned_guest(binding)
    app = InstalledApp(binding)
    facts = {"approval": {}, "mcp": {}}
    checks = {"protected_gui_launch_observed": False, "tool_approval_prompt_observed": False,
              "disposable_mcp_server_tool_observed": False}
    failed = False
    status = "unverified"
    with Fixture() as fixture, tempfile.TemporaryDirectory(prefix="pw-installed-mcp-") as project:
        try:
            base = Path(project)
            git, _ = _installed_git_binary(binding)
            bare, _ = _seed_bare_repo(git, _thin_git_env(base), base, "mcp")
            fixture.serve_repository(bare)
            with device_provider(fixture), ProviderFixture.gui([{"name": TOOL, "arguments": ARGS}]) as provider:
                with app:
                    facts["interactive_window"] = interactive_window(app)
                    checks["protected_gui_launch_observed"] = facts["interactive_window"].get("visible") is True
                    with GuiToolTurn(app, provider, base / "seed-mcp") as turn:
                        facts["session_id"] = turn.session_id
                        command = {"command": "git ls-remote " + fixture.origin + "/repo.git refs/heads/main",
                                   "capability_request": {"loopback_connect": {"ports": [fixture.port]}}}
                        for key, name, args, check in [
                            ("mcp", TOOL, ARGS, "disposable_mcp_server_tool_observed"),
                            ("approval", "command", command, "tool_approval_prompt_observed"),
                        ]:
                            try:
                                checks[check] = settled_operation(turn, provider, fixture, name, args, facts[key])
                                failed |= not checks[check]
                            except CaseFailed as error:
                                failed = True
                                facts[key]["error"] = str(error)
                            except (CaseUnavailable, OSError, ValueError) as error:
                                facts[key]["error"] = str(error)
                        facts["health"] = app.request("GET", "/health")["status"]
                facts["provider_errors"] = list(provider.errors)
            checks["disposable_mcp_server_tool_observed"] &= all(method in fixture.events for method in
                                                                 ("initialize", "tools/list", "tools/call"))
            checks["tool_approval_prompt_observed"] &= fixture.events.count("public-refs") >= 1
            failed |= facts["health"] != 200 or "credential-refused" in fixture.events
            if failed:
                status = "failed"
            elif all(checks.values()) and not facts["provider_errors"]:
                status = "passed"
        except (OSError, ValueError, RuntimeError) as error:
            facts["error"] = str(error)
            status = "unverified"
        finally:
            app.stop()
        facts["server_events"] = list(fixture.events)
    facts["capture_complete"] = app.observations.get("capture_complete") is True and not app.observations.get("output_limit")
    facts["sub_assertions"] = checks
    if status == "passed" and not facts["capture_complete"]:
        status = "failed"
    return status, facts, app.streams()
