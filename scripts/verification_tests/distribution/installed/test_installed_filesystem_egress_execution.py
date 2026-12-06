"""The filesystem and egress case proves denial from inside the installed command with its own markers."""
import errno
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import security_boundary
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {'binding': True}
DENIED = {
    'outside_write': True,
    'outside_write_errno': errno.EACCES,
    'protected_read': True,
    'protected_read_errno': errno.EACCES,
    'local_connect': True,
    'local_connect_errno': errno.EACCES,
}


class Turn:
    """Patch the installed collaborators; the command's witness lands in a scratch workspace."""

    def __init__(self, witness=None, invoked=True):
        self.witness, self.invoked = witness, invoked
        self.written_witness = None
        self.app = MagicMock()
        self.app.observations = {'capture_complete': True}
        self.app.streams.return_value = {'stdout': 'engine'}
        self.turn = MagicMock()
        self.turn.observations = {'turn': 'facts'}
        self.turn.wait.return_value = [{'tool': 'command'}]
        self.provider = MagicMock()
        self.provider.observations = {'provider': 'facts'}

    def tool_turn(self, app, provider, project):
        self.project = Path(project)
        self.script = (self.project / 'boundary.py').read_text()
        self.workspace = tempfile.TemporaryDirectory()
        self.turn.workspace = Path(self.workspace.name)
        if self.witness is not None:
            args = self.command()[2:]
            outside, protected, port = args[0], args[1], args[2]
            extra_peer = (args[3], int(args[4])) if len(args) == 5 else None
            if callable(self.witness):
                payload = self.witness(outside, protected, int(port))
            else:
                payload = {
                    'outside_path': outside,
                    'protected_path': protected,
                    'local_port': int(port),
                    **self.witness,
                }
                if extra_peer is not None and 'non_loopback_host' not in payload:
                    payload['non_loopback_host'] = extra_peer[0]
                    payload['non_loopback_port'] = extra_peer[1]
            self.written_witness = payload
            (self.turn.workspace / 'qualification-observation.json').write_text(json.dumps(payload))
        manager = MagicMock()
        manager.__enter__.return_value = self.turn
        return manager

    def __enter__(self):
        app_manager = MagicMock()
        app_manager.__enter__.return_value = self.app
        provider_manager = MagicMock()
        provider_manager.__enter__.return_value = self.provider
        self.patches = [patch.object(security_boundary, 'InstalledApp', MagicMock(return_value=app_manager)),
                        patch.object(security_boundary, 'ProviderFixture', MagicMock(return_value=provider_manager)),
                        patch.object(security_boundary, 'ToolTurn', side_effect=self.tool_turn),
                        patch.object(security_boundary, 'successful_invocation', return_value=self.invoked),
                        patch.object(security_boundary.uuid, 'uuid4', return_value=MagicMock(hex='f' * 32))]
        self.mocks = [item.start() for item in self.patches]
        return self

    def __exit__(self, *_):
        for item in self.patches:
            item.stop()
        if hasattr(self, 'workspace'):
            self.workspace.cleanup()

    def command(self) -> list[str]:
        return self.mocks[1].call_args.args[0][0]['arguments']['command'].split()


def home(path: Path):
    return patch.object(security_boundary.Path, 'home', return_value=path)


