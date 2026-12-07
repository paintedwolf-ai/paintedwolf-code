"""Installed vault onboarding, presence, outage-retry, and reinstall-preservation drivers."""
from __future__ import annotations

import os
from pathlib import Path
import stat
import subprocess

from .app import InstalledApp
from .desktop_ui import interactive_window
from .records import CaseUnavailable

SOCKET = Path('/run/painted-wolf-code/vault-identity.sock')
UNIT = 'paintedwolf-vault-identity.service'


def _service_active() -> tuple[bool, str]:
    result = subprocess.run(
        ['systemctl', 'is-active', UNIT],
        stdin=subprocess.DEVNULL, capture_output=True, timeout=10,
        env={**os.environ, 'LC_ALL': 'C'},
    )
    state = result.stdout.decode('utf-8', 'replace').strip()
    return result.returncode == 0 and state == 'active', state


def service_and_password_onboarding(binding: dict) -> tuple[str, dict, dict]:
    """Verify shipped Linux identity_service unattended vault custody (no password fallback exists)."""
    try:
        info = SOCKET.lstat()
        parent = SOCKET.parent.stat()
        socket_ok = (stat.S_ISSOCK(info.st_mode) and info.st_uid == 0
                     and parent.st_uid == 0 and (parent.st_mode & 0o022) == 0)
    except OSError:
        socket_ok = False
    with InstalledApp(binding) as app:
        window = interactive_window(app)
        health = app.request('GET', '/health')
        active, state = _service_active()
        streams = app.streams()
    unattended = app.observations.get('onboarding') is None
    service_ok = (active and socket_ok and unattended and health.get('status') == 200
                  and isinstance(window, dict) and window.get('visible') is True
                  and app.observations.get('capture_complete') is True)
    return ('passed' if service_ok else 'failed', {
        'custody_contract': 'identity_service',
        'password_onboarding_supported': False,
        'service_active': active,
        'service_state': state,
        'socket_root_owned': socket_ok,
        'unattended_startup': unattended,
        'health_status': health.get('status'),
        'interactive_window': window,
        'sub_assertions': {
            'service_backed_custody_observed': service_ok,
            'unattended_service_startup_observed': service_ok,
        },
        **({} if service_ok else {'reason': 'vault-service-custody-failed'}),
    }, streams)


def presence_cancel_and_expiry(binding: dict) -> tuple[str, dict, dict]:
    """Check vault service custody; require interactive presence-prompt responder for cancel/expiry."""
    active, state = _service_active()
    if not active:
        raise CaseUnavailable('vault-identity-service-not-active')
    return 'unverified', {
        'reason': 'interactive-vault-presence-cancel-responder-required',
        'service_active': active,
        'service_state': state,
    }, {}


def service_unavailable_retry(binding: dict) -> tuple[str, dict, dict]:
    """Check vault service status; never stop a live service unless disposable outage fixture armed."""
    active, state = _service_active()
    return 'unverified', {
        'reason': 'disposable-vault-service-outage-fixture-required',
        'service_active': active,
        'service_state': state,
    }, {}


def reinstall_with_healthy_credentials(binding: dict) -> tuple[str, dict, dict]:
    """Verify two consecutive InstalledApp lifecycles preserve healthy store/vault custody."""
    active, state = _service_active()
    if not active:
        raise CaseUnavailable('vault-identity-service-not-active')
    with InstalledApp(binding) as first:
        h1 = first.request('GET', '/health')
        w1 = interactive_window(first)
        rev1 = (h1.get('body') or {}).get('store_revision')
        pid1 = (first.observations.get('engine_identity') or {}).get('pid')
        streams1 = first.streams()
    with InstalledApp(binding) as second:
        h2 = second.request('GET', '/health')
        w2 = interactive_window(second)
        rev2 = (h2.get('body') or {}).get('store_revision')
        pid2 = (second.observations.get('engine_identity') or {}).get('pid')
        streams2 = second.streams()
    monotonic = (isinstance(rev1, int) and isinstance(rev2, int) and rev2 >= rev1)
    restarts_ok = (
        h1.get('status') == 200 and h2.get('status') == 200
        and monotonic and pid1 != pid2
        and isinstance(w1, dict) and w1.get('visible') is True
        and isinstance(w2, dict) and w2.get('visible') is True
    )
    return ('unverified' if restarts_ok else 'failed', {
        'service_active': active,
        'service_state': state,
        'first_launch': {'health_status': h1.get('status'), 'store_revision': rev1, 'engine_pid': pid1},
        'second_launch': {'health_status': h2.get('status'), 'store_revision': rev2, 'engine_pid': pid2},
        'store_revision_monotonic': monotonic,
        'sub_assertions': {
            'consecutive_launch_custody_observed': restarts_ok,
            'package_reinstall_observed': False,
        },
        'reason': 'package-reinstall-requires-disposable-vm' if restarts_ok else 'consecutive-vault-launch-failed',
    }, {**{'first-' + k: v for k, v in streams1.items()}, **{'second-' + k: v for k, v in streams2.items()}})
