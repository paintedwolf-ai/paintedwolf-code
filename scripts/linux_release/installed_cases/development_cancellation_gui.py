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


def _card_stop(ui, card, deadline, trace=None):
    """Return the one Stop in the nearest container of the expanded card's body.

    The card's disclosure button and body are siblings at a depth the toolkit
    decides, so search outward and stop at the first container holding a Stop.
    That container must expand no other disclosure, so the Stop is this card's.
    WebKitGTK may leave freshly revealed controls without STATE_SHOWING, so a
    visible Stop inside the card qualifies.
    """
    ancestor = card.parent
    for level in range(6):
        if ancestor is None:
            return None
        stops, expanded = [], []
        for node in ui.descendants(ancestor, deadline):
            if node.getRole() != ui.api.ROLE_PUSH_BUTTON:
                continue
            if node.name == 'Stop' and ui.visible(node, require_showing=False):
                stops.append(node)
            elif node.name != card.name and node.getState().contains(ui.api.STATE_EXPANDED):
                expanded.append(node)
        if stops:
            if trace is not None and len(trace) < 8:
                trace.append({'level': level, 'stops': len(stops), 'other_expanded': len(expanded)})
            return stops[0] if len(stops) == 1 and not expanded else None
        ancestor = ancestor.parent
    if trace is not None and len(trace) < 8:
        trace.append({'level': None, 'stops': 0, 'card_body': _card_outline(ui, card, deadline)})
    return None


def _card_outline(ui, card, deadline, levels=3, limit=40):
    """Bounded role/name/text outline around a card that offered no Stop (diagnostic only)."""
    ancestor = card
    for _ in range(levels):
        if ancestor.parent is None:
            break
        ancestor = ancestor.parent
    rows = []
    for node in ui.descendants(ancestor, deadline):
        if len(rows) >= limit:
            break
        try:
            role = node.getRoleName()
            name = (node.name or '')[:60]
            text = ''
            if not node.childCount:
                try:
                    query = node.queryText()
                    text = query.getText(0, min(query.characterCount, 60))
                except Exception:
                    text = ''
            if name or text:
                rows.append({'role': role, 'name': name, 'text': text})
        except Exception:
            continue
    return rows


def _action_card_stop(ui, command):
    """Open the exact command's activity card and return its Stop.

    The same command can appear both in the transcript and under Running
    programs; each card controls the same job handle, so any one qualifies.
    """
    deadline = time.monotonic() + 20
    opened = {'group': 0, 'card': 0}
    facts, searches, counts = [], [], []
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
                    if (group or target) and ui.visible(node, require_showing=False):
                        rows.append((node, group, target))
                    if len(facts) < 24 and (name.startswith('Running programs') or 'development-stop.py' in name):
                        fact = {'group': parts[0] == 'Running programs', 'running': 'running' in parts,
                                'target': target, 'fixture': 'development-stop.py' in name,
                                'parts_count': len(parts), 'showing': ui.visible(node),
                                'expanded': node.getState().contains(ui.api.STATE_EXPANDED)}
                        if fact not in facts:
                            facts.append(fact)
            is_open = lambda node: node.getState().contains(ui.api.STATE_EXPANDED)
            cards = [(n, is_open(n)) for n, _, target in rows if target]
            groups = [n for n, group, _ in rows if group]
            expanded = [n for n, open_ in cards if open_]
            collapsed = [n for n, open_ in cards if not open_]
            census = {'cards': len(cards), 'expanded_cards': len(expanded), 'groups': len(groups)}
            if len(counts) < 8 and (not counts or counts[-1] != census):
                counts.append(census)
            for card in expanded:
                stop = _card_stop(ui, card, deadline, searches)
                if stop is not None:
                    return stop
            key, candidates = ('card', collapsed) if cards else ('group', [n for n in groups if not is_open(n)])
            if candidates and opened[key] < 3:
                action = candidates[0].queryAction()
                if action.nActions == 1 and action.doAction(0) is True:
                    opened[key] += 1
        except CaseUnavailable:
            break
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(0.25)
    error = CaseFailed('owned running command did not expose its public Stop action')
    error.observations = {'cancellation_disclosures': {'opened': opened, 'facts': facts,
                                                       'censuses': counts, 'stop_searches': searches}}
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
        observations['provider_errors'] = list(provider.errors)
        if provider.turn_errors():
            raise CaseFailed('installed development provider recorded a fixture error')
    health = app.request('GET', '/health')
    observations['engine_health_after_cancel'] = {'status': health['status']}
    if health['status'] != 200:
        raise CaseFailed('installed development engine was unhealthy after cancellation')
