"""Drive a real read-only research worker through a normal coordinator delegation."""
from __future__ import annotations

import json
import time
import uuid

from ..profile_observer import fixture_call_ids, invocations
from ..provider import MODEL
from ..records import CaseFailed, CaseUnavailable
from ..workflow import PROMPT_PREFIX
from .fixture import (
    LINKED_TARGET_MARKER, LINKED_TARGET_REL, LINKED_TARGET_SYMBOL, PRIMARY_DECOY_SYMBOL, path_evidence,
    SequentialProviderFixture, UNSAVED_DRAFT_SYMBOL, extract_observed_path, inspect_receipt, verify_path_absent,
)
from .observation import _receipt, command_stdout, worker_binding

GOAL = "Verify the linked search checkout and declaration for witness wcrsbr."
PROGRESS_LABEL = "Verify linked checkout discovery"
PARENT = [
    ("update_progress", {"replace": [{"label": PROGRESS_LABEL}]}),
    ("task", {"agent_type": "repo-researcher", "brief": {
        "goal": GOAL, "known_facts": ["Linked checkout attached."],
        "constraints": ["Read-only inspection."], "done_when": ["Report path and source line."]}}),
]
# Answering the worker-finished wake closes the coordinator's own checklist.
PARENT_CLOSE = ("update_progress", {"replace": [{"label": PROGRESS_LABEL, "state": "done"}]})
COMMANDS = [
    'printf "OBSERVED_PATH=%s\\n" "$PATH"',
    "rg --files | fzf -f crsbr",
    f"nl -ba {LINKED_TARGET_REL}",
    "readtags --project-tags -e -n -p SearchSource",
    f"sed -n '4p' {LINKED_TARGET_REL}",
]
WORKER_REPORT_TOOL = "complete_leg"
WORKER_PLAN = [("command", {"command": c}) for c in COMMANDS] + [
    (WORKER_REPORT_TOOL, {"leg_status": "complete", "brief": "Linked checkout path and declaration line verified."}),
]


