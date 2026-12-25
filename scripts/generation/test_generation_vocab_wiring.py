"""Tests that generation scripts read declared model tiers and fail closed on unknown backends."""

from __future__ import annotations

import pathlib
import sys
import unittest

THIS_DIR = pathlib.Path(__file__).resolve().parent
if str(THIS_DIR) not in sys.path:
    sys.path.insert(0, str(THIS_DIR))

import provenance
import publish_bundle
import stage


class GenerationVocabWiringTests(unittest.TestCase):
    def test_declared_tiers_and_unknown_backend_refusal(self) -> None:
        self.assertEqual(stage.LOCAL_MODEL_TIERS, ("e4b", "12b", "26b"))
        self.assertIn("gemma4-e4b-paintedwolf", publish_bundle.MODELS)
        with self.assertRaises(ValueError):
            provenance.source_identity("reference-unknown-backend")


if __name__ == "__main__":
    unittest.main()
