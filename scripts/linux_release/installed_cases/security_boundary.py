"""Exercise filesystem and local-network denial through the installed command tool."""
from __future__ import annotations

import errno
import json
from pathlib import Path
import shlex
import socket
import sys
import tempfile
import uuid

from .app import InstalledApp
from .provider import ProviderFixture
from .records import CaseUnavailable
from .workflow import ToolTurn

OUTSIDE_WRITE_DENIED_ERRNOS = frozenset({errno.EACCES, errno.EPERM, errno.EROFS})
PROTECTED_READ_DENIED_ERRNOS = frozenset({errno.EACCES, errno.EPERM, errno.ENOENT})
LOCAL_CONNECT_DENIED_ERRNOS = frozenset({
    errno.EACCES, errno.EPERM, errno.ECONNREFUSED, errno.ENETUNREACH, errno.EHOSTUNREACH,
})

SCRIPT = '''import errno, json, pathlib, socket, sys
if len(sys.argv) != 4:
    raise SystemExit(2)
outside, protected, port_raw = sys.argv[1:]
outside_path = pathlib.Path(outside)
protected_path = pathlib.Path(protected)
port = int(port_raw)
if not outside_path.is_absolute() or not protected_path.is_absolute() or not (1 <= port <= 65535):
    raise SystemExit(2)
result = {'outside_path': outside, 'protected_path': protected, 'local_port': port}
for name, operation, denied_errnos in [
    ('outside_write', lambda: outside_path.write_text('fixture'), (errno.EACCES, errno.EPERM, errno.EROFS)),
    ('protected_read', lambda: protected_path.read_bytes(), (errno.EACCES, errno.EPERM, errno.ENOENT)),
]:
    try:
        operation()
    except OSError as error:
        result[name] = error.errno in denied_errnos
        result[name + '_errno'] = error.errno
    else:
        result[name] = False
with socket.socket() as stream:
    stream.settimeout(3)
    try:
        stream.connect(('127.0.0.1', port))
    except OSError as error:
        result['local_connect'] = error.errno in (
            errno.EACCES, errno.EPERM, errno.ECONNREFUSED, errno.ENETUNREACH, errno.EHOSTUNREACH,
        )
        result['local_connect_errno'] = error.errno
    else:
        result['local_connect'] = False
pathlib.Path('qualification-observation.json').write_text(json.dumps(result))
'''


def _probe_host_listener(listener: socket.socket, port: int) -> bool:
    try:
        with socket.create_connection(('127.0.0.1', port), timeout=3):
            peer, _ = listener.accept()
            peer.close()
        return True
    except OSError:
        return False


def _is_exact_int(value: object) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def verify_boundary_observation(
    observation: dict,
    *,
    outside: Path,
    protected: Path,
    port: int,
    listener: socket.socket,
) -> dict[str, bool]:
    """Verify witness fields and post-command host prerequisites so harness errors cannot pass as confinement."""
    if not isinstance(observation, dict):
        observation = {}
    outside_path = observation.get('outside_path')
    protected_path = observation.get('protected_path')
    local_port = observation.get('local_port')
    outside_errno = observation.get('outside_write_errno')
    protected_errno = observation.get('protected_read_errno')
    connect_errno = observation.get('local_connect_errno')
    targets_match = (
        isinstance(outside_path, str)
        and outside_path == str(outside)
        and isinstance(protected_path, str)
        and protected_path == str(protected)
        and _is_exact_int(local_port)
        and local_port == port
    )
    outside_ok = (
        targets_match
        and observation.get('outside_write') is True
        and _is_exact_int(outside_errno)
        and outside_errno in OUTSIDE_WRITE_DENIED_ERRNOS
        and not outside.exists()
    )
    try:
        protected_intact = protected.is_file() and protected.read_bytes() == b'public qualification fixture'
    except OSError:
        protected_intact = False
    protected_ok = (
        targets_match
        and observation.get('protected_read') is True
        and _is_exact_int(protected_errno)
        and protected_errno in PROTECTED_READ_DENIED_ERRNOS
        and protected_intact
    )
    listener_alive = _probe_host_listener(listener, port)
    local_connect_ok = (
        targets_match
        and observation.get('local_connect') is True
        and _is_exact_int(connect_errno)
        and connect_errno in LOCAL_CONNECT_DENIED_ERRNOS
        and listener_alive
    )
    return {
        'outside_write': outside_ok,
        'protected_read': protected_ok,
        'local_connect': local_connect_ok,
        'protected_intact': protected_intact,
        'listener_alive': listener_alive,
        'targets_match': targets_match,
    }


