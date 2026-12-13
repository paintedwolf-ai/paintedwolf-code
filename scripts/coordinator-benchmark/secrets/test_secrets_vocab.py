"""Tests for secrets oracle declared vocabulary and fail-closed grading."""

from __future__ import annotations

import pathlib
import sys
from types import SimpleNamespace
import unittest

SECRETS_DIR = pathlib.Path(__file__).resolve().parent
if str(SECRETS_DIR) not in sys.path:
    sys.path.insert(0, str(SECRETS_DIR))

import backup_restore
import checker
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


if __name__ == "__main__":
    unittest.main()
