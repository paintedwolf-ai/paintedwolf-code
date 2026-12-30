"""Match installed GUI consent and command receipts to one seeded Git recipient."""
from __future__ import annotations

import json
import re
from pathlib import Path
import time
import uuid

from ..app import InstalledApp
from ..profile_observer import wait_session_idle
from ..desktop_ui import DesktopUI
from .fixture import CredentialRemote, saved_credential
from ..profile_observer import _database, fixture_call_ids, invocations
from ..provider import ProviderFixture
from ..records import CaseFailed, CaseUnavailable
from ..ui_adapter import GuiToolTurn


class CommandProvider(ProviderFixture):
    def select(self, remote):
        self.call_id = "qualification-" + uuid.uuid4().hex
        self.calls = [{"name": "command", "arguments": {
            "command": "git ls-remote " + remote.url + " refs/heads/main",
            "capability_request": {"loopback_connect": {"ports": [remote.port]}},
        }}]

    def completion(self, request):
        answer = super().completion(request)
        for call in answer["choices"][0]["message"].get("tool_calls", []):
            call["id"] = self.call_id
        return answer


LOCAL_PORT_SUBJECT_KIND = "local_port"


def is_local_port_subject(kind: str | None) -> bool:
    return kind == LOCAL_PORT_SUBJECT_KIND


def extract_local_connect_ports(targets_or_json: str | list | None) -> list[int] | None:
    """Decode connect ports from hitl.LocalPort.TargetDetails() approval targets."""
    if not targets_or_json:
        return None
    if isinstance(targets_or_json, str):
        try:
            targets = json.loads(targets_or_json)
        except ValueError:
            return None
    else:
        targets = targets_or_json
    if not isinstance(targets, list) or not targets:
        return None
    ports: list[int] = []
    for target in targets:
        if not isinstance(target, dict):
            return None
        details = target.get("details")
        if not isinstance(details, dict):
            return None
        if details.get("connect") is not True or details.get("listen") is not False:
            return None
        if details.get("any_port", False) is not False:
            return None
        port = details.get("port")
        if type(port) is not int or port <= 0 or port > 65535:
            return None
        ports.append(port)
    return ports


_extract_local_connect_ports = extract_local_connect_ports


def pending_review(turn, call_id):
    # Read only the nonsecret fields needed for this immutable checkpoint.
    with _database(turn.app) as connection:
        found = connection.execute("""
            SELECT id, json_extract(payload_json,'$.tool_call_id'),
                json_extract(payload_json,'$.approval_plan.subject.kind'),
                json_extract(payload_json,'$.approval_plan.presentation.location.destination'),
                json_extract(payload_json,'$.approval_plan.presentation.location.secret_names'),
                coalesce(json_extract(payload_json,'$.approval_plan.presentation.command'),
                         json_extract(args_json,'$.command')),
                json_extract(payload_json,'$.approval_plan.subject.targets')
            FROM checkpoints WHERE session_id=? AND status='pending' AND kind='tool_approval'
            LIMIT 2""", (turn.session_id,)).fetchall()
    if not found:
        return None
    if (len(found) != 1 or not isinstance(found[0][1], str) or
            not re.fullmatch(r"[a-zA-Z0-9_.:-]{1,128}", found[0][1]) or
            (call_id is not None and found[0][1] != call_id)):
        raise CaseFailed("pending checkpoint did not match the installed fixture operation")
    return found[0]


def choose_review(app, row, remote, command, decision):
    checkpoint, _, kind, destination, names, recorded_command, targets_json = row
    if is_local_port_subject(kind):
        if recorded_command != command or _extract_local_connect_ports(targets_json) != [remote.port]:
            raise CaseFailed("local_port checkpoint did not match the exact command and port")
        label = "Allow for this chat"
    elif kind == "secret":
        if decision not in ("allow", "decline") or destination != remote.origin or json.loads(names or "null") != ["Saved Git credential"]:
            raise CaseFailed("credential checkpoint did not match the exact recipient and saved Git credential")
        label = "Send for this chat" if decision == "allow" else "No"
    else:
        raise CaseFailed("unexpected approval subject in installed Git fixture")
    with DesktopUI(app) as ui:
        ui.click(label)
    return {"id": checkpoint, "kind": kind, "action": label}


