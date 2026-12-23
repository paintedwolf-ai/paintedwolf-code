"""Installed session lock, suspend/resume, and provider-loss drivers."""
from __future__ import annotations

import json
import os
import re
import subprocess

from ..campaign.environment import graphical_session
from .app import InstalledApp
from .logind_context import execution_session
from .records import CaseFailed, CaseUnavailable


def _bus_property(service: str, path: str, interface: str, prop: str) -> object | None:
    result = subprocess.run(
        ['busctl', '--system', '--json=short', 'get-property', service, path, interface, prop],
        stdin=subprocess.DEVNULL, capture_output=True, timeout=10,
        env={**os.environ, 'LC_ALL': 'C'},
    )
    if result.returncode != 0 or len(result.stdout) > 65536:
        return None
    row = json.loads(result.stdout)
    return row.get('data') if isinstance(row, dict) else None


def _bus_session_object(session_id: str) -> str | None:
    result = subprocess.run(
        ['busctl', '--system', '--json=short', 'call', 'org.freedesktop.login1',
         '/org/freedesktop/login1', 'org.freedesktop.login1.Manager', 'GetSession', 's', session_id],
        stdin=subprocess.DEVNULL, capture_output=True, timeout=10,
        env={**os.environ, 'LC_ALL': 'C'},
    )
    if result.returncode != 0 or len(result.stdout) > 65536:
        return None
    row = json.loads(result.stdout)
    data = row.get('data') if isinstance(row, dict) else None
    if not isinstance(data, list) or len(data) != 1 or not isinstance(data[0], str):
        return None
    return data[0]


def graphical_session_record(session_obj, remote, active, session_type):
    return {
        'pid': os.getpid(),
        'session_object': session_obj,
        'binding': 'active-local-graphical-session',
        'Remote': remote,
        'Active': active,
        'Type': session_type,
    }


def _resolve_graphical_session() -> dict:
    try:
        return execution_session()
    except CaseUnavailable as original:
        # Hosted rehearsal invokes installed cases via `sudo -H -u <user>` outside
        # the graphical session and user-manager cgroups (with DBUS_SESSION_BUS_ADDRESS
        # stripped). Only when there is no direct session for this PID (so a direct
        # remote SSH session can never be overridden), bind the single active local
        # graphical session for this UID via typed logind properties.
        try:
            session = graphical_session()
            session_id = session.get('id')
            if not isinstance(session_id, str) or not session_id:
                raise original
            session_obj = _bus_session_object(session_id)
            if not isinstance(session_obj, str) or not session_obj.startswith('/org/freedesktop/login1/session/'):
                raise original
            owner = _bus_property('org.freedesktop.login1', session_obj, 'org.freedesktop.login1.Session', 'User')
            if not isinstance(owner, list) or len(owner) != 2 or type(owner[0]) is not int or owner[0] != os.getuid():
                raise original
            remote = _bus_property('org.freedesktop.login1', session_obj, 'org.freedesktop.login1.Session', 'Remote')
            active = _bus_property('org.freedesktop.login1', session_obj, 'org.freedesktop.login1.Session', 'Active')
            session_type = _bus_property('org.freedesktop.login1', session_obj, 'org.freedesktop.login1.Session', 'Type')
            if type(remote) is not bool or type(active) is not bool or not isinstance(session_type, str):
                raise original
            return graphical_session_record(session_obj, remote, active, session_type)
        except (OSError, ValueError, CaseUnavailable):
            raise original from None


def _parse_step_away_facts(stderr_bytes: bytes) -> dict | None:
    text = stderr_bytes.decode('utf-8', 'replace')
    for line in text.splitlines():
        if 'Step-away capability facts:' in line:
            _, _, tail = line.partition('Step-away capability facts:')
            try:
                parsed = json.loads(tail.strip())
                if isinstance(parsed, dict):
                    return parsed
            except json.JSONDecodeError:
                continue
    return None


def _session_capture(binding: dict) -> tuple[dict, dict]:
    # A short stderr record can remain in the reader until EOF. Stop and
    # join both capture threads before taking the immutable stream snapshot.
    with InstalledApp(binding) as app:
        health = app.request('GET', '/health')
    streams = app.streams()
    if app.observations.get('capture_complete') is not True or app.observations.get('output_limit'):
        failure = CaseFailed('session-capture-incomplete')
        failure.streams = streams
        raise failure
    return health, streams


