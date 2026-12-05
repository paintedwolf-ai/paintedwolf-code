"""Actual installed desktop interactions; missing drivers remain unverified."""
from __future__ import annotations

from pathlib import Path
import json
import re

from .. import installed_evidence as evidence

from . import desktop_a11y
from .app import InstalledApp
from .desktop_ops import OPS_CASES, execute_ops_case
from .desktop_ui import interactive_window
from .records import CaseUnavailable, retain


def observed_journal(binding: dict, root: Path, transaction: dict, phase: str, *, first_launch=False) -> dict:
    fields = {"format_version", "status", "source_commit", "artifact_id", "evidence", "observations"}
    if first_launch:
        fields.add("execution_nonce")
    row = evidence.object_fields(transaction, fields)
    if first_launch and (not isinstance(binding.get("execution_nonce"), str)
            or re.fullmatch(r"[a-f0-9]{32}", binding["execution_nonce"]) is None):
        raise ValueError("first launch journal requires the actual fresh execution nonce")
    if (type(row["format_version"]) is not int or row["format_version"] != 1
            or row["status"] not in {"passed", "failed", "unverified"}
            or row["source_commit"] != binding["source_commit"] or row["artifact_id"] != binding["artifact"]["id"]
            or first_launch and row["execution_nonce"] != binding.get("execution_nonce")
            or not isinstance(row["evidence"], list) or not 1 <= len(row["evidence"]) <= 17):
        raise ValueError("installation journal differs from the selected native execution")
    journal, seen = None, set()
    prefix = "installation/" + phase + "/"
    for record in row["evidence"]:
        evidence.retained_file(record, root)
        if record["path"] in seen or not record["path"].startswith(prefix):
            raise ValueError("installation journal repeats or crosses retained operation evidence")
        seen.add(record["path"])
        if record["path"] == prefix + "execution.json":
            path = root / record["path"]
            if path.stat().st_size > 1 << 20:
                raise ValueError("installation journal exceeds its bound")
            journal = json.loads(path.read_text())
    expected = {"format_version": 1, "source_commit": binding["source_commit"], "artifact": binding["artifact"],
                "capability": "installation", "case": phase, "status": row["status"],
                "observations": row["observations"]}
    if journal != expected or not isinstance(row["observations"], dict):
        raise ValueError("installation journal differs from its actual retained operation")
    return row


def installation_transaction(binding: dict, root: Path) -> list[dict] | None:
    if binding.get("installation_transaction") is None:
        return None
    row = observed_journal(binding, root, binding["installation_transaction"], "preinstallation-transaction")
    observations = row["observations"]
    if (row["status"] != "passed" or observations.get("operation") != "fresh-install"
            or observations.get("expected_absent") is not True or observations.get("profile_absent") is not True
            or observations.get("webview_profile_absent") is not True
            or observations.get("installed") is not True or observations.get("recovery_required") is not False
            or observations.get("output_limit") is not False):
        raise ValueError("fresh installation journal did not observe successful absent-to-installed effects")
    return row["evidence"]


def prepare_first_launch(binding: dict, root: Path) -> dict:
    installation = installation_transaction(binding, root)
    if installation is None:
        raise ValueError("first postinstallation launch requires its actual fresh installation")
    nonce = binding.get("execution_nonce")
    if not isinstance(nonce, str) or re.fullmatch(r"[a-f0-9]{32}", nonce) is None:
        raise ValueError("first postinstallation launch requires the fresh controller nonce")
    return observe_startup(binding, root, "first-launch-transaction",
        {"execution_nonce": nonce, "profile_absent_before": True, "webview_profile_absent_before": True,
         "preinstallation_evidence": installation})


def observe_startup(binding: dict, root: Path, phase: str, observations: dict) -> dict:
    app, status = InstalledApp(binding), "failed"
    nonce = binding["execution_nonce"]
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            response = app.request("GET", "/health")
            observations["engine_health"] = response["status"]
            if response["status"] != 200:
                raise ValueError("first installed application launch did not establish its actual engine")
        status = "passed"
    except (OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations
    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
    result = retain(binding, "installation", phase, root, status, observations, app.streams())
    return {"format_version": 1, "status": status, "source_commit": binding["source_commit"],
            "artifact_id": binding["artifact"]["id"], "execution_nonce": nonce,
            "observations": observations, "evidence": result["evidence"]}

def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    inputs = binding.get("case_inputs", {}).get("desktop", {})
    if inputs not in ({}, {"format_version": 1}):
        raise ValueError("desktop driver does not accept arbitrary fixture or command inputs")
    if (capability, case) in OPS_CASES:
        return execute_ops_case(binding, capability, case, root)
    if capability == "accessibility":
        return desktop_a11y.execute(binding, capability, case, root)