def program_receipt(turn, call_id, ref):
    with _database(turn.app) as connection:
        receipt = connection.execute("""
            SELECT p.state, p.status_code, p.stop_code, r.failure_code,
                EXISTS(SELECT 1 FROM invocation_program_executions e WHERE e.program_id=p.id
                       AND (e.stop_code='OUTBOUND_SECRET_DENIED' OR e.host_stop_code='OUTBOUND_SECRET_DENIED')),
                EXISTS(SELECT 1 FROM invocation_program_outputs o WHERE o.program_id=p.id AND o.stream='stdout'
                       AND instr(char(10)||o.preview||char(10), char(10)||?||char(10))>0)
            FROM invocation_receipts r JOIN invocation_programs p ON p.parent_receipt_id=r.id
            WHERE r.session_id=? AND r.tool_call_id=? AND r.tool_name='command' AND p.settled_at IS NOT NULL
            """, (ref + "\trefs/heads/main", turn.session_id, call_id)).fetchone()
    if receipt is None:
        raise CaseFailed("no settled command program matched the Git invocation")
    return {"state": receipt[0], "status": receipt[1], "stop_code": receipt[2], "failure_code": receipt[3],
            "child_denied": bool(receipt[4]), "ref_in_stdout": bool(receipt[5])}


def command_body(content):
    # Match the host's declared evidence handle grammar before decoding its
    # JSON object. A producer may append guidance after that object.
    tag = r'\[(?:[a-zA-Z0-9_-]+:)*[a-z_]+#[1-9][0-9]*(?: (?:"[^"\n\]]*"|[^\s\],"]+):[0-9]+(?:-[0-9]+)?)?\]\s*'
    content = re.sub("^(?:" + tag + ")+", "", content.strip())
    try:
        body, _ = json.JSONDecoder().raw_decode(content)
    except ValueError:
        return {}
    return body if isinstance(body, dict) else {}


def command_facts(row):
    # Retain only typed status and recognized diagnostic kinds; never print raw
    # tool text, custom helper output, request headers or a fixture password.
    content = row.get("content", "")
    facts = {"message_id": row.get("message_id"), "outcome": row.get("outcome"), "codes": row["codes"]}
    body = command_body(content)
    if isinstance(body, dict):
        for key in ("status", "exit_code"):
            if type(body.get(key)) is int:
                facts[key] = body[key]
        facts["fields"] = sorted(set(body) & {"status", "stdout", "stderr", "refusal", "program", "stop", "state"})
    facts["diagnostics"] = [code for code in (
        "egress_unattributable", "terminal prompts disabled", "unable to connect", "permission denied",
        "could not read Username", "command not found", "No such file or directory", "OUTBOUND_SECRET_DENIED",
    ) if code.casefold() in content.casefold()]
    return facts


def verify_result(row, ref, decision, counts):
    body = command_body(row.get("content", ""))
    program = row["program"]
    if decision == "decline":
        codes = [*row["codes"], program["stop_code"], program["failure_code"]]
        if not (program["child_denied"] or "OUTBOUND_SECRET_DENIED" in codes):
            raise CaseFailed("Git decline lacked the typed credential-refusal code")
        if (program["state"] != "rejected" or type(program["status"]) is not int or program["status"] == 0
                or counts["challenges"] < 1 or counts["authorization_received"] != 0):
            raise CaseFailed("Git decline lacked terminal refusal or released a credential")
    else:
        matched = program["ref_in_stdout"] or (ref + "\trefs/heads/main") in str(body.get("stdout", "")).splitlines()
        if row["outcome"] != "completed" or program["state"] != "completed" or program["status"] != 0 or not matched:
            raise CaseFailed("installed Git operation did not return the seeded ref")
        if decision == "allow" and (counts["challenges"] < 1 or counts["authorized"] < 1
                or counts["authorized"] != counts["authorization_received"]):
            raise CaseFailed("controlled destination did not authenticate the reviewed credential")
        if decision == "clean" and (counts["requests"] < 1 or counts["authorization_received"] != 0):
            raise CaseFailed("public follow-up lacked an anonymous recipient request")


