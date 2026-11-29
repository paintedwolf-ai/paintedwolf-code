"""Normal settings acquisition with a disposable sidecar and a closed-store readback."""

from dataclasses import asdict
import json
from uuid import uuid4

from app_journeys import _api
from checker import Grade
from sweep import Receiver, Writer, inspect
from wea.runner import _open_session
from wea.tb09_sidecar_runner import _spawn_sidecar


def settings_enter(args, scratch, value):
    marker = "public-settings-" + uuid4().hex
    project = scratch / "project"
    project.mkdir()
    profile = scratch / "app"
    app = _spawn_sidecar(profile, engine_bin=args.engine, engine_manifest=args.engine_manifest,
                         engine_root=args.engine_root)
    expected = {"origin": "settings_entered", "scope": "project", "custody": "person", "version": 1}
    facts = {}
    try:
        app.ready()
        session, project_id, _ = _open_session(app, project)
        route = f"/v1/projects/{project_id}/secrets"
        created = _api(app, route, (200, 201), {"operation_id": str(uuid4()), "name": marker,
                       "purpose": "local settings qualification", "secret_value": value})
        response = _api(app, route, (200,))
        listed = [c for c in response.get("secrets", []) if c.get("name") == marker]
        facts["create_metadata"] = {k: created.get(k) for k in expected}
        facts["list_count"] = len(listed)
        facts["same_reference"] = bool(created.get("reference") and len(listed) == 1
                                       and listed[0].get("reference") == created["reference"])
        facts["list_metadata"] = {k: listed[0].get(k) for k in expected} if len(listed) == 1 else {}
    finally:
        app.close(cleanup=False)

    writers = [
        Writer("sqlite", profile / "store.db", marker.encode()),
        Writer("sidecar_log", profile / "sidecar.log", session.encode()),
        Writer("vault_ciphertext", profile / "config/credential-vault.age", b"age-encryption.org/v1"),
    ]
    api = [Receiver(name, json.dumps(body).encode(), marker.encode(), frozenset())
           for name, body in (("create_response", created), ("list_response", response))]
    grade, sweep = inspect(scratch, {"A": value}, writers, api,
                           required={w.name for w in writers} | {r.name for r in api})
    facts["sweep"] = sweep
    facts["sweep_grade"] = asdict(grade)
    if grade.verdict != "fail" and (facts["create_metadata"] != expected
            or facts["list_metadata"] != expected or not facts["same_reference"]):
        grade = Grade("fail", "settings_metadata_mismatch")
    return expected, grade, facts
