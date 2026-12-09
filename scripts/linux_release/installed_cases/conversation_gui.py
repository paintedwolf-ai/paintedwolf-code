"""Protected GUI session drivers for conversation/* cases (zero private API token).

Uses ordinary AT-SPI UI interactions (GuiToolTurn) and read-only profile_observer
witnesses so shipped pw-launch sessions with private_api_available=False execute
real product turns without weakening the credential boundary.

Per Coordinator Decisions 080 and 083:
- Explicitly distinguishes an ordinary command tool turn from separate multi-step
  workflow behavior or live stream reconnect behavior.
- Fails closed to 'failed' on broken app behavior (tool error, session stuck
  non-idle, lost session across restart, unhealthy engine).
- Keeps 'unverified' until every sub-assertion required by the case is observed.
"""
from __future__ import annotations

from pathlib import Path
import tempfile
import time

from . import conversation_workflow
from .app import InstalledApp
from .conversation_reconnect import ReconnectProvider, reconnect_during_turn
from .stream_diagnostics import desktop_performance_capture
from .desktop_ui import interactive_window
from .profile_observer import invocations, project_for_owned_root, sessions_for_project
from .provider import ProviderFixture
from .ui_adapter import GuiToolTurn


def _wait_session_idle(app, project_id: str, session_id: str, timeout: float = 30.0) -> tuple[bool, str | None]:
    """Poll read-only profile_observer until the given session settles to 'idle'."""
    deadline = time.monotonic() + timeout
    last_status: str | None = None
    while time.monotonic() < deadline:
        rows = sessions_for_project(app, project_id)
        for row in rows:
            if row.get('id') == session_id:
                last_status = row.get('status')
                if last_status == 'idle':
                    return True, last_status
                if last_status == 'error':
                    return False, last_status
        time.sleep(0.1)
    return False, last_status


