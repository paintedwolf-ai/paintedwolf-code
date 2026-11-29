"""Check startup recovery in isolated development profiles using the reported boot outcome."""

import json
from hashlib import sha256
from uuid import uuid4

from app_journeys import _api, _application
from checker import Grade
from wea.runner import _open_session
from wea.tb09_sidecar_runner import _spawn_sidecar


def populate(args, scratch, name, value):
    project = scratch / (name + "-project")
    project.mkdir()
    with _application(args, scratch / name) as app:
        session, project_id, _ = _open_session(app, project)
        metadata = _api(app, f"/v1/projects/{project_id}/secrets", (201,), {
            "operation_id": str(uuid4()), "name": name, "purpose": "vault recovery fixture",
            "secret_value": value,
        })
        return project_id, session, metadata["reference"], app.process.pid


def reopens(args, profile, state):
    project, session, reference, old_pid = state
    with _application(args, profile, reopen=True) as app:
        stored = _api(app, f"/v1/projects/{project}/secrets", (200,)).get("secrets", [])
        saved = _api(app, f"/v1/sessions/{session}", (200,))
        return (old_pid != app.process.pid and saved.get("id") == session and len(stored) == 1
                and stored[0].get("reference") == reference and stored[0].get("version") == 1
                and stored[0].get("state") == "active")


def vault_recovery(args, scratch, variant, tokens):
    profile = scratch / "selected"
    selected = populate(args, scratch, "selected", tokens["A"])
    neighbor = populate(args, scratch, "neighbor", tokens["B"])
    vault = profile / "config/credential-vault.age"
    identity = profile / "config/.credential-vault-development-identity"
    original = vault.read_bytes()
    if variant == "missing-key":
        identity.rename(scratch / "saved-identity")
        wanted = "credential_vault_identity_missing"
    else:
        vault.write_bytes(b"invalid public fixture document")
        wanted = "credential_vault_corrupt"
    before = sha256(vault.read_bytes()).digest()
    app = _spawn_sidecar(profile, engine_bin=args.engine, engine_manifest=args.engine_manifest,
                         engine_root=args.engine_root, reuse_existing=True, startup_protocol=True)
    try:
        exited = app.process.wait(timeout=45)
    finally:
        app.close(cleanup=False)
    outcomes = []
    for line in (profile / "sidecar.log").read_text(errors="replace").splitlines():
        if not line.startswith("{"):
            continue
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if isinstance(event, dict) and event.get("protocol") == 1 and event.get("pid") == app.process.pid and event.get("kind") == "failed":
            outcomes.append(event.get("code"))
    facts = {"codes": outcomes, "failed_exit": exited != 0, "ciphertext_unchanged": before == sha256(vault.read_bytes()).digest(),
             "fresh_process": app.process.pid != selected[3]}
    if variant == "missing-key":
        facts["preserved_missing_identity"] = not identity.exists()
        (scratch / "saved-identity").replace(identity)
    else:
        vault.write_bytes(original)
    facts["selected_restored"] = reopens(args, profile, selected)
    facts["neighbor_intact"] = reopens(args, scratch / "neighbor", neighbor)
    expected = dict.fromkeys(facts, True)
    expected["codes"] = [wanted]
    return expected, Grade("pass", "vault_recovery_verified") if facts == expected else Grade("fail", "vault_recovery_mismatch"), facts
