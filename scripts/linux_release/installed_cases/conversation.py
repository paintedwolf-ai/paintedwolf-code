"""Normal owned-window provider setup with independent installed API witnesses."""
from __future__ import annotations

from contextlib import ExitStack
from pathlib import Path
import re
import time
import uuid

from .records import launch_observation
from .app import InstalledApp
from .conversation_gui import (
    approvals_and_mcp_protected_gui,
    chat_and_workflow_protected_gui,
    restart_and_reconnect_protected_gui,
)
from .desktop_ui import DesktopUI, interactive_window
from .provider import ProviderFixture
from .providers.onboarding import first_credential_turn, reconnect_credential_turn
from .records import CaseFailed, CaseUnavailable, require_complete_capture, retain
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
        ui.click('OpenAI-compatible', require_showing=False, dialog_name='Add an AI provider')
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


def chat_and_workflow(binding: dict) -> tuple[str, dict, dict]:
    """Run a deterministic ProviderFixture tool workflow through InstalledApp + ToolTurn."""
    import tempfile
    from .workflow import ToolTurn, wait_settled
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix='pw-chat-workflow-') as directory:
        with ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}]) as provider:
            try:
                with app:
                    window = interactive_window(app)
                    if app.observations.get('private_api_available') is False:
                        return 'unverified', {
                            'reason': 'chat-workflow-requires-private-api-or-atspi-turn-adapter',
                            'interactive_window': window,
                        }, app.streams()
                    with ToolTurn(app, provider, Path(directory)) as turn:
                        turn.submit()
                        results = turn.wait(timeout=60)
                        wait_settled(app, turn.session_id)
                    capture_ok = app.observations.get('capture_complete') is True and not app.observations.get('output_limit')
                    passed = bool(results) and all(row.get('outcome') == 'completed' for row in results) and capture_ok
                    return ('passed' if passed else 'failed', {
                        'interactive_window': window,
                        'turn': turn.observations,
                        'provider_requests': provider.observations,
                    }, app.streams())
            finally:
                app.stop()


def approvals_and_mcp(binding: dict) -> tuple[str, dict, dict]:
    """Verify InstalledApp health and fail closed when disposable MCP server fixture is absent."""
    app = InstalledApp(binding)
    try:
        with app:
            window = interactive_window(app)
            health = app.request('GET', '/health')
            if health.get('status') != 200:
                return 'failed', {
                    'reason': 'installed-app-health-failed',
                    'interactive_window': window,
                    'health_status': health.get('status'),
                }, app.streams()
            return 'unverified', {
                'reason': 'disposable-mcp-server-and-approval-fixture-required',
                'interactive_window': window,
                'health_status': health.get('status'),
            }, app.streams()
    finally:
        app.stop()


def restart_and_reconnect(binding: dict) -> tuple[str, dict, dict]:
    """Verify process restart + session continuity across two InstalledApp lifecycles."""
    import tempfile
    from .workflow import ToolTurn, wait_settled
    app1 = InstalledApp(binding)
    session_id = None
    pre_turn_completed = False
    with tempfile.TemporaryDirectory(prefix='pw-restart-reconnect-') as directory:
        with ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}]) as provider:
            try:
                with app1:
                    w1 = interactive_window(app1)
                    h1 = app1.request('GET', '/health')
                    rev1 = (h1.get('body') or {}).get('store_revision')
                    pid1 = (app1.observations.get('engine_identity') or {}).get('pid')
                    if app1.observations.get('private_api_available') is not False:
                        with ToolTurn(app1, provider, Path(directory)) as turn:
                            session_id = turn.session_id
                            turn.submit()
                            turn_results = turn.wait(timeout=60)
                            wait_settled(app1, session_id)
                            pre_turn_completed = bool(turn_results) and all(
                                row.get('outcome') == 'completed' for row in turn_results
                            )
                    streams1 = app1.streams()
            finally:
                app1.stop()
    app2 = InstalledApp(binding)
    session_retained = False
    try:
        with app2:
            w2 = interactive_window(app2)
            h2 = app2.request('GET', '/health')
            rev2 = (h2.get('body') or {}).get('store_revision')
            pid2 = (app2.observations.get('engine_identity') or {}).get('pid')
            if session_id is not None and app2.observations.get('private_api_available') is not False:
                res = accepted(app2, 'GET', '/v1/sessions/' + session_id, None, {200})
                session_retained = res.get('id') == session_id
            streams2 = app2.streams()
    finally:
        app2.stop()
    captures_ok = (
        app1.observations.get('capture_complete') is True and not app1.observations.get('output_limit')
        and app2.observations.get('capture_complete') is True and not app2.observations.get('output_limit')
    )
    process_restarted = (
        h1.get('status') == 200 and h2.get('status') == 200
        and isinstance(rev1, int) and isinstance(rev2, int) and rev2 >= rev1
        and pid1 != pid2
        and isinstance(w1, dict) and w1.get('visible') is True
        and isinstance(w2, dict) and w2.get('visible') is True
        and captures_ok
    )
    observations = {
        'first_launch': launch_observation(h1, rev1, pid1),
        'second_launch': launch_observation(h2, rev2, pid2),
        'process_restarted': process_restarted,
        'pre_restart_session_id': session_id,
        'pre_restart_turn_completed': pre_turn_completed,
        'pre_restart_session_retained': session_retained,
    }
    streams = {**{'first-' + k: v for k, v in streams1.items()}, **{'second-' + k: v for k, v in streams2.items()}}
    if not process_restarted:
        return 'failed', observations, streams
    if session_id is None:
        observations['reason'] = 'pre-restart-conversation-continuity-unverified'
        return 'unverified', observations, streams
    return ('passed' if (pre_turn_completed and session_retained) else 'failed', observations, streams)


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
    credential = None
    status = 'unverified'
    # The provider fixture accepts only a fixed ordinary tool invocation; this
    # scenario adds it through the UI and never invokes a real model.
    with ExitStack() as fixtures:
        calls = [{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}]
        provider = fixtures.enter_context(ProviderFixture(calls))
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
                    if not observations_cleanup:
                        raise CaseFailed('installed app UI failed to remove temporary keyless provider')
                    keyed = fixtures.enter_context(ProviderFixture.gui(calls))
                    credential = first_credential_turn(app, keyed)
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
        if credential is not None:
            streams = require_complete_capture(app, 'installed onboarding app lost its bounded process capture')
            reconnect, second_streams = reconnect_credential_turn(binding, keyed, credential)
            observations.update({'credential_setup': credential, 'reconnect': reconnect})
            observations['sub_assertions'].update({
                'default_selection_observed': credential['model_selection']['default_selection_observed'],
                'first_turn_observed': True,
                'credential_provider_reconnect_observed': True,
            })
            observations['remaining_requirements'] = []
            status = 'passed'
            streams = {**{'first-' + k: v for k, v in streams.items()},
                       **{'second-' + k: v for k, v in second_streams.items()}}
        else:
            streams = app.streams()
    return retain(binding, capability, case, root, status, observations, streams)
