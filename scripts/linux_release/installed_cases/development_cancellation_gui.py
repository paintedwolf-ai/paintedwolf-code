"""Verify an installed development command can be stopped without changing confinement."""
from __future__ import annotations

import os
from pathlib import Path
import shlex
import sys
import time
import uuid

from .development_command import PlannedCommandFixture, submit_command
from .desktop_processes_gui import _wait_for_json_witness, _wait_processes_gone
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .lifecycle import SCRIPT, capture, cleanup, state
from .profile_observer import sessions_for_project
from .records import CaseFailed, CaseUnavailable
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


def _probe(turn, provider: PlannedCommandFixture, phase: str, script: str, host_namespace: int) -> dict:
    nonce = uuid.uuid4().hex
    workspace = turn.workspace
    fixture = workspace / f'development-probe-{phase}.py'
    observed = workspace / 'dev-probe.json'
    if observed.exists():
        observed.unlink()
    fixture.write_text(script, encoding='utf-8')
    command = shlex.join([str(Path(sys.executable).resolve()), '-I', str(fixture), nonce])
    receipt = submit_command(turn, provider, {'command': command})
    _idle(turn.app, turn)
    observation = _wait_for_json_witness(observed)
    if (observation.get('nonce') != nonce or observation.get('uid') != os.getuid()
            or type(observation.get('pid_namespace')) is not int
            or observation['pid_namespace'] == host_namespace):
        raise CaseFailed('installed development probe ran outside its expected confinement')
    return {**observation, 'message_id': receipt}


def _card_stop(ui, card, deadline):
    """Return the one Stop in the nearest container of the expanded card's body.

    The card's disclosure button and body are siblings at a depth the toolkit
    decides, so search outward and stop at the first container holding a Stop.
    That container must expand no other disclosure, so the Stop is this card's.
    """
    ancestor = card.parent
    for _ in range(6):
        if ancestor is None:
            return None
        stops, expanded = [], []
        for node in ui.descendants(ancestor, deadline):
            if node.getRole() != ui.api.ROLE_PUSH_BUTTON:
                continue
            if node.name == 'Stop' and ui.visible(node):
                stops.append(node)
            elif node.name != card.name and node.getState().contains(ui.api.STATE_EXPANDED):
                expanded.append(node)
        if stops:
            return stops[0] if len(stops) == 1 and not expanded else None
        ancestor = ancestor.parent
    return None


def _action_card_stop(ui, command):
    deadline = time.monotonic() + 20
    opened = set()
    facts = []
    while time.monotonic() < deadline:
        try:
            rows = []
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if node.getRole() != ui.api.ROLE_PUSH_BUTTON:
                        continue
                    name = node.name or ''
                    parts = name.split(', ')
                    group = parts[:2] == ['Running programs', 'running']
                    target = command in parts or command + ' &' in parts
                    if (group or target or name == 'Stop') and ui.visible(node):
                        rows.append((node, group, target, name == 'Stop'))
                    if len(facts) < 24 and (name.startswith('Running programs') or 'development-stop.py' in name):
                        fact = {'group': parts[0] == 'Running programs', 'running': 'running' in parts,
                                'target': target, 'fixture': 'development-stop.py' in name,
                                'parts_count': len(parts), 'showing': ui.visible(node)}
                        if fact not in facts:
                            facts.append(fact)
            cards = [n for n, _, target, _ in rows if target]
            groups = [n for n, group, _, _ in rows if group]
            if len(cards) == 1 and cards[0].getState().contains(ui.api.STATE_EXPANDED):
                stop = _card_stop(ui, cards[0], deadline)
                if stop is not None:
                    return stop
            key, candidates = ('card', cards) if cards else ('group', groups)
            if len(candidates) == 1 and key not in opened:
                candidate = candidates[0]
                if not candidate.getState().contains(ui.api.STATE_EXPANDED):
                    action = candidate.queryAction()
                    if action.nActions == 1 and action.doAction(0) is True:
                        opened.add(key)
        except CaseUnavailable:
            break
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(0.1)
    error = CaseFailed('owned running command did not expose its public Stop action')
    error.observations = {'cancellation_disclosures': {'opened': sorted(opened), 'facts': facts}}
    raise error


def _cancel(turn, provider: PlannedCommandFixture) -> dict:
    workspace = turn.workspace
    fixture = workspace / 'development-stop.py'
    fixture.write_text(SCRIPT + "\n(root / 'completed.flag').touch()\n", encoding='utf-8')
    command = shlex.join([str(Path(sys.executable).resolve()), '-I', str(fixture), 'primary'])
    arguments = {'command': command + ' &'}
    members = []
    try:
        receipt = submit_command(turn, provider, arguments)
        witness = _wait_for_json_witness(workspace / 'qualification-observation.json')
        started = time.monotonic()
        members = capture(witness, host_execution=False)
        if len(members) != 1:
            raise CaseFailed('installed development command lacked its live confined process')
        _idle(turn.app, turn)
        with DesktopUI(turn.app) as ui:
            stop = _action_card_stop(ui, command)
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
    with PlannedCommandFixture() as provider, GuiToolTurn(app, provider, root) as turn:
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
