"""Native provider setup observes asynchronous Settings fold transitions."""
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import ui_adapter as adapter


class ProviderSettingsTransitionTests(unittest.TestCase):
    def navigation(self, inventories, expanded):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(STATE_EXPANDED=1, STATE_DEFUNCT=2, ROLE_DIALOG=16, ROLE_PUSH_BUTTON=43)
        ui.find = MagicMock(side_effect=adapter.CaseUnavailable('normal-native-control-is-missing-or-ambiguous'))
        clicks, nodes = [], {}
        for name in ('Settings', 'AI providers', 'Add AI provider'):
            node = MagicMock()
            node.name = name
            node.getState.return_value.contains.side_effect = lambda state, name=name: (
                state == 1 and expanded and name == 'Settings')
            node.parent = None
            nodes[name] = node
        screens = [({name:nodes[name] for name in batch}, {}) for batch in inventories]
        def click(node):
            clicks.append(node.name)
            return True
        with patch.object(adapter, '_visible_controls', side_effect=screens), \
                patch.object(adapter, '_activate_control', side_effect=click), patch.object(adapter.time, 'sleep'):
            nav = adapter.open_ai_providers_settings(ui)
        self.assertEqual(nav, clicks)
        return clicks

    def test_detail_back_is_distinct_from_the_fold_and_accepted_only_once(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(ROLE_PUSH_BUTTON=43)
        link, back, rename, add = (MagicMock() for _ in range(4))
        section = {'AI providers': link}
        stale = {**section, 'Rename display name': rename}
        detail = {'AI providers': back, 'Rename display name': rename}
        screens = [(row, {}) for row in (section, stale, detail, detail, {'Add AI provider': add})]
        actions = []
        with patch.object(adapter, '_visible_controls', side_effect=screens), \
                patch.object(adapter, '_activate_control', side_effect=lambda n: actions.append(n) or True), \
                patch.object(adapter.time, 'sleep'):
            adapter.open_ai_providers_settings(ui)
        self.assertEqual(actions, [link, back])

    def test_partial_or_ambiguous_provider_views_offer_no_actions(self):
        ui = MagicMock()
        ui.api.ROLE_PUSH_BUTTON = 43
        ui.visible.return_value = True
        def button(name):
            node = MagicMock()
            node.name = name
            node.getRole.return_value = 43
            return node
        back, rename = button('AI providers'), button('Rename display name')
        def partial():
            yield back
            raise adapter.CaseUnavailable('incomplete')
        add = button('Add AI provider')
        for scans in ((partial(),), ([back, back, rename],), ([back], [rename]),
                      ([back, rename], [add]), ([back, rename, add],)):
            ui.windows.return_value = [({}, object()) for _ in scans]
            ui.descendants.side_effect = scans
            self.assertEqual(adapter._visible_controls(ui, 1, provider_route=True), ({}, {}))
        ui.windows.return_value = [({}, object())]
        ui.descendants.side_effect = [[back, rename]]
        self.assertEqual(adapter._visible_controls(ui, 1, provider_route=True)[0],
                         {'AI providers':back, 'Rename display name':rename})

    def detail_scan(self, *, back_beside_rename=True):
        """Settings window whose fold keeps its section link while a provider detail is open."""
        def node(name, parent):
            return SimpleNamespace(name=name, parent=parent, path=f'/{name}/{id(parent)}', app='den',
                                   getRole=lambda: 43)
        window = node('window', None)
        fold, panel = node('fold', window), node('panel', window)
        link = node('AI providers', fold)
        chrome = node('chrome', panel)
        back = node('AI providers', chrome if back_beside_rename else window)
        rename = node('Rename display name', node('detail', panel))
        ui = MagicMock()
        ui.api.ROLE_PUSH_BUTTON = 43
        ui.visible.return_value = True
        ui._same_accessible = adapter.DesktopUI._same_accessible
        ui.app = SimpleNamespace(observations={})
        ui.windows.return_value = [({}, window)]
        return ui, link, back, rename

    def test_detail_back_beside_the_rename_control_is_resolved_whatever_the_scan_order(self):
        for order in ((0, 1, 2), (1, 0, 2), (2, 1, 0)):
            ui, link, back, rename = self.detail_scan()
            ui.descendants.side_effect = [[(link, back, rename)[i] for i in order]]
            buttons, _ = adapter._visible_controls(ui, 1, provider_route=True)
            self.assertIs(buttons['AI providers'], back)
            self.assertIs(buttons['Rename display name'], rename)
            self.assertNotIn('provider_route_refusals', ui.app.observations)

    def test_two_back_candidates_equally_distant_from_rename_are_refused_and_recorded(self):
        ui, link, back, rename = self.detail_scan(back_beside_rename=False)
        link.parent = back.parent
        ui.descendants.side_effect = [[link, back, rename]]
        self.assertEqual(adapter._visible_controls(ui, 1, provider_route=True), ({}, {}))
        self.assertEqual(ui.app.observations['provider_route_refusals'], ['ambiguous-provider-detail-back'])

    def test_a_restored_provider_detail_is_closed_through_its_back_control_once(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(ROLE_PUSH_BUTTON=43)
        back, rename, link, add = (MagicMock() for _ in range(4))
        detail = {'AI providers': back, 'Rename display name': rename}
        screens = [(row, {}) for row in (detail, detail, {'AI providers': link, 'Add AI provider': add})]
        actions = []
        with patch.object(adapter, '_visible_controls', side_effect=screens), \
                patch.object(adapter, '_activate_control', side_effect=lambda n: actions.append(n) or True), \
                patch.object(adapter.time, 'sleep'):
            self.assertEqual(adapter.open_ai_providers_settings(ui), ['AI providers'])
        self.assertEqual(actions, [back])

    def test_incomplete_navigation_cannot_fall_through_to_an_unrelated_add_button(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=MagicMock(), observations={})
        ui.app.process.poll.side_effect = [None, 1]
        ui.api = SimpleNamespace()
        ui.click = MagicMock()
        with patch.object(adapter, 'dismiss_first_run_gate', return_value=[]), \
                patch.object(adapter, '_visible_controls', side_effect=[({}, {}), ({'Add AI provider': 1}, {})]), \
                patch.object(adapter.time, 'sleep'):
            with self.assertRaises(adapter.CaseUnavailable):
                adapter._open_provider_form(ui)
        ui.click.assert_not_called()

    def test_an_expanded_fold_is_not_closed_while_the_section_is_rendering(self):
        screens = [['Settings'], ['Settings'], ['Settings', 'AI providers'], ['Add AI provider']]
        self.assertEqual(self.navigation(screens, expanded=True), ['AI providers'])

    def test_each_accepted_transition_waits_for_the_next_view(self):
        screens = [['Settings'], ['Settings'], ['Settings', 'AI providers'],
                   ['Settings', 'AI providers'], ['Settings'], ['Add AI provider']]
        self.assertEqual(self.navigation(screens, expanded=False), ['Settings', 'AI providers'])


    def test_a_replaced_collapsed_settings_control_is_reopened(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(STATE_EXPANDED=1, STATE_DEFUNCT=2, ROLE_DIALOG=16)
        def node(name, *states):
            item = MagicMock()
            item.name, item.parent = name, None
            item.getRole.return_value = 43
            item.getState.return_value.contains.side_effect = lambda state: state in states
            return item
        first, replacement = node('Settings'), node('Settings')
        providers, add = node('AI providers'), node('Add AI provider')
        clicks = []
        def click(item):
            clicks.append(item)
            if item is first:
                first.getState.return_value.contains.side_effect = lambda state: state == 2
            return True
        screens = [({'Settings': first}, {}), ({'Settings': replacement}, {}),
                   ({'Settings': replacement, 'AI providers': providers}, {}), ({'Add AI provider': add}, {})]
        with patch.object(adapter, '_visible_controls', side_effect=screens), \
                patch.object(adapter, '_activate_control', side_effect=click), patch.object(adapter.time, 'sleep'):
            nav = adapter.open_ai_providers_settings(ui)
        self.assertEqual(nav, ['Settings', 'Settings', 'AI providers'])
        self.assertEqual(clicks, [first, replacement, providers])
        route = ui.app.observations['provider_route_states']
        self.assertEqual([(row['previous_defunct'], row['same_accessible']) for row in route],
                         [(False, False), (True, False), (False, True)])


    def test_an_expanded_fold_link_that_never_reports_showing_is_activated(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(STATE_EXPANDED=1, STATE_DEFUNCT=2, ROLE_DIALOG=16, ROLE_PUSH_BUTTON=43)
        def node(name, expanded=False):
            item = MagicMock()
            item.name, item.parent = name, None
            item.getRole.return_value = 43
            item.getState.return_value.contains.side_effect = lambda state: state == 1 and expanded
            return item
        settings, providers, add = node('Settings', expanded=True), node('AI providers'), node('Add AI provider')
        ui.find = MagicMock(return_value=providers)
        clicks = []
        screens = [({'Settings': settings, 'Close settings': node('Close settings')}, {}), ({'Add AI provider': add}, {})]
        with patch.object(adapter, '_visible_controls', side_effect=screens), \
                patch.object(adapter, '_activate_control', side_effect=lambda item: clicks.append(item) or True), \
                patch.object(adapter.time, 'sleep'):
            nav = adapter.open_ai_providers_settings(ui)
        self.assertEqual(nav, ['AI providers'])
        self.assertEqual(clicks, [providers])
        ui.find.assert_called_once_with(43, 'AI providers', require_showing=False)
        self.assertTrue(ui.app.observations['provider_route_states'][0]['section_in_fold'])

    def test_an_unavailable_fold_link_is_not_clicked(self):
        ui = SimpleNamespace(api=SimpleNamespace(ROLE_PUSH_BUTTON=43),
                             find=MagicMock(side_effect=adapter.CaseUnavailable('normal-native-control-is-missing-or-ambiguous')))
        self.assertIsNone(adapter._settings_section_control(ui, 'AI providers'))


class ProviderEntryTests(unittest.TestCase):
    def test_exact_aliases_share_one_owned_dialog_lookup(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.api = SimpleNamespace(ROLE_ENTRY=79)
        labels = ('Name (optional)', 'Name (optional) e.g. GPU box, Work account')
        ui.find = MagicMock(return_value=SimpleNamespace(name=labels[1]))
        ui.fill = MagicMock()
        result = adapter._fill_first(ui, labels, 'Fixture', require_showing=False,
                                     dialog_name='Add an AI provider', prefer_keyboard=True)
        self.assertEqual(result,labels[1])
        ui.find.assert_called_once_with(79,labels,require_showing=False,dialog_name='Add an AI provider')
        ui.fill.assert_called_once_with(79,labels[1],'Fixture',require_showing=False,
                                        dialog_name='Add an AI provider',prefer_keyboard=True)

    def test_only_an_observed_empty_entry_avoids_selection_and_backspace(self):
        from linux_release.installed_cases import desktop_ui
        ui = object.__new__(desktop_ui.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(pid=123))
        ui.api = SimpleNamespace(STATE_FOCUSED=6, ROLE_ENTRY=79)
        ui._x11_session_env = lambda: {'DISPLAY':':1'}
        ui._activate_x11_window_with_reason = MagicMock(return_value=('27',None))
        ui._x11_window_is_owned_active = MagicMock(return_value=True)
        ui._wait_for_entry_focus = MagicMock(return_value=True)
        ui._entry_has_focus = MagicMock(return_value=True)
        node = MagicMock()
        with patch.object(desktop_ui.shutil,'which',return_value='xdotool'), \
                patch.object(desktop_ui.subprocess,'run',return_value=SimpleNamespace(returncode=0)) as run:
            for length, expected in ((0,['type']),(2,['key','key','type']),(None,['key','key','type'])):
                node.queryText.return_value.characterCount = length
                run.reset_mock()
                result = ui._fill_via_keyboard_fallback(node,'Fixture',role=79,name='Name',
                    identity={'pid':123},require_showing=True,dialog_name='Add an AI provider')
                self.assertIsNone(result)
                self.assertEqual([call.args[0][1] for call in run.call_args_list],expected)
