"""Native provider setup observes asynchronous Settings fold transitions."""
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import ui_adapter as adapter


class ProviderSettingsTransitionTests(unittest.TestCase):
    def navigation(self, inventories, expanded):
        ui = object.__new__(adapter.DesktopUI)
        ui.app = SimpleNamespace(process=SimpleNamespace(poll=lambda:None))
        ui.api = SimpleNamespace(STATE_EXPANDED=1)
        clicks, nodes = [], {}
        for name in ('Settings', 'AI providers', 'Add AI provider'):
            node = MagicMock()
            node.name = name
            node.getState.return_value.contains.return_value = expanded and name == 'Settings'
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
