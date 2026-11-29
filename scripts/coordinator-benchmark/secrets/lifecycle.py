"""Exercise the supported value replacement workflow after disposable vault loss."""

from uuid import UUID

from app_journeys import _api, _application
from checker import Grade
from vault_recovery import populate


def unavailable_restore(args, scratch, tokens):
    project, _, reference, _ = populate(args, scratch, "selected", tokens["A"])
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
    return expected, grade, facts
