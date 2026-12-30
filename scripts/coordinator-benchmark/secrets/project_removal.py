"""Restore the pre-removal metadata to check what the project removal erased from its vault."""

from pathlib import Path
import json
import time
from uuid import uuid4

from app_journeys import _api, _application
from backup_restore import transfer
from checker import Grade
from vault_recovery import recovery_result
from wea.runner import _open_session
from harness_requests import editor_open_request, project_removal_request, secret_create_request


def evidence_visible(app, project, root, path, expected):
    route = f"/v1/projects/{project}/editor-documents"
    client = "removal-" + uuid4().hex
    doc = _api(app, route + "?checkout_target=project", (200, 201), editor_open_request(root_id=root, path=path.name, client_id=client))
    observed = route + "/" + doc["id"] + "/observe"
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        view = _api(app, observed, (200,), {"client_id": client})
        screen = view.get("secret_screen") or {}
        if screen.get("screened_revision") == doc["revision"]:
            spans = screen.get("spans") or []
            matched = any(s.get("rule_id") == "container-value" for s in spans)
            if matched == expected:
                return True
        time.sleep(0.2)
    return False


def project_removal(args, scratch, tokens):
    profile = scratch / "app"
    folder = scratch / "project"
    folder.mkdir()
    sample = "localexample" + uuid4().hex[:14]
    enrolled = dict(tokens, file_binding=sample)
    binding = folder / ".env"
    binding.write_text("DB_PASSWORD=" + sample + "\n")
    note = folder / "example.txt"
    note.write_text("public example " + sample + "\n")
    with _application(args, profile) as app:
        session, project, root = _open_session(app, folder)
        route = f"/v1/projects/{project}"
        capability = _api(app, route + "/secrets", (201,), secret_create_request(
            name="Temporary profile entry",
            purpose="Project cleanup verification",
            secret_value=tokens["A"],
        ))
        reference = capability["reference"]
        before = evidence_visible(app, project, root, note, True)
        binding.unlink()
        data = transfer(app, "/v1/backup")
        review = _api(app, route + "/removal-assessment", (200,))
        operation = str(uuid4())
        removal = route + "/removals"
        _api(app, removal, (202,), project_removal_request(
            assessment_token=review["assessment_token"], operation_id=operation,
        ))
        deadline = time.monotonic() + 45
        while time.monotonic() < deadline:
            receipt = _api(app, removal + "/" + operation, (200,))
            if receipt.get("project_state") == "deleted" or receipt.get("failure_code"):
                break
            time.sleep(0.2)
        gone = _api(app, route, (404,))
        staged = json.loads(transfer(app, "/v1/backup/restore", data))
        if not Path(staged["recovery_copy_path"]).resolve().is_relative_to(profile.resolve()):
            raise ValueError("restore path outside fixture")
    with _application(args, profile, reopen=True) as reopened:
        listed = _api(reopened, route + "/secrets", (200,))["secrets"]
        facts = {
            "binding_seen_before_removal": before, "capability_initially_active": capability.get("state") == "active",
            "project_removed": receipt.get("project_state") == "deleted" and bool(gone.get("code")),
            "restored_metadata_without_value": [(x["reference"], x["state"]) for x in listed] == [(reference, "unavailable")],
            "restored_metadata_without_file_evidence": evidence_visible(reopened, project, root, note, False),
        }
    expected = dict.fromkeys(facts, True)
    grade = Grade("pass", "project_vault_cleanup_verified") if facts == expected else Grade("fail", "project_cleanup_mismatch")
    return recovery_result(scratch, enrolled, expected, grade, facts, [("app", session)])
