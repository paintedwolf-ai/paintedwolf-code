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

        self.assertEqual(
            vc.load_wire_enum_group("InvocationEffectCertainty", "uncertain"),
            frozenset({"attempted", "unknown"}),
        )
        self.assertEqual(
            vc.require_declared_members("InvocationProgressRecordState", ("committed", "rejected", "unknown")),
            frozenset({"committed", "rejected", "unknown"}),
        )
        self.assertEqual(
            vc.require_declared_members("WatchRunStatus", ("queued", "running", "completed")),
            frozenset({"queued", "running", "completed"}),
        )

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

    def test_live_policy_codes_load_guidance_and_approval_outcomes(self) -> None:
        guidance = vc.load_guidance_hint_codes()
        outcomes = vc.load_approval_outcome_codes()
        retired = vc.load_retired_policy_codes()
        live = vc.load_live_policy_codes()

        self.assertEqual(outcomes, frozenset({"approval_denied", "approval_expired", "approval_canceled"}))
        self.assertEqual(live, guidance | outcomes)
        self.assertFalse(live & retired)
        self.assertIn("SANDBOX_EXECUTION_CAPABILITY_DENIED", live)
        self.assertIn("approval_denied", live)
        self.assertIn("USE_NATIVE_TOOL", retired)
        self.assertNotIn("USE_NATIVE_TOOL", live)

    def test_require_live_policy_codes_preserves_shape_order_and_multiplicity(self) -> None:
        ordered_tuple = (
            "SANDBOX_TRY_HOST_EXECUTION",
            "SANDBOX_EXECUTION_CAPABILITY_DENIED",
            "SANDBOX_TRY_HOST_EXECUTION",
        )
        got_tuple = vc.require_live_policy_codes(ordered_tuple)
        self.assertIs(type(got_tuple), tuple)
        self.assertEqual(got_tuple, ordered_tuple)

        singleton_tuple = ("SANDBOX_TERMINAL_PATH_REFUSED",)
        got_singleton = vc.require_live_policy_codes(singleton_tuple)
        self.assertIs(type(got_singleton), tuple)
        self.assertEqual(got_singleton, singleton_tuple)

        ordered_list = ["approval_denied", "SURVEY_PATH_ESCAPE", "approval_denied"]
        got_list = vc.require_live_policy_codes(ordered_list)
        self.assertIs(type(got_list), list)
        self.assertEqual(got_list, ordered_list)

        code_set = {"SANDBOX_WRITE_ROOT_DENIED", "SURVEY_PATH_ESCAPE", "approval_denied"}
        got_set = vc.require_live_policy_codes(code_set)
        self.assertIs(type(got_set), set)
        self.assertEqual(got_set, code_set)

        code_frozenset = frozenset({"SURVEY_PATH_ESCAPE", "TOOL_ARGS_INVALID", "approval_denied"})
        got_frozenset = vc.require_live_policy_codes(code_frozenset)
        self.assertIs(type(got_frozenset), frozenset)
        self.assertEqual(got_frozenset, code_frozenset)

    def test_require_live_policy_codes_fails_closed_on_missing_retired_and_invalid(self) -> None:
        with self.assertRaisesRegex(ValueError, "undeclared policy code"):
            vc.require_live_policy_codes(("SANDBOX_EXECUTION_CAPABILITY_DENIED", "NO_SUCH_POLICY_CODE_XYZ"))

        with self.assertRaisesRegex(ValueError, "retired policy code"):
            vc.require_live_policy_codes(("SANDBOX_EXECUTION_CAPABILITY_DENIED", "USE_NATIVE_TOOL"))

        with self.assertRaisesRegex(ValueError, "retired policy code.*undeclared policy code"):
            vc.require_live_policy_codes(("USE_NATIVE_TOOL", "NO_SUCH_POLICY_CODE_XYZ"))

        for empty in ((), [], set(), frozenset()):
            with self.assertRaises(ValueError):
                vc.require_live_policy_codes(empty)  # type: ignore[arg-type]

        for bad_container in ("approval_denied", {"approval_denied": True}, 123):
            with self.assertRaises(TypeError):
                vc.require_live_policy_codes(bad_container)  # type: ignore[arg-type]

        for bad_member in (("",), (" approval_denied",), (123,)):
            with self.assertRaises(ValueError):
                vc.require_live_policy_codes(bad_member)  # type: ignore[arg-type]

    def test_live_policy_codes_catalog_mutations_and_overlap_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = pathlib.Path(tmp)
            reg_path = tmp_dir / "guidance_registry.json"
            out_path = tmp_dir / "approval-outcome-codes.yaml"
            ret_path = tmp_dir / "retired-policy-codes.yaml"

            reg_path.write_text(json.dumps({"hint_codes": {"CUSTOM_LIVE_CODE": {"emit": "guard:test"}}}), encoding="utf-8")
            out_path.write_text("approval_outcomes:\n  custom_approval_outcome:\n    ui_visibility: normal\n", encoding="utf-8")
            ret_path.write_text("retired_codes:\n  CUSTOM_RETIRED_CODE: {ui_visibility: benign}\n", encoding="utf-8")

            got = vc._validate_live_policy_codes(
                ("CUSTOM_LIVE_CODE", "custom_approval_outcome"),
                registry_path=reg_path,
                outcomes_path=out_path,
                retired_path=ret_path,
            )
            self.assertEqual(got, ("CUSTOM_LIVE_CODE", "custom_approval_outcome"))

            # Public require_live_policy_codes must not accept catalog-path overrides.
            with self.assertRaises(TypeError):
                vc.require_live_policy_codes(("CUSTOM_LIVE_CODE",), registry_path=reg_path)  # type: ignore[call-arg]

            with self.assertRaisesRegex(ValueError, "retired policy code"):
                vc._validate_live_policy_codes(
                    ("CUSTOM_RETIRED_CODE",),
                    registry_path=reg_path,
                    outcomes_path=out_path,
                    retired_path=ret_path,
                )

            # Overlap between active and retired catalogs must fail closed.
            overlap_ret = tmp_dir / "retired-overlap.yaml"
            overlap_ret.write_text("retired_codes:\n  CUSTOM_LIVE_CODE: {ui_visibility: benign}\n", encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "also declared active"):
                vc.load_live_policy_codes(
                    registry_path=reg_path,
                    outcomes_path=out_path,
                    retired_path=overlap_ret,
                )

            with self.assertRaises(FileNotFoundError):
                vc.load_live_policy_codes(
                    registry_path=tmp_dir / "missing.json",
                    outcomes_path=out_path,
                    retired_path=ret_path,
                )


if __name__ == "__main__":
    unittest.main()
