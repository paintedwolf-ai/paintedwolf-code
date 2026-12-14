"""Unit tests for scripts/vocab_catalog.py declared-source loaders."""

from __future__ import annotations

import json
import pathlib
import sqlite3
import sys
import tempfile
import unittest

BENCH_DIR = pathlib.Path(__file__).resolve().parent
if str(BENCH_DIR) not in sys.path:
    sys.path.insert(0, str(BENCH_DIR))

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
        self.assertEqual(vc.decision_preload_head_name(), "turn-load")
        self.assertEqual(vc.decision_required_head_names(), ("turn-load", "unit-rank", "code-rank"))
        self.assertEqual(vc.decision_optional_head_names(), ("web-rank",))
        self.assertIn("answer_only", vc.decision_kind_names())
        self.assertEqual(vc.decision_veto_kind_name(), "answer_only")
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with self.assertRaises(FileNotFoundError):
                vc.decision_kind_names(decisions_path=root / "missing.yaml")
            empty_yaml = root / "empty.yaml"
            empty_yaml.write_text("version: 3\nturn: {}\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                vc.decision_kind_names(decisions_path=empty_yaml)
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

    def test_group_changes_in_generated_json_drive_oracle_classification_without_python_edits(self) -> None:
        base = json.loads(vc.wire_vocabularies_path().read_text(encoding="utf-8"))
        # Mutate the generated JSON artifact: add a new terminal WorkerStatus, move a SessionStatus,
        # add a new transient ApiErrorCode, and add a new SourceChangeOp write member.
        mutated = json.loads(json.dumps(base))
        mutated["vocabularies"]["WorkerStatus"]["values"].append("timed_out")
        mutated["vocabularies"]["WorkerStatus"]["groups"]["terminal"].append("timed_out")
        mutated["vocabularies"]["SessionStatus"]["values"].append("draining")
        mutated["vocabularies"]["SessionStatus"]["groups"]["working"].append("draining")
        mutated["vocabularies"]["SessionStatus"]["groups"]["settled"] = ["idle"]
        mutated["vocabularies"]["ApiErrorCode"]["values"].append("provider_quota_burst")
        mutated["vocabularies"]["ApiErrorCode"]["groups"]["provider_transient"].append("provider_quota_burst")
        mutated["vocabularies"]["SourceChangeOp"]["values"].append("chmod")
        mutated["vocabularies"]["SourceChangeOp"]["groups"]["write"].append("chmod")

        with tempfile.TemporaryDirectory() as tmp:
            catalog = pathlib.Path(tmp) / "wire_vocabularies.generated.json"
            catalog.write_text(json.dumps(mutated), encoding="utf-8")

            self.assertIn("timed_out", vc.worker_terminal_statuses(catalog_path=catalog))
            self.assertIn("draining", vc.session_active_statuses(catalog_path=catalog))
            self.assertEqual(vc.session_settled_statuses(catalog_path=catalog), frozenset({"idle"}))
            self.assertIn("provider_quota_burst", vc.provider_transient_error_codes(catalog_path=catalog))
            self.assertIn("chmod", vc.source_write_change_ops(catalog_path=catalog))

            # Undeclared group or group referencing an undeclared value fails closed.
            with self.assertRaises(ValueError):
                vc.load_wire_enum_group("WorkerStatus", "no_such_group", catalog_path=catalog)

            broken = json.loads(json.dumps(base))
            broken["vocabularies"]["WorkerStatus"]["groups"]["terminal"].append("ghost_status")
            broken_path = pathlib.Path(tmp) / "broken.json"
            broken_path.write_text(json.dumps(broken), encoding="utf-8")
            with self.assertRaises(ValueError):
                vc.worker_terminal_statuses(catalog_path=broken_path)


if __name__ == "__main__":
    unittest.main()
