"""Verify an installed development command can be stopped without changing confinement."""
from __future__ import annotations

import os
from pathlib import Path
import shlex
import sys
import time
import uuid

from .desktop_processes_gui import _wait_for_json_witness, _wait_processes_gone
from .desktop_ui import DesktopUI
from .lifecycle import SCRIPT, capture, cleanup, state
from .profile_observer import sessions_for_project
from .provider import ProviderFixture
from .records import CaseFailed
from .ui_adapter import GuiToolTurn


def _idle(app, turn):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        app.require_running()
        sessions = sessions_for_project(app, turn.observations['project_id'])
        if any(row['id'] == turn.session_id and row['status'] == 'idle' for row in sessions):
            return
        time.sleep(0.1)
    raise CaseFailed('installed development chat did not settle before stopping its background command')


def _probe(app, workspace: Path, script: str, host_namespace: int) -> dict:
    nonce = uuid.uuid4().hex
    fixture = workspace / 'development-probe.py'
    fixture.write_text(script, encoding='utf-8')
    command = shlex.join([str(Path(sys.executable).resolve()), '-I', str(fixture), nonce])
    with ProviderFixture.gui([{'name': 'command', 'arguments': {'command': command}}]) as provider:
        with GuiToolTurn(app, provider, workspace) as turn:
            turn.submit()
            results = turn.wait()
            if len(results) != 1 or results[0]['outcome'] != 'completed':
                raise CaseFailed('ordinary installed development probe did not complete')
            _idle(app, turn)
            if provider.errors:
                raise CaseFailed('ordinary installed development probe received a fixture provider error')
    observation = _wait_for_json_witness(workspace / 'dev-probe.json')
    if (observation.get('nonce') != nonce or observation.get('uid') != os.getuid()
            or type(observation.get('pid_namespace')) is not int
            or observation['pid_namespace'] == host_namespace):
        raise CaseFailed('installed development probe ran outside its expected confinement')
    return observation


def _cancel(app, workspace: Path) -> dict:
    fixture = workspace / 'development-stop.py'
    fixture.write_text(SCRIPT + "\n(root / 'completed.flag').touch()\n", encoding='utf-8')
    command = shlex.join([str(Path(sys.executable).resolve()), '-I', str(fixture), 'primary'])
    arguments = {'command': command, 'background': True, 'wait_ms': 1}
    members = []
    try:
        with ProviderFixture.gui([{'name': 'command', 'arguments': arguments}]) as provider:
            with GuiToolTurn(app, provider, workspace) as turn:
                turn.submit()
                results = turn.wait()
                if len(results) != 1 or results[0]['outcome'] != 'completed':
                    raise CaseFailed('installed development background command did not start')
                witness = _wait_for_json_witness(workspace / 'qualification-observation.json')
                started = time.monotonic()
                members = capture(witness, host_execution=False)
                if len(members) != 1:
                    raise CaseFailed('installed development command lacked its live confined process')
                _idle(app, turn)
                with DesktopUI(app) as ui:
                    stop = ui.find(ui.api.ROLE_PUSH_BUTTON, 'Stop')
                    if state(members[0]) is None or time.monotonic() - started >= 30:
                        raise CaseFailed('installed background process ceased before the measured Stop action')
                    action = stop.queryAction()
                    if action.nActions != 1 or action.doAction(0) is not True:
                        raise CaseFailed('installed action card refused to stop its background command')
                if _wait_processes_gone(members, timeout=10):
                    raise CaseFailed('installed Stop left its exact background process running')
                (workspace / 'qualification-release').touch(exist_ok=False)
                if (workspace / 'completed.flag').exists() or provider.errors:
                    raise CaseFailed('stopped installed development command published output or the fixture failed')
                return {'session_id': turn.session_id, 'confined_namespace': witness['namespace'],
                        'stopped_via_action_card': True, 'process_reaped': True, 'completion_absent': True}
    finally:
        cleanup(members)


def exercise(app, root: Path, probe_script: str, host_namespace: int, observations: dict):
    for phase in ('before', 'stop', 'after'):
        (root / phase).mkdir()
    observations['confinement_probe_before'] = _probe(app, root / 'before', probe_script, host_namespace)
    observations['no_silent_escalation_before'] = True
    observations['background_process'] = _cancel(app, root / 'stop')
    observations['incomplete_output_refused'] = True
    observations['confinement_probe_after'] = _probe(app, root / 'after', probe_script, host_namespace)
    observations['no_silent_escalation_after'] = True
    health = app.request('GET', '/health')
    observations['engine_health_after_cancel'] = {'status': health['status']}
    if health['status'] != 200:
        raise CaseFailed('installed development engine was unhealthy after cancellation')