class Delegation(SequentialProviderFixture):
    delegating = False

    def __init__(self, **kwargs):
        super().__init__(**kwargs)
        self.delegation_refusals = []

    def completion(self, request):
        try:
            return self._delegate(request)
        except ValueError as error:
            with self.lock:
                if len(self.delegation_refusals) < 8:
                    self.delegation_refusals.append(str(error)[:160])
            raise

    def _delegate(self, request):
        if not self.delegating or not request.get("tools"):
            return super().completion(request)
        if request.get("model") != MODEL:
            raise ValueError("unexpected delegation provider model")
        messages = request["messages"]
        available = {t["function"]["name"] for t in request["tools"]}
        # The host offers the leg report only to worker children. Host notices also arrive as
        # user messages, so each plan is anchored on its own opening prompt, never the latest one.
        worker = WORKER_REPORT_TOOL in available
        users = [i for i, m in enumerate(messages) if m.get("role") == "user"
                 and (worker or str(m.get("content", "")).startswith(PROMPT_PREFIX))]
        if not users:
            raise ValueError("delegation request has no fixture prompt")
        start = users[0] if worker else users[-1]
        sequence = WORKER_PLAN if worker else PARENT
        completed, woken = [], False
        for m in messages[start+1:]:
            if m["role"] == "user" and len(completed) == len(sequence):
                woken = True
            if m["role"] == "assistant":
                for c in m.get("tool_calls") or []:
                    fn = c["function"]
                    if fn["name"] != "request_tools":
                        completed.append((fn["name"], json.loads(fn["arguments"])))
        if not worker and woken:
            sequence = PARENT + [PARENT_CLOSE]
        if sequence[:len(completed)] != completed:
            raise ValueError("unexpected worker or coordinator call sequence")
        message = {"role": "assistant", "content": "Linked checkout inspection complete."}
        if len(completed) < len(sequence):
            name, args = sequence[len(completed)]
            if name not in available and "request_tools" in available:
                args, name = {"need": name}, "request_tools"
            if name not in available:
                raise CaseUnavailable("installed delegation tool not offered")
            message.update(content=None, tool_calls=[{
                "id": "delegation-" + uuid.uuid4().hex, "type": "function",
                "function": {"name": name, "arguments": json.dumps(args)},
            }])
        with self.lock:
            if len(self.observations) >= 64:
                raise ValueError("delegation request bound exceeded")
            self.observations.append({"worker": worker, "completed": "tool_calls" not in message,
                                      "offers": sorted(available)})
        return {"id": "delegation-completion", "object": "chat.completion", "created": 1, "model": MODEL,
                "choices": [{"index": 0, "message": message,
                             "finish_reason": "tool_calls" if "tool_calls" in message else "stop"}],
                "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}}


def drive_worker(turn, provider, evidence, *, edit=False):
    provider.select({"name": "task", "arguments": PARENT[1][1]})
    provider.delegating = True
    turn.submit()
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        entry = worker_binding(turn.app, turn.observations["project_id"], turn.session_id)
        if entry:
            evidence["delegation"] = entry
            if entry["status"] == "error":
                raise CaseFailed("delegated fixture session failed")
            evidence["stage"] = "worker_inventory"
            results = invocations(turn.app, entry["session"], ["command"], include_result=True)
            if entry["status"] == "idle" and len(results) >= len(COMMANDS):
                break
        time.sleep(0.2)
    else:
        raise CaseUnavailable("worker did not return the requested observations")
    if len(results) != len(COMMANDS) or len({r["tool_call_id"] for r in results}) != len(COMMANDS):
        raise CaseFailed("duplicate or extra worker commands")
    receipts, outputs = [], []
    evidence["worker_receipts"] = receipts
    for index, cmd in enumerate(COMMANDS):
        evidence.update(stage="worker_arguments", worker_step=index)
        ids = fixture_call_ids(turn.app, entry["session"], "command", {"command": cmd})
        matching = [r for r in results if r["tool_call_id"] in ids]
        if len(matching) != 1:
            raise CaseFailed("missing or ambiguous command in child session")
        evidence["stage"] = "worker_receipt"
        result = _receipt(turn.app, entry["session"], matching[0], {"command": cmd})
        receipt = inspect_receipt(result, expected_tool="command", expect="completed", require_activity=True)
        if not receipt["receipt_ok"]:
            raise CaseFailed("worker command receipt mismatch")
        receipts.append(receipt)
        evidence["stage"] = "worker_output"
        outputs.append(command_stdout(result))
    evidence["stage"] = "worker_path"
    check = verify_path_absent(extract_observed_path(outputs[0]), cwd=turn.workspace)
    evidence["worker_path"] = path_evidence(check)
    if not check["absent"]:
        raise CaseFailed("worker command-search dependency found or PATH unknown")
    evidence["stage"] = "worker_search"
    symbol = verify_search(outputs[1:], edit=edit)
    evidence.update(stage="worker_verified", verified_path=LINKED_TARGET_REL, verified_symbol=symbol, verified_line=4)


def verify_search(outputs, *, edit):
    path, source, declarations, line = outputs
    symbol = UNSAVED_DRAFT_SYMBOL if edit else LINKED_TARGET_SYMBOL
    other = LINKED_TARGET_SYMBOL if edit else UNSAVED_DRAFT_SYMBOL
    if not (path.splitlines() == [LINKED_TARGET_REL]
            and LINKED_TARGET_MARKER in source and symbol in source
            and declarations.startswith(f'{symbol}\t{LINKED_TARGET_REL}\t4;"')
            and line.strip() == f"func {symbol}() int {{ return 202 }}"
            and all(PRIMARY_DECOY_SYMBOL not in value and other not in value for value in outputs)):
        raise CaseFailed("search did not verify the expected linked checkout version")
    return symbol
