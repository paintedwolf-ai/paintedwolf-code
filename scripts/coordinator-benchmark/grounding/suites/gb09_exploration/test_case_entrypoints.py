from io import BytesIO
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from . import managed_case, orchestration
from .fixtures import SCENARIOS
from .spend import SpendLedger
from .synthetic import FIXTURE_KEY, SyntheticFireworks


class CaseEntrypointTests(unittest.TestCase):
    def setUp(self):
        temporary = TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.scenario = next(row for row in SCENARIOS if row.selector == "answer-after-compaction")
        self.identity = {
            "scenario": self.scenario,
            "engine_bin": self.root / "engine",
            "product_root": self.root / "product",
            "expected_sha256": "fixture-engine",
            "expected_commit": "fixture-commit",
        }

    def test_managed_forward_uses_staged_identity_and_consumes_loopback_key(self):
        variables = {
            "GND_D171_RUN_ID": "fixture-run",
            "GND_D171_ADMISSION": "fixture-admission",
            "GND_D171_LOOPBACK_KEY": FIXTURE_KEY,
            "GND_D171_SCENARIO": self.scenario.selector,
            "GND_D171_FIXTURE_CONTEXT_LENGTH": "32000",
            "GND_D171_ENGINE_SHA256": "fixture-engine",
            "GND_D171_PRODUCT_COMMIT": "fixture-commit",
            "GND_D171_PROVIDER_BASE": "http://127.0.0.1:41231/inference/v1",
        }
        report = {
            "provider_boundary_verified": True,
            "effective_pools": dict.fromkeys(("coordinator", "lite", "agent_pool"), {}),
            "turns": [{"execution": {"submission_status": "complete"}}],
            "sessions": {"root": {"friction": {"complete": True}}},
            "compaction": {"passed": True},
        }

        def forward(**kwargs):
            self.assertNotIn("GND_D171_LOOPBACK_KEY", os.environ)
            self.assertEqual(kwargs["scenario"], self.scenario)
            self.assertEqual(kwargs["engine_bin"], shared / "evidence/fixture-run/bin/lycaon-dev")
            self.assertEqual(kwargs["product_root"], shared / "worktrees/verify-fixture-run-main")
            self.assertEqual(kwargs["output"], shared / "evidence/fixture-run/fixture-admission")
            self.assertEqual(kwargs["disposable_key"], FIXTURE_KEY)
            self.assertEqual(kwargs["fixture_context_length"], 32000)
            return report

        shared = self.root / ".local/share/paintedwolf-grounding-bug-bash"
        with (
            patch.dict(os.environ, variables),
            patch.object(managed_case.Path, "home", return_value=self.root),
            patch.object(managed_case, "run_forwarded_case", side_effect=forward),
        ):
            managed_case.ManagedCase().test_forwarded_case()
            os.environ["GND_D171_LOOPBACK_KEY"] = FIXTURE_KEY
            report["compaction"]["passed"] = False
            with self.assertRaises(AssertionError):
                managed_case.ManagedCase().test_forwarded_case()

    def test_forwarded_case_authenticates_projection_and_preserves_partial_host_receipt(self):
        out = self.root / "forwarded"

        def run_engine(**kwargs):
            self.assertTrue(kwargs["retain_delivery_witness"])
            self.assertTrue(kwargs["workspace"].is_dir())
            self.assertEqual(kwargs["capture"](), {"request": ["tool-call"]})
            kwargs["result"]["session_id"] = "root"
            raise RuntimeError("fixture engine stopped")

        opener = SimpleNamespace(open=lambda request, timeout: self.projection_response(request, timeout))
        with (
            patch.object(orchestration.subprocess, "check_output", return_value="fixture-commit\n"),
            patch.object(orchestration, "ExplorationSidecar"),
            patch.object(orchestration, "build_opener", return_value=opener),
            patch.object(orchestration, "_run_engine_case", side_effect=run_engine),
        ):
            with self.assertRaisesRegex(RuntimeError, "fixture engine stopped"):
                orchestration.run_forwarded_case(
                    **self.identity, output=out, provider_base="http://127.0.0.1:41231/inference/v1",
                    disposable_key=FIXTURE_KEY, admission_id="fixture-admission",
                )
        receipt = json.loads((out / "host-receipt.json").read_text())
        self.assertEqual(receipt["admission_id"], "fixture-admission")
        self.assertEqual(receipt["session_id"], "root")
        self.assertNotIn(FIXTURE_KEY, json.dumps(receipt))

    def projection_response(self, request, timeout):
        self.assertTrue(request.full_url.endswith(orchestration.PROJECTION_PATH))
        self.assertEqual(request.get_header("Authorization"), f"Bearer {FIXTURE_KEY}")
        self.assertEqual(timeout, 10)
        return BytesIO(b'{"request":["tool-call"]}')

    def test_counted_chat_checks_identity_then_retains_admission_on_engine_failure(self):
        out = self.root / "chat"
        ledger = SpendLedger(self.root / "spend.db")
        upstream = SyntheticFireworks()
        sidecar = SimpleNamespace(provenance=SimpleNamespace(platform="macos"))

        with patch.object(orchestration.subprocess, "check_output", return_value="wrong-commit\n"):
            with self.assertRaisesRegex(ValueError, "differs from the requested exploration baseline"):
                orchestration.run_chat(**self.identity, output=out, ledger=ledger, key=FIXTURE_KEY, upstream=upstream)
        self.assertFalse(out.exists())

        def run_engine(**kwargs):
            self.assertIs(kwargs["sidecar"], sidecar)
            self.assertEqual(kwargs["timeout"], 42)
            self.assertEqual(kwargs["capture"](), {})
            kwargs["result"]["provider_boundary_verified"] = True
            raise RuntimeError("fixture engine stopped")

        with (
            patch.object(orchestration.subprocess, "check_output", return_value="fixture-commit\n"),
            patch.object(orchestration, "ExplorationSidecar", return_value=sidecar),
            patch.object(orchestration, "_run_engine_case", side_effect=run_engine),
        ):
            with self.assertRaisesRegex(RuntimeError, "fixture engine stopped"):
                orchestration.run_chat(
                    **self.identity, output=out, ledger=ledger, key=FIXTURE_KEY, upstream=upstream, timeout=42,
                )
        receipt = json.loads((out / "receipt.json").read_text())
        self.assertEqual(receipt["selector"], self.scenario.selector)
        self.assertEqual(receipt["calls"], [])
        self.assertEqual(receipt["spend"], json.loads(json.dumps(ledger.summary())))
        self.assertIs(receipt["provider_boundary_verified"], True)
        self.assertNotIn(FIXTURE_KEY, json.dumps(receipt))
