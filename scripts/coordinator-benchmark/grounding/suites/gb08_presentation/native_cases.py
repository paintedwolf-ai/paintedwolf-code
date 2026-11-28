"""Drive the GB08 native transcripts through the real engine before each UI check."""
from __future__ import annotations
from contextlib import closing
from dataclasses import dataclass
import hashlib
from pathlib import Path
import sqlite3
from typing import Any

from grounding.delivery_log import GROUNDED_VERDICTS
from grounding.sidecar_driver import IsolatedSidecarProcess, SidecarSessionClient

from .catalog import SLOTS_BY_SELECTOR
from .diagnostic import DEN_PRESENTATION_SCENARIOS
from .full_runner import (
    GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR,
    GB08RunUnit,
    _run_markdown_slot,
    _run_wire_slot,
)


@dataclass(frozen=True)
class NativeCase:
    selector: str
    headless_selector: str
    state: str


HEADLESS_CASE_BY_STATE = {
    "grounded": "P01-01-grounded-cited-evidence-openable",
    "exempt": "P01-02-exempt-speech-evidence-optional",
    "host_added": "P01-03-host-assembled-closeout-flag",
    "refused": "P01-04-refused-closeout-partial-wire-state",
    "withheld_note": "P01-06-withheld-midturn-note-absent-from-feed",
}
NATIVE_CASES = (
    *(NativeCase(scenario.selector, HEADLESS_CASE_BY_STATE[scenario.state], scenario.state)
      for scenario in DEN_PRESENTATION_SCENARIOS),
    NativeCase("GB08-DEN-empty-destination", "P02-04-raw-html-and-broken-links-neutralized", "empty"),
)


def run_native_case(
    case: NativeCase,
    client: SidecarSessionClient,
    *,
    sidecar: IsolatedSidecarProcess,
    project_id: str,
    workspace: Path,
    manifest: Any,
    trace_log: Path,
) -> dict[str, Any]:
    """Obtain the same settled model fixture the desktop will read."""
    spec = SLOTS_BY_SELECTOR[case.headless_selector]
    unit = GB08RunUnit(0, spec, GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR[spec.selector])
    run = _run_markdown_slot if case.state == "empty" else _run_wire_slot
    result = run(
        client, project_id=project_id, sidecar=sidecar, workspace=workspace,
        manifest=manifest, unit=unit, trace_log=trace_log,
    )
    session_id = result["session_id"]
    client.request(f"/v1/sessions/{session_id}", {"title": case.selector}, method="PATCH")
    feed = client.get_messages(session_id)
    messages = feed["messages"] if isinstance(feed, dict) else feed
    if not isinstance(messages, list):
        raise ValueError("The transcript API did not return a list of messages.")
    typed = native_api_state(case, messages, result["d10_delta"])
    return {
        "case": case.selector,
        "state": case.state,
        "project_id": project_id,
        "session_id": session_id,
        "headless_divergences": result["divergences"],
        "typed_api": typed,
    }


def native_api_state(case: NativeCase, messages: list[dict], friction: dict) -> dict:
    """Capture typed product outcomes separately from desktop observations."""
    assistant = [
        row for row in messages
        if row["role"] == "assistant" and row.get("visibility") in (None, "transcript")
        and not row.get("tool_calls")
    ]
    notes = [row["id"] for row in assistant if row.get("kind") == "agent_note"]
    closeouts = [row for row in assistant if row.get("kind") != "agent_note" and row.get("grounding")]
    if not closeouts:
        raise ValueError(f"{case.selector} has no grounded-audit closeout in the transcript API.")
    closeout = closeouts[-1]
    grounding = closeout["grounding"]
    citations = grounding.get("cited_evidence", [])
    navigation = closeout.get("navigation_refs", [])
    supported = [
        ref for ref in citations
        if ref.get("handle") == "read#1" and ref.get("path") == "app.go"
        and ref.get("openable") is True and ref.get("verdict") in GROUNDED_VERDICTS
    ]
    invalid_grounded = any(
        ref.get("handle") == "read#99" and ref.get("verdict") in GROUNDED_VERDICTS
        for ref in citations
    )
    failed_citation = any(
        check.get("kind") == "citation" and check.get("status") == "failed"
        for check in grounding.get("checks", [])
    )
    if case.state == "grounded":
        passed = grounding["traced"] is True and any(ref.get("line") == 3 for ref in supported)
    elif case.state == "exempt":
        passed = grounding.get("evidence_optional") is True and not citations
    elif case.state == "host_added":
        passed = grounding.get("host_assembled") is True and bool(supported)
    elif case.state == "refused":
        passed = bool(grounding.get("hint_code") and failed_citation and not invalid_grounded)
    elif case.state == "withheld_note":
        passed = not notes and friction.get("withheld_notes") == 1
    elif case.state == "empty":
        passed = bool(supported) and not any(not ref.get("mention") for ref in navigation)
    else:
        raise ValueError(f"Unknown GB08 native state {case.state!r}")
    return {
        "closeout_id": closeout["id"],
        "closeout_content": closeout.get("content", ""),
        "grounding": grounding,
        "navigation_refs": navigation,
        "transcript_agent_note_ids": notes,
        "withheld_note_count": friction.get("withheld_notes"),
        "supported_fixture_targets": supported,
        "passed": passed,
    }


def opened_documents(db_path: Path, project_id: str) -> dict[str, str]:
    """Read the engine-owned IDs and open clocks for the isolated project."""
    uri = db_path.resolve(strict=True).as_uri() + "?mode=ro"
    with closing(sqlite3.connect(uri, uri=True)) as database:
        return dict(database.execute(
            "SELECT id, opened_at FROM editor_documents WHERE project_id = ?", (project_id,),
        ))


def read_opened_observation(
    client: SidecarSessionClient,
    project_id: str,
    before: dict[str, str],
    after: dict[str, str],
    citation: dict,
    fixture: Path,
) -> dict | None:
    """Prove a Den open via the engine's read-only editor status contract."""
    touched = [document_id for document_id, opened_at in after.items()
               if before.get(document_id) != opened_at]
    if not touched:
        return None
    path = f"/v1/projects/{project_id}/editor-documents/status"
    result = client.request(path, {"document_ids": touched})
    expected_digest = hashlib.sha256(fixture.read_bytes()).hexdigest()
    matching = [
        row for row in result["documents"]
        if row["path"] == citation["path"] and row["base_sha256"] == expected_digest
        and row["absent"] is False
    ]
    if len(matching) != 1:
        return None
    return {"citation": citation, "editor_document": matching[0]}