def chat_and_workflow_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Exercise a chat turn and the ambient workflow using the installed desktop."""
    app = InstalledApp(binding)
    checks = {'ordinary_command_tool_turn_observed': False, 'session_settled_idle_observed': False,
              'multi_step_workflow_behavior_observed': False}
    facts = {'via': 'protected_gui_atspi', 'sub_assertions': checks}
    with tempfile.TemporaryDirectory(prefix='pw-gui-chat-') as directory:
        project_dir = Path(directory).resolve()
        with ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}]) as provider:
            try:
                with app:
                    facts['interactive_window'] = interactive_window(app)
                    health = app.request('GET', '/health')
                    facts['health_status'] = health.get('status')
                    if health.get('status') != 200:
                        raise ValueError('installed-app-health-failed')
                    label = 'Read the installed workflow fixture'
                    with GuiToolTurn(app, provider, project_dir) as turn:
                        facts['turn'] = turn.observations
                        project = turn.observations['project_id']
                        before = conversation_workflow.snapshot(app, turn.session_id, project, label)
                        facts['workflow'] = {'before_chat': before}
                        turn.submit()
                        results = turn.wait(timeout=60)
                        idle, facts['session_final_status'] = _wait_session_idle(app, project, turn.session_id)
                        command = bool(results) and all(row.get('outcome') == 'completed' for row in results)
                        checks.update(ordinary_command_tool_turn_observed=command, session_settled_idle_observed=idle)
                        if command and idle:
                            complete, facts['workflow'] = conversation_workflow.verify(
                                turn, provider, label, before, _wait_session_idle)
                            checks['multi_step_workflow_behavior_observed'] = complete
            except (ValueError, OSError, TimeoutError, RuntimeError) as error:
                facts['error'] = str(error)
            finally:
                app.stop()
            facts['provider_requests'] = provider.observations
            facts['provider_errors'] = list(provider.errors)
    facts['capture_complete'] = app.observations.get('capture_complete') is True and not app.observations.get('output_limit')
    passed = (all(checks.values()) and not facts['provider_errors'] and facts['capture_complete'] and 'error' not in facts)
    return ('passed' if passed else 'failed'), facts, app.streams()


def restart_and_reconnect_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Run a protected GUI turn, restart InstalledApp, and verify durable session via profile_observer."""
    with tempfile.TemporaryDirectory(prefix='pw-gui-restart-') as directory:
        root = Path(directory).resolve()
        project_dir = root / ('original-' + root.name)
        other_project = root / ('other-' + root.name)
        project_dir.mkdir()
        other_project.mkdir()
        app1 = InstalledApp(binding)
        with desktop_performance_capture(binding), ReconnectProvider() as provider:
            try:
                with app1:
                    w1 = interactive_window(app1)
                    h1 = app1.request('GET', '/health')
                    rev1 = (h1.get('body') or {}).get('store_revision')
                    pid1 = (app1.observations.get('engine_identity') or {}).get('pid')
                    with GuiToolTurn(app1, provider, project_dir) as turn:
                        submitted_at = time.time()
                        turn.submit()
                        reconnect = reconnect_during_turn(turn, provider, other_project, submitted_at)
                        results = turn.wait(timeout=60)
                        project_id = turn.observations['project_id']
                        session_id = turn.session_id
                        settled_idle, _ = _wait_session_idle(app1, project_id, session_id)
                    streams1 = app1.streams()
            finally:
                app1.stop()

        turn_ok = (len(results) == 1 and results[0].get('tool') == 'command'
                   and results[0].get('outcome') == 'completed' and bool(results[0].get('message_id'))
                   and bool(results[0].get('tool_call_id')) and settled_idle)

        app2 = InstalledApp(binding)
        try:
            with app2:
                w2 = interactive_window(app2)
                h2 = app2.request('GET', '/health')
                rev2 = (h2.get('body') or {}).get('store_revision')
                pid2 = (app2.observations.get('engine_identity') or {}).get('pid')
                restored_project = project_for_owned_root(app2, project_dir)
                restored_sessions = (
                    sessions_for_project(app2, restored_project['project_id'])
                    if restored_project and restored_project.get('project_id') == project_id
                    else []
                )
                session_retained = any(row.get('id') == session_id for row in restored_sessions)
                transcript_retained = (session_retained and turn_ok
                                       and invocations(app2, session_id, ['command']) == results)
                streams2 = app2.streams()
        finally:
            app2.stop()

    process_restarted = (
        h1.get('status') == 200 and h2.get('status') == 200
        and type(rev1) is int and type(rev2) is int and rev2 >= rev1
        and type(pid1) is int and type(pid2) is int and pid1 > 0 and pid2 > 0 and pid1 != pid2
        and isinstance(w1, dict) and w1.get('visible') is True
        and isinstance(w2, dict) and w2.get('visible') is True
    )
    observations = {
        'via': 'protected_gui_atspi',
        'first_launch': {'health_status': h1.get('status'), 'store_revision': rev1, 'engine_pid': pid1},
        'second_launch': {'health_status': h2.get('status'), 'store_revision': rev2, 'engine_pid': pid2},
        'project_id': project_id,
        'pre_restart_session_id': session_id,
        'process_restarted': process_restarted,
        'pre_restart_session_retained': session_retained,
        'same_command_result_after_restart': transcript_retained,
        'live_stream_reconnect': reconnect,
        'sub_assertions': {
            'pre_restart_gui_turn_observed': turn_ok,
            'post_restart_session_retained_observed': session_retained,
            'live_stream_reconnect_observed': reconnect['live_stream_reopened_before_completion'],
        },
    }
    streams = {**{'first-' + k: v for k, v in streams1.items()}, **{'second-' + k: v for k, v in streams2.items()}}
    if not (process_restarted and turn_ok and transcript_retained
            and reconnect.get('live_stream_reopened_before_completion') is True):
        observations['reason'] = 'protected-gui-restart-continuity-failed'
        return 'failed', observations, streams
    return 'passed', observations, streams


def approvals_and_mcp_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Verify protected GUI launch and fail closed while disposable MCP fixture is absent."""
    app = InstalledApp(binding)
    try:
        with app:
            window = interactive_window(app)
            health = app.request('GET', '/health')
            if health.get('status') != 200:
                return 'failed', {
                    'via': 'protected_gui_atspi',
                    'reason': 'installed-app-health-failed',
                    'interactive_window': window,
                    'health_status': health.get('status'),
                }, app.streams()
            return 'unverified', {
                'via': 'protected_gui_atspi',
                'reason': 'disposable-mcp-server-and-approval-fixture-required',
                'interactive_window': window,
                'health_status': health.get('status'),
                'sub_assertions': {
                    'protected_gui_launch_observed': True,
                    'tool_approval_prompt_observed': False,
                    'disposable_mcp_server_tool_observed': False,
                },
                'remaining_requirements': ['tool-approval-prompt', 'disposable-mcp-server-tool'],
            }, app.streams()
    finally:
        app.stop()
