"""Run the sealed desktop's remote-builder exercise against a selected native Nix installation."""
import json
import re
import shlex
import sys
import tempfile
import uuid
from pathlib import Path

from ...campaign.runtime import file_identity
from ..app import InstalledApp
from ..conversation_gui import _wait_session_idle
from ..gui_host_approval import approve_gui_host_once
from ..nix_remote import SCRIPT, select, successful
from ..nix_workflows import witness
from ..development_command import PlannedCommandFixture
from ..records import CaseFailed
from ..ui_adapter import GuiToolTurn
from .nix_receipt import command_receipt


def native_binding(binding):
    from ..package_development import native_nix_client
    program = native_nix_client()
    identity = file_identity(program)
    return {**binding, 'payload': {**binding.get('payload', {}),
                                   'nix_client': {'path': str(program), 'sha256': identity['sha256']}}}


def command(fixture, nonce, mode):
    remote = fixture['remote_builder']
    selected = {'client': {'path': fixture['client']['path']},
                'remote_builder': {key: remote[key] for key in ('uri', 'ssh_key', 'known_hosts', 'output', 'derivation')}}
    return shlex.join([str(Path(sys.executable).resolve()), '-I', '-c', SCRIPT, nonce, mode,
                       json.dumps(selected, separators=(',', ':'), sort_keys=True)])


def approve_remote_once(turn, arguments, nonce):
    def validate(current, request):
        fixture, _ = select(native_binding(current.app.binding))
        if (re.fullmatch('[0-9a-f]{32}', nonce) is None
                or request != {'command': command(fixture, nonce, 'approved'), 'capability_request': {'host_execution': True}}):
            raise ValueError('remote Nix approval differs from the selected immutable fixture command')
    return approve_gui_host_once(turn, arguments, validate)


def run_phase(turn, provider, fixture, mode):
    nonce = uuid.uuid4().hex
    arguments = {'command': command(fixture, nonce, mode)}
    if mode == 'approved':
        arguments['capability_request'] = {'host_execution': True}
    provider.select(arguments)
    start = len(provider.observations)
    turn.submit()
    if mode == 'approved':
        approve_remote_once(turn, arguments, nonce)
    calls = [row for row in turn.wait(timeout=240) if row.get('tool') == 'command']
    if len(calls) != 1 or calls[0].get('outcome') != 'completed':
        raise CaseFailed('installed remote builder command did not complete')
    project_id = turn.observations['project_id']
    invocation = command_receipt(turn.app, project_id, turn.session_id, calls[0].get('tool_call_id'))
    if not _wait_session_idle(turn.app, project_id, turn.session_id)[0]:
        raise CaseFailed('installed remote builder session did not settle')
    return {'native': witness(turn, nonce), 'turn': turn.observations, 'invocation': invocation,
            'provider': provider.observations[start:]}


def scenario(binding):
    fixture, remote = select(native_binding(binding))
    namespace = Path('/proc/self/ns/pid').stat().st_ino
    observations = {'endpoint': remote['uri'], 'server': remote['server'], 'derivation': remote['derivation'], 'phases': []}
    with tempfile.TemporaryDirectory(prefix='paintedwolf-native-ssh-') as directory, InstalledApp(binding) as app:
        ordinary = Path(directory).resolve() / 'ordinary'
        approved = ordinary.parent / 'approved'
        ordinary.mkdir(mode=0o700)
        approved.mkdir(mode=0o700)
        with PlannedCommandFixture() as provider, GuiToolTurn(app, provider, ordinary) as first:
            observations['phases'].append(run_phase(first, provider, fixture, 'ordinary'))
            second = GuiToolTurn(app, provider, approved).open_project()
            if (second.session_id == first.session_id
                    or second.observations['project_id'] == first.observations['project_id']):
                raise CaseFailed('installed remote build did not open a separate project and session')
            observations['phases'].append(run_phase(second, provider, fixture, 'approved'))
        from ..nix_fixture import load
        if load(native_binding(binding)) != fixture:
            raise ValueError('remote Nix fixture identity changed during the installed run')
        ordinary, approved = [phase['native'] for phase in observations['phases']]
        observations['app'] = app.observations
        return 'passed' if successful(ordinary, approved, remote, namespace) else 'failed', observations, app.streams()
