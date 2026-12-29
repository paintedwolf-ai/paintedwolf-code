"""Physical guest mailbox bounds and fresh, nonreplayed delivery contracts."""
import io
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.installed_input import mailbox, protocol


class NativeInputMailboxTests(unittest.TestCase):
    def test_root_vm_marker_refuses_boolean_version_even_when_identity_matches(self):
        actor = mailbox.Mailbox.__new__(mailbox.Mailbox)
        actor.vm_id = 'owned-fedora'
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory).resolve() / 'marker.json'
            for version in (1, True):
                path.write_text('{"format_version":' + ('true' if version is True else '1') + ',"vm_id":"owned-fedora"}')
                info = path.stat()
                values = {name: getattr(info, name) for name in ('st_dev', 'st_ino', 'st_size', 'st_mtime_ns', 'st_ctime_ns')}
                values.update(st_uid=0, st_gid=0, st_mode=0o100444)
                with patch.object(mailbox, 'Path', return_value=path), \
                        patch.object(mailbox.os, 'fstat', return_value=SimpleNamespace(**values)):
                    if version is True:
                        with self.assertRaises(ValueError):
                            self.marker_owner(actor)
                    else:
                        self.assertIsNone(self.marker_owner(actor))

    def setUp(self):
        self.marker_owner = mailbox.Mailbox.marker
        marker = patch.object(mailbox.Mailbox, 'marker')
        marker.start()
        self.addCleanup(marker.stop)
        self.execution = {'format_version': 1, 'execution_nonce': 'a' * 32,
            'source_commit': 'b' * 40, 'driver_tree': 'c' * 40,
            'artifact_id': 'native-rpm-amd64.rpm', 'environment_id': 'fedora', 'variant_id': 'gnome-wayland'}

    def selected(self, directory):
        selected = mailbox.Mailbox(self.execution, 'owned-fedora')
        selected.path = Path(directory).resolve() / 'mailbox'
        selected.create()
        return selected

    def test_private_bounded_atomic_files_and_no_replacement(self):
        with tempfile.TemporaryDirectory() as directory:
            selected = self.selected(directory)
            selected.attach()
            binding = selected.read('binding.json')
            path = selected.path / 'binding.json'
            for invalid in (True, 1.0):
                for record in (dict(binding, format_version=invalid),
                               dict(binding, binding=dict(self.execution, format_version=invalid))):
                    path.write_bytes(protocol.canonical(record))
                    with self.subTest(record=record), self.assertRaises(ValueError):
                        selected.attach()
            path.write_bytes(protocol.canonical(binding))
            selected.attach()
            self.assertIsNone(selected.read('request.json'))
            selected.write('request.json', {'value': 1})
            self.assertEqual(selected.read('request.json'), {'value': 1})
            with self.assertRaises(FileExistsError):
                selected.write('request.json', {'value': 2})
            with self.assertRaises(ValueError):
                selected.read('../outside')
            (selected.path / 'request.json').chmod(0o644)
            with self.assertRaises(ValueError):
                selected.read('request.json')

    def test_refuses_symlinks_stale_binding_duplicate_keys_and_nonfinite_json(self):
        with tempfile.TemporaryDirectory() as directory:
            selected = self.selected(directory)
            selected.execution = {**self.execution, 'execution_nonce': 'd' * 32}
            with self.assertRaises(ValueError):
                selected.attach()
            (selected.path / 'request.json').symlink_to('/dev/null')
            with self.assertRaises(OSError):
                selected.read('request.json')
        for raw in (b'{"a":1,"a":2}', b'{"a":NaN}', b'[]', b' ' * (protocol.MAX_DOCUMENT + 1)):
            with self.subTest(raw=raw[:32]), self.assertRaises(ValueError):
                mailbox.decode(raw)

    def test_server_exposes_only_fixed_poll_ack_close_operations(self):
        class Pipe:
            def __init__(self, raw=b''):
                self.buffer = io.BytesIO(raw)
        output = Pipe()
        with tempfile.TemporaryDirectory() as directory:
            selected = self.selected(directory)
            with patch.object(mailbox, 'Mailbox', return_value=selected), \
                    patch.object(mailbox.sys, 'stdin', Pipe(b'{"operation":"poll"}\n{"operation":"close"}\n')), \
                    patch.object(mailbox.sys, 'stdout', output):
                mailbox.serve(self.execution, 'owned-fedora')
            self.assertEqual(mailbox.decode(output.buffer.getvalue()), {'state': 'waiting'})
            with patch.object(mailbox, 'Mailbox', return_value=selected), \
                    patch.object(mailbox.sys, 'stdin', Pipe(b'{"operation":"exec","command":"foreign"}\n')):
                with self.assertRaises(ValueError):
                    mailbox.serve(self.execution, 'owned-fedora')

    def test_server_stores_valid_acknowledgment_and_rejects_replay(self):
        class Pipe:
            def __init__(self, raw=b''):
                self.buffer = io.BytesIO(raw)

        proc = {'pid': 10, 'parent_pid': 1, 'start_time_ticks': 42}
        pending = {
            'format_version': 1,
            'binding': self.execution,
            'transaction_id': '1' * 32,
            'operation': 'editor-find-needle-v1',
            'ordinal': 0,
            'focus': {
                'launch': proc,
                'entry': proc,
                'frame': proc,
                'entry_focused': True,
                'frame_active': True,
                'frame_visible': True,
            },
        }
        ack = {
            'format_version': 1,
            'request_sha256': protocol.request_sha256(pending),
            'delivery': {
                'format_version': 1,
                'execution_nonce': self.execution['execution_nonce'],
                'vm_id': 'owned-fedora',
                'transaction_id': '1' * 32,
                'operation': 'editor-find-needle-v1',
                'ordinal': 0,
                'event_sha256': protocol.event_sha256('editor-find-needle-v1', 0),
                'lease': {'vm_id': 'owned-fedora'},
                'qmp_ack': {'id': 1, 'return': {}},
            },
        }
        commands = b''.join([
            protocol.canonical({'operation': 'poll'}),
            protocol.canonical({'operation': 'ack', 'acknowledgment': ack}),
            protocol.canonical({'operation': 'poll'}),
            protocol.canonical({'operation': 'close'}),
        ])
        output = Pipe()
        with tempfile.TemporaryDirectory() as directory:
            selected = self.selected(directory)
            selected.write('request.json', pending)
            with patch.object(mailbox, 'Mailbox', return_value=selected), \
                    patch.object(mailbox.sys, 'stdin', Pipe(commands)), \
                    patch.object(mailbox.sys, 'stdout', output):
                mailbox.serve(self.execution, 'owned-fedora')
            responses = [mailbox.decode(line + b'\n') for line in output.buffer.getvalue().splitlines()]
            self.assertEqual(responses, [
                {'state': 'request', 'request': pending},
                {'state': 'acknowledged'},
                {'state': 'acknowledged'},
            ])
            self.assertEqual(selected.read('ack.json'), ack)
            replay = protocol.canonical({'operation': 'ack', 'acknowledgment': ack})
            with patch.object(mailbox, 'Mailbox', return_value=selected), \
                    patch.object(mailbox.sys, 'stdin', Pipe(replay)), \
                    patch.object(mailbox.sys, 'stdout', Pipe()):
                with self.assertRaisesRegex(ValueError, 'replayed'):
                    mailbox.serve(self.execution, 'owned-fedora')


if __name__ == '__main__':
    unittest.main()