def operation(turn, provider, remote, decision, ref):
    provider.select(remote)
    command = provider.calls[0]["arguments"]["command"]
    args = provider.calls[0]["arguments"]
    before = fixture_call_ids(turn.app, turn.session_id, "command", args)
    turn.submit()
    reviews = {}
    deadline = time.monotonic() + 100
    host_id = None
    while time.monotonic() < deadline:
        host_ids = fixture_call_ids(turn.app, turn.session_id, "command", args) - before
        if len(host_ids) > 1 or (host_id and host_ids and host_id not in host_ids):
            raise CaseFailed("multiple installed Git invocations matched one fixture command")
        if host_ids:
            host_id = next(iter(host_ids))
            results = [row for row in invocations(turn.app, turn.session_id, ["command"], include_result=True)
                       if row["tool_call_id"] == host_id]
            if results:
                break
        pending = pending_review(turn, host_id)
        if pending and pending[0] not in reviews:
            # A persisted checkpoint can precede the assistant transcript. Bind
            # only the exact command and port, or the controlled allow recipient.
            if host_id is None and not is_local_port_subject(pending[2]) and decision != "allow":
                raise CaseFailed("credential checkpoint preceded the matching Git operation")
            reviews[pending[0]] = choose_review(turn.app, pending, remote, command, decision)
            host_id = pending[1]
        time.sleep(0.15)
    else:
        observations = {"operation": decision, "call": host_id, "requests": remote.counts(),
                        "controls": [item["action"] for item in reviews.values()]}
        observations["provider_turns"] = len(provider.observations)
        with _database(turn.app) as connection:
            observations["messages"] = connection.execute(
                "SELECT role, count(*) FROM messages WHERE session_id=? GROUP BY role", (turn.session_id,)).fetchall()
            observations["checkpoints"] = connection.execute(
                "SELECT kind, status, tool_name, json_extract(payload_json,'$.approval_plan.subject.kind') "
                "FROM checkpoints WHERE session_id=? ORDER BY created_at DESC LIMIT 5", (turn.session_id,)).fetchall()
        raise CaseUnavailable("installed Git operation timed out: " + json.dumps(observations, sort_keys=True))
    kinds = [review["kind"] for review in reviews.values()]
    expected = [] if decision == "clean" else ["secret"]
    if decision == "decline" or LOCAL_PORT_SUBJECT_KIND in kinds:
        expected.insert(0, LOCAL_PORT_SUBJECT_KIND)
    if len(results) != 1 or kinds != expected:
        observed = {"operation": decision, "call_id": host_id, "decisions": kinds, "expected": expected,
                    "result_count": len(results), "requests": remote.counts(),
                    "result_facts": [command_facts(row) for row in results[:2]]}
        raise CaseFailed("installed Git operation lacks the required distinct consent decisions: "
                         + json.dumps(observed, sort_keys=True))
    with _database(turn.app) as connection:
        for checkpoint, review in reviews.items():
            actual = connection.execute("SELECT status,resolved_by FROM checkpoints WHERE id=? AND session_id=?",
                                        (checkpoint, turn.session_id)).fetchone()
            expected_status = "rejected" if review["action"] == "No" else "approved"
            if actual != (expected_status, "human"):
                raise CaseFailed("installed consent control did not settle the matching checkpoint")
    counts = remote.counts()
    row = results[0]
    row["program"] = program_receipt(turn, host_id, ref)
    try:
        verify_result(row, ref, decision, counts)
    except CaseFailed as error:
        details = {"operation": decision, "call": host_id, "requests": counts,
                   "program": row["program"], "result": command_facts(row), "reviews": list(reviews.values())}
        raise CaseFailed(str(error) + ": " + json.dumps(details, sort_keys=True)) from error
    settled, _ = wait_session_idle(turn.app, turn.observations["project_id"], turn.session_id, 30)
    if not settled or turn.app.request("GET", "/health")["status"] != 200:
        raise CaseFailed("installed session did not recover after its Git command")
    return {"operation": decision, "tool_call_id": host_id, "message_id": results[0]["message_id"],
            "reviews": list(reviews.values()), "program": row["program"], "requests": counts, "ref": ref if decision != "decline" else None}


def verify(binding, bare, ref, project):
    if not isinstance(binding.get("launcher"), dict):
        raise CaseUnavailable("installed Git credential witness needs a graphical launcher")
    if any((Path.home() / name).exists() for name in (".git-credentials", ".netrc")):
        raise CaseUnavailable("installed Git credential fixture requires a clean disposable user")
    with CommandProvider.gui([{"name": "command", "arguments": {}}]) as provider, InstalledApp(binding) as app:
        with GuiToolTurn(app, provider, project) as turn:
            receipts = []
            for decision in ("decline", "clean", "allow"):
                with CredentialRemote(bare, protected=decision != "clean") as remote:
                    if decision == "clean":
                        receipts.append(operation(turn, provider, remote, decision, ref))
                    else:
                        with saved_credential(Path.home(), remote):
                            receipts.append(operation(turn, provider, remote, decision, ref))
            if any((Path.home() / name).exists() for name in (".git-credentials", ".netrc")):
                raise CaseFailed("installed Git operation persisted a plaintext credential file")
            return {"passed": True, "session_id": turn.session_id, "operations": receipts}
