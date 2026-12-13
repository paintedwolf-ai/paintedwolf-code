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
            children: dict[str, list[dict[str, object]]] = {}
            calls = {
                ("s1", "c1"): {
                    "id": "op1",
                    "message_id": "m1",
                    "tool": "read",
                    "args_sha256": receipts.args_digest({}),
                    "effect_state": "mystery_state",
                }
            }

            def earlier(self, op):
                return []

        with self.assertRaises(ValueError):
            receipts.call_facts(
                _Bundle(),
                {"session_id": "s1", "message_id": "m1"},
                {"id": "c1", "name": "read", "arguments": {}},
                {"read"},
            )


if __name__ == "__main__":
    unittest.main()
