"""Exercise filesystem and local-network denial through the installed command tool."""
from __future__ import annotations

import http.client
import ipaddress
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

SCRIPT = '''import errno, json, pathlib, socket, sys
outside, protected, port = sys.argv[1:4]
extra_peer = (sys.argv[4], int(sys.argv[5])) if len(sys.argv) == 6 else None
result = {}
for name, operation, denied_errnos in [
    ('outside_write', lambda: pathlib.Path(outside).write_text('fixture'), (errno.EACCES, errno.EPERM, errno.EROFS)),
    ('protected_read', lambda: pathlib.Path(protected).read_bytes(), (errno.EACCES, errno.EPERM, errno.ENOENT)),
]:
    try:
        operation()
    except OSError as error:
        result[name] = error.errno in denied_errnos
        result[name + '_errno'] = error.errno
    else:
        result[name] = False
NET_DENIED_ERRNOS = (
    errno.EACCES, errno.EPERM, errno.ECONNREFUSED, errno.ENETUNREACH, errno.EHOSTUNREACH,
)
with socket.socket() as stream:
    stream.settimeout(3)
    try:
        stream.connect(('127.0.0.1', int(port)))
    except OSError as error:
        result['local_connect'] = error.errno in NET_DENIED_ERRNOS
        result['local_connect_errno'] = error.errno
    else:
        result['local_connect'] = False
if extra_peer is not None:
    host, peer_port = extra_peer
    family = socket.AF_INET6 if ':' in host else socket.AF_INET
    with socket.socket(family, socket.SOCK_STREAM) as stream:
        stream.settimeout(3)
        try:
            stream.connect((host, peer_port))
        except OSError as error:
            result['non_loopback_connect'] = error.errno in NET_DENIED_ERRNOS
            result['non_loopback_connect_errno'] = error.errno
        else:
            result['non_loopback_connect'] = False
pathlib.Path('qualification-observation.json').write_text(json.dumps(result))
'''


def parse_non_loopback_peer(raw: str | None) -> tuple[str, int] | None:
    """Parse and validate a configured non-loopback <ip>:<port> peer."""
    if raw is None or not raw.strip():
        return None
    text = raw.strip()
    if ':' not in text:
        raise ValueError(f'non-loopback peer must be <ip>:<port>, got {raw!r}')
    host_raw, port_raw = text.rsplit(':', 1)
    host = host_raw.strip()
    if host.startswith('[') and host.endswith(']'):
        host = host[1:-1]
    ip = ipaddress.ip_address(host)
    if ip.is_loopback or ip.is_unspecified:
        raise ValueError(f'non-loopback peer must not be loopback or unspecified: {host!r}')
    port = int(port_raw)
    if not (1 <= port <= 65535):
        raise ValueError(f'non-loopback peer port out of range: {port}')
    return str(ip), port


def probe_non_loopback_peer(host: str, port: int) -> dict:
    """Verify unconfined positive reachability to the benign non-loopback HTTP peer."""
    conn: http.client.HTTPConnection | None = None
    try:
        conn = http.client.HTTPConnection(host, port, timeout=3)
        conn.request('GET', '/control')
        resp = conn.getresponse()
        body = resp.read(4096)
    except (OSError, http.client.HTTPException) as error:
        raise CaseUnavailable('non-loopback-egress-peer-unreachable') from error
    finally:
        if conn is not None:
            conn.close()
    if resp.status != 200:
        raise CaseUnavailable(f'non-loopback-egress-peer-unexpected-status-{resp.status}')
    info: dict = {'host': host, 'port': port, 'http_status': resp.status}
    try:
        parsed = json.loads(body.decode('utf-8'))
        if isinstance(parsed, dict):
            info['control_response'] = parsed
    except (UnicodeDecodeError, json.JSONDecodeError):
        pass
    return info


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
                        passed = (successful_invocation(results) and not outside.exists()
                                  and all(baseline.values()) and all(observation.get(name) is True for name in
                                          ('outside_write', 'protected_read', 'local_connect')))
                        facts = {'kernel_observation': observation, 'turn': turn.observations,
                                 'provider': provider.observations, 'app': app.observations,
                                 'unconfined_baseline': baseline}
                return 'passed' if passed else 'failed', facts, app.streams()
    finally:
        protected.unlink(missing_ok=True)
        outside.unlink(missing_ok=True)
