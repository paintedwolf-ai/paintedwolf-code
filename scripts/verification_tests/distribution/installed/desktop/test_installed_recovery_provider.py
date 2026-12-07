"""A recovery fixture archives only public provider metadata before later credential entry."""
import json
from pathlib import Path
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import recovery_provider as fixture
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
        self.assertEqual(fixture.unique_control(ui, 3, lambda name: name == "same"), "same")
        ui.descendants.return_value = [node,node]
        with self.assertRaises(CaseFailed):
            fixture.unique_control(ui, 3, lambda name: name == "same")

    def test_existing_provider_is_given_a_key_before_the_authenticated_turn(self):
        ui = MagicMock()
        ui.__enter__.return_value = ui
        def choose(adapter, role, matcher):
            for name in ("fixture 127.0.0.1 Needs API key","API key No key saved Paste your API key…"):
                if matcher(name):
                    return name
            self.fail("expected a provider-specific control")
        app = SimpleNamespace(observations={"engine_identity":{"pid":23}})
        with patch.object(fixture, "DesktopUI", return_value=ui), patch.object(fixture, "dismiss_first_run_gate"), \
                patch.object(fixture, "open_ai_providers_settings"), patch.object(fixture, "unique_control", side_effect=choose), \
                patch.object(fixture, "credential_turn", return_value={"tool_call_id":"new-call"}):
            result = fixture.save_and_use(app, object(), ("fixture","recovery-id"))
        self.assertEqual(result["turn"]["tool_call_id"],"new-call")
        self.assertEqual(result["provider_id"], "recovery-id")
        self.assertEqual(ui.click.call_args_list[-1].args, ("Save key",))
        self.assertEqual(ui.fill.call_count,1)
