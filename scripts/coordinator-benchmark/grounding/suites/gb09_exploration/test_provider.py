"""A live campaign routes every effective model pool through the admitting transport."""
import unittest

from grounding.suites.gb09_exploration.provider import configure_fireworks
from grounding.suites.gb09_exploration.spend import MODEL, PROVIDER_ID


class FakeClient:
    def __init__(self, *, wrong_lite=False):
        self.provider = None
        self.policy = None
        self.wrong_lite = wrong_lite

    def request(self, path, body=None, method=None):
        if path == "/v1/providers" and body:
            self.provider = body
        if path == "/v1/providers" and not body:
            return {"providers": [self.provider]}
        if path == "/v1/settings/model-policy":
            self.policy = body
        if path == "/v1/settings/model-policy?effective=true":
            if self.wrong_lite:
                return {**self.policy, "lite": {"provider_id": "unadmitted-provider", "model": "other"}}
            return self.policy
        return {}


class ProviderTests(unittest.TestCase):
    def test_all_effective_pools_are_explicitly_pinned(self):
        client = FakeClient()
        configure_fireworks(client, "http://127.0.0.1:56789/inference/v1", "offline-fixture")
        ref = {"provider_id": PROVIDER_ID, "model": MODEL}
        self.assertEqual(client.policy["lite"], ref)
        self.assertEqual(client.policy["coordinator"], ref)
        self.assertEqual(client.policy["agent_pool"]["models"], [ref])
        self.assertEqual(client.provider["kind"], "fireworks")

    def test_a_misdirected_utility_pool_or_external_base_fails_closed(self):
        with self.assertRaisesRegex(RuntimeError, "effective model pool"):
            configure_fireworks(
                FakeClient(wrong_lite=True), "http://127.0.0.1:56789/inference/v1", "offline-fixture",
            )
        with self.assertRaisesRegex(ValueError, "loopback"):
            configure_fireworks(FakeClient(), "https://api.fireworks.ai/inference/v1", "offline-fixture")
