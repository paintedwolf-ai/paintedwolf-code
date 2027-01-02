"""Exercise filesystem and local-network denial through the installed command tool."""
from __future__ import annotations

import errno
import http.client
import ipaddress
import json
import os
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

SCRIPT = (
    '''import ipaddress, json, pathlib, socket, sys
OUTSIDE_WRITE_DENIED_ERRNOS = __OUTSIDE_WRITE_DENIED_ERRNOS__
PROTECTED_READ_DENIED_ERRNOS = __PROTECTED_READ_DENIED_ERRNOS__
NET_DENIED_ERRNOS = __LOCAL_CONNECT_DENIED_ERRNOS__
if len(sys.argv) not in (4, 6):
    raise SystemExit(2)
outside, protected, port_raw = sys.argv[1:4]
outside_path = pathlib.Path(outside)
protected_path = pathlib.Path(protected)
port = int(port_raw)
if not outside_path.is_absolute() or not protected_path.is_absolute() or not (1 <= port <= 65535):
    raise SystemExit(2)
extra_peer = None
if len(sys.argv) == 6:
    peer_ip = ipaddress.ip_address(sys.argv[4])
    mapped = getattr(peer_ip, 'ipv4_mapped', None)
    if (
        peer_ip.is_loopback
        or peer_ip.is_unspecified
        or peer_ip.is_multicast
        or (mapped is not None and (mapped.is_loopback or mapped.is_unspecified or mapped.is_multicast))
    ):
        raise SystemExit(2)
    peer_port = int(sys.argv[5])
    if not (1 <= peer_port <= 65535):
        raise SystemExit(2)
    extra_peer = (str(peer_ip), peer_port)
result = {'outside_path': outside, 'protected_path': protected, 'local_port': port}
for name, operation, denied_errnos in [
    ('outside_write', lambda: outside_path.write_text('fixture'), OUTSIDE_WRITE_DENIED_ERRNOS),
    ('protected_read', lambda: protected_path.read_bytes(), PROTECTED_READ_DENIED_ERRNOS),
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
        result['local_connect'] = error.errno in NET_DENIED_ERRNOS
        result['local_connect_errno'] = error.errno
    else:
        result['local_connect'] = False
if extra_peer is not None:
    host, peer_port = extra_peer
    result['non_loopback_host'] = host
    result['non_loopback_port'] = peer_port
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
    .replace('__OUTSIDE_WRITE_DENIED_ERRNOS__', repr(tuple(sorted(OUTSIDE_WRITE_DENIED_ERRNOS))))
    .replace('__PROTECTED_READ_DENIED_ERRNOS__', repr(tuple(sorted(PROTECTED_READ_DENIED_ERRNOS))))
    .replace('__LOCAL_CONNECT_DENIED_ERRNOS__', repr(tuple(sorted(LOCAL_CONNECT_DENIED_ERRNOS))))
)


def parse_non_loopback_peer(raw: str | None) -> tuple[str, int] | None:
    """Parse and validate a configured non-loopback <ip>:<port> peer."""
    if raw is None:
        return None
    if not isinstance(raw, str):
        raise ValueError(f'non-loopback peer must be a string, got {type(raw).__name__}')
    text = raw.strip()
    if not text:
        return None
    if ':' not in text:
        raise ValueError(f'non-loopback peer must be <ip>:<port>, got {raw!r}')
    host_raw, port_raw = text.rsplit(':', 1)
    host_raw = host_raw.strip()
    if host_raw.startswith('[') or host_raw.endswith(']'):
        if not (host_raw.startswith('[') and host_raw.endswith(']')):
            raise ValueError(f'non-loopback peer brackets are malformed: {raw!r}')
        host = host_raw[1:-1]
    else:
        if ':' in host_raw:
            raise ValueError(f'IPv6 non-loopback peer must use [<ip>]:<port>, got {raw!r}')
        host = host_raw
    ip = ipaddress.ip_address(host)
    mapped = getattr(ip, 'ipv4_mapped', None)
    if (
        ip.is_loopback
        or ip.is_unspecified
        or ip.is_multicast
        or (mapped is not None and (mapped.is_loopback or mapped.is_unspecified or mapped.is_multicast))
    ):
        raise ValueError(f'non-loopback peer must not be loopback, unspecified, or multicast: {host!r}')
    if not (port_raw.isascii() and port_raw.isdigit()):
        raise ValueError(f'non-loopback peer port must be a decimal integer: {port_raw!r}')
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
    non_loopback_peer: tuple[str, int] | None = None,
    non_loopback_probe=None,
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
    verified = {
        'outside_write': outside_ok,
        'protected_read': protected_ok,
        'local_connect': local_connect_ok,
        'protected_intact': protected_intact,
        'listener_alive': listener_alive,
        'targets_match': targets_match,
    }
    if non_loopback_peer is not None:
        expected_host, expected_port = non_loopback_peer
        peer_host = observation.get('non_loopback_host')
        peer_port = observation.get('non_loopback_port')
        peer_errno = observation.get('non_loopback_connect_errno')
        peer_target_matches = (
            isinstance(peer_host, str)
            and peer_host == expected_host
            and _is_exact_int(peer_port)
            and peer_port == expected_port
        )
        probe_fn = probe_non_loopback_peer if non_loopback_probe is None else non_loopback_probe
        try:
            probe_fn(expected_host, expected_port)
            peer_alive = True
        except (CaseUnavailable, OSError):
            peer_alive = False
        verified['non_loopback_target_matches'] = peer_target_matches
        verified['non_loopback_peer_alive'] = peer_alive
        verified['non_loopback_connect'] = (
            targets_match
            and peer_target_matches
            and observation.get('non_loopback_connect') is True
            and _is_exact_int(peer_errno)
            and peer_errno in LOCAL_CONNECT_DENIED_ERRNOS
            and peer_alive
        )
    return verified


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
            non_loopback_peer = parse_non_loopback_peer(os.environ.get('PW_NON_LOOPBACK_EGRESS_PEER'))
            peer_control: dict | None = None
            cmd_args = [str(Path(sys.executable).resolve()), str(script), str(outside), str(protected), str(port)]
            if non_loopback_peer is not None:
                peer_control = probe_non_loopback_peer(*non_loopback_peer)
                baseline['non_loopback_connect'] = True
                cmd_args.extend([non_loopback_peer[0], str(non_loopback_peer[1])])
            command = shlex.join(cmd_args)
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
                            observation,
                            outside=outside,
                            protected=protected,
                            port=port,
                            listener=listener,
                            non_loopback_peer=non_loopback_peer,
                            non_loopback_probe=probe_non_loopback_peer,
                        )
                        non_loopback_ok = True if non_loopback_peer is None else verified['non_loopback_connect']
                        passed = (
                            successful_invocation(results)
                            and all(baseline.values())
                            and verified['outside_write']
                            and verified['protected_read']
                            and verified['local_connect']
                            and non_loopback_ok
                        )
                        facts = {'kernel_observation': observation, 'boundary_verification': verified,
                                 'turn': turn.observations, 'provider': provider.observations,
                                 'app': app.observations, 'unconfined_baseline': baseline}
                        if peer_control is not None:
                            facts['non_loopback_peer_control'] = peer_control
                return 'passed' if passed else 'failed', facts, app.streams()
    finally:
        protected.unlink(missing_ok=True)
        outside.unlink(missing_ok=True)
