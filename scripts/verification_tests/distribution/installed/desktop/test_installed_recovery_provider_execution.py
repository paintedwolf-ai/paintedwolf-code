"""A recovery fixture archives only public provider metadata before later credential entry."""
import json
from pathlib import Path
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.recovery import provider as fixture
from linux_release.installed_cases.records import CaseFailed


class RecoveryProviderTests(unittest.TestCase):
    def test_credential_is_absent_from_the_two_archived_public_files(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path)
            providers = root / "providers.local.yaml"
            providers.write_bytes(b"providers: []\n")
            provider = SimpleNamespace(base_url="http://127.0.0.1:1234/v1")
            label, instance = fixture.seed_definition(root, provider)
            public = json.loads(providers.read_text())["providers"]
            self.assertEqual(public, [{"id":instance,"label":label,"kind":"litellm-proxy",
                                      "base_url":provider.base_url,"requires_api_key":True,
                                      "models":[{"id":fixture.MODEL}]}])
            policy = root / "model-policy.yaml"
            self.assertEqual(json.loads(policy.read_text()), {"coordinator":{"provider_id":instance,"model":fixture.MODEL}})
            self.assertEqual(set(root.iterdir()), {policy,providers})
            with self.assertRaises(CaseFailed):
                fixture.seed_definition(root, provider)

    def test_control_selection_requires_one_visible_matching_role(self):
        ui = MagicMock()
        ui.windows.return_value = [(None, object())]
        node = MagicMock()
        node.name = "same"
        node.getRole.return_value = 3
        ui.descendants.return_value = [node]
        self.assertEqual(fixture.unique_control(ui, {3}, lambda name: name == "same", "test", 0), node)
        ui.descendants.return_value = [node,node]
        with self.assertRaises(CaseFailed):
            fixture.unique_control(ui, {3}, lambda name: name == "same", "test", 0)

    def test_late_and_missing_controls(self):
        ui = MagicMock()
        with patch.object(fixture.time, "monotonic", side_effect=[0,0,11]), patch.object(fixture.time, "sleep") as pause:
            with self.assertRaisesRegex(CaseFailed, "found 0"):
                fixture.unique_control(ui, {3}, lambda name: True, "fixture")
        pause.assert_called_once()

    def test_existing_provider_is_given_a_key_before_the_authenticated_turn(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        def choose(adapter, roles, matcher, description):
            for name in ("fixture 127.0.0.1 Needs API key","API key No key saved Paste your API key…"):
                if matcher(name):
                    node = MagicMock()
                    node.name = name
                    node.queryAction.return_value.doAction.return_value = True
                    return node
            self.fail("expected a provider-specific control")
        app = SimpleNamespace(observations={"engine_identity":{"pid":23}})
        with patch.object(fixture, "DesktopUI", return_value=ui), patch.object(fixture, "dismiss_first_run_gate"), \
                patch.object(fixture, "open_ai_providers_settings"), patch.object(fixture, "unique_control", side_effect=choose), \
                patch.object(fixture, "RecoveryKeyField") as target, \
                patch.object(fixture, "credential_turn", return_value={"tool_call_id":"new-call"}):
            result = fixture.save_and_use(app, object(), ("fixture","recovery-id"))
        self.assertEqual(result["turn"]["tool_call_id"],"new-call")
        self.assertEqual(result["provider_id"], "recovery-id")
        target.assert_called_once_with(app, "recovery-id")
        target.return_value.__enter__.return_value.save_fixture_key.assert_called_once()

    def test_refused_provider_row_never_receives_a_key(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        row = MagicMock()
        row.queryAction.return_value.doAction.return_value = False
        with patch.object(fixture, "DesktopUI", return_value=ui), patch.object(fixture, "dismiss_first_run_gate"), \
                patch.object(fixture, "open_ai_providers_settings"), patch.object(fixture, "unique_control", return_value=row):
            with self.assertRaisesRegex(CaseFailed, "refused opening"):
                fixture.save_and_use(object(), object(), ("fixture","recovery-id"))
        ui.fill.assert_not_called()


class RecoveryKeyFieldTests(unittest.TestCase):
    def test_card_scope_checks_instance_and_save_key(self):
        from linux_release.installed_cases.recovery.key_field import DesktopUI, RecoveryKeyField

        app = SimpleNamespace(observations={"session": {}})
        with patch.object(DesktopUI, "__init__", return_value=None):
            ui = RecoveryKeyField(app, "recovery-selected")
        ui.api = SimpleNamespace(ROLE_ARTICLE=1, ROLE_PUSH_BUTTON=2)
        nodes = []
        for role, name in [(0,"window"),(1,"card"),(1,"wrong card"),(2,"Save key"),(0,"recovery-selected"),(0,"other")]:
            node = MagicMock()
            node.getRole.return_value = role
            node.name = name
            nodes.append(node)
        window, matched, wrong, save, public_id, other = nodes
        public_id.getAttributes.return_value = ["tag:code"]
        public_id.queryText.return_value.getText.return_value = "recovery-selected"
        window.parent = None
        matched.parent = wrong.parent = window
        save.parent = public_id.parent = matched
        other.parent = wrong
        ui._same_accessible = lambda l, r: l is r
        ui.visible = lambda node: True
        ui.descendants = lambda node, deadline: {window:[matched,wrong,other],matched:[public_id,save],wrong:[other,save]}[node]
        with patch.object(DesktopUI, "windows", return_value=[("owner",window)]):
            self.assertEqual(list(ui.windows()), [("owner",matched)])
            self.assertEqual(list(ui.windows()), [("owner",matched)])
            save.parent = wrong
            self.assertEqual(list(ui.windows()), [])
            other.parent = other
            self.assertFalse(ui.contains(window, other))

    def test_key_follows_owned_focused_node_and_refuses_failed_input(self):
        from linux_release.installed_cases.recovery.key_field import RecoveryKeyField

        ui = object.__new__(RecoveryKeyField)
        ui.api = SimpleNamespace(ROLE_PASSWORD_TEXT=4)
        ui._find_owned = MagicMock(return_value=("owner","selected-node"))
        ui.click = MagicMock()
        ui._fill_via_keyboard_fallback = MagicMock(return_value="focus-not-confirmed")
        with self.assertRaisesRegex(ValueError, "focus-not-confirmed"):
            ui.save_fixture_key("API key")
        ui.click.assert_not_called()
        ui._fill_via_keyboard_fallback.return_value = None
        ui.save_fixture_key("API key")
        ui.click.assert_called_once_with("Save key")


class RestoredDiscoveryTests(unittest.TestCase):
    def invoke(self, *, pid=23, selection="provider", discovery=True, session="new", soft_delay=False):
        from contextlib import nullcontext
        app = SimpleNamespace(observations={"engine_identity":{"pid":24}})
        provider = SimpleNamespace(lock=nullcontext(), discovery_observations=[{"model":fixture.MODEL, "fixture_credential_observed":True}])
        first = {"engine_pid":pid, "provider_id":"provider", "provider_label":"Restored",
                 "turn":{"session_id":"old","project_id":"old-project"}}
        ui = MagicMock()
        clock = [0,0,22] if soft_delay else [0,22]
        def click(label):
            self.assertEqual(label,"Refresh models")
            if discovery:
                provider.discovery_observations.append({"model":fixture.MODEL,"fixture_credential_observed":True})
        ui.click.side_effect=click
        with patch.object(fixture, "InstalledApp", return_value=nullcontext(app)), \
                patch.object(fixture, "interactive_window", return_value={"visible":True}), \
                patch.object(fixture, "default_model_policy", return_value={"provider_id":selection,"model":fixture.MODEL}), \
                patch.object(fixture, "DesktopUI", return_value=nullcontext(ui)), patch.object(fixture, "open_definition"), \
                patch.object(fixture, "credential_turn", return_value={"session_id":session,"project_id":"new-project"}), \
                patch.object(fixture.time, "monotonic", side_effect=clock), patch.object(fixture.time, "sleep"):
            progress = {}
            result = fixture.restored_credential_turn({}, provider, first, progress)
        self.assertTrue(progress["authenticated_post_restore_discovery"])
        return result

    def test_new_authenticated_discovery_and_distinct_turn(self):
        self.assertTrue(self.invoke()["authenticated_discovery"])

    def test_stale_discovery_wrong_selection_and_reused_turn_do_not_pass(self):
        for kwargs in ({"pid":24}, {"selection":"other"}, {"session":"old"}, {"discovery":False,"soft_delay":True}):
            with self.subTest(kwargs=kwargs), self.assertRaises(CaseFailed):
                self.invoke(**kwargs)
