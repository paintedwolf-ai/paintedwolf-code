"""Wire bodies shared by benchmark transports and installed application controls."""
import sys
import time
from typing import Any, Callable, Sequence, TypedDict
from uuid import uuid4

from snapshot import ROOT

if str(ROOT) not in sys.path:
    sys.path.append(str(ROOT))

from scripts.harness.checkpoint_requests import approve_option, reject_with_guidance
from scripts.harness.model_policy import routing_policy, select_model
from scripts.harness.tool_outcomes import TOOL_MESSAGE_COLUMNS, TOOL_RESULT_OUTCOMES, failed_tool_outcome
from scripts.harness.workflow_requests import done_phase, workflow_request

__all__ = (
    "TOOL_MESSAGE_COLUMNS", "TOOL_RESULT_OUTCOMES", "failed_tool_outcome", "routing_policy", "select_model",
    "approve_option", "reject_with_guidance", "editor_open_request", "open_editor_doc",
    "editor_replace_request", "editor_content_request", "source_write_request", "source_restore_request",
    "source_transfer_request", "project_removal_request", "settle_project_removal", "recording_provider",
    "complete_leg_request",
    "secret_create_request", "tool_call", "worker_task", "workflow_request", "done_phase",
)


def editor_open_request(*, root_id: str, path: str, client_id: str) -> dict[str, str]:
    return {"root_id": root_id, "path": path, "client_id": client_id}


def editor_content_request(*, operation_id: str, client_id: str, expected_revision: int, content: str,
                           eol: str) -> dict[str, Any]:
    return {
        "operation_id": operation_id, "client_id": client_id, "expected_revision": expected_revision,
        "content": content, "eol": eol,
    }


def editor_replace_request(*, operation_id: str, client_id: str, expected_revision: int, content: str,
                           eol: str, mixed_eol: bool, history_vector: str | None, session_id: str | None) -> dict[str, Any]:
    return {
        **editor_content_request(operation_id=operation_id, client_id=client_id, expected_revision=expected_revision,
                                 content=content, eol=eol),
        "mixed_eol": mixed_eol,
        "history_vector": history_vector, "session_id": session_id,
    }


def recording_provider(*, provider_id: str, label: str, endpoint: str, model_id: str) -> dict[str, Any]:
    return {
        "id": provider_id, "kind": "openai-compatible", "label": label,
        "base_url": endpoint + "/v1", "requires_api_key": False,
        "models": [{"id": model_id, "context_length": 200000}],
    }


def project_removal_request(*, operation_id: str, assessment_token: str, dependents_digest: str = "") -> dict[str, Any]:
    body = {"operation_id": operation_id, "assessment_token": assessment_token, "remove_extensions": [], "force": True}
    return body | {"dependents_digest": dependents_digest} if dependents_digest else body


def settle_project_removal(request: Callable[[str, dict[str, Any] | None], dict[str, Any]], route: str, *,
                           assessment_token: str, timeout_s: float = 45) -> dict[str, Any]:
    """Remove a project with its open documents and running work, and return the last receipt.

    The host refuses once with a digest of what is still open; the removal is repeated with it.
    """
    deadline = time.monotonic() + timeout_s
    confirmed: set[str] = set()
    digest = ""
    while True:
        operation = str(uuid4())
        receipt = request(route + "/removals", project_removal_request(
            operation_id=operation, assessment_token=assessment_token, dependents_digest=digest,
        ))
        while receipt.get("project_state") != "deleted" and not receipt.get("failure_code"):
            if time.monotonic() >= deadline:
                return receipt
            time.sleep(0.2)
            receipt = request(route + "/removals/" + operation, None)
        digest = str(receipt.get("dependents_digest") or "")
        if receipt.get("failure_code") != "root_busy" or not digest or digest in confirmed:
            return receipt
        confirmed.add(digest)


def folder_removal_request(*, operation_id: str, root_id: str, force: bool) -> dict[str, Any]:
    """The same operation as a project removal, with a folder as its subject."""
    return {**project_removal_request(operation_id=operation_id, assessment_token=""), "root_id": root_id, "force": force}


def source_transfer_request(*, operation_id: str, root_id: str, source: str, destination: str) -> dict[str, str]:
    return {"operation_id": operation_id, "root_id": root_id, "from": source, "to": destination}


def source_restore_request(*, operation_id: str, file_id: str, root_id: str, path: str,
                           base: dict[str, str]) -> dict[str, Any]:
    return {"operation_id": operation_id, "file_id": file_id, "root_id": root_id, "path": path, "base": base}


def source_write_request(*, operation_id: str, root_id: str, path: str, content: str,
                         encoding: str, base_sha256: str) -> dict[str, str]:
    return {
        "operation_id": operation_id, "root_id": root_id, "path": path,
        "content": content, "encoding": encoding, "base_sha256": base_sha256,
    }


def open_editor_doc(app: Any, project_id: str, root_id: str, rel_path: str, client_id: str) -> dict[str, Any]:
    return app.request(
        f"/v1/projects/{project_id}/editor-documents?checkout_target=project",
        editor_open_request(root_id=root_id, path=rel_path, client_id=client_id),
    )


def secret_create_request(*, name: str, purpose: str, secret_value: str) -> dict[str, str]:
    return {"operation_id": str(uuid4()), "name": name, "purpose": purpose, "secret_value": secret_value}


def tool_call(call_id: str, name: str, args: dict[str, Any]) -> dict[str, Any]:
    """Keep the caller's correlation ID, including intentional replays."""
    return {"id": call_id, "name": name, "args": args}


class GroundedFinding(TypedDict):
    path: str
    line: int
    evidence: str
    note: str


class FindingReport(TypedDict):
    leg_status: str
    brief: str
    findings: list[dict[str, Any]]


def complete_leg_request(brief: str, objectives_met: list[str], *, leg_status: str = "complete") -> dict[str, Any]:
    return {"leg_status": leg_status, "brief": brief, "objectives_met": objectives_met}


def worker_task(
    agent_type: str, *, goal: str, done_when: str, mode: str, paths: Sequence[str], name: str | None = None,
) -> dict[str, Any]:
    """Build an initial worker dispatch with one explicit completion criterion."""
    task: dict[str, Any] = {
        "agent_type": agent_type,
        "brief": {"goal": goal, "done_when": [done_when]},
        "scope": {"mode": mode, "paths": list(paths)},
    }
    if name is not None:
        task["name"] = name
    return task
