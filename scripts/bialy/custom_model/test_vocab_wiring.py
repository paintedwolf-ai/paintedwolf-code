"""Tests for custom_model declared source classes and fail-closed effect_state."""

from __future__ import annotations

import pathlib
import sys
import unittest

THIS_DIR = pathlib.Path(__file__).resolve().parent
if str(THIS_DIR) not in sys.path:
    sys.path.insert(0, str(THIS_DIR))

import admission
import receipts


class CustomModelVocabTests(unittest.TestCase):
    def test_derived_sources_explicit_set(self) -> None:
        self.assertTrue(admission.DERIVED_SOURCES <= admission.ALLOWED_SOURCES)
        self.assertIn("factory_capture", admission.DERIVED_SOURCES)

    def test_undeclared_effect_state_raises(self) -> None:
        class _Bundle:
            children = {}

            def earlier(self, op):
                return []

            def match(self, call, msg):
                return {
                    "id": "op1",
                    "tool": "read",
                    "args_sha256": "abc",
                    "invoked": True,
                    "settlement": "settled",
                    "semantic_outcome": "ok",
                    "effect_state": "mystery_state",
                    "started_at": "2026-01-01T00:00:00Z",
                }

        with self.assertRaises(ValueError):
            receipts.tool_facts(
                {"id": "c1", "name": "read", "arguments": "{}"},
                {"id": "m1"},
                _Bundle(),
                {"read"},
            )


if __name__ == "__main__":
    unittest.main()
