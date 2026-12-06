"""Installed session lock, suspend/resume, and provider-loss drivers."""
from __future__ import annotations

import json
import os
import re
import subprocess

from .app import InstalledApp
from .logind_context import execution_session
from .records import CaseUnavailable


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


def initial_lock_state(binding: dict) -> tuple[str, dict, dict]:
    """Verify the installed app observes the real logind initial LockedHint state."""
    context = execution_session()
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
    with InstalledApp(binding) as app:
        health = app.request('GET', '/health')
        streams = app.streams()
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
    session_facts = facts.get('session') or {}
    locked_observed = session_facts.get('locked')
    mode = facts.get('mode')
    capture_ok = app.observations.get('capture_complete') is True and not app.observations.get('output_limit')
    passed = (
        type(locked_observed) is bool
        and locked_observed == expected_locked
        and isinstance(mode, str) and bool(mode)
        and facts.get('system_connected') is True
        and capture_ok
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
    context = execution_session()
    with InstalledApp(binding) as app:
        health = app.request('GET', '/health')
        streams = app.streams()
    if health.get('status') != 200:
        return 'failed', {
            'reason': 'installed-app-health-failed',
            'execution_session': context,
            'health_status': health.get('status'),
        }, streams
    facts = _parse_step_away_facts(streams.get('app-stderr', b''))
    can_lock = bool((facts or {}).get('session', {}).get('can_lock'))
    if not can_lock:
        raise CaseUnavailable('session-lock-trigger-unavailable-on-host')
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
    context = execution_session()
    with InstalledApp(binding) as app:
        health = app.request('GET', '/health')
        streams = app.streams()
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