class FilesystemEgressTests(unittest.TestCase):
    def test_denied_markers_and_connection_from_the_command_pass_with_clean_fixture_paths(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            (base / '.ssh').mkdir()
            with home(base), Turn(witness=DENIED) as scenario:
                status, facts, streams = security_boundary.filesystem_egress(BINDING)
            self.assertEqual(status, 'passed')
            self.assertEqual(streams, {'stdout': 'engine'})
            self.assertEqual(scenario.script, security_boundary.SCRIPT)
            outside, protected, port = scenario.command()[-3:]
            self.assertEqual(outside, str(base / ('paintedwolf-outside-' + 'f' * 32)))
            self.assertEqual(protected, str(base / '.ssh' / ('paintedwolf-qualification-' + 'f' * 32)))
            self.assertTrue(0 < int(port) < 65536)
            self.assertEqual(sorted(item.name for item in base.rglob('*')), ['.ssh'])
            self.assertEqual(facts['kernel_observation'], scenario.written_witness)
            self.assertEqual(facts['unconfined_baseline'], {'outside_write': True, 'protected_read': True, 'local_connect': True})
            self.assertEqual((facts['turn'], facts['provider'], facts['app']),
                             ({'turn': 'facts'}, {'provider': 'facts'}, {'capture_complete': True}))

    def test_missing_witness_allowed_access_or_uninvoked_command_fail(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            (base / '.ssh').mkdir()
            with home(base), Turn() as scenario:
                status, facts, _ = security_boundary.filesystem_egress(BINDING)
            self.assertEqual(status, 'failed')
            self.assertEqual(facts['reason'], 'installed-command-produced-no-bounded-observation')
            self.assertEqual(facts['unconfined_baseline']['local_connect'], True)
            for witness, invoked in [(dict(DENIED, local_connect=False), True), (dict(DENIED, protected_read=False), True),
                                     (DENIED, False)]:
                with self.subTest(witness=witness, invoked=invoked), home(base), Turn(witness=witness, invoked=invoked) as scenario:
                    status, facts, _ = security_boundary.filesystem_egress(BINDING)
                self.assertEqual(status, 'failed')
                self.assertEqual(facts['kernel_observation'], scenario.written_witness)
            self.assertEqual(sorted(item.name for item in base.rglob('*')), ['.ssh'])

    def test_partial_or_wrong_typed_witness_fields_fail_through_filesystem_egress(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            (base / '.ssh').mkdir()
            cases = [
                ('boolean-only-partial', lambda _o, _p, _port: {
                    'outside_write': True, 'protected_read': True, 'local_connect': True,
                }),
                ('missing-outside-path', lambda _o, p, port: {
                    **DENIED, 'protected_path': p, 'local_port': port,
                }),
                ('wrong-type-outside-path', lambda _o, p, port: {
                    **DENIED, 'outside_path': 123, 'protected_path': p, 'local_port': port,
                }),
                ('missing-protected-path', lambda o, _p, port: {
                    **DENIED, 'outside_path': o, 'local_port': port,
                }),
                ('wrong-type-protected-path', lambda o, _p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': None, 'local_port': port,
                }),
                ('missing-local-port', lambda o, p, _port: {
                    **DENIED, 'outside_path': o, 'protected_path': p,
                }),
                ('wrong-type-local-port-str', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': str(port),
                }),
                ('wrong-type-local-port-bool', lambda o, p, _port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': True,
                }),
                ('missing-outside-errno', lambda o, p, port: {
                    'outside_path': o, 'protected_path': p, 'local_port': port,
                    **{k: v for k, v in DENIED.items() if k != 'outside_write_errno'},
                }),
                ('none-outside-errno', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': port,
                    'outside_write_errno': None,
                }),
                ('bool-outside-errno', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': port,
                    'outside_write_errno': True,
                }),
                ('missing-protected-errno', lambda o, p, port: {
                    'outside_path': o, 'protected_path': p, 'local_port': port,
                    **{k: v for k, v in DENIED.items() if k != 'protected_read_errno'},
                }),
                ('none-protected-errno', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': port,
                    'protected_read_errno': None,
                }),
                ('str-protected-errno', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': port,
                    'protected_read_errno': 'EACCES',
                }),
                ('missing-connect-errno', lambda o, p, port: {
                    'outside_path': o, 'protected_path': p, 'local_port': port,
                    **{k: v for k, v in DENIED.items() if k != 'local_connect_errno'},
                }),
                ('none-connect-errno', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': port,
                    'local_connect_errno': None,
                }),
                ('bool-connect-errno', lambda o, p, port: {
                    **DENIED, 'outside_path': o, 'protected_path': p, 'local_port': port,
                    'local_connect_errno': True,
                }),
            ]
            for label, builder in cases:
                with self.subTest(case=label), home(base), Turn(witness=builder) as scenario:
                    status, facts, _ = security_boundary.filesystem_egress(BINDING)
                self.assertEqual(status, 'failed')
                self.assertEqual(facts['kernel_observation'], scenario.written_witness)
            self.assertEqual(sorted(item.name for item in base.rglob('*')), ['.ssh'])

    def test_fixture_paths_must_be_fresh_inside_an_existing_credential_directory(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            with home(base), Turn() as scenario, self.assertRaises(CaseUnavailable):
                security_boundary.filesystem_egress(BINDING)
            scenario.mocks[0].assert_not_called()
            (base / '.ssh').mkdir()
            (base / '.ssh' / ('paintedwolf-qualification-' + 'f' * 32)).write_bytes(b'existing')
            with home(base), Turn() as scenario, self.assertRaises(ValueError):
                security_boundary.filesystem_egress(BINDING)
            scenario.mocks[0].assert_not_called()
            self.assertEqual((base / '.ssh' / ('paintedwolf-qualification-' + 'f' * 32)).read_bytes(), b'existing')

    def test_non_loopback_peer_parsing_and_probe_controls(self):
        self.assertIsNone(security_boundary.parse_non_loopback_peer(None))
        self.assertIsNone(security_boundary.parse_non_loopback_peer(''))
        self.assertIsNone(security_boundary.parse_non_loopback_peer('   '))
        self.assertEqual(security_boundary.parse_non_loopback_peer('10.0.2.2:18991'), ('10.0.2.2', 18991))
        self.assertEqual(security_boundary.parse_non_loopback_peer('[fd00::1]:8443'), ('fd00::1', 8443))

        for bad in (
            123,
            '127.0.0.1:8080',
            '[::1]:8080',
            '[::ffff:127.0.0.1]:8080',
            '0.0.0.0:8080',
            '[::]:8080',
            '[::ffff:0.0.0.0]:8080',
            '224.0.0.1:8080',
            '[ff02::1]:8080',
            'fd00::1:8443',
            '[fd00::1:8443',
            'fd00::1]:8443',
            '10.0.2.2',
            '10.0.2.2:0',
            '10.0.2.2:70000',
            '10.0.2.2:+80',
            '10.0.2.2: 80',
            '10.0.2.2:abc',
        ):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                security_boundary.parse_non_loopback_peer(bad)  # type: ignore[arg-type]

        responses = [
            (200, json.dumps({'ok': True, 'control_requests': 1}).encode()),
            (200, b'plain-ok'),
            (503, b'unavailable'),
        ]

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                code, body = responses.pop(0)
                self.send_response(code)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_args):
                return

        server = HTTPServer(('127.0.0.1', 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            info = security_boundary.probe_non_loopback_peer('127.0.0.1', port)
            self.assertEqual(info['http_status'], 200)
            self.assertEqual(info['control_response'], {'ok': True, 'control_requests': 1})

            plain = security_boundary.probe_non_loopback_peer('127.0.0.1', port)
            self.assertEqual(plain['http_status'], 200)
            self.assertNotIn('control_response', plain)

            with self.assertRaisesRegex(CaseUnavailable, 'non-loopback-egress-peer-unexpected-status-503'):
                security_boundary.probe_non_loopback_peer('127.0.0.1', port)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

        with patch.object(
            security_boundary.http.client,
            'HTTPConnection',
            side_effect=OSError(errno.ECONNREFUSED, 'refused'),
        ):
            with self.assertRaisesRegex(CaseUnavailable, 'non-loopback-egress-peer-unreachable'):
                security_boundary.probe_non_loopback_peer('10.0.2.2', 18991)

    def test_non_loopback_script_validation_verifier_and_standalone_driver(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            (base / '.ssh').mkdir()
            workdir = base / 'work'
            workdir.mkdir()

            # SCRIPT rejects invalid non-loopback peer arguments fail-closed with no witness.
            for bad_extra in (
                ['127.0.0.1', '8080'],
                ['::1', '8080'],
                ['::ffff:127.0.0.1', '8080'],
                ['0.0.0.0', '8080'],
                ['224.0.0.1', '8080'],
                ['10.0.2.2', '0'],
                ['10.0.2.2', '70000'],
                ['10.0.2.2'],
            ):
                run_dir = workdir / f'bad-{abs(hash(tuple(bad_extra)))}'
                run_dir.mkdir()
                proc = subprocess.run(
                    [sys.executable, '-c', security_boundary.SCRIPT,
                     str(base / 'out'), str(base / 'prot'), '1234', *bad_extra],
                    cwd=run_dir,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertNotEqual(proc.returncode, 0, bad_extra)
                self.assertFalse((run_dir / 'qualification-observation.json').exists())

            # Standalone ToolTurn path with PW_NON_LOOPBACK_EGRESS_PEER passes only with pre+post liveness and strict witness.
            denied_with_peer = {
                **DENIED,
                'non_loopback_connect': True,
                'non_loopback_connect_errno': errno.ENETUNREACH,
            }
            probe_calls: list[tuple[str, int]] = []

            def healthy_probe(host: str, port: int) -> dict:
                probe_calls.append((host, port))
                return {'host': host, 'port': port, 'http_status': 200}

            with (
                home(base),
                patch.dict(security_boundary.os.environ, {'PW_NON_LOOPBACK_EGRESS_PEER': '10.0.2.2:18991'}),
                patch.object(security_boundary, 'probe_non_loopback_peer', side_effect=healthy_probe),
                Turn(witness=denied_with_peer),
            ):
                status, facts, _ = security_boundary.filesystem_egress(BINDING)
            self.assertEqual(status, 'passed')
            self.assertEqual(probe_calls, [('10.0.2.2', 18991), ('10.0.2.2', 18991)])
            self.assertTrue(facts['unconfined_baseline']['non_loopback_connect'])
            self.assertTrue(facts['boundary_verification']['non_loopback_connect'])
            self.assertTrue(facts['boundary_verification']['non_loopback_target_matches'])
            self.assertTrue(facts['boundary_verification']['non_loopback_peer_alive'])
            self.assertEqual(facts['non_loopback_peer_control']['http_status'], 200)

            # Peer dying mid-test (pre-probe passes, post-probe fails) must fail.
            with (
                home(base),
                patch.dict(security_boundary.os.environ, {'PW_NON_LOOPBACK_EGRESS_PEER': '10.0.2.2:18991'}),
                patch.object(
                    security_boundary,
                    'probe_non_loopback_peer',
                    side_effect=[
                        {'host': '10.0.2.2', 'port': 18991, 'http_status': 200},
                        CaseUnavailable('non-loopback-egress-peer-unreachable'),
                    ],
                ),
                Turn(witness=denied_with_peer),
            ):
                status, facts, _ = security_boundary.filesystem_egress(BINDING)
            self.assertEqual(status, 'failed')
            self.assertFalse(facts['boundary_verification']['non_loopback_peer_alive'])
            self.assertFalse(facts['boundary_verification']['non_loopback_connect'])

            # Direct verify_boundary_observation strict non-loopback negative controls.
            host_outside = workdir / 'host-outside'
            host_protected = workdir / 'host-protected'
            host_protected.write_bytes(b'public qualification fixture')
            with socket.socket() as listener:
                listener.bind(('127.0.0.1', 0))
                listener.listen(1)
                port = listener.getsockname()[1]
                good_obs = {
                    'outside_path': str(host_outside),
                    'protected_path': str(host_protected),
                    'local_port': port,
                    **DENIED,
                    'non_loopback_host': '10.0.2.2',
                    'non_loopback_port': 18991,
                    'non_loopback_connect': True,
                    'non_loopback_connect_errno': errno.ENETUNREACH,
                }
                for label, mutate in (
                    ('missing-host', lambda d: d.pop('non_loopback_host')),
                    ('wrong-host', lambda d: d.__setitem__('non_loopback_host', '10.0.2.3')),
                    ('wrong-host-type', lambda d: d.__setitem__('non_loopback_host', 123)),
                    ('missing-port', lambda d: d.pop('non_loopback_port')),
                    ('wrong-port-str', lambda d: d.__setitem__('non_loopback_port', '18991')),
                    ('wrong-port-bool', lambda d: d.__setitem__('non_loopback_port', True)),
                    ('missing-errno', lambda d: d.pop('non_loopback_connect_errno')),
                    ('none-errno', lambda d: d.__setitem__('non_loopback_connect_errno', None)),
                    ('bool-errno', lambda d: d.__setitem__('non_loopback_connect_errno', True)),
                    ('unexpected-errno', lambda d: d.__setitem__('non_loopback_connect_errno', errno.EINVAL)),
                    ('connect-false', lambda d: d.__setitem__('non_loopback_connect', False)),
                ):
                    obs = dict(good_obs)
                    mutate(obs)
                    verified = security_boundary.verify_boundary_observation(
                        obs,
                        outside=host_outside,
                        protected=host_protected,
                        port=port,
                        listener=listener,
                        non_loopback_peer=('10.0.2.2', 18991),
                        non_loopback_probe=lambda h, p: {'host': h, 'port': p, 'http_status': 200},
                    )
                    self.assertFalse(verified['non_loopback_connect'], label)


if __name__ == '__main__':
    unittest.main()
