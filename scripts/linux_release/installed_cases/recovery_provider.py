"""A released profile's nonsecret provider definition and its later device-only credential."""
import json
import os
from uuid import uuid4

from .desktop_ui import DesktopUI
from .provider import GUI_API_KEY, MODEL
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


def unique_control(ui, role, matches):
    names = [node.name for _, window in ui.windows() for node in ui.descendants(window)
             if node.getRole() == role and ui.visible(node) and isinstance(node.name, str) and matches(node.name)]
    if len(names) != 1:
        raise CaseFailed("expected one visible recovery provider control in the installed window")
    return names[0]


def save_and_use(app, provider, definition):
    label, instance = definition
    with DesktopUI(app) as ui:
        dismiss_first_run_gate(ui)
        open_ai_providers_settings(ui)
        row = unique_control(ui, ui.api.ROLE_PUSH_BUTTON, lambda name: name == label or name.startswith(label + " "))
        ui.click(row)
        ui.find(ui.api.ROLE_PUSH_BUTTON, "Save key")
        role = ui.api.ROLE_PASSWORD_TEXT
        field = unique_control(ui, role, lambda name: "API key" in name and "No key saved" in name)
        ui.fill(role, field, GUI_API_KEY)
        ui.click("Save key")
    return {"provider_id": instance, "provider_label": label,
            "engine_pid": app.observations["engine_identity"]["pid"], "turn": credential_turn(app, provider, instance)}