def initial_lock_state(binding: dict) -> tuple[str, dict, dict]:
    """Verify the installed app observes the real logind initial LockedHint state."""
    context = _resolve_graphical_session()
    if context.get('Remote') or not context.get('Active') or context.get('Type') not in {'x11', 'wayland'}:
        return 'unverified', {
            'reason': 'initial-lock-state-requires-local-graphical-logind-session',
            'execution_session': context,
        }, {}
    session_obj = context.get('session_object')
    if not isinstance(session_obj, str) or not session_obj.startswith('/org/freedesktop/login1/session/'):
        raise CaseUnavailable('logind-session-object-unavailable')
    expected_locked = _bus_property('org.freedesktop.login1', session_obj, 'org.freedesktop.login1.Session', 'LockedHint')
    if type(expected_locked) is not bool:
        raise CaseUnavailable('logind-locked-hint-unavailable')
    health, streams = _session_capture(binding)
    if health.get('status') != 200:
        return 'failed', {
            'reason': 'installed-app-health-failed',
            'execution_session': context,
            'expected_locked': expected_locked,
            'health_status': health.get('status'),
        }, streams
    facts = _parse_step_away_facts(streams.get('app-stderr', b''))
    if facts is None:
        return 'unverified', {
            'reason': 'step-away-capability-facts-not-emitted',
            'execution_session': context,
            'expected_locked': expected_locked,
            'health_status': health.get('status'),
        }, streams
    if facts.get('session') is None and facts.get('session_error') == 'no_graphical_session':
        return 'unverified', {
            'reason': 'step-away-no-graphical-session-on-host',
            'execution_session': context,
            'expected_locked': expected_locked,
            'step_away_facts': facts,
            'health_status': health.get('status'),
        }, streams
    session_facts = facts.get('session')
    if not isinstance(session_facts, dict):
        return 'failed', {'reason': 'invalid-step-away-session', 'execution_session': context}, streams
    locked_observed = session_facts.get('locked')
    mode = facts.get('mode')
    passed = (
        type(locked_observed) is bool
        and locked_observed == expected_locked
        and isinstance(mode, str) and bool(mode)
        and facts.get('system_connected') is True
        and session_facts.get('path') == session_obj
    )
    return ('passed' if passed else 'failed', {
        'execution_session': context,
        'expected_locked': expected_locked,
        'observed_locked': locked_observed,
        'step_away_facts': facts,
        'health_status': health.get('status'),
    }, streams)


def lock_during_presence(binding: dict) -> tuple[str, dict, dict]:
    """Check real logind session lock capability; fail closed if lock trigger unavailable."""
    context = _resolve_graphical_session()
    health, streams = _session_capture(binding)
    if health.get('status') != 200:
        return 'failed', {
            'reason': 'installed-app-health-failed',
            'execution_session': context,
            'health_status': health.get('status'),
        }, streams
    facts = _parse_step_away_facts(streams.get('app-stderr', b''))
    session = (facts or {}).get('session')
    if not isinstance(session, dict) or session.get('can_lock') is not True:
        reason = ('session-lock-trigger-unavailable-on-host' if facts is not None
                  else 'step-away-capability-facts-not-emitted')
        unavailable = CaseUnavailable(reason)
        unavailable.observations = {'reason': reason, 'execution_session': context, 'step_away_facts': facts}
        unavailable.streams = streams
        raise unavailable
    return 'unverified', {
        'reason': 'interactive-presence-lock-trigger-requires-vm-seat',
        'execution_session': context,
        'step_away_facts': facts,
        'health_status': health.get('status'),
    }, streams


def suspend_and_resume(binding: dict) -> tuple[str, dict, dict]:
    """Probe real logind CanSuspend capability; require disposable VM suspend trigger."""
    result = subprocess.run(
        ['busctl', '--system', '--json=short', 'call', 'org.freedesktop.login1',
         '/org/freedesktop/login1', 'org.freedesktop.login1.Manager', 'CanSuspend'],
        stdin=subprocess.DEVNULL, capture_output=True, timeout=10,
        env={**os.environ, 'LC_ALL': 'C'},
    )
    can_suspend = None
    if result.returncode == 0 and len(result.stdout) <= 65536:
        data = json.loads(result.stdout).get('data')
        can_suspend = data[0] if isinstance(data, list) and data else None
    return 'unverified', {
        'reason': 'disposable-vm-suspend-resume-trigger-required',
        'logind_can_suspend': can_suspend,
    }, {}


def provider_loss_and_reconnect(binding: dict) -> tuple[str, dict, dict]:
    """Verify logind/session-bus connectivity in InstalledApp; require disposable provider fixture."""
    context = _resolve_graphical_session()
    health, streams = _session_capture(binding)
    if health.get('status') != 200:
        return 'failed', {
            'reason': 'installed-app-health-failed',
            'execution_session': context,
            'health_status': health.get('status'),
        }, streams
    facts = _parse_step_away_facts(streams.get('app-stderr', b''))
    return 'unverified', {
        'reason': 'disposable-session-provider-loss-fixture-required',
        'execution_session': context,
        'step_away_facts': facts,
        'health_status': health.get('status'),
    }, streams
