"""Unit tests for scripts/vocab_catalog.py declared-source loaders."""

from __future__ import annotations

import pathlib
import sqlite3
import sys
import unittest

SCRIPTS_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vocab_catalog as vc


class VocabCatalogTests(unittest.TestCase):
    def test_wire_enums_load_and_validate(self) -> None:
        worker_statuses = vc.load_wire_enum("WorkerStatus")
        self.assertIn("canceled", worker_statuses)
        self.assertNotIn("cancelled", worker_statuses)
        self.assertEqual(vc.worker_terminal_statuses(), frozenset({"complete", "failed", "canceled"}))
        self.assertEqual(vc.worker_canceled_status(), "canceled")

        with self.assertRaises(ValueError):
            vc.require_declared_members("WorkerStatus", ("cancelled",))
        with self.assertRaises(FileNotFoundError):
            vc.load_wire_enum("NoSuchWireEnumForTest")

    def test_session_and_checkpoint_statuses(self) -> None:
        self.assertEqual(vc.session_settled_statuses(), frozenset({"idle", "error"}))
        self.assertEqual(vc.session_active_statuses(), frozenset({"preparing", "busy"}))
        self.assertEqual(vc.checkpoint_pending_statuses(), frozenset({"pending"}))
        self.assertIn("approved", vc.checkpoint_terminal_statuses())
        self.assertNotIn("pending", vc.checkpoint_terminal_statuses())

    def test_guidance_registry_and_workflow_vocab(self) -> None:
        codes = vc.load_guidance_hint_codes()
        self.assertIn("COMMAND_NOT_ARGV", codes)
        mid_turn = vc.guidance_codes_by_emit("guard:mid_turn_note")
        self.assertIn("MID_TURN_NOTE_UNGROUNDED", mid_turn)
        self.assertEqual(vc.guidance_emit_family("COMMAND_NOT_ARGV"), "guard:command_surface")
        self.assertEqual(vc.guidance_emit_family("UNDECLARED_CODE_XYZ"), "other")
        self.assertTrue(vc.guidance_codes_with_prefix("WATCH_"))
        with self.assertRaises(ValueError):
            vc.guidance_codes_with_prefix("NO_SUCH_PREFIX_XYZ_")
        with self.assertRaises(ValueError):
            vc.guidance_codes_by_emit("guard:no_such_emit_xyz")
        self.assertTrue(vc.load_workflow_vocabulary())

    def test_providers_decisions_and_tiers(self) -> None:
        all_kinds = vc.all_provider_kinds()
        local_kinds = vc.local_provider_kinds()
        cloud_kinds = vc.cloud_provider_kinds()
        self.assertIn("ollama", local_kinds)
        self.assertIn("openai", cloud_kinds)
        self.assertIn("vertex", cloud_kinds)
        self.assertFalse(local_kinds & cloud_kinds)
        self.assertEqual(local_kinds | cloud_kinds, all_kinds)

        self.assertIn("turn-load", vc.decision_head_names())
        self.assertIn("answer_only", vc.decision_kind_names())
        self.assertEqual(vc.nativegen_tier_short_names(), ("e4b", "12b", "26b"))
        self.assertIn("gemma4-e4b-paintedwolf", vc.nativegen_tier_ids())
        self.assertIn("provider_rate_limited", vc.provider_transient_error_codes())

    def test_require_sqlite_columns_raises_on_missing(self) -> None:
        conn = sqlite3.connect(":memory:")
        self.addCleanup(conn.close)
        conn.execute("CREATE TABLE sample (id TEXT, status TEXT)")
        present = vc.require_sqlite_columns(conn, "sample", ("id", "status"))
        self.assertEqual(present, frozenset({"id", "status"}))
        with self.assertRaises(RuntimeError):
            vc.require_sqlite_columns(conn, "sample", ("id", "missing_col"))


if __name__ == "__main__":
    unittest.main()
