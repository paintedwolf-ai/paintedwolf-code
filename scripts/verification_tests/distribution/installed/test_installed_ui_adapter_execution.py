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


def _profile_fixture(stack: ExitStack, yaml_text: str | None):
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
    if yaml_text is not None:
        yaml_path = prof / 'providers.local.yaml'
        yaml_path.write_text(yaml_text, encoding='utf-8')
        yaml_path.chmod(0o600)
    app = SimpleNamespace(
        binding={'install_root': '/owned', 'images': {'/owned/bin/pw': {'device': 1, 'inode': 2, 'bytes': 3}}},
        observations={'engine_identity': {'pid': 123, 'start_time_ticks': 9}},
        require_running=Mock(), require_engine=Mock(),
    )
    stack.enter_context(patch.object(Path, 'home', return_value=home))
    stack.enter_context(patch.object(profile_observer, 'require_owned_guest'))
    stack.enter_context(patch.object(profile_observer, 'engine_image', return_value=(1, 2, 3)))
    return app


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

    def test_profile_observer_accepts_schema_v5_and_ordinary_yaml_forms(self):
        yaml_variants = [
            # Block style with unquoted values and unrelated provider entry
            (
                'providers:\n'
                '  - id: included\n'
                '    label: Included\n'
                '    kind: llama-cpp\n'
                '    base_url: http://127.0.0.1:1111/v1\n'
                '  - id: custom-1\n'
                '    label: Installed UI abc\n'
                '    kind: openai-compatible\n'
                '    base_url: http://127.0.0.1:4444/v1\n'
                '    requires_api_key: false\n'
            ),
            # Single/double quoted strings, comments, extra whitespace
            (
                '# Local provider catalog\n'
                'providers:\n'
                '  -   id:   "custom-1"   # provider id\n'
                "      label: 'Installed UI abc'\n"
                '      kind:  "openai-compatible"\n'
                "      base_url:  'http://127.0.0.1:4444/v1' # local fixture\n"
                '      requires_api_key:   false\n'
            ),
            # Flow / inline mapping style and omitted requires_api_key (omitempty)
            (
                'providers: [{id: "custom-1", label: \'Installed UI abc\', '
                'kind: openai-compatible, base_url: "http://127.0.0.1:4444/v1"}]\n'
            ),
        ]
        for variant in yaml_variants:
            with self.subTest(yaml_variant=variant[:40]), ExitStack() as stack:
                app = _profile_fixture(stack, variant)
                with profile_observer._database(app) as ro:
                    self.assertEqual(ro.execute('PRAGMA user_version').fetchone(), (5,))
                witness = profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:4444/v1')
                self.assertEqual(witness, {
                    'provider_id': 'custom-1',
                    'kind': 'openai-compatible',
                    'configured': True,
                    'requires_api_key': False,
                    'credential_present': False,
                    'witness_source': 'profile_observer',
                })
                # Wrong endpoint fails closed
                with self.assertRaises(ValueError):
                    profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:9999/v1')

    def test_profile_observer_returns_none_for_empty_or_absent_providers_yaml(self):
        for yaml_text in (None, '', '# comments only\n', 'providers:\n'):
            with self.subTest(yaml_text=yaml_text), ExitStack() as stack:
                app = _profile_fixture(stack, yaml_text)
                self.assertIsNone(
                    profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:4444/v1')
                )

    def test_profile_observer_fails_closed_on_malformed_or_ambiguous_yaml_without_leaking_secrets(self):
        secret_canary = 'SECRET_API_KEY_CANARY_998877'
        bad_cases = [
            # Non-mapping root (top-level list, scalar)
            '- id: custom-1\n  label: Installed UI abc\n',
            '"just a string"\n',
            # Non-list providers field
            'providers: {custom-1: {label: Installed UI abc}}\n',
            # Wrong field types
            'providers:\n  - id: 12345\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n',
            'providers:\n  - id: custom-1\n    label: [Installed UI abc]\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n',
            'providers:\n  - id: custom-1\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n    requires_api_key: "false"\n',
            'providers:\n  - id: custom-1\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n    requires_api_key: 0\n',
            # Keyed provider rejected for keyless fixture
            'providers:\n  - id: custom-1\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n    requires_api_key: true\n',
            # Duplicate matching providers (same label)
            (
                'providers:\n'
                '  - id: custom-1\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n'
                '  - id: custom-2\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n'
            ),
            # Duplicate matching endpoint under different label
            (
                'providers:\n'
                '  - id: custom-1\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n'
                '  - id: custom-2\n    label: Other\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n'
            ),
            # Duplicate provider ids across catalog
            (
                'providers:\n'
                '  - id: dup-1\n    label: First\n    kind: openai-compatible\n    base_url: http://127.0.0.1:1111/v1\n'
                '  - id: dup-1\n    label: Installed UI abc\n    kind: openai-compatible\n    base_url: http://127.0.0.1:4444/v1\n'
            ),
            # Malformed YAML syntax containing a secret canary
            f'providers:\n  - id: [unterminated {secret_canary}\n',
        ]
        for bad_yaml in bad_cases:
            with self.subTest(bad_yaml=bad_yaml[:48]), ExitStack() as stack:
                app = _profile_fixture(stack, bad_yaml)
                with self.assertRaises(ValueError) as ctx:
                    profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:4444/v1')
                self.assertNotIn(secret_canary, str(ctx.exception))

    def test_conversation_uses_atspi_adapter_and_separates_unobserved_sub_assertions(self):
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
        obs = retained.call_args.args[5]
        self.assertEqual(obs['via'], 'atspi_ui_adapter')
        self.assertTrue(obs['provider_ui_cleanup'])
        self.assertEqual(obs['sub_assertions'], {
            'keyless_provider_setup_observed': True,
            'default_selection_observed': False,
            'first_turn_observed': False,
            'credential_provider_reconnect_observed': False,
        })
        self.assertEqual(obs['remaining_requirements'], [
            'default-selection',
            'first-turn',
            'credential-provider-reconnect',
        ])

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
