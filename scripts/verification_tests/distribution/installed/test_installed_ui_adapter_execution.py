"""Ordinary AT-SPI UI adapter keeps native-memory token boundaries intact."""
from contextlib import ExitStack
import hashlib
from pathlib import Path
import sqlite3
import tempfile
import traceback
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, Mock, patch
from uuid import uuid4

import yaml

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
        yaml_path.touch(mode=0o600, exist_ok=False)
        yaml_path.write_text(yaml_text, encoding='utf-8')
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
        # The parser prints the offending source line. Use a public fixture ID
        # to prove the observer suppresses even a diagnostic containing that value.
        marker = uuid4().hex[:12]
        malformed = f'providers:\n  - api_key: @{marker}\n'
        with self.assertRaises(yaml.YAMLError) as raw:
            yaml.safe_load(malformed)
        self.assertIn(marker, str(raw.exception))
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
            malformed,
        ]
        for index, bad_yaml in enumerate(bad_cases):
            with self.subTest(index=index), ExitStack() as stack:
                app = _profile_fixture(stack, bad_yaml)
                with self.assertRaises(ValueError) as ctx:
                    profile_observer.provider_for_endpoint(app, 'Installed UI abc', 'http://127.0.0.1:4444/v1')
                self.assertNotIn(marker, "".join(traceback.format_exception(ctx.exception)))

    def test_protected_onboarding_runs_second_authenticated_turn_after_first_app_stop(self):
        app, provider = MagicMock(), MagicMock()
        app.__enter__.return_value, provider.__enter__.return_value = app, provider
        app.observations = {'private_api_available': False, 'capture_complete': True, 'output_limit': False}
        app.streams.return_value = {}
        provider.observations = {'requests': 0}
        with patch.object(conversation, 'InstalledApp', return_value=app), \
                patch.object(conversation, 'ProviderFixture', return_value=provider) as fixture_type, \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'add_keyless_provider_via_ui',
                             return_value=('Installed UI x', {'provider_id': 'p1', 'witness_source': 'profile_observer'}, ['Continue', 'Get started'])) as add_ui, \
                patch.object(conversation, 'remove_provider_via_ui', return_value=True) as remove_ui, \
                patch.object(conversation, 'first_credential_turn',
                             return_value={'model_selection': {'default_selection_observed': True}}) as first, \
                patch.object(conversation, 'reconnect_credential_turn',
                             side_effect=lambda *args: (app.stop.assert_called_once() or {}, {})) as reconnect, \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            keyed = fixture_type.gui.return_value.__enter__.return_value
            conversation.execute({}, 'conversation', 'provider-onboarding', None)
        add_ui.assert_called_once_with(app, provider)
        remove_ui.assert_called_once_with(app, 'Installed UI x')
        first.assert_called_once_with(app, keyed)
        reconnect.assert_called_once_with({}, keyed, first.return_value)
        app.request.assert_not_called()
        obs = retained.call_args.args[5]
        self.assertEqual(obs['via'], 'atspi_ui_adapter')
        self.assertTrue(obs['provider_ui_cleanup'])
        self.assertEqual(obs['sub_assertions'], {
            'keyless_provider_setup_observed': True,
            'default_selection_observed': True,
            'first_turn_observed': True,
            'credential_provider_reconnect_observed': True,
        })
        self.assertEqual(obs['remaining_requirements'], [])
        self.assertEqual(retained.call_args.args[4], 'passed')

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
                    patch.object(documents, 'verify_positive_canary_control', return_value={
                        'source_fixture_sha256': 'b' * 64,
                        'rendered_png_sha256': 'a' * 64,
                        'rendered_png_bytes': 123,
                        'word_count': 4,
                        'public_heading_read': True,
                        'fixture_canary_read': True,
                    }) as positive_control, \
                    patch.object(documents, 'read_pixels', return_value=(
                        {'public_heading_read': True, 'fixture_canary_read': False},
                        {'stdout': b'', 'stderr': b''},
                    )) as read_pixels_mock:
                obs, _ = documents.visual_roundtrip({'install_root': '/opt/painted-wolf-code'}, verify_redaction=True)
        gui_turn_cls.assert_called_once()
        approve_ui.assert_called_once_with(app)
        positive_control.assert_called_once()
        self.assertEqual(positive_control.call_args.args[0], {'install_root': '/opt/painted-wolf-code'})
        self.assertIn(documents.CANARY.encode(), positive_control.call_args.args[1])
        read_pixels_mock.assert_called_once()
        self.assertEqual(obs['redacted_send']['via'], 'atspi_ui')
        self.assertEqual(obs['result']['via'], 'atspi_ui_adapter')
        self.assertIs(obs['positive_control']['fixture_canary_read'], True)

    def test_open_ai_providers_settings_and_add_remove_provider_via_ui(self):
        # Already visible
        ui_ready = MagicMock()
        self.assertEqual(ui_adapter.open_ai_providers_settings(ui_ready), [])

        # Navigate via direct 'Add a provider' button
        ui_direct = MagicMock()
        ui_direct.find.side_effect = CaseUnavailable('not visible')
        self.assertEqual(ui_adapter.open_ai_providers_settings(ui_direct), ['Add a provider'])

        # Navigate Settings -> AI providers (skipping missing 'Add a provider')
        ui_nav = MagicMock()
        ui_nav.find.side_effect = CaseUnavailable('not visible')
        ui_nav.click.side_effect = [CaseUnavailable('no direct'), None, None]
        self.assertEqual(ui_adapter.open_ai_providers_settings(ui_nav), ['Settings', 'AI providers'])

        ui_partial = MagicMock()
        ui_partial.find.side_effect = CaseUnavailable('not visible')
        ui_partial.click.side_effect = [CaseUnavailable('no direct'), CaseUnavailable('no settings'), None]
        self.assertEqual(ui_adapter.open_ai_providers_settings(ui_partial), ['AI providers'])

        # _fill_first falls back to WebKitGTK placeholder-suffixed AT-SPI name and raises when all absent
        ui_fb = MagicMock()
        ui_fb.api.ROLE_ENTRY = 'entry'
        ui_fb.fill.side_effect = [CaseUnavailable('short missing'), None]
        self.assertEqual(
            ui_adapter._fill_first(ui_fb, ui_adapter.PROVIDER_URL_FIELDS, 'http://127.0.0.1:4444/v1'),
            'Endpoint URL http://127.0.0.1:8080/v1',
        )
        ui_fb_miss = MagicMock()
        ui_fb_miss.api.ROLE_ENTRY = 'entry'
        ui_fb_miss.fill.side_effect = CaseUnavailable('missing')
        with self.assertRaises(CaseUnavailable):
            ui_adapter._fill_first(ui_fb_miss, ui_adapter.PROVIDER_URL_FIELDS, 'http://127.0.0.1:4444/v1')

        # add_keyless_provider_via_ui happy path
        ui_add = MagicMock()
        ui_add.__enter__.return_value = ui_add
        ui_add.api.ROLE_ENTRY = 'entry'
        app = MagicMock()
        fixture = SimpleNamespace(base_url='http://127.0.0.1:4444/v1')
        witness = {'provider_id': 'p-1', 'witness_source': 'profile_observer'}
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_add), \
                patch.object(ui_adapter, 'dismiss_first_run_gate', return_value=['Skip']), \
                patch.object(ui_adapter, 'open_ai_providers_settings', return_value=['Settings']), \
                patch.object(ui_adapter, 'provider_for_endpoint', side_effect=[None, witness]), \
                patch.object(ui_adapter.time, 'sleep'):
            label, got, nav = ui_adapter.add_keyless_provider_via_ui(app, fixture)
        self.assertTrue(label.startswith('Installed UI '))
        self.assertEqual(got, witness)
        self.assertEqual(nav, ['Skip', 'Settings'])

        # add_keyless_provider_via_ui timeout fails closed
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_add), \
                patch.object(ui_adapter, 'dismiss_first_run_gate', return_value=[]), \
                patch.object(ui_adapter, 'open_ai_providers_settings', return_value=[]), \
                patch.object(ui_adapter, 'provider_for_endpoint', return_value=None), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 31.0]):
            with self.assertRaises(ValueError):
                ui_adapter.add_keyless_provider_via_ui(app, fixture)

        # remove_provider_via_ui happy (disappears), retained (fails), and absent paths
        ui_rm = MagicMock()
        ui_rm.__enter__.return_value = ui_rm
        ui_rm.click.side_effect = [CaseUnavailable('nope'), None]
        ui_rm.find.side_effect = CaseUnavailable('gone')
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_rm):
            self.assertTrue(ui_adapter.remove_provider_via_ui(app, 'Installed UI x'))

        ui_rm_stuck = MagicMock()
        ui_rm_stuck.__enter__.return_value = ui_rm_stuck
        ui_rm_stuck.click.return_value = None
        ui_rm_stuck.find.return_value = MagicMock()
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_rm_stuck), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 11.0]), \
                patch.object(ui_adapter.time, 'sleep'):
            self.assertFalse(ui_adapter.remove_provider_via_ui(app, 'Installed UI x'))

        ui_rm_none = MagicMock()
        ui_rm_none.__enter__.return_value = ui_rm_none
        ui_rm_none.click.side_effect = CaseUnavailable('nope')
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_rm_none):
            self.assertFalse(ui_adapter.remove_provider_via_ui(app, 'Installed UI x'))

    def test_approve_redacted_send_and_gui_tool_turn_happy_and_failure_paths(self):
        from linux_release.installed_cases.records import CaseFailed

        app = MagicMock(binding={'install_root': '/opt/painted-wolf-code'})
        provider = SimpleNamespace(base_url='http://127.0.0.1:4444/v1', calls=[{'name': 'view_image'}])

        # approve_redacted_send_via_ui happy + timeout
        ui_ok = MagicMock()
        ui_ok.__enter__.return_value = ui_ok
        ui_ok.click.side_effect = [CaseUnavailable('wait'), None]
        ui_ok.find.side_effect = CaseUnavailable('no menu')
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_ok), patch.object(ui_adapter.time, 'sleep'):
            res = ui_adapter.approve_redacted_send_via_ui(app, timeout=5.0)
        self.assertEqual(res['status'], 'approved')

        ui_miss = MagicMock()
        ui_miss.__enter__.return_value = ui_miss
        ui_miss.click.side_effect = CaseUnavailable('missing')
        ui_miss.find.side_effect = CaseUnavailable('missing')
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_miss), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 10.0]):
            with self.assertRaises(CaseUnavailable):
                ui_adapter.approve_redacted_send_via_ui(app, timeout=1.0)

        # GuiToolTurn non-bool vision rejected
        with self.assertRaises(ValueError):
            ui_adapter.GuiToolTurn(app, provider, Path('/tmp'), vision='yes')

        # GuiToolTurn full happy lifecycle (__enter__ -> submit -> wait -> __exit__)
        ui_chat = MagicMock()
        ui_chat.__enter__.return_value = ui_chat
        ui_chat.api.ROLE_ENTRY = 'entry'
        ui_chat.api.ROLE_PUSH_BUTTON = 'button'
        tip = SimpleNamespace(name='Got it', getRole=lambda: 'button')
        entry = SimpleNamespace(name='Message…', getRole=lambda: 'entry')
        ui_chat.windows.return_value = [('owned', object())]
        ui_chat.descendants.side_effect = [[tip], [entry]]
        ui_chat.visible.return_value = True
        provider.gui_purpose = False
        provider.supports_vision = False
        provider.observations = [{'completed': False}]
        provider.lock = None
        poll_count = 0

        def _invocations_step(*_args, **_kwargs):
            nonlocal poll_count
            poll_count += 1
            if poll_count == 1:
                return []
            if poll_count == 2:
                return [{'tool': 'view_image', 'outcome': 'completed'}]
            provider.observations.append({'completed': True})
            return [{'tool': 'view_image', 'outcome': 'completed'}]

        with patch.object(ui_adapter, 'add_litellm_provider_via_ui',
                          return_value=('Installed UI 1', {'provider_id': 'p1'}, ['Skip'])), \
                patch.object(ui_adapter, 'select_discovered_model_via_ui',
                             return_value={'default_selection_observed': True, 'via': 'atspi_ui'}), \
                patch.object(ui_adapter, 'run', return_value={'exit_code': 0, 'timed_out': False, 'output_limit': False}), \
                patch.object(ui_adapter, 'project_for_owned_root', side_effect=[None, {'project_id': 'proj-1'}]), \
                patch.object(ui_adapter, 'sessions_for_project', return_value=[{'id': 'sess-1'}]), \
                patch.object(ui_adapter, 'DesktopUI', return_value=ui_chat), \
                patch.object(ui_adapter, 'invocations', side_effect=_invocations_step), \
                patch.object(ui_adapter, 'remove_provider_via_ui', return_value=True) as rm_mock, \
                patch.object(ui_adapter.time, 'sleep'):
            with ui_adapter.GuiToolTurn(app, provider, Path('/tmp/proj'), vision=True) as turn:
                self.assertIs(provider.gui_purpose, True)
                self.assertIs(provider.supports_vision, True)
                turn.submit()
                found = turn.wait()
            self.assertEqual(poll_count, 3)
            self.assertEqual(found[0]['outcome'], 'completed')
            self.assertEqual(turn.observations['session_id'], 'sess-1')
            self.assertEqual([call.args[0] for call in ui_chat.click.call_args_list], ['Got it', 'Send message'])
            self.assertEqual(ui_chat.fill.call_args.args[:2], ('entry', 'Message…'))
            rm_mock.assert_called_once_with(app, 'Installed UI 1')

        # GuiToolTurn failure paths: pw open refused, session timeout, composer unavailable, wait timeout
        with patch.object(ui_adapter, 'add_litellm_provider_via_ui', return_value=('L', {'provider_id': 'p1'}, [])), \
                patch.object(ui_adapter, 'select_discovered_model_via_ui',
                             return_value={'default_selection_observed': True, 'via': 'atspi_ui'}), \
                patch.object(ui_adapter, 'remove_provider_via_ui', return_value=True) as rm_fail1, \
                patch.object(ui_adapter, 'run', return_value={'exit_code': 1, 'timed_out': False, 'output_limit': False}):
            with self.assertRaises(CaseFailed):
                ui_adapter.GuiToolTurn(app, provider, Path('/tmp/proj')).__enter__()
            rm_fail1.assert_called_once_with(app, 'L')

        with patch.object(ui_adapter, 'add_litellm_provider_via_ui', return_value=('L', {'provider_id': 'p1'}, [])), \
                patch.object(ui_adapter, 'select_discovered_model_via_ui',
                             return_value={'default_selection_observed': True, 'via': 'atspi_ui'}), \
                patch.object(ui_adapter, 'remove_provider_via_ui', return_value=True) as rm_fail2, \
                patch.object(ui_adapter, 'run', return_value={'exit_code': 0, 'timed_out': False, 'output_limit': False}), \
                patch.object(ui_adapter, 'project_for_owned_root', return_value=None), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 31.0]):
            with self.assertRaises(CaseUnavailable):
                ui_adapter.GuiToolTurn(app, provider, Path('/tmp/proj')).__enter__()
            rm_fail2.assert_called_once_with(app, 'L')

        turn_err = ui_adapter.GuiToolTurn(app, provider, Path('/tmp/proj'))
        turn_err.session_id = 'sess-1'
        ui_no_entry = MagicMock()
        ui_no_entry.__enter__.return_value = ui_no_entry
        ui_no_entry.api.ROLE_ENTRY = 'entry'
        ui_no_entry.fill.side_effect = CaseUnavailable('missing')
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_no_entry), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 26.0]):
            with self.assertRaises(CaseUnavailable):
                turn_err.submit()
        with patch.object(ui_adapter, 'invocations', return_value=[]), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 91.0]):
            with self.assertRaises(CaseUnavailable):
                turn_err.wait()

        # Vision completion wait fails closed on missing/empty/prior/error observations,
        # honors provider.lock, and non-vision turns clear supports_vision.
        import threading
        vision_provider = MagicMock()
        vision_provider.calls = [{'name': 'view_image', 'arguments': {'path': 'fixture.svg'}}]
        vision_provider.lock = threading.Lock()
        vision_provider.observations = [{'completed': True}]  # prior-turn completion
        vision_turn = ui_adapter.GuiToolTurn(app, vision_provider, Path('/tmp/proj'), vision=True)
        vision_turn.session_id = 'sess-1'
        vision_turn._record_provider_obs_start()
        self.assertFalse(vision_turn._provider_completed())
        vision_provider.observations.append({'completed': False})
        self.assertFalse(vision_turn._provider_completed())
        vision_provider.observations.append({'completed': 'error'})
        self.assertFalse(vision_turn._provider_completed())
        with patch.object(ui_adapter, 'invocations', return_value=[{'tool': 'view_image', 'outcome': 'completed'}]), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 1.0, 91.0]), \
                patch.object(ui_adapter.time, 'sleep'):
            with self.assertRaises(CaseUnavailable):
                vision_turn.wait()
        vision_provider.observations.append({'completed': True})
        self.assertTrue(vision_turn._provider_completed())
        vision_provider.observations = None
        self.assertFalse(vision_turn._provider_completed())

        non_vision_provider = MagicMock()
        non_vision_provider.calls = [{'name': 'command', 'arguments': {}}]
        non_vision_provider.supports_vision = True
        with patch.object(ui_adapter, 'add_litellm_provider_via_ui', return_value=('L', {'provider_id': 'p1'}, [])), \
                patch.object(ui_adapter, 'select_discovered_model_via_ui',
                             return_value={'default_selection_observed': True, 'via': 'atspi_ui'}), \
                patch.object(ui_adapter, 'run', return_value={'exit_code': 0, 'timed_out': False, 'output_limit': False}), \
                patch.object(ui_adapter, 'project_for_owned_root', return_value={'project_id': 'proj-1'}), \
                patch.object(ui_adapter, 'sessions_for_project', return_value=[{'id': 'sess-1'}]), \
                patch.object(ui_adapter, 'remove_provider_via_ui', return_value=True):
            with ui_adapter.GuiToolTurn(app, non_vision_provider, Path('/tmp/proj'), vision=False):
                self.assertIs(non_vision_provider.gui_purpose, True)
                self.assertIs(non_vision_provider.supports_vision, False)

    def test_profile_observer_accepts_sealed_generation_engine_image_and_refuses_tampered(self):
        import hashlib
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve() / 'opt' / 'painted-wolf-code'
            gen_id = 'a' * 64
            payload = b'sealed-pw-engine-binary'
            sha = hashlib.sha256(payload).hexdigest()
            gen_bin = root / 'generations' / gen_id / 'bin' / 'pw'
            gen_bin.parent.mkdir(parents=True)
            gen_bin.write_bytes(payload)
            gen_bin.chmod(0o755)
            st = gen_bin.stat()

            app = SimpleNamespace(
                binding={
                    'install_root': str(root),
                    'images': {
                        str(root / 'bin/pw'): {
                            'device': 999,
                            'inode': 888,
                            'bytes': len(payload),
                            'sha256': sha,
                            'mode': 0o755,
                        },
                    },
                },
                observations={'selected_generation_id': gen_id, 'engine_identity': {'pid': 42}},
            )
            self.assertEqual(
                profile_observer._expected_engine_image(app),
                (st.st_dev, st.st_ino, st.st_size),
            )

            # Tampered generation executable -> refused
            gen_bin.write_bytes(b'tampered-pw-engine-XXXX')
            with self.assertRaisesRegex(ValueError, 'sealed candidate image'):
                profile_observer._expected_engine_image(app)

    def test_provider_form_failure_retains_only_fixed_route_controls(self):
        ui = Mock(spec=ui_adapter.DesktopUI)
        ui.app = SimpleNamespace(observations={})
        missing = CaseUnavailable('normal-native-control-observation-deadline')
        missing.observations = {'desktop_control': {'inventory_complete': False}}
        ui.click.side_effect = missing
        with patch.object(ui_adapter, 'dismiss_first_run_gate', return_value=['Skip']), \
             patch.object(ui_adapter, 'open_ai_providers_settings', return_value=['Settings']), \
             patch.object(ui_adapter, '_visible_controls', return_value=({'Files': 1, 'private project': 2}, {})), \
             self.assertRaises(CaseUnavailable) as caught:
            ui_adapter._open_provider_form(ui)
        self.assertEqual(caught.exception.observations['desktop_control'], {
            'inventory_complete': False, 'onboarding_actions': ['Skip'],
            'settings_navigation': ['Settings'], 'visible_route_controls': ['Files'], 'route_states': [],
        })

    def test_single_pass_desktop_ui_onboarding_and_settings_navigation(self):
        class FakeAction:
            def __init__(self, on_click):
                self.nActions = 1
                self._on_click = on_click

            def doAction(self, idx):
                assert idx == 0
                self._on_click()
                return True

        class FakeNode:
            def __init__(self, role, name, on_click=None):
                self._role = role
                self.name = name
                self.parent = None
                self._on_click = on_click or (lambda: None)

            def getRole(self):
                return self._role

            def getState(self):
                return SimpleNamespace(contains=lambda state: False)

            def queryAction(self):
                return FakeAction(self._on_click)

        api = SimpleNamespace(ROLE_PUSH_BUTTON=43, ROLE_RADIO_BUTTON=44, ROLE_DIALOG=16, STATE_DEFUNCT=2)

        def make_ui(screen_fn):
            ui = object.__new__(ui_adapter.DesktopUI)
            ui.api = api
            ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda: None), observations={})
            ui.windows = lambda deadline=None: [(None, 'win')]
            ui.descendants = lambda win, deadline=None: iter(screen_fn())
            ui.visible = lambda node: True
            return ui

        # 1. Already settled workspace -> returns [] immediately without clicking anything.
        ui_settled = make_ui(lambda: [FakeNode(43, 'Settings'), FakeNode(43, 'All projects')])
        self.assertEqual(ui_adapter.dismiss_first_run_gate(ui_settled, timeout=2.0), [])

        # 2. Onboarding Step 1 (radio -> Continue) -> Step 2 (Get started) -> Workspace (Settings).
        state = {'step': 0}
        def step_nodes():
            if state['step'] == 0:
                return [FakeNode(44, 'Files and chat Your project files', lambda: state.__setitem__('step', 1))]
            if state['step'] == 1:
                return [FakeNode(43, 'Continue', lambda: state.__setitem__('step', 2))]
            if state['step'] == 2:
                return [FakeNode(43, 'Get started', lambda: state.__setitem__('step', 3))]
            return [FakeNode(43, 'Settings')]

        with patch.object(ui_adapter.time, 'sleep'):
            actions = ui_adapter.dismiss_first_run_gate(make_ui(step_nodes), timeout=5.0)
        self.assertEqual(actions, ['Files and chat', 'Continue', 'Get started'])

        # 3. Settings already open (both 'Settings' and 'AI providers' visible): must click
        #    'AI providers' directly and NEVER toggle 'Settings' closed!
        nav_state = {'step': 'settings_open', 'clicked': []}
        def settings_open_nodes():
            if nav_state['step'] == 'settings_open':
                return [
                    FakeNode(43, 'Settings', lambda: (nav_state['clicked'].append('Settings'), nav_state.__setitem__('step', 'closed'))),
                    FakeNode(43, 'AI providers', lambda: (nav_state['clicked'].append('AI providers'), nav_state.__setitem__('step', 'providers'))),
                ]
            if nav_state['step'] == 'providers':
                return [FakeNode(43, 'Add AI provider')]
            return []

        with patch.object(ui_adapter.time, 'sleep'):
            nav = ui_adapter.open_ai_providers_settings(make_ui(settings_open_nodes), timeout=5.0)
        self.assertEqual(nav, ['AI providers'])
        self.assertEqual(nav_state['clicked'], ['AI providers'])

        # 4. Workspace -> Settings -> AI providers -> Add AI provider
        full_state = {'step': 'workspace'}
        def full_nodes():
            if full_state['step'] == 'workspace':
                return [FakeNode(43, 'Settings', lambda: full_state.__setitem__('step', 'settings'))]
            if full_state['step'] == 'settings':
                return [
                    FakeNode(43, 'Settings'),
                    FakeNode(43, 'AI providers', lambda: full_state.__setitem__('step', 'providers')),
                ]
            return [FakeNode(43, 'Add AI provider')]

        with patch.object(ui_adapter.time, 'sleep'):
            nav_full = ui_adapter.open_ai_providers_settings(make_ui(full_nodes), timeout=5.0)
        self.assertEqual(nav_full, ['Settings', 'AI providers'])

    def test_desktop_ui_require_showing_false_matches_scrolled_visible_provider_kind(self):
        from linux_release.installed_cases import desktop_ui

        class FakeState:
            def __init__(self, flags):
                self._flags = set(flags)

            def contains(self, flag):
                return flag in self._flags

        class FakeAction:
            nActions = 1

            def __init__(self):
                self.clicks = 0

            def doAction(self, index):
                self.clicks += 1
                return index == 0

        class FakeNode:
            def __init__(self, role, name, flags, children=None):
                self._role = role
                self.name = name
                self._state = FakeState(flags)
                self._children = list(children or [])
                self.childCount = len(self._children)
                self._action = FakeAction()

            def getRole(self):
                return self._role

            def getState(self):
                return self._state

            def __getitem__(self, idx):
                return self._children[idx]

            def queryAction(self):
                return self._action

        api = SimpleNamespace(
            ROLE_FRAME=23,
            ROLE_DIALOG=16,
            ROLE_PUSH_BUTTON=43,
            STATE_DEFUNCT=1,
            STATE_SHOWING=2,
            STATE_VISIBLE=3,
            STATE_SENSITIVE=4,
            STATE_ENABLED=5,
        )
        scrolled_btn = FakeNode(43, 'OpenAI-compatible', {3, 4, 5})
        hidden_btn = FakeNode(43, 'Hidden', {4, 5})
        defunct_btn = FakeNode(43, 'Defunct', {1, 3, 4, 5})
        disabled_btn = FakeNode(43, 'Disabled', {3, 4})
        window = FakeNode(23, 'Painted Wolf Code', {2, 3, 4, 5}, [scrolled_btn, hidden_btn, defunct_btn, disabled_btn])

        app = SimpleNamespace(
            process=SimpleNamespace(poll=lambda: None),
            observations={'session': {}},
        )
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.app = app
        ui.api = api
        identity = {'pid': 42, 'start_time_ticks': 100}
        ui.windows = lambda deadline=None: [(identity, window)]

        self.assertFalse(ui.visible(scrolled_btn))
        self.assertTrue(ui.visible(scrolled_btn, require_showing=False))
        self.assertFalse(ui.visible(hidden_btn, require_showing=False))
        self.assertFalse(ui.visible(defunct_btn, require_showing=False))
        self.assertFalse(ui.visible(disabled_btn, require_showing=False))

        with patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True):
            ui.click('OpenAI-compatible', require_showing=False)
        self.assertEqual(scrolled_btn._action.clicks, 1)

        # Dialog-scoped lookup: matches scrolled STATE_VISIBLE option inside visible 'Add an AI provider' dialog,
        # rejects matching button on a background surface outside the dialog, and rejects non-actionable disabled button.
        class _DialogState:
            def __init__(self, states):
                self._states = set(states)
            def contains(self, s):
                return s in self._states

        class _DialogAction:
            def __init__(self):
                self.nActions = 1
                self.clicks = 0
            def doAction(self, _idx):
                self.clicks += 1
                return True

        class _DialogNode:
            def __init__(self, role, name, states, children=()):
                self._role = role
                self.name = name
                self._states = _DialogState(states)
                self._children = list(children)
                self._action = _DialogAction()
            @property
            def childCount(self):
                return len(self._children)
            def __getitem__(self, idx):
                return self._children[idx]
            def getRole(self):
                return self._role
            def getState(self):
                return self._states
            def queryAction(self):
                return self._action

        api2 = SimpleNamespace(
            STATE_DEFUNCT=1, STATE_SHOWING=2, STATE_VISIBLE=3, STATE_SENSITIVE=4, STATE_ENABLED=5,
            ROLE_PUSH_BUTTON=43, ROLE_DIALOG=16,
        )
        ui2 = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui2.api = api2
        ui2.app = SimpleNamespace(process=SimpleNamespace(poll=lambda: None))
        identity = {'pid': 1234, 'start_time_ticks': 99}

        # Background surface button (outside dialog) + dialog scrolled button -> only dialog button clicked.
        bg_btn = _DialogNode(43, 'OpenAI-compatible', {2, 3, 4, 5})
        dlg_btn = _DialogNode(43, 'OpenAI-compatible', {3, 4, 5})
        dlg = _DialogNode(16, 'Add an AI provider', {2, 3, 4, 5}, children=[dlg_btn])
        win_with_dlg = _DialogNode(0, 'Main', {2, 3, 4, 5}, children=[bg_btn, dlg])
        with patch.object(ui2, 'windows', return_value=[(identity, win_with_dlg)]), \
             patch.object(desktop_ui, 'process_identity', return_value=identity), \
             patch.object(desktop_ui, 'owned_process', return_value=True):
            ui2.click('OpenAI-compatible', require_showing=False, dialog_name='Add an AI provider')
        self.assertEqual(dlg_btn._action.clicks, 1)
        self.assertEqual(bg_btn._action.clicks, 0)

        # Wrong-surface negative control: button exists on background surface only, no visible dialog -> CaseUnavailable.
        win_bg_only = _DialogNode(0, 'Main', {2, 3, 4, 5}, children=[bg_btn])
        with patch.object(ui2, 'windows', return_value=[(identity, win_bg_only)]), \
             patch.object(desktop_ui.time, 'monotonic', side_effect=[0.0, 0.1, 20.0]):
            with self.assertRaises(CaseUnavailable):
                ui2.click('OpenAI-compatible', require_showing=False, dialog_name='Add an AI provider')

        # Non-actionable (disabled) button inside visible dialog -> CaseUnavailable.
        disabled_btn = _DialogNode(43, 'OpenAI-compatible', {3, 4})  # missing STATE_ENABLED (5)
        dlg_disabled = _DialogNode(16, 'Add an AI provider', {2, 3, 4, 5}, children=[disabled_btn])
        win_disabled = _DialogNode(0, 'Main', {2, 3, 4, 5}, children=[dlg_disabled])
        with patch.object(ui2, 'windows', return_value=[(identity, win_disabled)]), \
             patch.object(desktop_ui.time, 'monotonic', side_effect=[0.0, 0.1, 20.0]):
            with self.assertRaises(CaseUnavailable):
                ui2.click('OpenAI-compatible', require_showing=False, dialog_name='Add an AI provider')

    def test_add_keyless_provider_via_ui_passes_require_showing_false_for_desktop_ui(self):
        from linux_release.installed_cases import desktop_ui

        clicks = []
        fills = []

        class RecordingDesktopUI(desktop_ui.DesktopUI):
            def __init__(self, _app):
                self.api = SimpleNamespace(ROLE_ENTRY=79)

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def click(self, name, **kwargs):
                clicks.append((name, kwargs))

            def find(self, role, names, **kwargs):
                return SimpleNamespace(name=names[0])

            def fill(self, role, name, value, **kwargs):
                fills.append((role, name, value, kwargs))
                return None

        app = MagicMock()
        fixture = SimpleNamespace(base_url='http://127.0.0.1:4444/v1')
        witness = {'provider_id': 'p-scrolled', 'witness_source': 'profile_observer'}

        with patch.object(ui_adapter, 'DesktopUI', RecordingDesktopUI), \
                patch.object(ui_adapter, 'dismiss_first_run_gate', return_value=[]), \
                patch.object(ui_adapter, 'open_ai_providers_settings', return_value=['Settings']), \
                patch.object(ui_adapter, 'provider_for_endpoint', return_value=witness):
            _, got, _ = ui_adapter.add_keyless_provider_via_ui(app, fixture)

        self.assertEqual(got, witness)
        self.assertEqual(clicks, [
            ('Add AI provider', {}),
            ('OpenAI-compatible', {'require_showing': False, 'dialog_name': 'Add an AI provider'}),
            ('Add AI provider', {'require_showing': False, 'dialog_name': 'Add an AI provider'}),
        ])
        self.assertEqual(len(fills), 2)
        self.assertEqual(fills[0][3], {
            'require_showing': False,
            'dialog_name': 'Add an AI provider',
            'allow_keyboard_fallback': True,
            'prefer_keyboard': True,
        })
        self.assertEqual(fills[1][2], 'http://127.0.0.1:4444/v1')
        self.assertEqual(fills[1][3], {
            'require_showing': False,
            'dialog_name': 'Add an AI provider',
            'allow_keyboard_fallback': True,
            'prefer_keyboard': True,
        })

    def test_desktop_ui_fill_handles_webkitgtk_editable_fallbacks_and_scrolled_entries(self):
        from linux_release.installed_cases import desktop_ui, security

        class _StateSet:
            def __init__(self, states):
                self._states = set(states)
            def contains(self, state):
                return state in self._states

        class _ScrolledEntry:
            def __init__(self, role, name, states, *, editable=None, text=None, component=None, children=()):
                self._role = role
                self.name = name
                self._states = _StateSet(states)
                self._editable = editable
                self._text = text
                self._component = component
                self._children = list(children)
                self.childCount = len(self._children)
            def __getitem__(self, idx):
                return self._children[idx]
            def getChildAtIndex(self, idx):
                return self._children[idx]
            def getRole(self):
                return self._role
            def getState(self):
                return self._states
            def queryEditableText(self):
                if isinstance(self._editable, Exception):
                    raise self._editable
                return self._editable
            def queryText(self):
                return self._text
            def queryComponent(self):
                return self._component

        api = SimpleNamespace(
            STATE_DEFUNCT=1, STATE_SHOWING=2, STATE_VISIBLE=3, STATE_SENSITIVE=4, STATE_ENABLED=5, STATE_FOCUSED=6,
            ROLE_ENTRY=79, ROLE_DIALOG=16, DESKTOP_COORDS=0,
        )
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api = api
        ui.app = SimpleNamespace(
            process=SimpleNamespace(poll=lambda: None),
            observations={'session': {'display': ':99'}},
        )
        identity = {'pid': 1234, 'start_time_ticks': 99}

        # 1. Scrolled entry where setTextContents raises NotImplementedError -> deleteText + insertText succeeds.
        ops = []
        editable_ins = SimpleNamespace(
            setTextContents=MagicMock(side_effect=NotImplementedError('no setTextContents')),
            deleteText=lambda s, e: ops.append(('delete', s, e)) or True,
            insertText=lambda pos, val, n: ops.append(('insert', pos, val, n)) or True,
        )
        entry_ins = _ScrolledEntry(
            79, 'Endpoint URL', {3, 4, 5},  # STATE_VISIBLE only (scrolled)
            editable=editable_ins, text=SimpleNamespace(characterCount=5),
        )
        dlg_ins = _ScrolledEntry(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry_ins])
        win_ins = _ScrolledEntry(0, 'Main', {2, 3, 4, 5}, children=[dlg_ins])
        with patch.object(ui, 'windows', return_value=[(identity, win_ins)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True):
            ui.fill(79, 'Endpoint URL', 'http://127.0.0.1:8080/v1', require_showing=False, dialog_name='Add an AI provider')
        self.assertEqual(ops, [('delete', 0, 5), ('insert', 0, 'http://127.0.0.1:8080/v1', 24)])

        # 2. WebKitGTK ROLE_ENTRY where queryEditableText raises NotImplementedError ->
        #    activates X11 window FIRST, then grabFocus confirms STATE_FOCUSED + xdotool succeeds.
        cmds = []
        entry_kb = _ScrolledEntry(79, 'Name (optional)', {3, 4, 5}, editable=NotImplementedError('no editable'))
        comp_ok = SimpleNamespace(
            grabFocus=MagicMock(side_effect=lambda: cmds.append('grabFocus') or entry_kb._states._states.add(6) or True),
        )
        entry_kb._component = comp_ok
        dlg_kb = _ScrolledEntry(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry_kb])
        win_kb = _ScrolledEntry(0, 'Main', {2, 3, 4, 5}, children=[dlg_kb])

        def _kb_run(cmd, **kw):
            cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] == 'search':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if len(cmd) > 1 and cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_kb)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':99'}), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_kb_run):
            ui.fill(
                79, 'Name (optional)', 'My Provider',
                require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
            )
        comp_ok.grabFocus.assert_called_once()
        self.assertEqual(cmds, [
            ['/usr/bin/xdotool', 'search', '--onlyvisible', '--pid', '1234'],
            ['/usr/bin/xdotool', 'windowactivate', '--sync', '23068687'],
            ['/usr/bin/xdotool', 'getactivewindow'],
            ['/usr/bin/xdotool', 'getactivewindow'],
            'grabFocus',
            ['/usr/bin/xdotool', 'getactivewindow'],
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'ctrl+a'],
            ['/usr/bin/xdotool', 'getactivewindow'],
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'BackSpace'],
            ['/usr/bin/xdotool', 'getactivewindow'],
            ['/usr/bin/xdotool', 'type', '--clearmodifiers', '--delay', '5', '--', 'My Provider'],
        ])

        # 3. Coordinate click fallback when grabFocus() does not confirm STATE_FOCUSED;
        #    verifies owned X11 window is active and click point lies inside its geometry before clicking.
        entry_click = _ScrolledEntry(79, 'Name (optional)', {3, 4, 5}, editable=NotImplementedError('no editable'))
        comp_click = SimpleNamespace(
            grabFocus=MagicMock(return_value=False),
            getExtents=lambda coord: SimpleNamespace(x=100, y=200, width=80, height=20),
        )
        entry_click._component = comp_click
        dlg_click = _ScrolledEntry(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry_click])
        win_click = _ScrolledEntry(0, 'Main', {2, 3, 4, 5}, children=[dlg_click])
        click_cmds = []

        def _click_run(cmd, **kw):
            click_cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if len(cmd) > 1 and cmd[1] == 'getwindowgeometry':
                return SimpleNamespace(
                    returncode=0,
                    stdout=b'WINDOW=23068687\nX=50\nY=50\nWIDTH=400\nHEIGHT=400\nSCREEN=0\n',
                    stderr=b'',
                )
            if len(cmd) > 1 and cmd[1] == 'mousemove':
                entry_click._states._states.add(6)
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        from itertools import count
        identity_wid = {'pid': 1234, 'start_time_ticks': 99, 'window_id': '23068687'}
        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity_wid, win_click)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity_wid), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':99'}), \
                patch.object(desktop_ui.time, 'monotonic', side_effect=count(0.0, 0.2)), \
                patch.object(desktop_ui.time, 'sleep'), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_click_run):
            ui.fill(
                79, 'Name (optional)', 'Clicked',
                require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
            )
        self.assertEqual(click_cmds[0], ['/usr/bin/xdotool', 'windowactivate', '--sync', '23068687'])
        self.assertIn(['/usr/bin/xdotool', 'getwindowgeometry', '--shell', '23068687'], click_cmds)
        self.assertIn(['/usr/bin/xdotool', 'mousemove', '140', '210', 'click', '1'], click_cmds)
        self.assertEqual([c for c in click_cmds if c[1] in ('key', 'type')], [
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'ctrl+a'],
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'BackSpace'],
            ['/usr/bin/xdotool', 'type', '--clearmodifiers', '--delay', '5', '--', 'Clicked'],
        ])

        with patch.object(ui, 'windows', return_value=[(identity, win_kb)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.shutil, 'which', return_value=None):
            with self.assertRaises(CaseUnavailable) as ctx:
                ui.fill(
                    79, 'Name (optional)', 'Fail',
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        self.assertEqual(ctx.exception.observations['desktop_mutation']['fallback_error'], 'xdotool-unavailable')
        self.assertEqual(ctx.exception.observations['desktop_mutation']['dialog_name'], 'Add an AI provider')

        # 4. Misplaced focus defensive control: owned X11 window is active and click exits 0,
        #    but selected entry never holds STATE_FOCUSED -> ZERO keystrokes sent, CaseUnavailable raised,
        #    and typed text is absent from error/observations.
        secret_value = 'SECRET_TYPED_SENTINEL_99123'
        other_focused = _ScrolledEntry(79, 'Other Entry', {2, 3, 4, 5, 6})
        entry_misplaced = _ScrolledEntry(79, 'Name (optional)', {3, 4, 5}, editable=NotImplementedError('no editable'))
        entry_misplaced._component = SimpleNamespace(
            grabFocus=MagicMock(return_value=True),
            getExtents=lambda coord: SimpleNamespace(x=100, y=200, width=80, height=20),
        )
        dlg_misplaced = _ScrolledEntry(16, 'Add an AI provider', {2, 3, 4, 5}, children=[other_focused, entry_misplaced])
        win_misplaced = _ScrolledEntry(0, 'Main', {2, 3, 4, 5}, children=[dlg_misplaced])
        misplaced_cmds = []

        def _misplaced_run(cmd, **kw):
            misplaced_cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] in ('search', 'getactivewindow'):
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if len(cmd) > 1 and cmd[1] == 'getwindowgeometry':
                return SimpleNamespace(
                    returncode=0,
                    stdout=b'WINDOW=23068687\nX=50\nY=50\nWIDTH=400\nHEIGHT=400\nSCREEN=0\n',
                    stderr=b'',
                )
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_misplaced)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':99'}), \
                patch.object(desktop_ui.time, 'monotonic', side_effect=count(0.0, 0.2)), \
                patch.object(desktop_ui.time, 'sleep'), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_misplaced_run):
            with self.assertRaises(CaseUnavailable) as misplaced_ctx:
                ui.fill(
                    79, 'Name (optional)', secret_value,
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        self.assertEqual([c for c in misplaced_cmds if c[1] in ('key', 'type')], [])
        self.assertIn(['/usr/bin/xdotool', 'mousemove', '140', '210', 'click', '1'], misplaced_cmds)
        self.assertEqual(misplaced_ctx.exception.observations['desktop_mutation']['fallback_error'], 'focus-not-confirmed')
        self.assertNotIn(secret_value, str(misplaced_ctx.exception))
        self.assertNotIn(secret_value, repr(misplaced_ctx.exception.observations))

        # 5. Terminal editable-action refusal defensive control: setTextContents returning False must NOT
        #    fall back to deleteText/insertText or xdotool even when allow_keyboard_fallback=True.
        editable_refused = SimpleNamespace(
            setTextContents=MagicMock(return_value=False),
            deleteText=MagicMock(return_value=True),
            insertText=MagicMock(return_value=True),
        )
        entry_refused = _ScrolledEntry(79, 'Endpoint URL', {3, 4, 5, 6}, editable=editable_refused)
        dlg_refused = _ScrolledEntry(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry_refused])
        win_refused = _ScrolledEntry(0, 'Main', {2, 3, 4, 5}, children=[dlg_refused])
        with patch.object(ui, 'windows', return_value=[(identity, win_refused)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.subprocess, 'run') as refused_run:
            with self.assertRaises(CaseUnavailable) as refused_ctx:
                ui.fill(
                    79, 'Endpoint URL', secret_value,
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        editable_refused.deleteText.assert_not_called()
        editable_refused.insertText.assert_not_called()
        refused_run.assert_not_called()
        self.assertEqual(refused_ctx.exception.observations['desktop_mutation']['phase'], 'set-fixed-content-refused')
        self.assertNotIn('fallback_error', refused_ctx.exception.observations['desktop_mutation'])
        self.assertNotIn(secret_value, str(refused_ctx.exception))
        self.assertNotIn(secret_value, repr(refused_ctx.exception.observations))

        # 6. Scoping & timeout redaction: default allow_keyboard_fallback=False never runs xdotool;
        #    unscoped allow_keyboard_fallback=True without dialog_name raises ValueError;
        #    xdotool type TimeoutExpired never leaks typed text into exception or observations.
        with patch.object(ui, 'windows', return_value=[(identity, win_kb)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.subprocess, 'run') as unscoped_run:
            with self.assertRaises(CaseUnavailable) as no_kb_ctx:
                ui.fill(79, 'Name (optional)', secret_value, require_showing=False, dialog_name='Add an AI provider')
        unscoped_run.assert_not_called()
        self.assertNotIn('fallback_error', no_kb_ctx.exception.observations['desktop_mutation'])

        with self.assertRaises(ValueError):
            ui.fill(79, 'Name (optional)', secret_value, allow_keyboard_fallback=True)

        def _timeout_on_type(cmd, **kw):
            if len(cmd) > 1 and cmd[1] in ('search', 'getactivewindow'):
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if len(cmd) > 1 and cmd[1] == 'type':
                raise desktop_ui.subprocess.TimeoutExpired(cmd, 10)
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_kb)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':99'}), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_timeout_on_type):
            with self.assertRaises(CaseUnavailable) as timeout_ctx:
                ui.fill(
                    79, 'Name (optional)', secret_value,
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        self.assertEqual(timeout_ctx.exception.observations['desktop_mutation']['fallback_error'], 'xdotool-type-timeout')
        self.assertNotIn(secret_value, str(timeout_ctx.exception))
        self.assertNotIn(secret_value, repr(timeout_ctx.exception.observations))

        # 7. _fill_first and security.execute preserve diagnostic observations (never bare interaction-unavailable).
        ui_miss = MagicMock()
        ui_miss.api.ROLE_ENTRY = 79
        inner_err = CaseUnavailable('normal-native-editable-action-unavailable')
        inner_err.observations = {'desktop_mutation': {'phase': 'editable-interface', 'fallback_error': 'focus-failed'}}
        ui_miss.fill.side_effect = inner_err
        with self.assertRaises(CaseUnavailable) as fill_ctx:
            ui_adapter._fill_first(ui_miss, ('Endpoint URL',), 'http://127.0.0.1:1/v1', require_showing=False, dialog_name='Add an AI provider')
        self.assertEqual(fill_ctx.exception.observations['dialog_name'], 'Add an AI provider')
        self.assertEqual(fill_ctx.exception.observations['entry_attempts'][0]['reason'], 'normal-native-editable-action-unavailable')

        with patch.object(security, 'require_owned_guest'), \
                patch.object(security, 'PROBES', {('browser', 'test-case'): Mock(side_effect=fill_ctx.exception)}), \
                patch.object(security, 'retain', side_effect=lambda *args: args) as retained:
            security.execute({}, 'browser', 'test-case', Path('/tmp'))
        retained_obs = retained.call_args.args[5]
        self.assertIn('installed UI entry unavailable', retained_obs['reason'])
        self.assertEqual(retained_obs['entry_attempts'][0]['observations']['desktop_mutation']['fallback_error'], 'focus-failed')

    def test_desktop_ui_fill_distinguishes_known_empty_from_unreadable_text_length(self):
        from linux_release.installed_cases import desktop_ui

        class _StateSet:
            def __init__(self, states):
                self._states = set(states)
            def contains(self, state):
                return state in self._states

        class _Node:
            def __init__(self, role, name, states, *, editable=None, text=None, component=None, children=()):
                self._role = role
                self.name = name
                self._states = _StateSet(states)
                self._editable = editable
                self._text = text
                self._component = component
                self._children = list(children)
                self.childCount = len(self._children)
            def __getitem__(self, idx):
                return self._children[idx]
            def getRole(self):
                return self._role
            def getState(self):
                return self._states
            def queryEditableText(self):
                return self._editable
            def queryText(self):
                if isinstance(self._text, Exception):
                    raise self._text
                return self._text
            def queryComponent(self):
                return self._component

        api = SimpleNamespace(
            STATE_DEFUNCT=1, STATE_SHOWING=2, STATE_VISIBLE=3, STATE_SENSITIVE=4, STATE_ENABLED=5, STATE_FOCUSED=6,
            ROLE_ENTRY=79, ROLE_DIALOG=16, DESKTOP_COORDS=0,
        )
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api = api
        ui.app = SimpleNamespace(
            process=SimpleNamespace(poll=lambda: None),
            observations={'session': {'display': ':99'}},
        )
        identity = {'pid': 1234, 'start_time_ticks': 99}

        def _wrap(entry):
            dlg = _Node(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry])
            return _Node(0, 'Main', {2, 3, 4, 5}, children=[dlg])

        # 1. Known-empty (characterCount == 0): insertText allowed without deleteText.
        ed_empty = SimpleNamespace(
            setTextContents=MagicMock(side_effect=NotImplementedError('no setTextContents')),
            deleteText=MagicMock(return_value=True),
            insertText=MagicMock(return_value=True),
        )
        win_empty = _wrap(_Node(79, 'Endpoint URL', {3, 4, 5}, editable=ed_empty, text=SimpleNamespace(characterCount=0)))
        with patch.object(ui, 'windows', return_value=[(identity, win_empty)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True):
            ui.fill(79, 'Endpoint URL', 'http://127.0.0.1:8080/v1', require_showing=False, dialog_name='Add an AI provider')
        ed_empty.deleteText.assert_not_called()
        ed_empty.insertText.assert_called_once_with(0, 'http://127.0.0.1:8080/v1', 24)

        # 2. Unsupported queryText (NotImplementedError): NEVER insert into unknown content.
        #    Without allow_keyboard_fallback -> CaseUnavailable without mutating field or running xdotool.
        ed_unreadable = SimpleNamespace(
            setTextContents=MagicMock(side_effect=NotImplementedError('no setTextContents')),
            deleteText=MagicMock(return_value=True),
            insertText=MagicMock(return_value=True),
        )
        entry_unreadable = _Node(
            79, 'Endpoint URL', {3, 4, 5},
            editable=ed_unreadable, text=NotImplementedError('no text interface'),
        )
        entry_unreadable._component = SimpleNamespace(
            grabFocus=MagicMock(side_effect=lambda: entry_unreadable._states._states.add(6) or True),
        )
        win_unreadable = _wrap(entry_unreadable)
        with patch.object(ui, 'windows', return_value=[(identity, win_unreadable)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.subprocess, 'run') as no_kb_run:
            with self.assertRaises(CaseUnavailable) as ctx_unreadable:
                ui.fill(79, 'Endpoint URL', 'http://127.0.0.1:8080/v1', require_showing=False, dialog_name='Add an AI provider')
        ed_unreadable.deleteText.assert_not_called()
        ed_unreadable.insertText.assert_not_called()
        no_kb_run.assert_not_called()
        self.assertEqual(ctx_unreadable.exception.observations['desktop_mutation']['phase'], 'read-text-length')

        # 3. Unsupported queryText on opted-in dialog entry -> uses verified keyboard path (ctrl+a/BackSpace/type)
        #    without ever calling insertText.
        kb_cmds = []

        def _unreadable_kb_run(cmd, **kw):
            kb_cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] in ('search', 'getactivewindow'):
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_unreadable)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':99'}), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_unreadable_kb_run):
            ui.fill(
                79, 'Endpoint URL', 'http://127.0.0.1:8080/v1',
                require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
            )
        ed_unreadable.deleteText.assert_not_called()
        ed_unreadable.insertText.assert_not_called()
        self.assertEqual([c for c in kb_cmds if c[1] in ('key', 'type')], [
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'ctrl+a'],
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'BackSpace'],
            ['/usr/bin/xdotool', 'type', '--clearmodifiers', '--delay', '5', '--', 'http://127.0.0.1:8080/v1'],
        ])

        # 4. Non-NotImplementedError queryText failure or invalid characterCount (negative/bool/None) ->
        #    terminal CaseUnavailable even with allow_keyboard_fallback=True (never mutates, never runs xdotool).
        for bad_text in (
            RuntimeError('dbus error'),
            SimpleNamespace(characterCount=-1),
            SimpleNamespace(characterCount=None),
            SimpleNamespace(characterCount=False),
        ):
            ed_bad = SimpleNamespace(
                setTextContents=MagicMock(side_effect=NotImplementedError('no setTextContents')),
                deleteText=MagicMock(return_value=True),
                insertText=MagicMock(return_value=True),
            )
            win_bad = _wrap(_Node(79, 'Endpoint URL', {3, 4, 5, 6}, editable=ed_bad, text=bad_text))
            with patch.object(ui, 'windows', return_value=[(identity, win_bad)]), \
                    patch.object(desktop_ui, 'process_identity', return_value=identity), \
                    patch.object(desktop_ui, 'owned_process', return_value=True), \
                    patch.object(desktop_ui.subprocess, 'run') as bad_run:
                with self.assertRaises(CaseUnavailable) as bad_ctx:
                    ui.fill(
                        79, 'Endpoint URL', 'http://127.0.0.1:8080/v1',
                        require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                    )
            ed_bad.deleteText.assert_not_called()
            ed_bad.insertText.assert_not_called()
            bad_run.assert_not_called()
            self.assertEqual(bad_ctx.exception.observations['desktop_mutation']['phase'], 'read-text-length')

    def test_desktop_ui_fill_x11_window_ownership_and_session_defensive_controls(self):
        from itertools import count
        from linux_release.installed_cases import desktop_ui

        class _StateSet:
            def __init__(self, states):
                self._states = set(states)
            def contains(self, state):
                return state in self._states

        class _Node:
            def __init__(self, role, name, states, *, editable=None, component=None, children=()):
                self._role = role
                self.name = name
                self._states = _StateSet(states)
                self._editable = editable
                self._component = component
                self._children = list(children)
                self.childCount = len(self._children)
            def __getitem__(self, idx):
                return self._children[idx]
            def getRole(self):
                return self._role
            def getState(self):
                return self._states
            def queryEditableText(self):
                if isinstance(self._editable, Exception):
                    raise self._editable
                return self._editable
            def queryComponent(self):
                return self._component

        api = SimpleNamespace(
            STATE_DEFUNCT=1, STATE_SHOWING=2, STATE_VISIBLE=3, STATE_SENSITIVE=4, STATE_ENABLED=5, STATE_FOCUSED=6,
            ROLE_ENTRY=79, ROLE_DIALOG=16, DESKTOP_COORDS=0,
        )
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api = api
        ui.app = SimpleNamespace(
            process=SimpleNamespace(poll=lambda: None, pid=1234),
            observations={'session': {'display': ':99'}},
        )
        identity = {'pid': 1234, 'start_time_ticks': 99, 'window_id': '23068687'}
        secret = 'SECRET_X11_GUARD_SENTINEL_7741'

        def _wrap(entry):
            dlg = _Node(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry])
            return _Node(0, 'Main', {2, 3, 4, 5}, children=[dlg])

        # 1. Wrong active window after failed activation -> zero geometry click or keystrokes, CaseUnavailable.
        entry_wrong = _Node(79, 'Name (optional)', {3, 4, 5}, editable=NotImplementedError('no editable'))
        entry_wrong._component = SimpleNamespace(
            grabFocus=MagicMock(return_value=False),
            getExtents=lambda coord: SimpleNamespace(x=100, y=200, width=80, height=20),
        )
        win_wrong = _wrap(entry_wrong)
        wrong_cmds = []

        def _wrong_active_run(cmd, **kw):
            wrong_cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] in ('windowactivate', 'windowfocus'):
                return SimpleNamespace(returncode=1, stdout=b'', stderr=b'failed')
            if len(cmd) > 1 and cmd[1] in ('getactivewindow', 'getwindowfocus'):
                return SimpleNamespace(returncode=0, stdout=b'99999999\n', stderr=b'')
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_wrong)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_wrong_active_run):
            with self.assertRaises(CaseUnavailable) as wrong_ctx:
                ui.fill(
                    79, 'Name (optional)', secret,
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        self.assertEqual(wrong_ctx.exception.observations['desktop_mutation']['fallback_error'], 'x11-window-activation-failed')
        self.assertEqual([c for c in wrong_cmds if c[1] in ('mousemove', 'key', 'type')], [])
        entry_wrong._component.grabFocus.assert_not_called()
        self.assertNotIn(secret, str(wrong_ctx.exception))
        self.assertNotIn(secret, repr(wrong_ctx.exception.observations))

        # 2. Lost X11 active window after the first key (ctrl+a) -> BackSpace and type are NEVER dispatched.
        entry_lost = _Node(79, 'Name (optional)', {3, 4, 5}, editable=NotImplementedError('no editable'))
        entry_lost._component = SimpleNamespace(
            grabFocus=MagicMock(side_effect=lambda: entry_lost._states._states.add(6) or True),
        )
        win_lost = _wrap(entry_lost)
        lost_cmds = []
        state = {'first_key_sent': False}

        def _lost_after_first_key(cmd, **kw):
            lost_cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] == 'getactivewindow':
                wid = b'88888888\n' if state['first_key_sent'] else b'23068687\n'
                return SimpleNamespace(returncode=0, stdout=wid, stderr=b'')
            if len(cmd) > 1 and cmd[1] == 'key' and cmd[-1] == 'ctrl+a':
                state['first_key_sent'] = True
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_lost)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_lost_after_first_key):
            with self.assertRaises(CaseUnavailable) as lost_ctx:
                ui.fill(
                    79, 'Name (optional)', secret,
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        self.assertEqual(lost_ctx.exception.observations['desktop_mutation']['fallback_error'], 'x11-window-lost-before-key')
        self.assertEqual([c for c in lost_cmds if c[1] in ('key', 'type')], [
            ['/usr/bin/xdotool', 'key', '--clearmodifiers', 'ctrl+a'],
        ])
        self.assertNotIn(secret, str(lost_ctx.exception))
        self.assertNotIn(secret, repr(lost_ctx.exception.observations))

        # 3. Click point outside owned X11 window bounds -> zero mousemove/click or keystrokes.
        entry_oob = _Node(79, 'Name (optional)', {3, 4, 5}, editable=NotImplementedError('no editable'))
        entry_oob._component = SimpleNamespace(
            grabFocus=MagicMock(return_value=False),
            getExtents=lambda coord: SimpleNamespace(x=500, y=600, width=80, height=20),
        )
        win_oob = _wrap(entry_oob)
        oob_cmds = []

        def _oob_run(cmd, **kw):
            oob_cmds.append(cmd)
            if len(cmd) > 1 and cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if len(cmd) > 1 and cmd[1] == 'getwindowgeometry':
                return SimpleNamespace(
                    returncode=0,
                    stdout=b'WINDOW=23068687\nX=0\nY=0\nWIDTH=300\nHEIGHT=300\nSCREEN=0\n',
                    stderr=b'',
                )
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.dict(desktop_ui.os.environ, {'DISPLAY': ':99'}, clear=True), \
                patch.object(ui, 'windows', return_value=[(identity, win_oob)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui.time, 'monotonic', side_effect=count(0.0, 0.2)), \
                patch.object(desktop_ui.time, 'sleep'), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_oob_run):
            with self.assertRaises(CaseUnavailable) as oob_ctx:
                ui.fill(
                    79, 'Name (optional)', secret,
                    require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                )
        self.assertEqual(oob_ctx.exception.observations['desktop_mutation']['fallback_error'], 'focus-not-confirmed')
        self.assertEqual([c for c in oob_cmds if c[1] in ('mousemove', 'key', 'type')], [])

        # 4. Stale inherited DISPLAY on a Wayland session must NOT authorize X11 input.
        for session_obs, env_vars in (
            ({'id': '2', 'Type': 'wayland', 'Desktop': 'GNOME'}, {'DISPLAY': ':0'}),
            ({}, {'DISPLAY': ':0', 'XDG_SESSION_TYPE': 'wayland'}),
            ({}, {'DISPLAY': ':0', 'WAYLAND_DISPLAY': 'wayland-0'}),
        ):
            ui.app.observations = {'session': session_obs}
            with patch.dict(desktop_ui.os.environ, env_vars, clear=True), \
                    patch.object(ui, 'windows', return_value=[(identity, win_wrong)]), \
                    patch.object(desktop_ui, 'process_identity', return_value=identity), \
                    patch.object(desktop_ui, 'owned_process', return_value=True), \
                    patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                    patch.object(desktop_ui.subprocess, 'run') as wayland_run:
                with self.assertRaises(CaseUnavailable) as wayland_ctx:
                    ui.fill(
                        79, 'Name (optional)', secret,
                        require_showing=False, dialog_name='Add an AI provider', allow_keyboard_fallback=True,
                    )
            wayland_run.assert_not_called()
            self.assertEqual(wayland_ctx.exception.observations['desktop_mutation']['fallback_error'], 'x11-session-required')

    def test_desktop_ui_fill_prefer_keyboard_bypasses_set_text_contents_and_handles_multi_window_search(self):
        from linux_release.installed_cases import desktop_ui

        class _StateSet:
            def __init__(self, states):
                self._states = set(states)
            def contains(self, state):
                return state in self._states

        class _Node:
            def __init__(self, role, name, states, *, editable=None, text=None, component=None, children=()):
                self._role = role
                self.name = name
                self._states = _StateSet(states)
                self._editable = editable
                self._text = text
                self._component = component
                self._children = list(children)
                self.childCount = len(self._children)
            def __getitem__(self, idx):
                return self._children[idx]
            def getRole(self):
                return self._role
            def getState(self):
                return self._states
            def queryEditableText(self):
                return self._editable
            def queryText(self):
                return self._text
            def queryComponent(self):
                return self._component

        api = SimpleNamespace(
            STATE_DEFUNCT=1, STATE_SHOWING=2, STATE_VISIBLE=3, STATE_SENSITIVE=4, STATE_ENABLED=5, STATE_FOCUSED=6,
            ROLE_ENTRY=79, ROLE_DIALOG=16, DESKTOP_COORDS=0,
        )
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api = api
        ui.app = SimpleNamespace(
            process=SimpleNamespace(poll=lambda: None, pid=1234),
            observations={'session': {'id': '3', 'Type': 'x11', 'Display': ':0'}},
        )
        identity = {'pid': 1234, 'start_time_ticks': 99}

        # Guard: prefer_keyboard requires dialog_name and ROLE_ENTRY.
        with self.assertRaises(ValueError):
            ui.fill(79, 'Endpoint URL', 'http://127.0.0.1:8080/v1', prefer_keyboard=True)

        # Even when AT-SPI setTextContents WOULD return True, prefer_keyboard=True skips it
        # and uses verified X11 keyboard typing (also trying multiple visible window IDs).
        set_contents = MagicMock(return_value=True)
        get_text = MagicMock(return_value='http://127.0.0.1:9999/v1')
        entry = _Node(
            79, 'Endpoint URL', {3, 4, 5},
            editable=SimpleNamespace(setTextContents=set_contents),
            text=SimpleNamespace(characterCount=24, getText=get_text),
        )
        entry._component = SimpleNamespace(
            grabFocus=MagicMock(side_effect=lambda: entry._states._states.add(6) or True),
        )
        dlg = _Node(16, 'Add an AI provider', {2, 3, 4, 5}, children=[entry])
        win = _Node(0, 'Main', {2, 3, 4, 5}, children=[dlg])

        cmds = []
        active_wid = {'val': '99999'}

        def _multi_win_run(cmd, **kw):
            cmds.append(cmd)
            if cmd[1] == 'search':
                # First WID is an unactivatable helper window; second is the real GTK frame.
                return SimpleNamespace(returncode=0, stdout=b'11111\n23068687\n', stderr=b'')
            if cmd[1] == 'windowactivate':
                if cmd[-1] == '23068687':
                    active_wid['val'] = '23068687'
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            if cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=(active_wid['val'] + '\n').encode(), stderr=b'')
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.object(ui, 'windows', return_value=[(identity, win)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':0', 'XDG_SESSION_TYPE': 'x11'}), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_multi_win_run):
            ui.fill(
                79, 'Endpoint URL', 'http://127.0.0.1:9999/v1',
                require_showing=False, dialog_name='Add an AI provider',
                allow_keyboard_fallback=True, prefer_keyboard=True,
            )
        set_contents.assert_not_called()
        get_text.assert_called_once()
        self.assertIn(['/usr/bin/xdotool', 'windowactivate', '--sync', '23068687'], cmds)
        self.assertIn(['/usr/bin/xdotool', 'type', '--clearmodifiers', '--delay', '5', '--', 'http://127.0.0.1:9999/v1'], cmds)

        # When prefer_keyboard=True fails, raise CaseUnavailable with
        # phase=keyboard-input and never fall back to setTextContents.
        with patch.object(ui, 'windows', return_value=[(identity, win)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.shutil, 'which', return_value=None):
            with self.assertRaises(CaseUnavailable) as fail_ctx:
                ui.fill(
                    79, 'Endpoint URL', 'http://127.0.0.1:9999/v1',
                    require_showing=False, dialog_name='Add an AI provider',
                    allow_keyboard_fallback=True, prefer_keyboard=True,
                )
        set_contents.assert_not_called()
        self.assertEqual(fail_ctx.exception.observations['desktop_mutation']['phase'], 'keyboard-input')
        self.assertEqual(fail_ctx.exception.observations['desktop_mutation']['fallback_error'], 'xdotool-unavailable')

        # Defensive control 1: prefer_keyboard=True must NOT bypass explicit non-editable / read-only AT-SPI state.
        secret_ro = 'SECRET_READONLY_GUARD_5512'
        api_ro = SimpleNamespace(
            STATE_DEFUNCT=1, STATE_SHOWING=2, STATE_VISIBLE=3, STATE_SENSITIVE=4, STATE_ENABLED=5, STATE_FOCUSED=6,
            STATE_EDITABLE=7, STATE_READ_ONLY=8, ROLE_ENTRY=79, ROLE_DIALOG=16, DESKTOP_COORDS=0,
        )
        ui.api = api_ro
        for bad_states in ({3, 4, 5}, {3, 4, 5, 7, 8}):
            ro_entry = _Node(79, 'Endpoint URL', bad_states, editable=SimpleNamespace(setTextContents=set_contents))
            ro_win = _Node(0, 'Main', {2, 3, 4, 5}, children=[_Node(16, 'Add an AI provider', {2, 3, 4, 5}, children=[ro_entry])])
            with patch.object(ui, 'windows', return_value=[(identity, ro_win)]), \
                    patch.object(desktop_ui, 'process_identity', return_value=identity), \
                    patch.object(desktop_ui, 'owned_process', return_value=True), \
                    patch.object(desktop_ui.subprocess, 'run') as ro_run:
                with self.assertRaises(CaseUnavailable) as ro_ctx:
                    ui.fill(
                        79, 'Endpoint URL', secret_ro,
                        require_showing=False, dialog_name='Add an AI provider',
                        allow_keyboard_fallback=True, prefer_keyboard=True,
                    )
            ro_run.assert_not_called()
            self.assertEqual(ro_ctx.exception.observations['desktop_mutation']['phase'], 'editable-state-refused')
            self.assertNotIn(secret_ro, str(ro_ctx.exception))
            self.assertNotIn(secret_ro, repr(ro_ctx.exception.observations))
        ui.api = api

        # Defensive control 2: multi-window activation must require active_wid == target_wid;
        # if activating target '23068687' leaves sibling '11111' active, do NOT accept sibling or type.
        sibling_cmds = []

        def _sibling_stuck_run(cmd, **kw):
            sibling_cmds.append(cmd)
            if cmd[1] == 'search':
                return SimpleNamespace(returncode=0, stdout=b'11111\n23068687\n', stderr=b'')
            if cmd[1] in ('windowactivate', 'windowfocus') and cmd[-1] == '11111':
                return SimpleNamespace(returncode=1, stdout=b'', stderr=b'denied')
            if cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'11111\n', stderr=b'')
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.object(ui, 'windows', return_value=[(identity, win)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[1234]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=1234), \
                patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(desktop_ui, 'session_environment', return_value={'DISPLAY': ':0', 'XDG_SESSION_TYPE': 'x11'}), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=_sibling_stuck_run):
            with self.assertRaises(CaseUnavailable) as sib_ctx:
                ui.fill(
                    79, 'Endpoint URL', secret_ro,
                    require_showing=False, dialog_name='Add an AI provider',
                    allow_keyboard_fallback=True, prefer_keyboard=True,
                )
        self.assertEqual(sib_ctx.exception.observations['desktop_mutation']['fallback_error'], 'x11-window-activation-failed')
        self.assertEqual([c for c in sibling_cmds if c[1] in ('mousemove', 'key', 'type')], [])
        self.assertNotIn(secret_ro, str(sib_ctx.exception))
        self.assertNotIn(secret_ro, repr(sib_ctx.exception.observations))

    def test_provider_fixture_matches_normalized_assistant_tool_call_ids_and_rejects_mismatches(self):
        from scripts.linux_release.installed_cases.provider import MODEL, ProviderFixture

        fixture = ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}])
        tools = [{'type': 'function', 'function': {'name': 'command'}}]

        # Positive control: host normalizes 'qualification-0' -> 'call_b42f6b1b' in the assistant turn
        # and returns a matching role='tool' result for 'call_b42f6b1b'.
        resp_ok = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'call_b42f6b1b', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'call_b42f6b1b', 'content': 'ok'},
            ],
        })
        self.assertEqual(resp_ok['choices'][0]['finish_reason'], 'stop')
        self.assertTrue(fixture.observations[-1]['completed'])
        self.assertEqual(fixture.observations[-1]['matched_tool_call_ids'], ['call_b42f6b1b'])
        self.assertEqual(fixture.observations[-1]['matched_tool_names'], ['command'])

        # Positive control: legacy 'qualification-0' ID completes when actual emitted tool call matches.
        resp_legacy = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'qualification-0', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'qualification-0', 'content': 'ok'},
            ],
        })
        self.assertEqual(resp_legacy['choices'][0]['finish_reason'], 'stop')
        self.assertTrue(fixture.observations[-1]['completed'])
        self.assertEqual(fixture.observations[-1]['matched_tool_call_ids'], ['qualification-0'])
        self.assertEqual(fixture.observations[-1]['matched_tool_names'], ['command'])

        # Positive control: multi-tool pairing preserves emission order rather than sorting IDs.
        multi = ProviderFixture([
            {'name': 'command', 'arguments': {'command': '/usr/bin/true'}},
            {'name': 'python', 'arguments': {'code': 'print(1)'}},
        ])
        multi_tools = [
            {'type': 'function', 'function': {'name': 'command'}},
            {'type': 'function', 'function': {'name': 'python'}},
        ]
        resp_multi = multi.completion({
            'model': MODEL,
            'tools': multi_tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [
                    {'id': 'call_zzz', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}},
                    {'id': 'call_aaa', 'type': 'function', 'function': {'name': 'python', 'arguments': '{}'}},
                ]},
                {'role': 'tool', 'tool_call_id': 'call_aaa', 'content': 'ok2'},
                {'role': 'tool', 'tool_call_id': 'call_zzz', 'content': 'ok1'},
            ],
        })
        self.assertEqual(resp_multi['choices'][0]['finish_reason'], 'stop')
        self.assertEqual(multi.observations[-1]['matched_tool_call_ids'], ['call_zzz', 'call_aaa'])
        self.assertEqual(multi.observations[-1]['matched_tool_names'], ['command', 'python'])

        # Negative control 1: tool result has an unmatched tool_call_id -> must NOT complete.
        resp_bad_id = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'call_b42f6b1b', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'call_wrong', 'content': 'ok'},
            ],
        })
        self.assertEqual(resp_bad_id['choices'][0]['finish_reason'], 'tool_calls')
        self.assertFalse(fixture.observations[-1]['completed'])
        self.assertEqual(fixture.observations[-1]['matched_tool_call_ids'], [])

        # Negative control 2: assistant called a different tool name -> must NOT complete.
        resp_bad_tool = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'call_9999', 'type': 'function', 'function': {'name': 'python', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'call_9999', 'content': 'ok'},
            ],
        })
        self.assertEqual(resp_bad_tool['choices'][0]['finish_reason'], 'tool_calls')
        self.assertFalse(fixture.observations[-1]['completed'])
        self.assertEqual(fixture.observations[-1]['matched_tool_call_ids'], [])

        # Negative control 3: stray legacy qualification-0 result without matching assistant emission.
        for bad_messages in (
            [
                {'role': 'user', 'content': 'run'},
                {'role': 'tool', 'tool_call_id': 'qualification-0', 'content': 'stray'},
            ],
            [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': []},
                {'role': 'tool', 'tool_call_id': 'qualification-0', 'content': 'stray'},
            ],
            [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'qualification-0', 'type': 'function', 'function': {'name': 'python', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'qualification-0', 'content': 'wrong-name'},
            ],
        ):
            resp_stray = fixture.completion({'model': MODEL, 'tools': tools, 'messages': bad_messages})
            self.assertEqual(resp_stray['choices'][0]['finish_reason'], 'tool_calls')
            self.assertFalse(fixture.observations[-1]['completed'])

        # Negative control 4: pre-emission tool result before matching assistant message -> must NOT complete.
        resp_pre = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'tool', 'tool_call_id': 'call_pre', 'content': 'stale'},
                {'role': 'assistant', 'tool_calls': [{'id': 'call_pre', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
            ],
        })
        self.assertEqual(resp_pre['choices'][0]['finish_reason'], 'tool_calls')
        self.assertFalse(fixture.observations[-1]['completed'])

        # Negative control 5: duplicate tool_call_ids in assistant emission -> must NOT complete.
        resp_dup = multi.completion({
            'model': MODEL,
            'tools': multi_tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [
                    {'id': 'call_dup', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}},
                    {'id': 'call_dup', 'type': 'function', 'function': {'name': 'python', 'arguments': '{}'}},
                ]},
                {'role': 'tool', 'tool_call_id': 'call_dup', 'content': 'ok'},
            ],
        })
        self.assertEqual(resp_dup['choices'][0]['finish_reason'], 'tool_calls')
        self.assertFalse(multi.observations[-1]['completed'])

        # Negative control 6: malformed function objects -> must NOT crash or complete.
        for bad_fn in (None, 'command', ['command'], 42, {'name': ''}, {'name': 123}):
            resp_malformed = fixture.completion({
                'model': MODEL,
                'tools': tools,
                'messages': [
                    {'role': 'user', 'content': 'run'},
                    {'role': 'assistant', 'tool_calls': [{'id': 'call_bad', 'type': 'function', 'function': bad_fn}]},
                    {'role': 'tool', 'tool_call_id': 'call_bad', 'content': 'ok'},
                ],
            })
            self.assertEqual(resp_malformed['choices'][0]['finish_reason'], 'tool_calls')
            self.assertFalse(fixture.observations[-1]['completed'])

        # Negative control 7: duplicate post-emission result for the same ID -> must NOT complete.
        resp_dup_res = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'call_once', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'call_once', 'content': 'ok1'},
                {'role': 'tool', 'tool_call_id': 'call_once', 'content': 'ok2'},
            ],
        })
        self.assertEqual(resp_dup_res['choices'][0]['finish_reason'], 'tool_calls')
        self.assertFalse(fixture.observations[-1]['completed'])

        # Negative control 8: extra/unrelated post-emission result in the block -> must NOT complete.
        resp_extra = fixture.completion({
            'model': MODEL,
            'tools': tools,
            'messages': [
                {'role': 'user', 'content': 'run'},
                {'role': 'assistant', 'tool_calls': [{'id': 'call_one', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'call_one', 'content': 'ok'},
                {'role': 'tool', 'tool_call_id': 'call_stray', 'content': 'unrelated'},
            ],
        })
        self.assertEqual(resp_extra['choices'][0]['finish_reason'], 'tool_calls')
        self.assertFalse(fixture.observations[-1]['completed'])

        # Negative control 9: malformed tool result alongside valid ones -> must NOT complete.
        for bad_tc_id in (None, '', 123):
            resp_bad_res = fixture.completion({
                'model': MODEL,
                'tools': tools,
                'messages': [
                    {'role': 'user', 'content': 'run'},
                    {'role': 'assistant', 'tool_calls': [{'id': 'call_valid', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}}]},
                    {'role': 'tool', 'tool_call_id': 'call_valid', 'content': 'ok'},
                    {'role': 'tool', 'tool_call_id': bad_tc_id, 'content': 'malformed'},
                ],
            })
            self.assertEqual(resp_bad_res['choices'][0]['finish_reason'], 'tool_calls')
            self.assertFalse(fixture.observations[-1]['completed'])

    def test_entry_has_focus_survives_webkitgtk_accessible_name_mutation_after_backspace(self):
        from scripts.linux_release.installed_cases import desktop_ui

        class _BoxNode:
            def __init__(self, role, name, children=None, states=None):
                self._role = role
                self.name = name
                self._children = list(children or [])
                self._states = set(states or {3, 4, 5, 6})
            def getRole(self):
                return self._role
            def getState(self):
                return SimpleNamespace(contains=lambda s: s in self._states)
            @property
            def childCount(self):
                return len(self._children)
            def __len__(self):
                return len(self._children)
            def __getitem__(self, idx):
                return self._children[idx]

        entry = _BoxNode(79, 'Endpoint URL http://localhost:4000/v1', states={3, 4, 5, 6, 9})
        dlg = _BoxNode(16, 'Add an AI provider', children=[entry])
        win = _BoxNode(0, 'Main', children=[dlg])
        identity = {'pid': 1234, 'parent_pid': 1, 'start_time_ticks': 42}
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda: None))
        ui.api = SimpleNamespace(
            ROLE_ENTRY=79, ROLE_DIALOG=16, ROLE_ALERT=2, ROLE_FRAME=0,
            STATE_VISIBLE=3, STATE_SHOWING=4, STATE_SENSITIVE=5, STATE_ENABLED=6, STATE_FOCUSED=9,
            STATE_DEFUNCT=99,
        )
        # Simulate WebKitGTK changing accessible name after BackSpace clears pre-filled value.
        entry.name = 'Endpoint URL https://\u2026'
        with patch.object(desktop_ui.time, 'monotonic', return_value=0.0), \
                patch.object(ui, 'windows', return_value=[(identity, win)]), \
                patch.object(desktop_ui, 'process_identity', return_value=identity), \
                patch.object(desktop_ui, 'owned_process', return_value=True):
            self.assertTrue(
                ui._entry_has_focus(
                    79, 'Endpoint URL http://localhost:4000/v1', identity,
                    require_showing=False, dialog_name='Add an AI provider',
                    deadline=10.0, node=entry,
                )
            )
            # Negative control 1: replaced node with the old name must refuse.
            replacement = _BoxNode(79, 'Endpoint URL http://localhost:4000/v1', states={3, 4, 5, 6, 9})
            dlg_replaced = _BoxNode(16, 'Add an AI provider', children=[replacement])
            win_replaced = _BoxNode(0, 'Main', children=[dlg_replaced])
            with patch.object(ui, 'windows', return_value=[(identity, win_replaced)]):
                self.assertFalse(
                    ui._entry_has_focus(
                        79, 'Endpoint URL http://localhost:4000/v1', identity,
                        require_showing=False, dialog_name='Add an AI provider',
                        deadline=10.0, node=entry,
                    )
                )
            # Negative control 2: moved cached node outside expected dialog must refuse.
            other_dlg = _BoxNode(16, 'Other dialog', children=[entry])
            empty_dlg = _BoxNode(16, 'Add an AI provider', children=[])
            win_moved = _BoxNode(0, 'Main', children=[empty_dlg, other_dlg])
            with patch.object(ui, 'windows', return_value=[(identity, win_moved)]):
                self.assertFalse(
                    ui._entry_has_focus(
                        79, 'Endpoint URL http://localhost:4000/v1', identity,
                        require_showing=False, dialog_name='Add an AI provider',
                        deadline=10.0, node=entry,
                    )
                )
            # Negative control 3: vanished dialog must refuse even when cached node still holds focus.
            win_no_dlg = _BoxNode(0, 'Main', children=[])
            with patch.object(ui, 'windows', return_value=[(identity, win_no_dlg)]):
                self.assertFalse(
                    ui._entry_has_focus(
                        79, 'Endpoint URL http://localhost:4000/v1', identity,
                        require_showing=False, dialog_name='Add an AI provider',
                        deadline=10.0, node=entry,
                    )
                )
            # Negative control 4: ambiguous name match in expected dialog must refuse.
            entry.name = 'Endpoint URL http://localhost:4000/v1'
            dup_entry = _BoxNode(79, 'Endpoint URL http://localhost:4000/v1', states={3, 4, 5, 6})
            dlg_ambig = _BoxNode(16, 'Add an AI provider', children=[entry, dup_entry])
            win_ambig = _BoxNode(0, 'Main', children=[dlg_ambig])
            with patch.object(ui, 'windows', return_value=[(identity, win_ambig)]):
                self.assertFalse(
                    ui._entry_has_focus(
                        79, 'Endpoint URL http://localhost:4000/v1', identity,
                        require_showing=False, dialog_name='Add an AI provider',
                        deadline=10.0, node=entry,
                    )
                )
            # Negative control 5: focus lost on same node must refuse.
            entry.name = 'Endpoint URL https://\u2026'
            entry._states.discard(9)
            self.assertFalse(
                ui._entry_has_focus(
                    79, 'Endpoint URL http://localhost:4000/v1', identity,
                    require_showing=False, dialog_name='Add an AI provider',
                    deadline=10.0, node=entry,
                )
            )

        # Descendants skips disappearing child IndexError but propagates native failures.
        class _FlakyContainer:
            def __init__(self, exc):
                self._exc = exc
                self.childCount = 1
            def __getitem__(self, idx):
                raise self._exc

        with patch.object(desktop_ui.time, 'monotonic', return_value=0.0):
            skipped = list(ui.descendants(_FlakyContainer(IndexError('child gone')), deadline=10.0))
            self.assertEqual(len(skipped), 1)
            with self.assertRaises(RuntimeError):
                list(ui.descendants(_FlakyContainer(RuntimeError('atspi-native-failure')), deadline=10.0))

    def test_desktop_ui_activate_x11_window_rejects_unverified_class_and_wrong_owner_same_label(self):
        from scripts.linux_release.installed_cases import desktop_ui

        # 1. Class-discovered candidate with verified owned host PID activates exact target WID.
        def fake_owned_discovered(cmd, **kw):
            if cmd[1] == 'search' and '--pid' in cmd:
                return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')
            if cmd[1] == 'search' and '--class' in cmd:
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if cmd[1] == 'getwindowpid':
                return SimpleNamespace(returncode=0, stdout=b'45000\n', stderr=b'')
            if cmd[1] == 'windowactivate':
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            if cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')

        with patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=45000), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=fake_owned_discovered):
            wid = desktop_ui.DesktopUI._activate_x11_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', pids=[45000],
            )
        self.assertEqual(wid, '23068687')

        # 2. PID-namespaced candidate: --pid empty, --class finds WID, getwindowpid returns inner PID 2,
        #    XRes SO_PEERCRED host PID confirms owned PID 45000 -> activates exact target WID.
        def fake_pidns_xres_owned(cmd, **kw):
            if cmd[1] == 'search' and '--pid' in cmd:
                return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')
            if cmd[1] == 'search' and '--class' in cmd:
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if cmd[1] == 'getwindowpid':
                return SimpleNamespace(returncode=0, stdout=b'2\n', stderr=b'')
            if cmd[1] == 'windowactivate':
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            if cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')

        with patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=45000), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=fake_pidns_xres_owned):
            pidns_wid = desktop_ui.DesktopUI._activate_x11_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', pids=[45000],
            )
        self.assertEqual(pidns_wid, '23068687')

        # 3. Wrong-owner same-label negative control: foreign PID (77777) or inner-namespace PID (2)
        #    discovered via --class with foreign or unavailable XRes host PID MUST NOT be activated.
        for bad_pid, xres_pid in ((b'77777\n', 77777), (b'2\n', 77777), (b'2\n', None)):
            seen_cmds = []

            def fake_unowned_same_label(cmd, **kw):
                seen_cmds.append(cmd)
                if cmd[1] == 'search' and '--pid' in cmd:
                    return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')
                if cmd[1] == 'search' and '--class' in cmd:
                    return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
                if cmd[1] == 'getwindowpid':
                    return SimpleNamespace(returncode=0, stdout=bad_pid, stderr=b'')
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')

            with patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                    patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=xres_pid), \
                    patch.object(desktop_ui.subprocess, 'run', side_effect=fake_unowned_same_label):
                rejected = desktop_ui.DesktopUI._activate_x11_window(
                    {'DISPLAY': ':0'}, '/usr/bin/xdotool', pids=[45000],
                )
            self.assertIsNone(rejected)
            self.assertEqual([c for c in seen_cmds if c[1] in ('windowactivate', 'windowfocus')], [])

        # 4. Spoofed _NET_WM_PID negative control: --pid search and getwindowpid report owned PID 45000,
        #    while authoritative XRes reports foreign owner 77777 or unavailable (None) -> MUST refuse.
        for xres_pid, expected_reason in ((77777, 'x11-window-activation-failed'), (None, 'x11-xres-unavailable')):
            spoof_cmds = []

            def fake_spoofed_pid_run(cmd, **kw):
                spoof_cmds.append(cmd)
                if cmd[1] == 'search' and '--pid' in cmd:
                    return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
                if cmd[1] == 'getwindowpid':
                    return SimpleNamespace(returncode=0, stdout=b'45000\n', stderr=b'')
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')

            with patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                    patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=xres_pid), \
                    patch.object(desktop_ui.subprocess, 'run', side_effect=fake_spoofed_pid_run):
                wid_spoof, reason_spoof = desktop_ui.DesktopUI._activate_x11_window_with_reason(
                    {'DISPLAY': ':0'}, '/usr/bin/xdotool', pids=[45000],
                )
            self.assertIsNone(wid_spoof)
            self.assertEqual(reason_spoof, expected_reason)
            self.assertEqual([c for c in spoof_cmds if c[1] in ('windowactivate', 'windowfocus')], [])

        # 5. Foreign --pid hit masking valid namespaced window: BOTH windows present at once.
        #    --pid returns foreign WID 99999 (XRes=77777), --class dev.paintedwolf.code finds
        #    owned WID 23068687 (XRes=45000). Rejects 99999 and activates owned 23068687 without xprop.
        both_cmds = []

        def fake_both_present(cmd, **kw):
            both_cmds.append(cmd)
            if cmd[1] == 'search' and '--pid' in cmd:
                return SimpleNamespace(returncode=0, stdout=b'99999\n', stderr=b'')
            if cmd[1:5] == ['search', '--onlyvisible', '--class', 'dev.paintedwolf.code']:
                return SimpleNamespace(returncode=0, stdout=b'99999\n23068687\n', stderr=b'')
            if cmd[1] == 'windowactivate' and cmd[-1] == '23068687':
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            if cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')

        with patch.object(desktop_ui.shutil, 'which', return_value=None), \
                patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                patch.object(
                    desktop_ui.DesktopUI,
                    '_x11_window_local_client_pid',
                    side_effect=lambda _env, wid: 45000 if wid == '23068687' else 77777,
                ), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=fake_both_present):
            wid_both = desktop_ui.DesktopUI._activate_x11_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', pids=[45000],
            )
        self.assertEqual(wid_both, '23068687')
        self.assertNotIn(['/usr/bin/xdotool', 'windowactivate', '--sync', '99999'], both_cmds)

        # Matching dev.paintedwolf.code class without owned XRes evidence MUST refuse.
        with patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=77777):
            self.assertFalse(
                desktop_ui.DesktopUI._x11_window_is_owned_wid(
                    {'DISPLAY': ':0'}, '/usr/bin/xdotool', '23068687', set(), {45000},
                )
            )
            self.assertFalse(
                desktop_ui.DesktopUI._x11_window_is_owned_wid(
                    {'DISPLAY': ':0'}, '/usr/bin/xdotool', '23068687', set(), set(),
                )
            )

        # 6. Explicit window_id with owned PID evidence MUST still pass authoritative XRes.
        explicit_cmds = []

        def fake_explicit_foreign(cmd, **kw):
            explicit_cmds.append(cmd)
            return SimpleNamespace(returncode=0, stdout=b'99999\n', stderr=b'')

        with patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=77777), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=fake_explicit_foreign):
            wid_exp = desktop_ui.DesktopUI._activate_x11_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', window_id='99999', pids=[45000],
            )
        self.assertIsNone(wid_exp)
        self.assertEqual(explicit_cmds, [])

        # 7. Exact pinned window check: activating owned target 23068687 when sibling 23068688
        #    remains active MUST be rejected.
        def fake_sibling_active(cmd, **kw):
            if cmd[1] == 'search' and '--pid' in cmd:
                return SimpleNamespace(returncode=0, stdout=b'23068687\n', stderr=b'')
            if cmd[1] == 'windowactivate':
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            if cmd[1] == 'getactivewindow':
                return SimpleNamespace(returncode=0, stdout=b'23068688\n', stderr=b'')
            return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')

        with patch.object(desktop_ui.DesktopUI, '_descendant_pids', return_value=[45000]), \
                patch.object(desktop_ui.DesktopUI, '_x11_window_local_client_pid', return_value=45000), \
                patch.object(desktop_ui.subprocess, 'run', side_effect=fake_sibling_active):
            sibling_rejected = desktop_ui.DesktopUI._activate_x11_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', pids=[45000],
            )
        self.assertIsNone(sibling_rejected)

    def test_provider_for_endpoint_litellm_requires_verified_credential_and_keyed_metadata(self):
        from contextlib import nullcontext
        with tempfile.TemporaryDirectory() as tmp:
            prof = Path(tmp).resolve(strict=True)
            app = MagicMock()
            yaml_path = prof / 'providers.local.yaml'
            # Missing credential: requires_api_key=true without observed auth must NOT report credential_present=True.
            yaml_path.write_text(
                'providers:\n'
                '  - id: litellm-1\n'
                '    label: Installed UI litellm\n'
                '    kind: litellm-proxy\n'
                '    base_url: http://127.0.0.1:4555/v1\n'
                '    requires_api_key: true\n',
                encoding='utf-8',
            )
            yaml_path.chmod(0o600)
            with patch.object(profile_observer, 'profile', side_effect=lambda _a: nullcontext(prof)):
                unverified = profile_observer.provider_for_endpoint(
                    app, 'Installed UI litellm', 'http://127.0.0.1:4555/v1',
                    expected_kind='litellm-proxy', requires_credential=True,
                )
                self.assertEqual(unverified['requires_api_key'], True)
                self.assertEqual(unverified['credential_present'], False)

                verified = profile_observer.provider_for_endpoint(
                    app, 'Installed UI litellm', 'http://127.0.0.1:4555/v1',
                    expected_kind='litellm-proxy', requires_credential=True, credential_observed=True,
                )
                self.assertEqual(verified['requires_api_key'], True)
                self.assertEqual(verified['credential_present'], True)

                # Negative control: requires_api_key=false or omitted without observed auth must be refused.
                for bad_yaml in (
                    'providers:\n  - id: litellm-1\n    label: Installed UI litellm\n'
                    '    kind: litellm-proxy\n    base_url: http://127.0.0.1:4555/v1\n'
                    '    requires_api_key: false\n',
                    'providers:\n  - id: litellm-1\n    label: Installed UI litellm\n'
                    '    kind: litellm-proxy\n    base_url: http://127.0.0.1:4555/v1\n',
                ):
                    yaml_path.write_text(bad_yaml, encoding='utf-8')
                    with self.assertRaises(ValueError):
                        profile_observer.provider_for_endpoint(
                            app, 'Installed UI litellm', 'http://127.0.0.1:4555/v1',
                            expected_kind='litellm-proxy', requires_credential=True,
                        )

        # add_litellm_provider_via_ui refuses when fixture never observed authenticated discovery,
        # and never leaks GUI_API_KEY into errors.
        from scripts.linux_release.installed_cases.provider import GUI_API_KEY

        fake_ui = MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.api = SimpleNamespace(ROLE_ENTRY=79, ROLE_PASSWORD_TEXT=80)
        fixture = SimpleNamespace(base_url='http://127.0.0.1:4555/v1', gui_purpose=False, discovery_observations=[])
        with patch.object(ui_adapter, 'DesktopUI', return_value=fake_ui), \
                patch.object(ui_adapter, 'dismiss_first_run_gate', return_value=[]), \
                patch.object(ui_adapter, 'open_ai_providers_settings', return_value=[]), \
                patch.object(ui_adapter, 'provider_for_endpoint') as obs_mock, \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 0.5, 31.0]), \
                patch.object(ui_adapter.time, 'sleep'):
            with self.assertRaises(ValueError) as err_ctx:
                ui_adapter.add_litellm_provider_via_ui(MagicMock(), fixture)
        obs_mock.assert_not_called()
        self.assertNotIn(GUI_API_KEY, str(err_ctx.exception))

        # Positive control: add_litellm_provider_via_ui polls until authenticated discovery
        # and persisted keyed witness both succeed.
        witness_ok = {
            'provider_id': 'litellm-1', 'kind': 'litellm-proxy',
            'configured': True, 'requires_api_key': True, 'credential_present': True,
        }
        fixture_ok = SimpleNamespace(
            base_url='http://127.0.0.1:4555/v1', gui_purpose=False,
            discovery_observations=[{'kind': 'litellm-proxy', 'fixture_credential_observed': True}],
        )
        with patch.object(ui_adapter, 'DesktopUI', return_value=fake_ui), \
                patch.object(ui_adapter, 'dismiss_first_run_gate', return_value=['Skip']), \
                patch.object(ui_adapter, 'open_ai_providers_settings', return_value=['AI providers']), \
                patch.object(ui_adapter, 'provider_for_endpoint', side_effect=[None, witness_ok]), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 0.5, 1.0]), \
                patch.object(ui_adapter.time, 'sleep'):
            label, witness, nav = ui_adapter.add_litellm_provider_via_ui(MagicMock(), fixture_ok)
        self.assertTrue(label.startswith('Installed UI '))
        self.assertEqual(witness, witness_ok)
        self.assertEqual(nav, ['Skip', 'AI providers'])

    def test_select_discovered_model_via_ui_clicks_breadcrumb_with_real_desktop_ui(self):
        from contextlib import nullcontext

        sidebar_btn = MagicMock()
        sidebar_btn.getRole.return_value = 42
        sidebar_btn.name = 'AI providers'
        breadcrumb_btn = MagicMock()
        breadcrumb_btn.getRole.return_value = 42
        breadcrumb_btn.name = 'AI providers'
        flaky_node = MagicMock()
        flaky_node.getRole.side_effect = RuntimeError('transient node gone')
        combo = MagicMock()
        combo.queryAction.return_value.doAction.return_value = True
        option = MagicMock()
        option.queryAction.return_value.doAction.return_value = True

        real_ui = ui_adapter.DesktopUI.__new__(ui_adapter.DesktopUI)
        real_ui.environment = nullcontext()
        real_ui.api = SimpleNamespace(ROLE_PUSH_BUTTON=42, ROLE_COMBO_BOX=11, ROLE_TOGGLE_BUTTON=57)
        real_ui.windows = lambda _d: [({'pid': 1234}, 'win')]
        real_ui.descendants = lambda _w, _d: [sidebar_btn, flaky_node, breadcrumb_btn]
        real_ui.visible = lambda _n, require_showing=True: True
        real_ui.find = MagicMock(side_effect=[combo, option])
        real_ui.click = MagicMock()

        policy = {'provider_id': 'p1', 'model': 'installed-qualification'}
        with patch.object(ui_adapter.DesktopUI, '__new__', return_value=real_ui), \
                patch.object(ui_adapter.DesktopUI, '__init__', return_value=None), \
                patch.object(ui_adapter, 'default_model_policy', return_value=policy), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 0.5, 1.0]):
            res = ui_adapter.select_discovered_model_via_ui(MagicMock(), 'Installed UI', 'installed-qualification', 'p1')
        self.assertTrue(res['default_selection_observed'])
        sidebar_btn.queryAction.assert_not_called()
        breadcrumb_btn.queryAction.return_value.doAction.assert_called_once_with(0)

    def test_x11_ownership_helpers_and_activation_diagnostics(self):
        from scripts.linux_release.installed_cases.x11 import ownership

        # 1. descendant_pids: parses /proc/<pid>/stat with parens in comm, skips malformed & missing.
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            (proc / 'notpid').mkdir()
            (proc / '100').mkdir()
            (proc / '100' / 'stat').write_text('100 (pw-launch) S 1 100\n', encoding='utf-8')
            (proc / '200').mkdir()
            (proc / '200' / 'stat').write_text('200 (app (1)) S 100 100\n', encoding='utf-8')
            (proc / '300').mkdir()
            (proc / '300' / 'stat').write_text('300 (child) S 200 100\n', encoding='utf-8')
            (proc / '400').mkdir()
            (proc / '400' / 'stat').write_text('400 malformed\n', encoding='utf-8')
            (proc / '500').mkdir()
            (proc / '500' / 'stat').write_text('500 (short) S\n', encoding='utf-8')
            self.assertEqual(ownership.descendant_pids([100, 100, -1], proc_root=proc), [100, 200, 300])
        self.assertEqual(ownership.descendant_pids([100], proc_root=Path('/nonexistent-proc-dir')), [100])

        # 2. x11_window_local_client_pid: invalid inputs, OSError, non-zero rc, valid pid, non-digit.
        self.assertIsNone(ownership.x11_window_local_client_pid({}, '123'))
        self.assertIsNone(ownership.x11_window_local_client_pid({'DISPLAY': ':0'}, '0'))
        self.assertIsNone(ownership.x11_window_local_client_pid({'DISPLAY': ':0'}, 'not-a-wid'))
        self.assertIsNone(
            ownership.x11_window_local_client_pid(
                {'DISPLAY': ':0'}, '123', run=MagicMock(side_effect=OSError('boom')),
            )
        )
        self.assertIsNone(
            ownership.x11_window_local_client_pid(
                {'DISPLAY': ':0'}, '123', run=MagicMock(return_value=SimpleNamespace(returncode=1, stdout=b'')),
            )
        )
        self.assertIsNone(
            ownership.x11_window_local_client_pid(
                {'DISPLAY': ':0'}, '123', run=MagicMock(return_value=SimpleNamespace(returncode=0, stdout=b'abc\n')),
            )
        )
        self.assertEqual(
            ownership.x11_window_local_client_pid(
                {'DISPLAY': ':0'}, '123', run=MagicMock(return_value=SimpleNamespace(returncode=0, stdout=b'4321\n')),
            ),
            4321,
        )

        # 3. active_x11_window: falls back from getactivewindow to getwindowfocus, handles OSError.
        def fake_active(cmd, **kw):
            if cmd[1] == 'getactivewindow':
                raise OSError('xdo err')
            return SimpleNamespace(returncode=0, stdout=b'777\n')

        self.assertEqual(ownership.active_x11_window({'DISPLAY': ':0'}, '/usr/bin/xdotool', run=fake_active), '777')
        self.assertIsNone(
            ownership.active_x11_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool',
                run=MagicMock(return_value=SimpleNamespace(returncode=1, stdout=b'')),
            )
        )

        # 4. x11_window_ownership_status: empty/0, pinned without PIDs, unowned.
        self.assertEqual(ownership.x11_window_ownership_status({'DISPLAY': ':0'}, '0', {'0'}, set()), 'unowned')
        self.assertEqual(ownership.x11_window_ownership_status({'DISPLAY': ':0'}, '99', {'99'}, set()), 'owned')
        self.assertEqual(ownership.x11_window_ownership_status({'DISPLAY': ':0'}, '99', set(), set()), 'unowned')

        # 5. x11_point_in_window: OSError, non-zero rc, window mismatch, malformed geom, inside/outside.
        self.assertFalse(
            ownership.x11_point_in_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', '55', 10, 10, run=MagicMock(side_effect=OSError('err')),
            )
        )
        self.assertFalse(
            ownership.x11_point_in_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', '55', 10, 10,
                run=MagicMock(return_value=SimpleNamespace(returncode=1, stdout=b'')),
            )
        )
        self.assertFalse(
            ownership.x11_point_in_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', '55', 10, 10,
                run=MagicMock(return_value=SimpleNamespace(returncode=0, stdout=b'WINDOW=99\nX=0\nY=0\nWIDTH=100\nHEIGHT=100\n')),
            )
        )
        self.assertFalse(
            ownership.x11_point_in_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', '55', 10, 10,
                run=MagicMock(return_value=SimpleNamespace(returncode=0, stdout=b'WINDOW=55\nX=bad\n')),
            )
        )
        self.assertTrue(
            ownership.x11_point_in_window(
                {'DISPLAY': ':0'}, '/usr/bin/xdotool', '55', 15, 25,
                run=MagicMock(return_value=SimpleNamespace(returncode=0, stdout=b'WINDOW=55\nX=10\nY=20\nWIDTH=50\nHEIGHT=50\n')),
            )
        )

        # 6. activate_x11_window_with_reason: windowfocus fallback, OSError, and structured diag fields.
        diag_empty: dict = {}
        wid_none, err_none = ownership.activate_x11_window_with_reason(
            {'DISPLAY': ':0'}, '/usr/bin/xdotool',
            find_fn=lambda *a, **k: ([], set(), {100}),
            active_fn=lambda *a, **k: '888',
            diag=diag_empty,
        )
        self.assertIsNone(wid_none)
        self.assertEqual(err_none, 'x11-window-activation-failed')
        self.assertEqual(diag_empty, {
            'candidate_wids': [], 'active_wid': '888', 'windowactivate_rc': None, 'display_set': True,
        })

        def fake_focus_fallback(cmd, **kw):
            if cmd[1] == 'windowactivate':
                return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')
            if cmd[1] == 'windowfocus':
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            return SimpleNamespace(returncode=1, stdout=b'', stderr=b'')

        diag_ok: dict = {}
        wid_foc, err_foc = ownership.activate_x11_window_with_reason(
            {'DISPLAY': ':0'}, '/usr/bin/xdotool',
            find_fn=lambda *a, **k: (['555'], set(), {100}),
            ownership_fn=lambda *a, **k: 'owned',
            active_fn=lambda *a, **k: '555',
            run=fake_focus_fallback,
            diag=diag_ok,
        )
        self.assertEqual(wid_foc, '555')
        self.assertIsNone(err_foc)
        self.assertEqual(diag_ok['windowactivate_rc'], 1)
        self.assertEqual(diag_ok['active_wid'], '555')

        diag_err: dict = {}
        wid_err, err_code = ownership.activate_x11_window_with_reason(
            {'DISPLAY': ':0'}, '/usr/bin/xdotool',
            find_fn=lambda *a, **k: (['555'], set(), {100}),
            ownership_fn=lambda *a, **k: 'owned',
            active_fn=lambda *a, **k: '999',
            run=MagicMock(side_effect=OSError('xdo fail')),
            diag=diag_err,
        )
        self.assertIsNone(wid_err)
        self.assertEqual(err_code, 'x11-window-activation-failed')
        self.assertEqual(diag_err['candidate_wids'], ['555'])
        self.assertEqual(diag_err['active_wid'], '999')

        # 7. windowactivate exits 0 while focus stays on a foreign window -> windowfocus --sync recovers.
        focus_calls: list[list[str]] = []
        active_seq = iter(['4194307', '555'])

        def fake_silent_activate_then_focus(cmd, **kw):
            focus_calls.append(list(cmd))
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        diag_silent: dict = {}
        wid_silent, err_silent = ownership.activate_x11_window_with_reason(
            {'DISPLAY': ':0'}, '/usr/bin/xdotool',
            find_fn=lambda *a, **k: (['555'], set(), {100}),
            ownership_fn=lambda *a, **k: 'owned',
            active_fn=lambda *a, **k: next(active_seq),
            run=fake_silent_activate_then_focus,
            diag=diag_silent,
        )
        self.assertEqual(wid_silent, '555')
        self.assertIsNone(err_silent)
        self.assertEqual([c[1] for c in focus_calls], ['windowactivate', 'windowfocus'])
        self.assertEqual(diag_silent['windowactivate_rc'], 0)
        self.assertEqual(diag_silent['windowfocus_rc'], 0)
        self.assertEqual(diag_silent['active_wid'], '555')

        # 8. With DBUS_SESSION_BUS_ADDRESS set, activate_x11_window_with_reason dismisses GNOME Overview first.
        overview_calls: list[list[str]] = []

        def fake_overview_then_activate(cmd, **kw):
            overview_calls.append(list(cmd))
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')

        with patch.object(ownership.shutil, 'which', return_value='/usr/bin/gdbus'):
            wid_ov, err_ov = ownership.activate_x11_window_with_reason(
                {'DISPLAY': ':0', 'DBUS_SESSION_BUS_ADDRESS': 'unix:path=/run/user/1002/bus'},
                '/usr/bin/xdotool',
                find_fn=lambda *a, **k: (['555'], set(), {100}),
                ownership_fn=lambda *a, **k: 'owned',
                active_fn=lambda *a, **k: '555',
                run=fake_overview_then_activate,
            )
        self.assertEqual(wid_ov, '555')
        self.assertIsNone(err_ov)
        self.assertEqual(overview_calls[0][0], '/usr/bin/gdbus')
        self.assertIn('OverviewActive', overview_calls[0])
        self.assertIn('<false>', overview_calls[0])
        self.assertEqual(overview_calls[1], ['/usr/bin/xdotool', 'windowactivate', '--sync', '555'])

        # 9. dismiss_gnome_shell_overview is a no-op without gdbus and swallows OSError best-effort.
        with patch.object(ownership.shutil, 'which', return_value=None):
            called_no_gdbus = MagicMock()
            ownership.dismiss_gnome_shell_overview(
                {'DBUS_SESSION_BUS_ADDRESS': 'unix:path=/run/user/1002/bus'},
                run=called_no_gdbus,
            )
            called_no_gdbus.assert_not_called()
        with patch.object(ownership.shutil, 'which', return_value='/usr/bin/gdbus'):
            ownership.dismiss_gnome_shell_overview(
                {'DBUS_SESSION_BUS_ADDRESS': 'unix:path=/run/user/1002/bus'},
                run=MagicMock(side_effect=OSError('bus unavailable')),
            )
