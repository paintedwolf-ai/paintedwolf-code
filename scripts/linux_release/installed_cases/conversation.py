"""Normal owned-window provider setup with independent installed API witnesses."""
from __future__ import annotations

from pathlib import Path
import re
import time
import uuid

from .app import InstalledApp
from .conversation_gui import (
    approvals_and_mcp_protected_gui,
    chat_and_workflow_protected_gui,
    restart_and_reconnect_protected_gui,
)
from .desktop_ui import DesktopUI, interactive_window
from .provider import ProviderFixture
from .records import CaseUnavailable, retain
from .ui_adapter import add_keyless_provider_via_ui, remove_provider_via_ui
from .workflow import accepted


def provider_record(app, label: str, endpoint: str) -> dict | None:
    document = accepted(app, 'GET', '/v1/providers', None, {200})
    rows = document.get('providers')
    if not isinstance(rows, list) or len(rows) > 256 or any(not isinstance(row, dict) for row in rows):
        raise ValueError('installed provider inventory exceeds its typed bound')
    matches = [row for row in rows if row.get('label') == label]
    if len(matches) > 1:
        raise ValueError('normal provider setup created ambiguous identity')
    if not matches:
        return None
    row = matches[0]
    if (not isinstance(row.get('id'), str) or re.fullmatch(r'[a-zA-Z0-9_.-]{1,128}', row['id']) is None
            or row.get('kind') != 'openai-compatible' or row.get('base_url') != endpoint
            or row.get('configured') is not True or row.get('requires_api_key') is not False
            or row.get('credential_present') is not False):
        raise ValueError('normal provider setup differs from its keyless fixture identity')
    return {'provider_id': row['id'], 'kind': row['kind'], 'configured': True,
            'requires_api_key': False, 'credential_present': False}


def add_keyless_provider(app, fixture) -> dict:
    label = 'Installed UI ' + uuid.uuid4().hex
    with DesktopUI(app) as ui:
        # These are the public provider picker and labeled native form controls.
        # A different screen is unavailable, never a reason to invoke a hidden route.
        ui.click('Add AI provider')
        ui.click('OpenAI-compatible')
        ui.fill(ui.api.ROLE_ENTRY, 'Name (optional)', label)
        ui.fill(ui.api.ROLE_ENTRY, 'Endpoint URL', fixture.base_url)
        ui.click('Add AI provider')
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        witness = provider_record(app, label, fixture.base_url)
        if witness is not None:
            return witness
        time.sleep(0.1)
    raise ValueError('normal provider form did not create the selected installed API identity')


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if binding.get('case_inputs', {}).get('desktop', {}) not in ({}, {'format_version': 1}):
        raise ValueError('conversation driver refuses arbitrary fixture and command inputs')
    if capability == 'conversation' and case == 'chat-and-workflow':
        status, observations, streams = chat_and_workflow_protected_gui(binding)
        return retain(binding, capability, case, root, status, observations, streams)
    if capability == 'conversation' and case == 'restart-and-reconnect':
        status, observations, streams = restart_and_reconnect_protected_gui(binding)
        return retain(binding, capability, case, root, status, observations, streams)
    if capability == 'conversation' and case == 'approvals-and-mcp':
        status, observations, streams = approvals_and_mcp_protected_gui(binding)
        return retain(binding, capability, case, root, status, observations, streams)
    if capability != 'conversation' or case != 'provider-onboarding':
        return retain(binding, capability, case, root, 'unverified',
                      {'reason': 'remaining-native-conversation-interaction-required'})
    app = InstalledApp(binding)
    # The provider fixture accepts only a fixed ordinary tool invocation; this
    # scenario adds it through the UI and never invokes a real model.
    with ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}]) as provider:
        try:
            with app:
                interactive = interactive_window(app)
                if app.observations.get('private_api_available') is False:
                    label, witness, nav = add_keyless_provider_via_ui(app, provider)
                    try:
                        observations = {'interactive': interactive, 'normal_provider_setup': witness,
                                        'provider_requests': provider.observations,
                                        'normal_onboarding_actions': nav,
                                        'via': 'atspi_ui_adapter',
                                        'sub_assertions': {
                                            'keyless_provider_setup_observed': True,
                                            'default_selection_observed': False,
                                            'first_turn_observed': False,
                                            'credential_provider_reconnect_observed': False,
                                        },
                                        'remaining_requirements': [
                                            'default-selection',
                                            'first-turn',
                                            'credential-provider-reconnect',
                                        ]}
                    finally:
                        observations_cleanup = remove_provider_via_ui(app, label)
                        observations['provider_ui_cleanup'] = observations_cleanup
                else:
                    accepted(app, 'GET', '/v1/providers', None, {200})
                    witness = add_keyless_provider(app, provider)
                    try:
                        skipped = False
                        with DesktopUI(app) as ui:
                            try:
                                ui.click('Skip')
                                skipped = True
                            except CaseUnavailable:
                                # Optional setup Skip is not completed onboarding.
                                pass
                        observations = {'interactive': interactive, 'normal_provider_setup': witness,
                                        'provider_requests': provider.observations,
                                        'normal_optional_setup_skip': skipped,
                                        'sub_assertions': {
                                            'keyless_provider_setup_observed': True,
                                            'default_selection_observed': False,
                                            'first_turn_observed': False,
                                            'credential_provider_reconnect_observed': False,
                                        },
                                        'remaining_requirements': [
                                            'default-selection',
                                            'first-turn',
                                            'credential-provider-reconnect',
                                        ]}
                    finally:
                        removed = app.request('DELETE', '/v1/providers/' + witness['provider_id'])
                        if removed['status'] != 204:
                            raise ValueError('installed UI fixture provider cleanup was refused')
        finally:
            app.stop()
    return retain(binding, capability, case, root, 'unverified', observations, app.streams())
