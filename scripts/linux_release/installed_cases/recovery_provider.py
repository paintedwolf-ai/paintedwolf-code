"""A released profile's nonsecret provider definition and its later device-only credential."""
import json
import os
import time
from uuid import uuid4

from .desktop_ui import DesktopUI
from .provider import MODEL
from .recovery_key_field import RecoveryKeyField
from .provider_onboarding import credential_turn
from .records import CaseFailed
from .ui_adapter import dismiss_first_run_gate, open_ai_providers_settings


def seed_definition(directory, provider):
    instance = "recovery-" + uuid4().hex
    label = "Recovered provider " + uuid4().hex
    entry = {"id": instance, "label": label, "kind": "litellm-proxy", "base_url": provider.base_url,
             "requires_api_key": True, "models": [{"id": MODEL}]}
    path = directory / "providers.local.yaml"
    if path.read_bytes() != b"providers: []\n":
        raise CaseFailed("released provider fixture differs from its expected empty list")
    path.write_text(json.dumps({"providers": [entry]}))
    policy = directory / "model-policy.yaml"
    with os.fdopen(os.open(policy, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as output:
        json.dump({"coordinator": {"provider_id": instance, "model": MODEL}}, output)
    return label, instance


def unique_control(ui, roles, matches, description, timeout=10):
    deadline = time.monotonic() + timeout
    while True:
        controls = [node for _, window in ui.windows() for node in ui.descendants(window)
                    if node.getRole() in roles and ui.visible(node) and isinstance(node.name, str)
                    and matches(node.name)]
        if len(controls) == 1:
            return controls[0]
        if controls or time.monotonic() >= deadline:
            raise CaseFailed(f"expected one visible {description} in the installed window, found {len(controls)}")
        time.sleep(0.15)


def save_and_use(app, provider, definition):
    label, instance = definition
    with DesktopUI(app) as ui:
        dismiss_first_run_gate(ui)
        open_ai_providers_settings(ui)
        row = unique_control(ui, {ui.api.ROLE_PUSH_BUTTON, ui.api.ROLE_TOGGLE_BUTTON},
                             lambda name: name.startswith(label), "fixture provider row")
        if row.queryAction().doAction(0) is not True:
            raise CaseFailed("installed provider row refused opening its details")
        ui.find(ui.api.ROLE_PUSH_BUTTON, "Save key")
        role = ui.api.ROLE_PASSWORD_TEXT
        field = unique_control(ui, {role}, lambda name: "API key" in name, "provider API key field")
        field_name = field.name
    with RecoveryKeyField(app, instance) as target:
        target.save_fixture_key(field_name)
    return {"provider_id": instance, "provider_label": label,
            "engine_pid": app.observations["engine_identity"]["pid"], "turn": credential_turn(app, provider, instance)}
