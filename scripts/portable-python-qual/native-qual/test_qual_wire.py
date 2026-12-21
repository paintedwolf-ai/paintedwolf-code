"""Unit tests for qual_wire.py typed API error and tool result helpers."""

from __future__ import annotations

import json
import pathlib
import sys
import unittest

THIS_DIR = pathlib.Path(__file__).resolve().parent
if str(THIS_DIR) not in sys.path:
    sys.path.insert(0, str(THIS_DIR))

import qual_wire


class QualWireTests(unittest.TestCase):
    def test_api_request_error_parses_typed_code(self) -> None:
        err = qual_wire.ApiRequestError("POST", "/v1/sessions/1/prompts", 409, json.dumps({"code": "session_preparing"}))
        self.assertEqual(err.error_code, qual_wire.SESSION_PREPARING_CODE)
        nested = qual_wire.ApiRequestError(
            "POST", "/v1/sessions/1/prompts", 409, json.dumps({"error": {"code": "session_preparing"}})
        )
        self.assertEqual(nested.error_code, qual_wire.SESSION_PREPARING_CODE)
        plain = qual_wire.ApiRequestError("POST", "/v1/sessions/1/prompts", 500, "not json")
        self.assertEqual(plain.error_code, "")

    def test_parse_python_tool_result(self) -> None:
        payload = {"execution_id": "e1", "backend": "native-aot", "clean_completion": True}
        self.assertEqual(qual_wire.parse_python_tool_result(json.dumps(payload)), payload)
        tagged = "[python#1]\n" + json.dumps(payload)
        self.assertEqual(qual_wire.parse_python_tool_result(tagged), payload)
        prose_wrapped = "header line\n" + json.dumps(payload) + "\ntrailer"
        with self.assertRaises(ValueError):
            qual_wire.parse_python_tool_result(prose_wrapped)
        with self.assertRaises(ValueError):
            qual_wire.parse_python_tool_result("")
        with self.assertRaises(ValueError):
            qual_wire.parse_python_tool_result("no structured json here")
        with self.assertRaises(ValueError):
            qual_wire.parse_python_tool_result(json.dumps(["not", "an", "object"]))

    def test_declared_status_sets(self) -> None:
        self.assertEqual(qual_wire.CHECKPOINT_PENDING_STATUSES, frozenset({"pending"}))
        self.assertIn("idle", qual_wire.SESSION_SETTLED_STATUSES)
        self.assertIn("busy", qual_wire.SESSION_ACTIVE_STATUSES)


if __name__ == "__main__":
    unittest.main()
