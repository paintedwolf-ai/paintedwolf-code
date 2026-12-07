"""Native provider setup observes asynchronous Settings fold transitions."""
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import ui_adapter as adapter


class ProviderSettingsTransitionTests(unittest.TestCase):
    def navigation(self, inventories, expanded):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(STATE_EXPANDED=1, STATE_DEFUNCT=2, ROLE_DIALOG=16)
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


    def test_an_expanded_fold_link_is_found_beside_the_toggle_when_the_inventory_stops_early(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None), observations={})
        ui.api = SimpleNamespace(STATE_EXPANDED=1, STATE_DEFUNCT=2, ROLE_DIALOG=16, ROLE_PUSH_BUTTON=43)
        def node(name, role=43, children=(), expanded=False):
            item = MagicMock()
            item.name, item.children, item.parent = name, list(children), None
            item.getRole.return_value = role
            item.getState.return_value.contains.side_effect = lambda state: state == 1 and expanded
            for child in item.children:
                child.parent = item
            return item
        providers, add = node('AI providers'), node('Add AI provider')
        settings = node('Settings', expanded=True)
        row = node('dock row', 0, [settings])
        node('dock', 0, [node('fold', 0, [node('General'), providers]), row])
        ui.descendants = lambda root, deadline: [root, *(item for child in root.children for item in ui.descendants(child, deadline))]
        ui.visible = lambda item, **kwargs: True
        clicks = []
        screens = [({'Settings': settings, 'Close settings': node('Close settings')}, {}), ({'Add AI provider': add}, {})]
        with patch.object(adapter, '_visible_controls', side_effect=screens), \
                patch.object(adapter, '_activate_control', side_effect=lambda item: clicks.append(item) or True), \
                patch.object(adapter.time, 'sleep'):
            nav = adapter.open_ai_providers_settings(ui)
        self.assertEqual(nav, ['AI providers'])
        self.assertEqual(clicks, [providers])
        state = ui.app.observations['provider_route_states'][0]
        self.assertTrue(state['section_in_fold'])
        self.assertEqual([(level['level'], level['matches']) for level in state['section_search']], [(0, 0), (1, 1)])
        self.assertEqual({row['name'] for row in state['section_search'][1]['labelled']}, {'General', 'AI providers', 'Settings'})

    def test_an_ambiguous_or_absent_fold_link_is_not_clicked(self):
        ui = object.__new__(adapter.DesktopUI)
        ui.api = SimpleNamespace(ROLE_PUSH_BUTTON=43)
        ui.visible = lambda item, **kwargs: True
        def node(name, children=()):
            item = MagicMock()
            item.name, item.children, item.parent = name, list(children), None
            item.getRole.return_value = 43
            for child in item.children:
                child.parent = item
            return item
        settings = node('Settings')
        node('dock', [node('AI providers'), node('AI providers'), settings])
        ui.descendants = lambda root, deadline: [root, *(item for child in root.children for item in ui.descendants(child, deadline))]
        self.assertIsNone(adapter._settings_section_control(ui, settings, 'AI providers', 0))
        lone = node('Settings')
        node('dock', [lone])
        self.assertIsNone(adapter._settings_section_control(ui, lone, 'AI providers', 0))
        def stopped(root, deadline):
            raise adapter.CaseUnavailable('normal-native-control-observation-deadline')
        ui.descendants = stopped
        trace = []
        self.assertIsNone(adapter._settings_section_control(ui, settings, 'AI providers', 0, trace))
        self.assertEqual(trace, [{'level': 0, 'visited': 0, 'labelled': [],
                                  'stopped': 'normal-native-control-observation-deadline'}])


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
