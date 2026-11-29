"""Exercise the supported value replacement workflow after disposable vault loss."""

from hashlib import sha256
import os
import subprocess
from uuid import UUID

from app_journeys import _api, _application
from checker import Grade
from vault_recovery import populate, recovery_result, reopens


def unavailable_restore(args, scratch, tokens):
    project, session, reference, _ = populate(args, scratch, "selected", tokens["A"])
    profile = scratch / "selected"
    (profile / "config/credential-vault.age").rename(scratch / "original-vault")
    route = f"/v1/projects/{project}/secrets"
    secret_id = UUID(reference.removeprefix("{{paintedwolf-secret:").removesuffix("}}"))

    def metadata(body):
        return {"same_reference": body.get("reference") == reference,
                "version": body.get("version"), "state": body.get("state")}

    def listed(app):
        matches = [m for m in _api(app, route, (200,))["secrets"] if m["reference"] == reference]
        return metadata(matches[0]) if len(matches) == 1 else {"matches": len(matches)}

    with _application(args, profile, reopen=True) as app:
        before = listed(app)
        response = _api(app, f"{route}/{secret_id}/value", (200,),
                        {"secret_value": tokens["B"]}, method="PUT")
        changed = metadata(response)
    with _application(args, profile, reopen=True) as app:
        after = listed(app)
    active = {"same_reference": True, "version": 2, "state": "active"}
    expected = {"before": {"same_reference": True, "version": 1, "state": "unavailable"},
                "response": active, "after_restart": active}
    facts = {"before": before, "response": changed, "after_restart": after}
    grade = Grade("pass", "replacement_restored") if facts == expected else Grade("fail", "restore_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("selected", session)])


def confirmed_reset(args, scratch, tokens):
    profile = scratch / "selected"
    project, session, reference, _ = populate(args, scratch, "selected", tokens["A"])
    neighbor = populate(args, scratch, "neighbor", tokens["B"])
    config = profile / "config"
    vault = config / "credential-vault.age"
    identity = config / ".credential-vault-development-identity"
    before = sha256(vault.read_bytes()).digest()
    env = {**os.environ, "LYCAON_CONFIG_DIR": str(config), "HOME": str(profile)}
    command = [str(args.engine), "credentials", "purge"]
    refused = subprocess.run(command, env=env, capture_output=True, timeout=30)
    facts = {"refused_without_confirmation": refused.returncode != 0 and b"without --yes" in refused.stderr,
             "refusal_preserved_vault": before == sha256(vault.read_bytes()).digest()}
    accepted = subprocess.run([*command, "--yes"], env=env, capture_output=True, timeout=30)
    facts.update(confirmed=accepted.returncode == 0, vault_removed=not vault.exists(),
                 identity_removed=not identity.exists())
    with _application(args, profile, reopen=True) as app:
        items = _api(app, f"/v1/projects/{project}/secrets", (200,)).get("secrets", [])
        saved = _api(app, f"/v1/sessions/{session}", (200,))
        facts.update(selected_session_preserved=saved.get("id") == session,
                     original_unavailable=len(items) == 1 and items[0].get("reference") == reference
                     and items[0].get("state") == "unavailable")
    facts["neighbor_intact"] = reopens(args, scratch / "neighbor", neighbor)
    expected = dict.fromkeys(facts, True)
    grade = Grade("pass", "confirmed_reset_verified") if facts == expected else Grade("fail", "confirmed_reset_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts,
                           [("selected", session), ("neighbor", neighbor[1])])
