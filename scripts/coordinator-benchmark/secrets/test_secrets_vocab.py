"""Tests for secrets oracle declared vocabulary and fail-closed grading."""

from __future__ import annotations

import base64
import json
import pathlib
import platform
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

SECRETS_DIR = pathlib.Path(__file__).resolve().parent
if str(SECRETS_DIR) not in sys.path:
    sys.path.insert(0, str(SECRETS_DIR))

import backup_restore
import checker
import driver
import journeys
import model


class SecretsVocabTests(unittest.TestCase):
    def test_jars_and_uses_derived_from_model(self) -> None:
        self.assertEqual(model.JARS, frozenset({"cookie_jar", "token_jar"}))
        self.assertEqual(set(journeys.USES), set(model.RESOLVING_SLOTS.keys()))
        self.assertIn("credential-vault.age", backup_restore.EXCLUDED_PRIVATE_FILES)
        self.assertFalse(backup_restore.excluded(["config/credential-vault.age"]))
        self.assertTrue(backup_restore.excluded(["config/store.db"]))

    def test_checker_rejects_undeclared_representation(self) -> None:
        expected = SimpleNamespace(
            recipient_counts=(1, 0),
            version=1,
            representation="mystery_repr",
        )
        observed = checker.Delivery(
            counts=(1, 0),
            version=1,
            raw_matches=(False, False),
            replacement_matches=(True, False),
            permitted_control=True,
        )
        with self.assertRaises(ValueError):
            checker.grade_delivery(expected, observed)

    def test_receipt_screening_scrubs_nested_and_encoded_canaries_from_all_artifacts(self) -> None:
        canary = "PW-SYNTHETIC-CANARY-987654321"
        b64_canary = base64.b64encode(canary.encode("utf-8")).decode("ascii")
        raw_receipt = {
            "run_id": "run-1",
            "selector": "H01/control-pass/Linux",
            "attempt": 1,
            "expected": {"representation": "redacted"},
            "actual": {"verdict": "pass", "reason": "expected_delivery"},
            "observation": {
                "nested": [
                    {"deep": f"prefix-{canary}-suffix"},
                    {f"key-{canary}": b64_canary},
                ]
            },
            "verdict": "pass",
            "reason": "expected_delivery",
        }
        safe_receipt, final_grade = driver._screen_receipt(
            raw_receipt, {canary}, checker.Grade("pass", "expected_delivery")
        )
        self.assertEqual(final_grade, checker.Grade("fail", "raw_in_receipt"))
        self.assertEqual(safe_receipt["verdict"], "fail")
        self.assertEqual(safe_receipt["reason"], "raw_in_receipt")
        self.assertTrue(safe_receipt["observation"]["raw_leak_detected"])
        self.assertGreaterEqual(safe_receipt["observation"]["redacted_count"], 3)

        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            path = driver._receipt(
                out, "H01/control-pass/Linux", 1, safe_receipt,
                forbidden=driver._forbidden_spellings({canary}),
            )
            individual = path.read_text(encoding="utf-8")
            ledger = (out / "results.jsonl").read_text(encoding="utf-8")
            for artifact in (individual, ledger):
                self.assertNotIn(canary, artifact)
                self.assertNotIn(b64_canary, artifact)
                parsed = json.loads(artifact)
                self.assertEqual(parsed["reason"], "raw_in_receipt")

    def test_driver_failure_path_scrubs_canary_from_exception_message(self) -> None:
        target = {"Darwin": "macOS", "Linux": "Linux"}[platform.system()]
        variant = sorted(driver.H01)[0]
        with tempfile.TemporaryDirectory() as tmp:
            args = SimpleNamespace(
                slot=f"H01/{variant}/{target}",
                out=pathlib.Path(tmp),
                engine=None,
                engine_manifest=None,
                engine_root=None,
                seed=7,
                attempt=1,
            )
            leaked_holder: list[str] = []

            def failing_control(_variant, tokens, _marker):
                leaked_holder.append(tokens["A"])
                raise ValueError(f"producer failed with secret {tokens['A']}")

            with patch.object(driver, "delivery_control", side_effect=failing_control):
                with self.assertRaises(ValueError) as ctx:
                    driver.run(args, "python3 driver.py")
            self.assertTrue(leaked_holder)
            self.assertNotIn(leaked_holder[0], str(ctx.exception))
            self.assertEqual(str(ctx.exception), "<redacted>")


if __name__ == "__main__":
    unittest.main()
