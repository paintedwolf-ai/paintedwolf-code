"""Verify an installed development command can be stopped without changing confinement."""
from __future__ import annotations

import os
from pathlib import Path
import shlex
import sys
import threading
import time
import uuid

from .desktop_processes_gui import _wait_for_json_witness, _wait_processes_gone
from .desktop_ui import DesktopUI, interactive_window
from .lifecycle import SCRIPT, capture, cleanup, state
from .profile_observer import invocations, sessions_for_project
from .provider import ProviderFixture
from .records import CaseFailed
from .ui_adapter import GuiToolTurn


class _CommandFixture(ProviderFixture):
    """Use one ordinary provider throughout the three observed chat turns."""

    def __init__(self):
        super().__init__([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}])
        self._plan_lock = threading.Lock()
        self.gui_purpose = True

    def select(self, arguments: dict):
        with self._plan_lock:
            self.calls = [{'name': 'command', 'arguments': arguments}]

    def completion(self, request: dict) -> dict:
        with self._plan_lock:
            return super().completion(request)


def _submit_command(turn, provider: _CommandFixture, arguments: dict) -> str:
    seen = {row['message_id'] for row in invocations(turn.app, turn.session_id, ['command'])}
    provider.select(arguments)
    turn.submit()
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        turn.app.require_running()
        rows = [row for row in invocations(turn.app, turn.session_id, ['command'])
                if row['message_id'] not in seen]
        if len(rows) == 1 and rows[0]['outcome'] == 'completed':
            return rows[0]['message_id']
        if rows:
            raise CaseFailed('installed development chat returned an unexpected command outcome')
        time.sleep(0.1)
    raise CaseFailed('installed development chat did not produce its new command receipt')


def _idle(app, turn):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        app.require_running()
        sessions = sessions_for_project(app, turn.observations['project_id'])
        if any(row['id'] == turn.session_id and row['status'] == 'idle' for row in sessions):
            return
        time.sleep(0.1)
    raise CaseFailed('installed development chat did not settle before stopping its background command')


def _probe(turn, provider: _CommandFixture, phase: str, script: str, host_namespace: int) -> dict:
    nonce = uuid.uuid4().hex
    workspace = turn.workspace
    fixture = workspace / f'development-probe-{phase}.py'
    observed = workspace / 'dev-probe.json'
    if observed.exists():
        observed.unlink()
    fixture.write_text(script, encoding='utf-8')
    command = shlex.join([str(Path(sys.executable).resolve()), '-I', str(fixture), nonce])
    receipt = _submit_command(turn, provider, {'command': command})
    _idle(turn.app, turn)
    observation = _wait_for_json_witness(observed)
    if (observation.get('nonce') != nonce or observation.get('uid') != os.getuid()
            or type(observation.get('pid_namespace')) is not int
            or observation['pid_namespace'] == host_namespace):
        raise CaseFailed('installed development probe ran outside its expected confinement')
    return {**observation, 'message_id': receipt}


def _cancel(turn, provider: _CommandFixture) -> dict:
    workspace = turn.workspace
    fixture = workspace / 'development-stop.py'
    fixture.write_text(SCRIPT + "\n(root / 'completed.flag').touch()\n", encoding='utf-8')
    command = shlex.join([str(Path(sys.executable).resolve()), '-I', str(fixture), 'primary'])
    arguments = {'command': command, 'background': True, 'wait_ms': 1}
    members = []
    try:
        receipt = _submit_command(turn, provider, arguments)
        witness = _wait_for_json_witness(workspace / 'qualification-observation.json')
        started = time.monotonic()
        members = capture(witness, host_execution=False)
        if len(members) != 1:
            raise CaseFailed('installed development command lacked its live confined process')
        _idle(turn.app, turn)
        with DesktopUI(turn.app) as ui:
            stop = ui.find(ui.api.ROLE_PUSH_BUTTON, 'Stop')
            if state(members[0]) is None or time.monotonic() - started >= 30:
                raise CaseFailed('installed background process ceased before the measured Stop action')
            action = stop.queryAction()
            if action.nActions != 1 or action.doAction(0) is not True:
                raise CaseFailed('installed action card refused to stop its background command')
        if _wait_processes_gone(members, timeout=10):
            raise CaseFailed('installed Stop left its exact background process running')
        (workspace / 'qualification-release').touch(exist_ok=False)
        if (workspace / 'completed.flag').exists():
            raise CaseFailed('stopped installed development command published completion output')
        return {'session_id': turn.session_id, 'message_id': receipt, 'confined_namespace': witness['namespace'],
                'stopped_via_action_card': True, 'process_reaped': True, 'completion_absent': True}
    finally:
        cleanup(members)


def exercise(app, root: Path, probe_script: str, host_namespace: int, observations: dict):
    observations['native_window'] = interactive_window(app)
    with _CommandFixture() as provider, GuiToolTurn(app, provider, root) as turn:
        observations['confinement_probe_before'] = _probe(turn, provider, 'before', probe_script, host_namespace)
        observations['no_silent_escalation_before'] = True
        observations['background_process'] = _cancel(turn, provider)
        observations['incomplete_output_refused'] = True
        observations['confinement_probe_after'] = _probe(turn, provider, 'after', probe_script, host_namespace)
        observations['no_silent_escalation_after'] = True
        if provider.errors:
            raise CaseFailed('installed development provider recorded a fixture error')
    health = app.request('GET', '/health')
    observations['engine_health_after_cancel'] = {'status': health['status']}
    if health['status'] != 200:
        raise CaseFailed('installed development engine was unhealthy after cancellation')
