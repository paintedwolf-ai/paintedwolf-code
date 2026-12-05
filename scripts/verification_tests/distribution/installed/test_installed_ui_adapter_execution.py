"""Ordinary AT-SPI UI adapter keeps native-memory token boundaries intact."""
from contextlib import ExitStack
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, Mock, patch

from linux_release.installed_cases import conversation, documents, profile_observer, ui_adapter
from linux_release.installed_cases.records import CaseUnavailable


class InstalledUiAdapterTests(unittest.TestCase):
    def test_dismiss_first_run_gate_handles_skip_and_multi_step_onboarding_gate(self):
        ui = MagicMock()
        self.assertEqual(ui_adapter.dismiss_first_run_gate(ui), ['Skip'])

        clicked = []
        ui2 = MagicMock()
        def click(name):
            if name in {'Skip', 'Continue without configuring a model'}:
                raise CaseUnavailable('absent')
            clicked.append(name)
        ui2.click.side_effect = click
        actions = ui_adapter.dismiss_first_run_gate(ui2)
        self.assertEqual(actions, ['Continue without a local model', 'Continue', 'Get started'])
        self.assertEqual(clicked, ['Continue without a local model', 'Continue', 'Get started'])

    def test_profile_observer_accepts_schema_v5_and_verifies_keyless_provider_yaml(self):
        with ExitStack() as stack:
            home = Path(stack.enter_context(tempfile.TemporaryDirectory())).resolve()
            prof = home / '.config/paintedwolf'
            prof.mkdir(parents=True, mode=0o700)
            prof.parent.chmod(0o700)
            db = prof / 'store.db'
            conn = sqlite3.connect(db)
            stack.callback(conn.close)
            conn.executescript('''PRAGMA journal_mode=WAL; PRAGMA user_version=5;
              CREATE TABLE projects(id TEXT);
              CREATE TABLE project_roots(id TEXT,project_id TEXT,path TEXT);
              CREATE TABLE sessions(id TEXT,project_id TEXT,status TEXT,provider_id TEXT,model TEXT);
              CREATE TABLE messages(id TEXT,session_id TEXT,role TEXT,tool_result_json TEXT);''')
            conn.commit()
            db.chmod(0o600)
            for suffix in ('-wal', '-shm'):
                Path(str(db) + suffix).chmod(0o600)
            yaml_path = prof / 'providers.local.yaml'
            yaml_path.write_text(
                '- id: custom-1\n'
                '  label: Installed UI abc\n'
                '  kind: openai-compatible\n'
                '  base_url: http://127.0.0.1:4444/v1\n'
                '  requires_api_key: false\n'
            )
            yaml_path.chmod(0o600)
            app = SimpleNamespace(
                binding={'install_root': '/owned', 'images': {'/owned/bin/pw': {'device': 1, 'inode': 2, 'bytes': 3}}},
                observations={'engine_identity': {'pid': 123, 'start_time_ticks': 9}},
                require_running=Mock(), require_engine=Mock(),
            )
            stack.enter_context(patch.object(Path, 'home', return_value=home))
            stack.enter_context(patch.object(profile_observer, 'require_owned_guest'))
            stack.enter_context(patch.object(profile_observer, 'engine_image', return_value=(1, 2, 3)))
            with profile_observer._database(app) as ro:
                self.assertEqual(ro.execute('PRAGMA user_version').fetchone(), (5,))
            witness = profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:4444/v1')
            self.assertEqual(witness['provider_id'], 'custom-1')
            self.assertEqual(witness['witness_source'], 'profile_observer')
            with self.assertRaises(ValueError):
                profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:9999/v1')

    def test_conversation_uses_atspi_adapter_when_private_api_unavailable(self):
        app, provider = MagicMock(), MagicMock()
        app.__enter__.return_value, provider.__enter__.return_value = app, provider
        app.observations = {'private_api_available': False}
        app.streams.return_value = {}
        provider.observations = {'requests': 0}
        with patch.object(conversation, 'InstalledApp', return_value=app), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'add_keyless_provider_via_ui',
                             return_value=('Installed UI x', {'provider_id': 'p1', 'witness_source': 'profile_observer'}, ['Continue', 'Get started'])) as add_ui, \
                patch.object(conversation, 'remove_provider_via_ui', return_value=True) as remove_ui, \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'provider-onboarding', None)
        add_ui.assert_called_once_with(app, provider)
        remove_ui.assert_called_once_with(app, 'Installed UI x')
        app.request.assert_not_called()
        self.assertEqual(retained.call_args.args[5]['via'], 'atspi_ui_adapter')
        self.assertTrue(retained.call_args.args[5]['provider_ui_cleanup'])

    def test_documents_visual_roundtrip_uses_gui_turn_and_atspi_redacted_send_when_private_api_unavailable(self):
        app = MagicMock()
        app.__enter__.return_value = app
        app.observations = {'private_api_available': False, 'capture_complete': True, 'output_limit': False}
        app.streams.return_value = {'app-stdout': b''}
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.images = [b'\x89PNG\r\n\x1a\nfake']
        provider.canary_in_text = False
        provider.observations = {'requests': 1}
        turn = MagicMock()
        turn.__enter__.return_value = turn
        turn.wait.return_value = [{'tool': 'view_image', 'outcome': 'completed'}]
        with tempfile.TemporaryDirectory() as tmp:
            turn.workspace = Path(tmp)
            with patch.object(documents, 'InstalledApp', return_value=app), \
                    patch.object(documents, 'VisualProvider', return_value=provider), \
                    patch.object(ui_adapter, 'GuiToolTurn', return_value=turn) as gui_turn_cls, \
                    patch.object(ui_adapter, 'approve_redacted_send_via_ui', return_value={'action': 'Send redacted', 'via': 'atspi_ui', 'status': 'approved'}) as approve_ui, \
                    patch.object(documents, 'read_pixels', return_value=({'public_heading_read': True, 'fixture_canary_read': False}, {'stdout': b'', 'stderr': b''})):
                obs, _ = documents.visual_roundtrip({'install_root': '/opt/painted-wolf-code'}, secret=True)
        gui_turn_cls.assert_called_once()
        approve_ui.assert_called_once_with(app)
        self.assertEqual(obs['redacted_send']['via'], 'atspi_ui')
        self.assertEqual(obs['result']['via'], 'atspi_ui_adapter')
