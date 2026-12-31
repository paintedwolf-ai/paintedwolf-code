"""Verify the installed credential-backed default on both sides of a desktop restart."""
from pathlib import Path
import tempfile

from ..app import InstalledApp
from ..profile_observer import wait_session_idle
from ..desktop_ui import interactive_window
from ..profile_observer import default_model_policy, sessions_for_project
from ..provider import MODEL
from ..records import CaseFailed, require_complete_capture
from ..ui_adapter import (GuiToolTurn, add_litellm_provider_via_ui, remove_provider_via_ui,
                          select_discovered_model_via_ui)


def credential_turn(app, provider, provider_id):
    with tempfile.TemporaryDirectory(prefix='pw-provider-onboarding-') as directory:
        turn = GuiToolTurn(app, provider, Path(directory).resolve()).open_project()
        with provider.lock:
            before = len(provider.observations)
        turn.submit()
        results = turn.wait()
        project = turn.observations['project_id']
        idle, _ = wait_session_idle(app, project, turn.session_id)
        sessions = [r for r in sessions_for_project(app, project) if r['id'] == turn.session_id]
        with provider.lock:
            requests = provider.observations[before:]
        if (not idle or len(sessions) != 1 or sessions[0]['provider_id'] not in (None, provider_id)
                or sessions[0]['model'] not in (None, MODEL) or len(results) != 1
                or results[0]['tool'] != 'command' or results[0]['outcome'] != 'completed'
                or not any(r['completed'] and r['matched_tool_names'] == ['command'] for r in requests)):
            raise CaseFailed('installed turn did not complete through the selected authenticated provider')
        return {'project_id': project, 'session_id': turn.session_id,
                'tool_call_id': results[0]['tool_call_id'], 'authenticated_requests': len(requests)}


def first_credential_turn(app, provider):
    label, witness, _ = add_litellm_provider_via_ui(app, provider)
    try:
        provider_id = witness['provider_id']
        selection = select_discovered_model_via_ui(app, label, MODEL, provider_id)
        turn = credential_turn(app, provider, provider_id)
        return {'provider_label': label, 'provider_id': provider_id, 'model_selection': selection,
                'engine_pid': app.observations['engine_identity']['pid'], 'turn': turn}
    except BaseException:
        remove_provider_via_ui(app, label)
        raise


def reconnect_credential_turn(binding, provider, first):
    with InstalledApp(binding) as app:
        removed = False
        try:
            window = interactive_window(app)
            pid = app.observations['engine_identity']['pid']
            policy = default_model_policy(app)
            if (type(pid) is not int or type(first['engine_pid']) is not int or pid == first['engine_pid']
                    or not policy or policy['provider_id'] != first['provider_id'] or policy['model'] != MODEL):
                raise CaseFailed('restarted installed app lost the selected default model')
            turn = credential_turn(app, provider, first['provider_id'])
            if turn['session_id'] == first['turn']['session_id'] or turn['project_id'] == first['turn']['project_id']:
                raise CaseFailed('reconnect reused the earlier project or session')
            result = {'engine_pid': pid, 'default_model': policy, 'turn': turn, 'window': window}
        finally:
            removed = remove_provider_via_ui(app, first['provider_label'])
        if not removed:
            raise CaseFailed('installed app UI failed to remove credential provider during cleanup')
    streams = require_complete_capture(app, 'restarted installed app lost its bounded process capture')
    return result, streams