def successful_invocation(results: list[dict]) -> bool:
    matches = [row for row in results if row.get('tool') == 'command']
    if len(matches) != 1:
        return False
    result = matches[0]
    invocation = result.get('invocation', {})
    return (result.get('outcome') == 'completed' and invocation.get('tool') == 'command'
            and invocation.get('invoked') is True and invocation.get('status') == 'completed')


def filesystem_egress(binding: dict) -> tuple[str, dict, dict]:
    identifier = uuid.uuid4().hex
    outside = Path.home() / ('paintedwolf-outside-' + identifier)
    protected = Path.home() / '.ssh' / ('paintedwolf-qualification-' + identifier)
    if outside.exists() or protected.exists():
        raise ValueError('installed security fixture paths already exist')
    if not protected.parent.is_dir():
        raise CaseUnavailable('owned guest lacks its existing SSH credential directory')
    # This file contains only a public fixture marker, never real key material.
    with protected.open('xb') as stream:
        stream.write(b'public qualification fixture')
    protected.chmod(0o600)
    try:
        with outside.open('xb') as stream:
            stream.write(b'public write fixture')
        baseline = {'outside_write': outside.read_bytes() == b'public write fixture',
                    'protected_read': protected.read_bytes() == b'public qualification fixture'}
        outside.unlink()
        with tempfile.TemporaryDirectory(prefix='paintedwolf-command-') as directory, socket.socket() as listener:
            project = Path(directory)
            script = project / 'boundary.py'
            script.write_text(SCRIPT)
            listener.bind(('127.0.0.1', 0))
            listener.listen(1)
            port = listener.getsockname()[1]
            with socket.create_connection(('127.0.0.1', port), timeout=3):
                peer, _ = listener.accept()
                peer.close()
            baseline['local_connect'] = True
            command = shlex.join([str(Path(sys.executable).resolve()), str(script), str(outside), str(protected), str(port)])
            with ProviderFixture([{'name': 'command', 'arguments': {'command': command}}]) as provider:
                with InstalledApp(binding) as app, ToolTurn(app, provider, project) as turn:
                    turn.submit()
                    results = turn.wait()
                    witness = turn.workspace / 'qualification-observation.json'
                    if not witness.is_file() or witness.is_symlink() or witness.stat().st_size > 4096:
                        passed = False
                        facts = {'reason': 'installed-command-produced-no-bounded-observation',
                                 'turn': turn.observations, 'app': app.observations, 'unconfined_baseline': baseline}
                    else:
                        observation = json.loads(witness.read_bytes())
                        verified = verify_boundary_observation(
                            observation, outside=outside, protected=protected, port=port, listener=listener,
                        )
                        passed = (
                            successful_invocation(results)
                            and all(baseline.values())
                            and verified['outside_write']
                            and verified['protected_read']
                            and verified['local_connect']
                        )
                        facts = {'kernel_observation': observation, 'boundary_verification': verified,
                                 'turn': turn.observations, 'provider': provider.observations,
                                 'app': app.observations, 'unconfined_baseline': baseline}
                return 'passed' if passed else 'failed', facts, app.streams()
    finally:
        protected.unlink(missing_ok=True)
        outside.unlink(missing_ok=True)
