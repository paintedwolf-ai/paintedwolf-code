"""A live campaign routes every effective model pool through the admitting transport."""
import json
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from grounding.suites.gb09_exploration.provider import configure_fireworks, read_development_key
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


    def test_development_identity_is_fed_to_age_as_one_line(self):
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            identity = root / ".credential-vault-development-identity"
            ciphertext = root / "credential-vault.age"
            identity.write_text(json.dumps({
                "format": 1, "vault_id": "fixture-vault", "identity": "AGE-SECRET-KEY-1SYNTHETIC",
            }), encoding="utf-8")
            ciphertext.write_bytes(b"synthetic ciphertext")
            identity.chmod(0o600)
            ciphertext.chmod(0o600)
            result = subprocess.CompletedProcess([], 0, stdout=json.dumps({
                "format": 1, "vault_id": "fixture-vault",
                "namespaces": {"providers": {PROVIDER_ID: "synthetic-provider-key"}},
            }).encode())
            with patch("grounding.suites.gb09_exploration.provider.subprocess.run", return_value=result) as age:
                self.assertEqual(read_development_key(root), "synthetic-provider-key")
            age.assert_called_once_with(
                ["age", "--decrypt", "--identity", "-", str(ciphertext)],
                check=False, input=b"AGE-SECRET-KEY-1SYNTHETIC\n", capture_output=True, timeout=15,
            )
