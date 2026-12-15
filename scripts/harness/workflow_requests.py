"""Start and complete a project-local workflow in disposable qualification projects."""

from uuid import uuid4


def workflow_request(workflow_id: str, version: str, request: str) -> dict[str, str]:
    """Start a workflow with an initial request, without replacing an active run."""
    return {
        "operation_id": str(uuid4()),
        "workflow_id": workflow_id,
        "workflow_version": version,
        "request": request,
    }


def done_phase(label: str) -> dict[str, str | bool]:
    """Terminal phase reached after the fixture's own evidence gates pass."""
    return {
        "id": "done",
        "activity_label": label,
        "terminal": True,
        "complete_when": "orchestration_complete",
    }
