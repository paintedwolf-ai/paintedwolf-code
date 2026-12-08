"""Native editor observations bind owned bytes, not a successful button action alone."""
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import MagicMock, Mock, call, patch

from linux_release.installed_cases import desktop_ui, workspace
from linux_release.installed_input import focus as focus_owner


class InstalledWorkspaceTests(unittest.TestCase):
    def test_x11_keyboard_uses_only_the_focused_owned_frame(self):
        ui = Mock()
        focus = {'frame': {'pid': 42}}
        actor = Mock()
        actor.observe.return_value = focus
        ui._x11_session_env.return_value = {'DISPLAY': ':1'}
        ui._active_x11_window.return_value = '123'
        ui._x11_window_local_client_pid.return_value = 42
        ui._x11_window_is_owned_active.return_value = True
        with patch.object(workspace.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(workspace.subprocess, 'run') as native:
            with patch.object(workspace, 'EntryFocus', return_value=actor):
                observed = workspace.fixed_editor_keyboard(SimpleNamespace(binding={}), ui, Path('/owned/fixture'))
            self.assertEqual(observed['keyboard_transport'], 'x11-xtest')
            commands = [call.args[0][1:] for call in native.call_args_list]
            lines = workspace.EDITOR_TEXT.splitlines()
            self.assertEqual(commands, [
                ['key', '--clearmodifiers', 'ctrl+a'],
                ['type', '--clearmodifiers', '--delay', '5', '--', lines[0]],
                ['key', '--clearmodifiers', 'Return'],
                ['type', '--clearmodifiers', '--delay', '5', '--', lines[1]],
                ['key', '--clearmodifiers', 'Return'],
                ['key', '--clearmodifiers', 'ctrl+s'],
            ])
            self.assertEqual(ui._x11_window_is_owned_active.call_count, 6)
            native.reset_mock()
            ui._x11_window_local_client_pid.return_value = 99
            with self.assertRaises(workspace.CaseUnavailable):
                workspace.x11_editor_keyboard(ui, actor)
            native.assert_not_called()
            ui._x11_window_local_client_pid.return_value = 42
            ui._x11_window_is_owned_active.side_effect = [True, False]
            with self.assertRaises(workspace.CaseUnavailable):
                workspace.x11_editor_keyboard(ui, actor)
            native.assert_called_once()

    def test_x11_activates_verified_shell_before_grabbing_entry_focus(self):
        identity = {'pid': 123, 'parent_pid': 1, 'start_time_ticks': 42}
        env, tool = {'DISPLAY': ':1'}, '/usr/bin/xdotool'
        ui = MagicMock()
        app = SimpleNamespace(observations={'launch_identity': identity, 'session': {'Type': 'x11'}},
                              require_running=lambda: None)
        ui._x11_session_env.return_value = env
        ui._activate_x11_window.return_value = '345'
        ui._x11_window_is_owned_active.return_value = False
        entry = ui.find.return_value
        entry.get_process_id.return_value = 123
        entry.queryComponent.return_value.grabFocus.return_value = True
        with patch.object(focus_owner, 'process_identity', return_value=identity), \
                patch.object(focus_owner, 'owned_process', return_value=True), \
                patch.object(focus_owner.shutil, 'which', return_value=tool), \
                patch.object(focus_owner.EntryFocus, 'observe') as observe:
            with self.assertRaisesRegex(workspace.CaseUnavailable, 'x11-activation-refused'):
                focus_owner.EntryFocus(app, ui, 'Contents of fixture')
            entry.queryComponent.assert_not_called()
            observe.assert_not_called()
            ui._activate_x11_window.assert_called_once_with(env, tool, pids=[123])
            ui._x11_window_is_owned_active.assert_called_once_with(env, tool, '345', identity)
            ui._x11_window_is_owned_active.return_value = True
            focus_owner.EntryFocus(app, ui, 'Contents of fixture')
            entry.queryComponent.return_value.grabFocus.assert_called_once_with()
            observe.assert_called_once_with()

    def test_x11_focus_requires_native_active_window_owned_by_the_visible_frame(self):
        actor = focus_owner.EntryFocus.__new__(focus_owner.EntryFocus)
        actor.ui, node, frame = MagicMock(), MagicMock(), MagicMock()
        env, tool = {'DISPLAY': ':1'}, '/usr/bin/xdotool'
        actor.x11_frame = (env, tool, '345')
        identity = {'pid': 123}
        node.queryComponent.return_value.getExtents.return_value = SimpleNamespace(x=20, y=30, width=40, height=60)
        frame.getState.return_value.contains.return_value = False
        actor.ui._x11_window_local_client_pid.return_value = 123
        actor.ui._x11_point_in_window.return_value = True
        actor.ui._x11_window_is_owned_active.return_value = True
        self.assertTrue(actor._native_frame_active(node, frame, identity))
        actor.ui._x11_point_in_window.assert_called_once_with(env, tool, '345', 40, 60)
        actor.ui._x11_window_is_owned_active.assert_called_once_with(env, tool, '345', identity)
        actor.ui._x11_window_is_owned_active.return_value = False
        self.assertFalse(actor._native_frame_active(node, frame, identity))
        actor.ui._x11_window_is_owned_active.return_value = True
        actor.ui._x11_point_in_window.return_value = False
        self.assertFalse(actor._native_frame_active(node, frame, identity))
        actor.ui._x11_point_in_window.return_value = True
        actor.ui._x11_window_local_client_pid.return_value = 456
        self.assertFalse(actor._native_frame_active(node, frame, identity))
        actor.x11_frame = None
        self.assertFalse(actor._native_frame_active(node, frame, identity))

    def test_x11_keyboard_requires_a_graphical_session_and_keyboard_tool(self):
        ui, actor = Mock(), Mock()
        ui._x11_session_env.return_value = None
        self.assertFalse(workspace.x11_editor_keyboard(ui, actor))
        ui._x11_session_env.return_value = {'DISPLAY': ':1'}
        with patch.object(workspace.shutil, 'which', return_value=None):
            with self.assertRaises(workspace.CaseUnavailable):
                workspace.x11_editor_keyboard(ui, actor)
        with patch.object(workspace.shutil, 'which', return_value='/usr/bin/xdotool'):
            ui._active_x11_window.return_value = None
            with self.assertRaises(workspace.CaseUnavailable):
                workspace.x11_editor_keyboard(ui, actor)

    def test_passive_focus_retry_never_mutates_and_respects_one_operation_deadline(self):
        actor = focus_owner.EntryFocus.__new__(focus_owner.EntryFocus)
        actor.deadline = 90
        retry = focus_owner._FocusUnavailable('typed missing focus')
        with patch.object(actor, '_observe_once', side_effect=[retry, {'focused': True}]) as observe, \
                patch.object(focus_owner.time, 'monotonic', side_effect=[0, 1]), \
                patch.object(focus_owner.time, 'sleep'):
            self.assertEqual(actor.observe(), {'focused': True})
            self.assertEqual(observe.call_count, 2)
        with patch.object(actor, '_observe_once', side_effect=retry) as observe, \
                patch.object(focus_owner.time, 'monotonic', side_effect=[89, 90]), \
                patch.object(focus_owner.time, 'sleep') as sleep:
            with self.assertRaises(focus_owner._FocusUnavailable):
                actor.observe()
            observe.assert_called_once_with()
            sleep.assert_not_called()

    def test_native_observer_exception_preserves_partial_delivery_evidence(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        error = RuntimeError('unretained native diagnostic prose')
        error.observations = {'native_input': {'completed': False, 'events': [{'ordinal': 0}]}}
        error.streams = {'fixed-proof': b'owned partial observation'}
        with patch.object(workspace, 'DesktopUI', return_value=ui), \
                patch.object(workspace, 'interactive_window', return_value={}), \
                patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                    'output_limit': False, 'stdout': b'', 'stderr': b''}), \
                patch.object(workspace, 'fixed_editor_keyboard', side_effect=error):
            with self.assertRaises(workspace.CaseUnavailable) as refusal:
                workspace.edit_and_find(SimpleNamespace(binding={}), Path('/owned/fixture'))
        self.assertEqual(refusal.exception.observations['native_input'], error.observations['native_input'])
        self.assertEqual(refusal.exception.streams['fixed-proof'], error.streams['fixed-proof'])
        self.assertNotIn('unretained native diagnostic prose', str(refusal.exception.observations))

    def test_actual_file_observation_requires_exact_saved_fixture_bytes(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'fixture.txt'
            path.write_text(workspace.BEFORE)
            self.assertFalse(workspace.observed_file(path)['expected_content'])
            path.write_text(workspace.EDITOR_TEXT)
            self.assertTrue(workspace.observed_file(path)['expected_content'])
            link = Path(directory) / 'link'
            link.symlink_to(path)
            with self.assertRaises(OSError):
                workspace.observed_file(link)
            path.write_bytes(b'x' * 65537)
            with self.assertRaises(ValueError):
                workspace.observed_file(path)

    def test_search_and_review_require_match_and_exact_seen_file(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        checkbox = MagicMock()
        checkbox.getState.return_value.contains.side_effect = [False, True]
        checkbox.queryAction.return_value.nActions = 1
        checkbox.queryAction.return_value.doAction.return_value = True
        ui.find.side_effect = [checkbox, checkbox, Mock()]
        observations = {}
        path = Path('/owned/fixture.txt')
        with patch.object(workspace, 'DesktopUI', return_value=ui), \
                patch.object(workspace, 'require_find_status') as require_status:
            workspace.verify_search_and_review(Mock(), path, observations)
        require_status.assert_called_once_with(ui, '1 of 1')
        ui.click.assert_any_call('Review', role=ui.api.ROLE_TOGGLE_BUTTON)
        self.assertEqual(ui.click.call_args_list.count(
            call('Scope: New since you looked', role=ui.api.ROLE_COMBO_BOX)), 2)
        self.assertEqual(observations['search']['matches'], 1)
        self.assertEqual(observations['review'], {'file': path.name, 'open_diffs': True, 'marked_seen': True})
        ui.click.assert_any_call('Open all diffs · new since you looked', role=ui.api.ROLE_TOGGLE_BUTTON)
        ui.find.assert_called_with(ui.api.ROLE_PUSH_BUTTON, 'Mark fixture.txt unseen')
        checkbox.queryAction.return_value.doAction.assert_called_once_with(0)

    def test_search_status_reads_visible_text_within_the_find_bar(self):
        ui, button, bar, result = MagicMock(), MagicMock(), MagicMock(), MagicMock()
        ui.find.return_value = button
        button.get_parent.return_value = bar
        bar.name = 'Find in view'
        ui.descendants.return_value = [result]
        result.name = ''
        result.getState.return_value.contains.side_effect = lambda key: key == ui.api.STATE_SHOWING
        text = result.queryText.return_value
        text.characterCount = 6
        text.getText.return_value = '1 of 1'
        workspace.require_find_status(ui, '1 of 1')
        text.getText.assert_called_once_with(0, 6)
        ui.descendants.assert_called_once()
        self.assertIs(ui.descendants.call_args.args[0], bar)
        text.getText.return_value = '0 of 1'
        with patch.object(workspace.time, 'monotonic', side_effect=[0, 1, 9]), \
                patch.object(workspace.time, 'sleep'):
            with self.assertRaises(workspace.CaseUnavailable) as refusal:
                workspace.require_find_status(ui, '1 of 1')
        self.assertEqual(refusal.exception.observations['find_status']['observed'], ['0 of 1'])

    def test_review_requires_explicitly_checked_mark_my_edits(self):
        for action_result in (False, True):
            ui = MagicMock()
            ui.__enter__.return_value = ui
            checkbox = MagicMock()
            checkbox.getState.return_value.contains.return_value = False
            checkbox.queryAction.return_value.nActions = 1
            checkbox.queryAction.return_value.doAction.return_value = action_result
            ui.find.side_effect = [checkbox, checkbox]
            observations = {}
            with patch.object(workspace, 'DesktopUI', return_value=ui), \
                    patch.object(workspace, 'require_find_status'):
                with self.assertRaises(workspace.CaseUnavailable):
                    workspace.verify_search_and_review(Mock(), Path('/owned/fixture.txt'), observations)
            self.assertNotIn('review', observations)

    def test_editor_case_passes_only_after_review_and_owned_cleanup(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            observed = {'remaining_requirements': []}
            app = MagicMock()
            app.__enter__.return_value = app
            app.observations = {'exit_code': 0, 'capture_complete': True}
            app.streams.return_value = {}
            with patch.object(workspace, 'InstalledApp', return_value=app), \
                    patch.object(workspace, 'edit_and_find', return_value=(observed, {})), \
                    patch.object(workspace, 'verify_search_and_review') as review, \
                    patch.object(workspace, 'retain') as retain:
                workspace.execute({}, 'files', 'edit-search-review', root)
            review.assert_called_once()
            self.assertEqual(retain.call_args.args[4], 'passed')
            self.assertTrue(observed['owned_fixture_removed'])
            self.assertFalse(Path(observed['fixture_root']).exists())
            app.observations['capture_complete'] = False
            with patch.object(workspace, 'InstalledApp', return_value=app), \
                    patch.object(workspace, 'edit_and_find', return_value=({}, {})), \
                    patch.object(workspace, 'verify_search_and_review'), \
                    patch.object(workspace, 'retain') as retain:
                with self.assertRaises(workspace.CaseFailed):
                    workspace.execute({}, 'files', 'edit-search-review', root)
            retain.assert_not_called()

    def test_x11_find_uses_the_owned_native_entry_after_the_edit_is_saved(self):
        app, ui, actor = SimpleNamespace(binding={}), MagicMock(), Mock()
        ui.__enter__.return_value = ui
        ui._x11_session_env.return_value = {'DISPLAY': ':1'}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'fixture.txt'
            path.write_text(workspace.EDITOR_TEXT)
            with patch.object(workspace, 'DesktopUI', return_value=ui), \
                    patch.object(workspace, 'interactive_window', return_value={}), \
                    patch.object(workspace, 'fixed_editor_keyboard', return_value={'completed': True}), \
                    patch.object(workspace, 'EntryFocus', return_value=actor) as owned_entry, \
                    patch.object(workspace, 'x11_owned_entry_keyboard', return_value=True) as keyboard, \
                    patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                        'output_limit': False, 'stdout': b'', 'stderr': b''}):
                observations, _ = workspace.edit_and_find(app, path)
            owned_entry.assert_called_once_with(app, ui, 'Find')
            keyboard.assert_called_once_with(ui, actor, [
                ['key', '--clearmodifiers', 'ctrl+a'],
                ['type', '--clearmodifiers', '--delay', '5', '--', 'qualification needle'],
            ])
            self.assertEqual(observations['editor_search_keyboard'], {'transport': 'x11-xtest'})

    def test_editor_uses_exact_owned_label_then_save_and_normal_find(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'fixture.txt'
            path.write_text(workspace.BEFORE)
            ui = MagicMock()
            ui.__enter__.return_value = ui
            ui._x11_session_env.return_value = None
            ui.api.ROLE_TEXT, ui.api.ROLE_ENTRY = 1, 2
            keyboard = Mock(side_effect=lambda *args: (path.write_text(workspace.EDITOR_TEXT), {'focused_entry': True})[1])
            with patch.object(workspace, 'DesktopUI', return_value=ui), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'fixed_editor_keyboard', keyboard), \
                    patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                        'output_limit': False, 'stdout': b'opened', 'stderr': b''}) as cli:
                result, streams = workspace.edit_and_find(SimpleNamespace(binding={}), path)
            self.assertTrue(result['saved_file']['expected_content'])
            self.assertTrue(result['normal_optional_setup_skip'])
            self.assertEqual(ui.click.call_args_list[0].args, ('Skip',))
            ui.find.assert_called_once_with(ui.api.ROLE_PUSH_BUTTON, 'Settings')
            self.assertEqual(ui.fill.call_args_list[0].args, (2, 'Contents of ' + path.name, workspace.EDITOR_TEXT))
            self.assertEqual(ui.fill.call_args_list[1].args, (2, 'Find', 'qualification needle'))
            self.assertEqual(ui.fill.call_args_list[1].kwargs, {})
            self.assertIn('applied-edit-review-interaction', result['remaining_requirements'])
            cli.assert_called_once_with({}, 'pw', ['open', str(path.parent)], timeout=30)
            self.assertEqual([call.args[0] for call in ui.click.call_args_list[:3]], ['Skip', 'Files', path.name])
            self.assertEqual(streams['project-open-stdout'], b'opened')

    def test_first_run_onboarding_gate_dismissed_via_normal_atspi_buttons(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'fixture.txt'
            path.write_text(workspace.BEFORE)
            ui = MagicMock()
            ui.__enter__.return_value = ui
            ui._x11_session_env.return_value = None
            ui.api.ROLE_TEXT, ui.api.ROLE_ENTRY = 1, 2
            clicked = []

            def click(label):
                if label in {'Skip', 'Continue without configuring a model'}:
                    raise workspace.CaseUnavailable('not shown')
                clicked.append(label)

            ui.click.side_effect = click
            keyboard = Mock(side_effect=lambda *args: (path.write_text(workspace.EDITOR_TEXT), {'focused_entry': True})[1])
            with patch.object(workspace, 'DesktopUI', return_value=ui), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'fixed_editor_keyboard', keyboard), \
                    patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                        'output_limit': False, 'stdout': b'opened', 'stderr': b''}):
                result, _ = workspace.edit_and_find(SimpleNamespace(binding={}), path)
            self.assertTrue(result['normal_optional_setup_skip'])
            self.assertEqual(result['normal_onboarding_actions'],
                             ['Continue without a local model', 'Continue', 'Get started'])
            self.assertEqual(clicked[:5], ['Continue without a local model', 'Continue', 'Get started', 'Files', path.name])
            ui.find.assert_called_once_with(ui.api.ROLE_PUSH_BUTTON, 'Settings')

    def test_saved_bytes_remain_observed_when_later_search_is_unavailable(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / 'fixture.txt'
            path.write_text(workspace.EDITOR_TEXT)
            ui = MagicMock()
            ui.__enter__.return_value = ui
            ui._x11_session_env.return_value = None
            ui.fill.side_effect = [None, workspace.CaseUnavailable('search unavailable')]
            with patch.object(workspace, 'DesktopUI', return_value=ui), \
                    patch.object(workspace, 'interactive_window', return_value={}), \
                    patch.object(workspace, 'fixed_editor_keyboard', return_value={'completed': True}), \
                    patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                        'output_limit': False, 'stdout': b'', 'stderr': b''}):
                with self.assertRaises(workspace.CaseUnavailable) as refusal:
                    workspace.edit_and_find(SimpleNamespace(binding={}), path)
            self.assertTrue(refusal.exception.observations['saved_file']['expected_content'])
            self.assertEqual(refusal.exception.observations['saved_file']['bytes'], len(workspace.EDITOR_TEXT.encode()))

    def test_fixed_keyboard_requires_owned_focus_and_releases_modifiers_on_failure(self):
        identity = {'pid': 123, 'parent_pid': 1, 'start_time_ticks': 42}
        ui, node, frame = MagicMock(), MagicMock(), MagicMock()
        ui.find.return_value = node
        node.get_process_id.return_value = 123
        node.queryComponent.return_value.grabFocus.return_value = True
        node.getState.return_value.contains.return_value = True
        frame.getState.return_value.contains.return_value = True
        ui.api.ROLE_FRAME, ui.api.ROLE_DIALOG = 23, 16
        node.get_parent.return_value = frame
        frame.getRole.return_value = 23
        frame.get_process_id.return_value = 123
        app = SimpleNamespace(observations={'launch_identity': identity}, require_running=lambda: None)
        native = SimpleNamespace(ModifierType=SimpleNamespace(CONTROL=2),
            KeySynthType=SimpleNamespace(LOCKMODIFIERS=5, UNLOCKMODIFIERS=6, SYM=3, STRING=4),
            generate_keyboard_event=Mock(return_value=True))
        with patch.object(focus_owner, 'process_identity', return_value=identity), \
                patch.object(focus_owner, 'owned_process', return_value=True):
            result = workspace.fixed_editor_keyboard(app, ui, Path('/owned/fixture'), native)
            self.assertTrue(result['normal_keyboard_replace_and_save'])
            self.assertFalse(result['text_readback'])
            self.assertEqual([call.args for call in native.generate_keyboard_event.call_args_list], [
                (4, None, 5), (97, None, 3), (4, None, 6), (0, workspace.EDITOR_TEXT, 4),
                (4, None, 5), (115, None, 3), (4, None, 6)])
            native.generate_keyboard_event.reset_mock()
            native.generate_keyboard_event.side_effect = [True, False, True]
            with self.assertRaises(workspace.CaseUnavailable):
                workspace.fixed_editor_keyboard(app, ui, Path('/owned/fixture'), native)
            self.assertEqual(native.generate_keyboard_event.call_args_list[-1].args, (4, None, 6))
            native.generate_keyboard_event.reset_mock()
            node.getState.return_value.contains.return_value = False
            with self.assertRaises(workspace.CaseUnavailable):
                workspace.fixed_editor_keyboard(app, ui, Path('/owned/fixture'), native)
            native.generate_keyboard_event.assert_not_called()
            node.getState.return_value.contains.return_value = True
            frame.getState.return_value.contains.return_value = False
            with self.assertRaises(workspace.CaseUnavailable) as refusal:
                workspace.fixed_editor_keyboard(app, ui, Path('/owned/fixture'), native)
            self.assertEqual(refusal.exception.observations['editor_focus']['container_identity'], identity)
            self.assertFalse(refusal.exception.observations['editor_focus']['container_active'])
            native.generate_keyboard_event.assert_not_called()
            frame.getState.return_value.contains.return_value = True
            node.get_process_id.return_value = 456
            child = {'pid': 456, 'parent_pid': 123, 'start_time_ticks': 43}
            native.generate_keyboard_event.side_effect = None
            with patch.object(focus_owner, 'process_identity', side_effect=lambda pid: child if pid == 456 else identity):
                result = workspace.fixed_editor_keyboard(app, ui, Path('/owned/fixture'), native)
            self.assertEqual(result['ui_identity'], child)
            self.assertEqual(native.generate_keyboard_event.call_count, 7)

    def test_replaced_accessible_entry_is_observed_without_refocusing_or_replaying(self):
        identity = {'pid': 123, 'parent_pid': 1, 'start_time_ticks': 42}
        ui, original, replacement, frame = MagicMock(), MagicMock(), MagicMock(), MagicMock()
        ui.api.ROLE_FRAME, ui.api.ROLE_DIALOG = 23, 16
        ui.find.side_effect = [original, replacement]
        original.get_process_id.return_value = replacement.get_process_id.return_value = 123
        original.queryComponent.return_value.grabFocus.return_value = True
        original.getState.return_value.contains.return_value = False
        replacement.getState.return_value.contains.return_value = True
        replacement.get_parent.return_value = frame
        frame.get_process_id.return_value = 123
        frame.getRole.return_value = 23
        frame.getState.return_value.contains.return_value = True
        app = SimpleNamespace(observations={'launch_identity': identity}, require_running=lambda: None)
        with patch.object(focus_owner, 'process_identity', return_value=identity), \
                patch.object(focus_owner, 'owned_process', return_value=True):
            selected = focus_owner.EntryFocus(app, ui, 'Contents of fixture')
            self.assertEqual(selected.observe()['entry'], identity)
        replacement.queryComponent.assert_not_called()
        original.queryComponent.return_value.grabFocus.assert_called_once_with()

    def test_entry_focus_accepts_shell_identity_frame_under_pw_launch(self):
        launch_id = {'pid': 100, 'parent_pid': 1, 'start_time_ticks': 10}
        guardian_id = {'pid': 150, 'parent_pid': 100, 'start_time_ticks': 15}
        shell_id = {'pid': 200, 'parent_pid': 150, 'start_time_ticks': 20}
        entry_id = {'pid': 300, 'parent_pid': 200, 'start_time_ticks': 30}
        ui, entry, frame = MagicMock(), MagicMock(), MagicMock()
        ui.api.ROLE_FRAME, ui.api.ROLE_DIALOG = 23, 16
        ui.find.return_value = entry
        entry.get_process_id.return_value = 300
        entry.queryComponent.return_value.grabFocus.return_value = True
        entry.getState.return_value.contains.return_value = True
        entry.get_parent.return_value = frame
        frame.get_process_id.return_value = 200
        frame.getRole.return_value = 23
        frame.getState.return_value.contains.return_value = True
        app = SimpleNamespace(
            observations={
                'launch_identity': launch_id,
                'guardian_identity': guardian_id,
                'shell_identity': shell_id,
            },
            require_running=lambda: None,
        )
        by_pid = {100: launch_id, 150: guardian_id, 200: shell_id, 300: entry_id}
        with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]):
            selected = focus_owner.EntryFocus(app, ui, 'Contents of fixture')
            obs = selected.observe()
        self.assertEqual(obs['frame'], shell_id)
        self.assertEqual(obs['launch'], shell_id)
        self.assertEqual(obs['entry'], entry_id)

    def test_entry_focus_rejects_foreign_stale_and_non_shell_frames_before_input(self):
        launch_id = {'pid': 100, 'parent_pid': 1, 'start_time_ticks': 10}
        guardian_id = {'pid': 150, 'parent_pid': 100, 'start_time_ticks': 15}
        shell_id = {'pid': 200, 'parent_pid': 150, 'start_time_ticks': 20}
        entry_id = {'pid': 300, 'parent_pid': 200, 'start_time_ticks': 30}
        foreign_id = {'pid': 999, 'parent_pid': 1, 'start_time_ticks': 99}
        stale_shell_id = {'pid': 200, 'parent_pid': 150, 'start_time_ticks': 21}

        def make_ui(frame_pid: int):
            ui, entry, frame = MagicMock(), MagicMock(), MagicMock()
            ui.api.ROLE_FRAME, ui.api.ROLE_DIALOG = 23, 16
            ui.find.return_value = entry
            entry.get_process_id.return_value = 300
            entry.queryComponent.return_value.grabFocus.return_value = True
            entry.getState.return_value.contains.return_value = True
            entry.get_parent.return_value = frame
            frame.get_process_id.return_value = frame_pid
            frame.getRole.return_value = 23
            frame.getState.return_value.contains.return_value = True
            return ui

        app = SimpleNamespace(
            observations={
                'launch_identity': launch_id,
                'guardian_identity': guardian_id,
                'shell_identity': shell_id,
            },
            require_running=lambda: None,
        )
        native = SimpleNamespace(
            ModifierType=SimpleNamespace(CONTROL=2),
            KeySynthType=SimpleNamespace(LOCKMODIFIERS=5, UNLOCKMODIFIERS=6, SYM=3, STRING=4),
            generate_keyboard_event=Mock(return_value=True),
        )
        by_pid = {100: launch_id, 150: guardian_id, 200: shell_id, 300: entry_id, 999: foreign_id}
        # Foreign frame, launcher frame, and guardian frame are all rejected before any text input.
        for bad_frame_pid in (999, 100, 150):
            native.generate_keyboard_event.reset_mock()
            with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                    patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]), \
                    patch.object(focus_owner.time, 'monotonic', side_effect=[0, 0, 3]), \
                    patch.object(focus_owner.time, 'sleep'):
                with self.assertRaises(workspace.CaseUnavailable) as refusal:
                    workspace.fixed_editor_keyboard(app, make_ui(bad_frame_pid), Path('/owned/fixture'), native)
            self.assertEqual(refusal.exception.observations['editor_focus']['container_identity'], by_pid[bad_frame_pid])
            native.generate_keyboard_event.assert_not_called()

        # Stale/reused shell identity or missing guardian/launcher raises CaseFailed before input.
        for mutated_map in (
            {100: launch_id, 150: guardian_id, 200: stale_shell_id, 300: entry_id},
            {100: launch_id, 200: shell_id, 300: entry_id},
            {150: guardian_id, 200: shell_id, 300: entry_id},
        ):
            def lookup(pid, table=mutated_map):
                if pid not in table:
                    raise ProcessLookupError(pid)
                return table[pid]

            native.generate_keyboard_event.reset_mock()
            with patch.object(focus_owner, 'process_identity', side_effect=lookup), \
                    patch.object(desktop_ui, 'process_identity', side_effect=lookup):
                with self.assertRaises(workspace.CaseFailed):
                    workspace.fixed_editor_keyboard(app, make_ui(200), Path('/owned/fixture'), native)
            native.generate_keyboard_event.assert_not_called()

        # Unowned shell_identity (not a descendant of launch_identity) never activates X11 and fails closed.
        unowned_shell = {'pid': 250, 'parent_pid': 1, 'start_time_ticks': 25}
        unowned_app = SimpleNamespace(
            observations={
                'launch_identity': launch_id,
                'shell_identity': unowned_shell,
                'session': {'id': '2', 'Type': 'x11', 'Display': ':0'},
            },
            require_running=lambda: None,
        )
        unowned_entry = {'pid': 300, 'parent_pid': 100, 'start_time_ticks': 30}
        unowned_map = {100: launch_id, 250: unowned_shell, 300: unowned_entry}
        with patch.object(focus_owner, 'process_identity', side_effect=lambda p: unowned_map[p]), \
                patch.object(desktop_ui, 'process_identity', side_effect=lambda p: unowned_map[p]), \
                patch.object(focus_owner, 'session_environment', return_value={'DISPLAY': ':0'}), \
                patch.object(focus_owner.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(focus_owner, 'activate_x11_window_with_reason') as activate, \
                patch.object(focus_owner.time, 'monotonic', side_effect=[0, 0, 3]), \
                patch.object(focus_owner.time, 'sleep'):
            with self.assertRaises(workspace.CaseUnavailable):
                focus_owner.EntryFocus(unowned_app, make_ui(250), 'Contents of fixture')
        activate.assert_not_called()

    def test_entry_focus_activates_x11_window_and_skips_activation_on_wayland(self):
        launch_id = {'pid': 100, 'parent_pid': 1, 'start_time_ticks': 10}
        shell_id = {'pid': 200, 'parent_pid': 100, 'start_time_ticks': 20}
        entry_id = {'pid': 300, 'parent_pid': 200, 'start_time_ticks': 30}
        by_pid = {100: launch_id, 200: shell_id, 300: entry_id}

        def make_ui(call_log: list[str] | None = None):
            ui, entry, frame = MagicMock(), MagicMock(), MagicMock()
            ui.api.ROLE_FRAME, ui.api.ROLE_DIALOG = 23, 16
            ui.find.return_value = entry
            entry.get_process_id.return_value = 300

            def grab():
                if call_log is not None:
                    call_log.append('grabFocus')
                return True

            entry.queryComponent.return_value.grabFocus.side_effect = grab
            entry.getState.return_value.contains.return_value = True
            entry.get_parent.return_value = frame
            frame.get_process_id.return_value = 200
            frame.getRole.return_value = 23
            frame.getState.return_value.contains.return_value = True
            return ui

        # X11 session activates the owned shell window BEFORE grabFocus().
        order: list[str] = []
        x11_app = SimpleNamespace(
            observations={
                'launch_identity': launch_id,
                'shell_identity': shell_id,
                'session': {'id': '2', 'Type': 'x11', 'Desktop': 'GNOME', 'Display': ':0'},
            },
            require_running=lambda: None,
        )
        with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.object(focus_owner, 'session_environment', return_value={
                    'DISPLAY': ':0', 'DBUS_SESSION_BUS_ADDRESS': 'unix:path=/run/user/1000/bus',
                }), \
                patch.object(focus_owner.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(focus_owner, 'activate_x11_window_with_reason',
                             side_effect=lambda env, xdo, **kw: (order.append('activate'), ('0x10', None))[1]) as activate:
            focus_owner.EntryFocus(x11_app, make_ui(order), 'Contents of fixture')
        self.assertEqual(order, ['activate', 'grabFocus'])
        activate.assert_called_once()
        self.assertEqual(activate.call_args.kwargs['pids'], [200])
        self.assertEqual(activate.call_args.args[0]['LC_ALL'], 'C')

        # Wayland and mixed sessions never invoke X11 activation or session_environment.
        for non_x11_session in (
            {'id': '2', 'Type': 'wayland', 'Desktop': 'GNOME'},
            {'Type': 'x11', 'WAYLAND_DISPLAY': 'wayland-0', 'Display': ':0'},
            {'Type': 'x11'},
        ):
            wl_app = SimpleNamespace(
                observations={'launch_identity': launch_id, 'shell_identity': shell_id, 'session': non_x11_session},
                require_running=lambda: None,
            )
            with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                    patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]), \
                    patch.object(focus_owner, 'session_environment') as sess_env, \
                    patch.object(focus_owner, 'activate_x11_window_with_reason') as activate:
                focus_owner.EntryFocus(wl_app, make_ui(), 'Contents of fixture')
            sess_env.assert_not_called()
            activate.assert_not_called()

        # Minimal X11 session without 'id': activates on X11 env, skips when os.environ is Wayland.
        min_x11_app = SimpleNamespace(
            observations={'launch_identity': launch_id, 'shell_identity': shell_id, 'session': {'Type': 'x11', 'Display': ':0'}},
            require_running=lambda: None,
        )
        with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.dict(focus_owner.os.environ, {'XDG_SESSION_TYPE': 'x11'}, clear=True), \
                patch.object(focus_owner.shutil, 'which', return_value='/usr/bin/xdotool'), \
                patch.object(focus_owner, 'activate_x11_window_with_reason', return_value=('0x10', None)) as activate:
            focus_owner.EntryFocus(min_x11_app, make_ui(), 'Contents of fixture')
        activate.assert_called_once()
        with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]), \
                patch.dict(focus_owner.os.environ, {'WAYLAND_DISPLAY': 'wayland-0'}, clear=True), \
                patch.object(focus_owner, 'activate_x11_window_with_reason') as activate:
            focus_owner.EntryFocus(min_x11_app, make_ui(), 'Contents of fixture')
        activate.assert_not_called()

        # Graceful skips: session_environment error, Wayland env from session_environment, missing xdotool.
        for sess_side_effect, xdotool_path in (
            (workspace.CaseUnavailable('no bus'), '/usr/bin/xdotool'),
            ({'DISPLAY': ':0', 'WAYLAND_DISPLAY': 'wayland-0'}, '/usr/bin/xdotool'),
            ({'DISPLAY': ':0'}, None),
        ):
            patch_kw = {'side_effect': sess_side_effect} if isinstance(sess_side_effect, Exception) else {'return_value': sess_side_effect}
            with patch.object(focus_owner, 'process_identity', side_effect=lambda p: by_pid[p]), \
                    patch.object(desktop_ui, 'process_identity', side_effect=lambda p: by_pid[p]), \
                    patch.object(focus_owner, 'session_environment', **patch_kw), \
                    patch.object(focus_owner.shutil, 'which', return_value=xdotool_path), \
                    patch.object(focus_owner, 'activate_x11_window_with_reason') as activate:
                focus_owner.EntryFocus(x11_app, make_ui(), 'Contents of fixture')
            activate.assert_not_called()

    def test_accepted_keyboard_dispatch_without_saved_bytes_never_passes(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        with patch.object(workspace, 'DesktopUI', return_value=ui), \
                patch.object(workspace, 'interactive_window', return_value={}), \
                patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                    'output_limit': False, 'stdout': b'', 'stderr': b''}), \
                patch.object(workspace, 'fixed_editor_keyboard', return_value={'normal_keyboard_replace_and_save': True}), \
                patch.object(workspace, 'observed_file', return_value={'expected_content': False, 'bytes': 57}), \
                patch.object(workspace.time, 'monotonic', side_effect=[0, 1, 31]), \
                patch.object(workspace.time, 'sleep'):
            with self.assertRaises(workspace.CaseUnavailable) as refusal:
                workspace.edit_and_find(SimpleNamespace(binding={}), Path('/owned/fixture'))
        self.assertEqual(refusal.exception.observations['keyboard_delivery'], {
            'dispatch_accepted': True, 'effect_observed': False})
        self.assertEqual(refusal.exception.observations['saved_file']['bytes'], 57)
        self.assertNotIn('Find in file', [call.args[0] for call in ui.click.call_args_list])

    def test_missing_editor_retains_bound_process_and_capture_evidence(self):
        app = MagicMock()
        app.__enter__.return_value = app
        app.observations = {'engine_identity': {'pid': 123}, 'capture_complete': True}
        app.streams.return_value = {'app-stderr': b'owned capture'}
        error = workspace.CaseUnavailable('missing')
        error.observations = {'desktop_control': {'role': 1, 'name': 'Contents of fixture', 'match_count': 0}}
        with patch.object(workspace, 'InstalledApp', return_value=app), patch.object(
                workspace, 'fixture_path', return_value=Path('/owned/fixture')), patch.object(
                workspace, 'edit_and_find', side_effect=error):
            with self.assertRaises(workspace.CaseUnavailable) as refusal:
                workspace.execute({}, 'files', 'edit-search-review', None)
        self.assertEqual(refusal.exception.observations['engine_identity'], {'pid': 123})
        self.assertEqual(refusal.exception.observations['desktop_control']['match_count'], 0)
        self.assertEqual(refusal.exception.streams, {'app-stderr': b'owned capture'})

    def test_owned_project_fixture_is_retained_inside_evidence_with_private_identity(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            path = workspace.fixture_path(root)
            self.assertTrue(path.is_relative_to(root / 'workspace-fixtures'))
            self.assertEqual(path.read_text(), workspace.BEFORE)
            self.assertEqual((root / 'workspace-fixtures').stat().st_mode & 0o777, 0o700)
            self.assertTrue(path.parent.exists())

    def test_refused_or_overflowed_cli_cannot_reach_editor_mutation(self):
        for code, output in [(1, b'refused'), (0, b'x' * ((512 << 10) + 1))]:
            ui = MagicMock()
            ui.__enter__.return_value = ui
            with patch.object(workspace, 'DesktopUI', return_value=ui), patch.object(
                    workspace, 'interactive_window', return_value={}), patch.object(
                    workspace, 'run', return_value={'exit_code': code, 'timed_out': False,
                        'output_limit': False, 'stdout': output, 'stderr': b''}):
                with self.assertRaises(workspace.CaseFailed) as refusal:
                    workspace.edit_and_find(SimpleNamespace(binding={}), Path('/owned/fixture.txt'))
            ui.fill.assert_not_called()
            self.assertEqual([call.args[0] for call in ui.click.call_args_list], ['Skip'])
            self.assertLessEqual(len(refusal.exception.streams['project-open-stdout']), 512 << 10)
            self.assertEqual(refusal.exception.observations['project_open']['exit_code'], code)

    def test_post_onboarding_shell_accepts_settings_without_open_a_folder(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        ui._x11_session_env.return_value = None
        ui.api.ROLE_PUSH_BUTTON = 11

        def click_gate(label: str):
            if label in {'Continue', 'Get started', 'Files', 'qualification-雪.txt', 'Find in file'}:
                return None
            raise workspace.CaseUnavailable(f'missing:{label}')

        def find_shell(role: int, label: str):
            if label == 'Settings':
                return MagicMock()
            raise workspace.CaseUnavailable(f'missing:{label}')

        ui.click.side_effect = click_gate
        ui.find.side_effect = find_shell
        with patch.object(workspace, 'DesktopUI', return_value=ui), \
                patch.object(workspace, 'interactive_window', return_value={}), \
                patch.object(workspace, 'run', return_value={'exit_code': 0, 'timed_out': False,
                    'output_limit': False, 'stdout': b'', 'stderr': b''}), \
                patch.object(workspace, 'fixed_editor_keyboard', return_value={'normal_keyboard_replace_and_save': True}), \
                patch.object(workspace, 'observed_file', return_value={'expected_content': True, 'bytes': 57}):
            obs, _ = workspace.edit_and_find(SimpleNamespace(binding={}), Path('/owned/qualification-雪.txt'))
        self.assertEqual(obs['normal_onboarding_actions'], ['Continue', 'Get started'])
        self.assertEqual(obs['normal_post_onboarding_shell'], 'Settings')

        ui_empty = MagicMock()
        ui_empty.api.ROLE_PUSH_BUTTON = 11
        ui_empty.find.side_effect = workspace.CaseUnavailable('no-shell')
        with self.assertRaises(workspace.CaseUnavailable):
            workspace.wait_for_post_onboarding_shell(ui_empty)
