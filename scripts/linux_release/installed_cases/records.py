"""Retain the exact observations behind one installed case outcome."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
from typing import TypedDict

from ..installed_evidence import IDENTIFIER, STATUSES, CaseResult, source


class Journal(TypedDict):
    format_version: int
    source_commit: str
    artifact: dict
    capability: str
    case: str
    status: str
    observations: dict


class Installation(TypedDict):
    format_version: int
    status: str
    source_commit: str
    artifact_id: str
    evidence: list[dict]
    observations: dict


class FirstLaunch(Installation):
    execution_nonce: str


class CaseUnavailable(ValueError):
    """A required native interaction cannot run in the selected guest state."""


class CaseFailed(ValueError):
    """A captured installed product or interaction failed its required contract."""


def launch_observation(health, revision, pid):
    return {'health_status': health.get('status'), 'store_revision': revision, 'engine_pid': pid}


def capture_observation(exit_code, output_limit, complete) -> dict:
    return {"exit_code": exit_code, "output_limit": output_limit, "capture_complete": complete}


def capture_complete(app, *, require_exit_code: bool = False) -> bool:
    """Return True only when an installed app stopped with complete, non-overflowed stream capture."""
    obs = getattr(app, "observations", None)
    if not isinstance(obs, dict):
        return False
    if require_exit_code and obs.get("exit_code") is None:
        return False
    return obs.get("capture_complete") is True and obs.get("output_limit") is not True


def require_complete_capture(
    app,
    message: str = "installed app capture incomplete or hit output limit",
    *,
    require_exit_code: bool = False,
) -> dict[str, bytes]:
    """Verify complete bounded capture after app.stop() and return the captured streams."""
    if not capture_complete(app, require_exit_code=require_exit_code):
        obs = getattr(app, "observations", None)
        failure = CaseFailed(message)
        if isinstance(obs, dict):
            failure.observations = capture_observation(
                obs.get("exit_code"), obs.get("output_limit"), obs.get("capture_complete"))
        raise failure
    return app.streams()


def node_observation(pid, role, name):
    return {"pid": pid, "role": role, "name": name}


def clipboard_unavailable(reason, xclip_bin, xdotool_bin):
    return {"reason": reason, "xclip_present": bool(xclip_bin), "xdotool_present": bool(xdotool_bin)}


def failure_observations(error: Exception, *, include_details: bool = False) -> dict:
    details = getattr(error, "observations", {}) or {}
    return {
        **(details if include_details else {}),
        "error_type": type(error).__name__,
        "reason": str(error),
        "failure_observations": details,
    }


MAX_STREAMS = 16
MAX_STREAM_BYTES = 8 << 20
MAX_CASE_BYTES = 32 << 20
MAX_OBSERVATION_BYTES = 1 << 20


# Auxiliary journals attached to a parent case and whether they carry
# environment_id/variant_id bindings (preinstallation runs before those exist).
AUXILIARY_CASE_JOURNALS: dict[tuple[str, str], dict[tuple[str, str], bool]] = {
    ("installation", "clean-install-and-launch"): {
        ("installation", "preinstallation-transaction"): False,
        ("installation", "first-launch-transaction"): True,
    },
}

UNBOUND_JOURNALS: frozenset[tuple[str, str]] = frozenset(
    journal_id
    for helpers in AUXILIARY_CASE_JOURNALS.values()
    for journal_id, carries_binding in helpers.items()
    if not carries_binding
)


def journal_document(binding: dict, capability: str, case: str, status: str, observations: dict) -> dict:
    """Build the canonical execution journal document for one binding and case.

    Journals listed in UNBOUND_JOURNALS (preinstallation-transaction) run before
    environment_id and variant_id exist on the binding, so those fields are
    omitted for them and included whenever present on the binding otherwise.
    """
    document = Journal(
        format_version=1,
        source_commit=binding["source_commit"],
        artifact=binding["artifact"],
        capability=capability,
        case=case,
        status=status,
        observations=observations,
    )
    if (capability, case) not in UNBOUND_JOURNALS:
        if isinstance(binding.get("environment_id"), str) and binding["environment_id"]:
            document["environment_id"] = binding["environment_id"]
        if isinstance(binding.get("variant_id"), str) and binding["variant_id"]:
            document["variant_id"] = binding["variant_id"]
    return document


def retain(binding: dict, capability: str, case: str, evidence_root: Path, status: str,
           observations: dict, streams: dict[str, bytes] | None = None) -> dict:
    if status == "skipped" or status not in STATUSES or not all(IDENTIFIER.fullmatch(value) for value in (capability, case)):
        raise ValueError("installed case has an invalid identity or outcome")
    source(binding["source_commit"])
    if not isinstance(observations, dict):
        raise ValueError("installed case observations must be an object")
    streams = streams or {}
    if (len(streams) > MAX_STREAMS or any(not IDENTIFIER.fullmatch(name) or not isinstance(raw, bytes)
            or len(raw) > MAX_STREAM_BYTES for name, raw in streams.items())
            or sum(map(len, streams.values())) > MAX_CASE_BYTES):
        raise ValueError("installed case evidence stream exceeds its contract")
    document = journal_document(binding, capability, case, status, observations)
    document_raw = (json.dumps(document, indent=2, sort_keys=True) + "\n").encode()
    if len(document_raw) > MAX_OBSERVATION_BYTES or len(document_raw) + sum(map(len, streams.values())) > MAX_CASE_BYTES:
        raise ValueError("installed case observations exceed the aggregate evidence contract")
    directory = evidence_root / capability / case
    directory.mkdir(parents=True, exist_ok=False)
    records = []
    for name, raw in streams.items():
        path = directory / (name + ".bin")
        with path.open("xb") as stream:
            stream.write(raw)
        records.append({"path": path.relative_to(evidence_root).as_posix(),
                        "sha256": hashlib.sha256(raw).hexdigest()})
    path = directory / "execution.json"
    with path.open("xb") as stream:
        stream.write(document_raw)
    records.append({"path": path.relative_to(evidence_root).as_posix(),
                    "sha256": hashlib.sha256(document_raw).hexdigest()})
    return CaseResult(id=case, status=status, evidence=records)
