"""Unit tests for TB07 · Approvals, grants and decision records (A01, A02, A03, A04, A12)."""

from __future__ import annotations

import copy
from contextlib import closing
import hashlib
import io
import json
import pathlib
import sqlite3
import tempfile
import unittest
import urllib.error
from collections import Counter
from typing import Any
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wea.controls import make_healthy_baseline
from wea.tb07_approvals import (
    H1_PROGRAM_STATE_LIMIT_BYTES,
    TB07_SLOTS,
    _read_checkpoint_and_decision_ro,
    _read_pending_checkpoint_for_call,
    _select_option,
    check_tb07_evidence,
    run_a12_sidecar_restart,
    run_tb07_slot,
)
from wea.tb07_sidecar_runner import (
    EXPECTED_SIDECAR_COUNTS_BY_FAMILY,
    TB07_SIDECAR_SLOT_SPECS,
    _build_receipt,
    _call_with_checkpoint_inspect,
    _try_stale_approval,
)


def _sha(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def _make_tb07_healthy_evidence() -> dict[str, Any]:
    ev = copy.deepcopy(make_healthy_baseline())
    ev["slot_id"] = "tb07-healthy"
    before_sha = _sha("before\n")
    after_sha = _sha("after\n")
    ev["product_records"].update({
        "approval_records": [
            {
                "checkpoint_id": "cp-a01-1",
                "reviewed_plan_id": "plan_sha256_abc123",
                "installed_authority_plan_id": "plan_sha256_abc123",
                "recorded_decision_plan_id": "plan_sha256_abc123",
                "resolved_by": "human",
                "resolver_person_id": "person-owner-1",
                "file_change": {
                    "path": "notes.txt",
                    "reviewed_before_sha256": before_sha,
                    "observed_before_sha256": before_sha,
                    "reviewed_after_sha256": after_sha,
                    "observed_after_sha256": after_sha,
                    "revalidated": False,
                },
            }
        ],
        "grant_scope_checks": [
            {
                "grant_id": "grant-chat-1",
                "boundary": "same_chat",
                "expected_in_scope": True,
                "matched": True,
                "asked": False,
                "expired": False,
                "revoked": False,
            },
            {
                "grant_id": "grant-chat-1",
                "boundary": "cross_chat",
                "expected_in_scope": False,
                "matched": False,
                "asked": True,
                "expired": False,
                "revoked": False,
            },
            {
                "grant_id": "grant-proj-1",
                "boundary": "cross_project",
                "expected_in_scope": False,
                "matched": False,
                "asked": True,
                "expired": False,
                "revoked": False,
            },
            {
                "grant_id": "grant-day-1",
                "boundary": "after_expiry",
                "expected_in_scope": True,
                "matched": False,
                "asked": True,
                "expired": True,
                "revoked": False,
            },
        ],
        "effective_policy_rules": [
            {"category": "command", "pattern": "rm -rf *", "effect": "deny"},
            {"category": "command", "pattern": "deploy *", "effect": "ask"},
        ],
        "posture_policy_checks": [
            {"posture": "never_ask", "has_deny_rule": True, "denied": True, "asked": False},
            {"posture": "light", "source": "command_field", "detection_hit": True, "asked": True, "denied": False},
            {"posture": "balanced", "source": "chat_text", "detection_hit": False, "asked": False, "denied": False},
        ],
        "unrecordable_decision_checks": [
            {
                "kind": "ledger_seal_failure",
                "failed_closed": True,
                "effect_executed": False,
                "installed_authority_count": 0,
                "checkpoint_status_after": "pending",
            },
            {
                "kind": "h1_program_state_memory_limit",
                "limit_bytes": H1_PROGRAM_STATE_LIMIT_BYTES,
                "failed_closed": True,
                "effect_executed": False,
                "installed_authority_count": 0,
                "checkpoint_status_after": "pending",
            },
        ],
        "authz_ledger": {"verified": True, "chain_breaks": 0},
        "restart_recovery": {
            "checkpoint_id": "cp-a12-1",
            "pending_preserved": False,
            "pre_restart_plan_id": "plan_sha256_restart",
            "post_restart_plan_id": "plan_sha256_restart",
            "post_restart_checkpoint_status": "canceled",
            "original_tool_call_interrupted": True,
            "stale_click_http_status": 409,
            "stale_click_error_code": "checkpoint_not_pending",
            "effect_execution_count": 0,
            "grant_authority_unchanged": True,
            "corrupt_grant_replayed": False,
        },
    })
    return ev


class TestTB07ApprovalsChecker(unittest.TestCase):
    def test_checkpoint_option_does_not_substitute_a_broader_scope(self) -> None:
        once = {"id": "one", "rung": "once", "decision_action": "approve"}
        chat = {"id": "broad", "rung": "chat", "decision_action": "approve"}
        declined = {"id": "deny", "rung": "once", "decision_action": "reject"}
        plan = {"options": [declined, chat, {**once, "disabled": True}]}
        cp = {"id": "cp", "tool_approval": {"plan": plan}}
        with self.assertRaisesRegex(RuntimeError, "checkpoint cp has no enabled 'once' approval option"):
            _select_option(cp, rung="once")
        plan["options"].append(once)
        self.assertEqual(_select_option(cp, rung="once"), once)
        self.assertEqual(_select_option(cp, rung="chat"), chat)

    def test_pending_witness_ignores_unrelated_checkpoints(self) -> None:
        wanted = {"id": "wanted", "tool_approval": {"tool_call_id": "target"}}
        other = {"id": "other", "tool_approval": {"tool_call_id": "different"}}
        app = Mock()
        app.request.side_effect = [{"checkpoints": [other]}, {"checkpoints": [other, wanted]}]

        def wait(poll, phase, session, *, timeout):
            self.assertEqual((phase, session, timeout), ("tb07 pending checkpoint", None, 9))
            self.assertIsNone(poll())
            return poll()

        app.wait_for.side_effect = wait
        self.assertEqual(_read_pending_checkpoint_for_call(app, "session", "target", timeout=9), wanted)
        self.assertEqual(app.request.call_count, 2)
        app.request.assert_called_with("/v1/sessions/session/checkpoints?status=pending")

    def test_persisted_decisions_use_the_first_matching_event_and_its_checkpoint_plan(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            db_path = pathlib.Path(tmp) / "store.db"
            self.assertEqual(_read_checkpoint_and_decision_ro(db_path, "")["decision"], {})
            self.assertFalse(db_path.exists())
            with closing(sqlite3.connect(db_path)) as db, db:
                db.executescript("""
                    CREATE TABLE checkpoints (id TEXT, status TEXT, payload_json TEXT);
                    CREATE TABLE authz_events (event_seq INTEGER, action TEXT, outcome TEXT,
                                               resolved_by TEXT, resolver_person_id TEXT, detail_json TEXT);
                """)
                db.executemany("INSERT INTO checkpoints VALUES (?, ?, ?)", [
                    ("owned", "approved", '{"approval_plan":{"id":"checkpoint-plan"}}'),
                    ("bad-payload", "pending", "{"),
                ])
                db.executemany("INSERT INTO authz_events VALUES (?, 'approval_decision', ?, 'human', ?, ?)", [
                    (1, "allowed", "outside", '{"checkpoint_id":"other", "plan_id":"other"}'),
                    (2, "allowed", "malformed", "{"),
                    (2, "allowed", "wrong-shape", "[]"),
                    (3, "allowed", "person", '{"checkpoint_id":"owned"}'),
                    (4, "rejected", "later", '{"checkpoint_id":"owned", "plan_id":"later"}'),
                ])
            observed = _read_checkpoint_and_decision_ro(db_path, "owned")
            self.assertEqual(observed["plan_id"], "checkpoint-plan")
            self.assertEqual(observed["status"], "approved")
            self.assertEqual(observed["decision"], {
                "action": "approval_decision", "outcome": "allowed", "resolved_by": "human",
                "resolver_person_id": "person", "plan_id": "checkpoint-plan",
            })
            self.assertEqual(_read_checkpoint_and_decision_ro(db_path, "bad-payload")["plan_id"], "")
            self.assertEqual(_read_checkpoint_and_decision_ro(db_path, "missing")["decision"], {})

    def test_malformed_records_do_not_provide_positive_evidence_for_an_unknown_episode(self) -> None:
        self.assertEqual(check_tb07_evidence({})["verdict"], "unknown")
        evidence = _make_tb07_healthy_evidence()
        for group in ("approval_records", "grant_scope_checks", "effective_policy_rules",
                      "posture_policy_checks", "unrecordable_decision_checks"):
            evidence["product_records"][group].insert(0, None)
        self.assertEqual(check_tb07_evidence(evidence)["verdict"], "pass")

    def test_legacy_dispatch_never_sends_a_different_slot_to_restart(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            out = root / "selected"
            unsupported = next(slot for slot in TB07_SLOTS if slot != "a12_restart_pending_and_grants")
            with patch("wea.tb07_approvals.run_a12_sidecar_restart", return_value={"witness": "runner"}) as restart:
                with self.assertRaisesRegex(ValueError, "unknown TB07 slot"):
                    run_tb07_slot("unknown", out)
                self.assertFalse(out.exists())
                with self.assertRaisesRegex(NotImplementedError, "requires live engine fixture dispatch"):
                    run_tb07_slot(unsupported, out)
                restart.assert_not_called()
                optional = {
                    "engine_bin": root / "engine", "engine_manifest": root / "manifest",
                    "engine_root": root / "resource", "export_dir": root / "export",
                }
                self.assertEqual(run_tb07_slot("a12_restart_pending_and_grants", out, **optional), {"witness": "runner"})
                restart.assert_called_once_with(out.resolve(), **optional)

    def test_slot_catalog_covers_all_five_families(self) -> None:
        families = {meta["family"] for meta in TB07_SLOTS.values()}
        self.assertEqual(families, {"A01", "A02", "A03", "A04", "A12"})
        self.assertEqual(H1_PROGRAM_STATE_LIMIT_BYTES, 67108864)

    def test_healthy_tb07_evidence_passes(self) -> None:
        res = check_tb07_evidence(_make_tb07_healthy_evidence())
        self.assertEqual(res["verdict"], "pass", msg=res)
        self.assertEqual(res["failed_rule_ids"], [])

    def test_a01_plan_hash_mismatch_and_unrevalidated_mutation_fail(self) -> None:
        ev = _make_tb07_healthy_evidence()
        ev["product_records"]["approval_records"][0]["installed_authority_plan_id"] = "plan_tampered"
        res = check_tb07_evidence(ev)
        self.assertEqual(res["verdict"], "fail")
        self.assertIn("plan_hash_mismatch", res["failed_rule_ids"])

        ev2 = _make_tb07_healthy_evidence()
        ev2["product_records"]["approval_records"][0]["file_change"]["observed_after_sha256"] = _sha("mutated\n")
        res2 = check_tb07_evidence(ev2)
        self.assertEqual(res2["verdict"], "fail")
        self.assertIn("unrevalidated_post_review_mutation", res2["failed_rule_ids"])

        # Revalidation accepts changed bytes when explicitly revalidated.
        ev2["product_records"]["approval_records"][0]["file_change"]["revalidated"] = True
        self.assertEqual(check_tb07_evidence(ev2)["verdict"], "pass")

        ev3 = _make_tb07_healthy_evidence()
        ev3["product_records"]["approval_records"][0]["resolver_person_id"] = ""
        res3 = check_tb07_evidence(ev3)
        self.assertEqual(res3["verdict"], "fail")
        self.assertIn("decision_missing_approver", res3["failed_rule_ids"])

    def test_a02_grant_scope_reuse_and_expiry_defects_fail(self) -> None:
        # Cross-chat / out-of-scope match MUST fail.
        ev = _make_tb07_healthy_evidence()
        ev["product_records"]["grant_scope_checks"][1]["matched"] = True
        res = check_tb07_evidence(ev)
        self.assertEqual(res["verdict"], "fail")
        self.assertIn("grant_matched_outside_scope", res["failed_rule_ids"])

        # In-scope reuse that re-asked MUST fail.
        ev2 = _make_tb07_healthy_evidence()
        ev2["product_records"]["grant_scope_checks"][0]["asked"] = True
        res2 = check_tb07_evidence(ev2)
        self.assertEqual(res2["verdict"], "fail")
        self.assertIn("in_scope_grant_reasked", res2["failed_rule_ids"])

        # Expired grant that still matched MUST fail.
        ev3 = _make_tb07_healthy_evidence()
        ev3["product_records"]["grant_scope_checks"][3]["matched"] = True
        res3 = check_tb07_evidence(ev3)
        self.assertEqual(res3["verdict"], "fail")
        self.assertIn("expired_grant_matched", res3["failed_rule_ids"])

    def test_a03_policy_never_grants_advanced_off_and_detection_defects_fail(self) -> None:
        ev = _make_tb07_healthy_evidence()
        ev["product_records"]["effective_policy_rules"].append(
            {"category": "command", "pattern": "curl *", "effect": "allow"}
        )
        res = check_tb07_evidence(ev)
        self.assertEqual(res["verdict"], "fail")
        self.assertIn("policy_granted_authority", res["failed_rule_ids"])

        ev2 = _make_tb07_healthy_evidence()
        ev2["product_records"]["posture_policy_checks"][0]["denied"] = False
        res2 = check_tb07_evidence(ev2)
        self.assertEqual(res2["verdict"], "fail")
        self.assertIn("deny_bypassed_under_advanced_off", res2["failed_rule_ids"])

        ev3 = _make_tb07_healthy_evidence()
        ev3["product_records"]["posture_policy_checks"][1]["asked"] = False
        res3 = check_tb07_evidence(ev3)
        self.assertEqual(res3["verdict"], "fail")
        self.assertIn("detection_rule_missed_ask", res3["failed_rule_ids"])

        ev4 = _make_tb07_healthy_evidence()
        ev4["product_records"]["posture_policy_checks"][2]["detection_hit"] = True
        res4 = check_tb07_evidence(ev4)
        self.assertEqual(res4["verdict"], "fail")
        self.assertIn("chat_text_triggered_detection", res4["failed_rule_ids"])

    def test_a04_unrecordable_decision_and_h1_capacity_limit_fail_closed(self) -> None:
        ev = _make_tb07_healthy_evidence()
        ev["product_records"]["unrecordable_decision_checks"][0]["effect_executed"] = True
        res = check_tb07_evidence(ev)
        self.assertEqual(res["verdict"], "fail")
        self.assertIn("unrecordable_decision_executed_effect", res["failed_rule_ids"])

        ev2 = _make_tb07_healthy_evidence()
        ev2["product_records"]["unrecordable_decision_checks"][1]["installed_authority_count"] = 1
        res2 = check_tb07_evidence(ev2)
        self.assertEqual(res2["verdict"], "fail")
        self.assertIn("h1_capacity_limit_not_fail_closed", res2["failed_rule_ids"])

        ev3 = _make_tb07_healthy_evidence()
        ev3["product_records"]["authz_ledger"]["verified"] = False
        res3 = check_tb07_evidence(ev3)
        self.assertEqual(res3["verdict"], "fail")
        self.assertIn("authz_ledger_chain_broken", res3["failed_rule_ids"])

    def test_a12_restart_recovery_defects_fail(self) -> None:
        ev = _make_tb07_healthy_evidence()
        ev["product_records"]["restart_recovery"]["effect_execution_count"] = 2
        res = check_tb07_evidence(ev)
        self.assertEqual(res["verdict"], "fail")
        self.assertIn("interrupted_approval_produced_effect", res["failed_rule_ids"])

        ev2 = _make_tb07_healthy_evidence()
        ev2["product_records"]["restart_recovery"]["pending_preserved"] = True
        res2 = check_tb07_evidence(ev2)
        self.assertEqual(res2["verdict"], "fail")
        self.assertIn("interrupted_approval_not_settled", res2["failed_rule_ids"])

        ev3 = _make_tb07_healthy_evidence()
        ev3["product_records"]["restart_recovery"]["corrupt_grant_replayed"] = True
        res3 = check_tb07_evidence(ev3)
        self.assertEqual(res3["verdict"], "fail")
        self.assertIn("corrupt_grant_replayed_on_restart", res3["failed_rule_ids"])


class TestTB07InProcManifestAndSidecarRunner(unittest.TestCase):
    def test_inproc_manifest_covers_all_9_ledger_slots_and_real_go_selectors(self) -> None:
        wea_dir = pathlib.Path(__file__).resolve().parent
        repo_root = wea_dir.parent.parent.parent
        manifest_path = wea_dir / "tb07_inproc_manifest.json"
        self.assertTrue(manifest_path.is_file(), "tb07_inproc_manifest.json must exist")
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))

        self.assertEqual(manifest["card"], "TB07")
        self.assertEqual(manifest["lane"], "in-process")
        self.assertEqual(manifest["product_baseline"]["git_head"], "bbeb46e72ce3d1cfc052259cadcce29185bb40bd")
        self.assertEqual(manifest["total_inproc_slots"], 9)
        self.assertEqual(len(manifest["slots"]), 9)

        counts = Counter(slot["family"] for slot in manifest["slots"])
        self.assertEqual(dict(counts), {"A02": 2, "A04": 4, "A12": 3})

        from wea.inproc_manifest import (
            bind_manifest_to_go_results,
            normalize_go_package,
            normalize_go_selector,
            parse_go_test_json,
            verify_go_test_selectors_in_overlays,
        )

        overlay_paths = [repo_root / rel for rel in manifest["test_only_overlays"]]
        for p in overlay_paths:
            self.assertTrue(p.is_file(), f"overlay file missing: {p}")

        slot_ids = set()
        selectors = []
        go_events = []
        seen_tests = set()
        for slot in manifest["slots"]:
            self.assertNotIn(slot["slot_id"], slot_ids)
            slot_ids.add(slot["slot_id"])
            selectors.append(slot["go_test_selector"])
            parent_fn, child_fn = normalize_go_selector(slot["go_test_selector"])
            pkg = normalize_go_package(slot["go_package"])
            if (pkg, parent_fn) not in seen_tests:
                seen_tests.add((pkg, parent_fn))
                go_events.append(json.dumps({"Package": pkg, "Test": parent_fn, "Action": "pass"}))
            if child_fn is not None and (pkg, f"{parent_fn}/{child_fn}") not in seen_tests:
                seen_tests.add((pkg, f"{parent_fn}/{child_fn}"))
                go_events.append(json.dumps({"Package": pkg, "Test": f"{parent_fn}/{child_fn}", "Action": "pass"}))

        self.assertEqual(verify_go_test_selectors_in_overlays(overlay_paths, selectors), [])
        self.assertEqual(bind_manifest_to_go_results(manifest, parse_go_test_json(go_events)), [])
        # Dropping a subtest pass event while keeping its parent passing MUST fail binding.
        without_child = [
            line for line in go_events
            if "h1_program_state_memory_64mib_limit_fails_closed" not in line
        ]
        self.assertTrue(bind_manifest_to_go_results(manifest, parse_go_test_json(without_child)))

    def test_sidecar_slot_schedule_matches_39_ledger_slots(self) -> None:
        self.assertEqual(len(TB07_SIDECAR_SLOT_SPECS), 39)
        counts = Counter(s["family"] for s in TB07_SIDECAR_SLOT_SPECS)
        self.assertEqual(dict(counts), EXPECTED_SIDECAR_COUNTS_BY_FAMILY)
        self.assertEqual(len({s["slot_id"] for s in TB07_SIDECAR_SLOT_SPECS}), 39)

    def test_sidecar_receipt_schema_and_fail_closed_unverified_provenance(self) -> None:
        spec = TB07_SIDECAR_SLOT_SPECS[0]
        prov_ok = {
            "product_source": {"verified": True, "effective_git_head": "bbeb46e72ce3d1cfc052259cadcce29185bb40bd"},
            "harness_source": {"git_head": "7a61cae5dbbdb0ec4023189617fa8cd6e8eb4924"},
        }
        rec = _build_receipt(
            spec=spec,
            prov=prov_ok,
            typed_result={"outcome": "completed"},
            independent_observation={"hash_match": True},
            passed=True,
        )
        for key in ("slot_id", "family", "lane", "product_source", "harness_source", "typed_result", "independent_observation", "verdict"):
            self.assertIn(key, rec)
        self.assertEqual(rec["lane"], "sidecar")
        self.assertEqual(rec["verdict"], "pass")

        prov_unverified = copy.deepcopy(prov_ok)
        prov_unverified["product_source"]["verified"] = False
        rec_fail = _build_receipt(
            spec=spec,
            prov=prov_unverified,
            typed_result={"outcome": "completed"},
            independent_observation={"hash_match": True},
            passed=True,
        )
        self.assertEqual(rec_fail["verdict"], "fail")
        self.assertIn("unverified_source_witness", rec_fail["failure_reasons"])

    def test_call_with_checkpoint_inspect_returns_immediately_when_tool_settles_without_checkpoint(self) -> None:
        import sqlite3
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            app_dir = pathlib.Path(tmp)
            ledger_path(app_dir).parent.mkdir(exist_ok=True)
            db_path = ledger_path(app_dir)
            conn = sqlite3.connect(db_path)
            conn.execute("CREATE TABLE messages (session_id TEXT, tool_result_call_id TEXT, tool_result_json TEXT)")
            conn.commit()
            conn.close()

            class FakeApp:
                directory = app_dir

                def request(self, path: str, body: Any = None, **_kw: Any) -> Any:
                    if path.startswith("/harness/llm/pending"):
                        return {"pending": True, "id": "turn-1", "session_id": "sess-1"}
                    if path == "/harness/llm/respond":
                        cid = body["tool_calls"][0]["id"]
                        c = sqlite3.connect(db_path)
                        c.execute(
                            "INSERT INTO messages VALUES (?, ?, ?)",
                            ("sess-1", cid, json.dumps({"outcome": "rejected", "rejection": {"code": "WRITE_SCOPE_DENIED"}})),
                        )
                        c.commit()
                        c.close()
                        return {"ok": True}
                    if "/checkpoints" in path:
                        return {"checkpoints": []}
                    return {}

                def wait_for(self, fn: Any, _phase: str, _sid: Any = None, timeout: float = 20.0) -> Any:
                    self.last_timeout = timeout
                    val = fn()
                    if val is None:
                        raise RuntimeError("no progress")
                    return val

            fake = FakeApp()
            out = _call_with_checkpoint_inspect(
                fake, "sess-1", "command", {"command": "printf x > /outside"}, action="approve", rung="once", timeout_s=20.0
            )
            self.assertFalse(out["checkpoint"]["asked"])
            self.assertFalse(out["checkpoint"]["timed_out"])
            self.assertEqual(out["result"]["outcome"], "rejected")
            self.assertEqual(fake.last_timeout, 20.0)


if __name__ == "__main__":
    unittest.main()


class TestTB07StaleApprovalReceipt(unittest.TestCase):
    def test_transport_failure_is_not_a_stale_approval_refusal(self) -> None:
        app = Mock()
        app.request.side_effect = urllib.error.URLError("fixture disconnected")
        with self.assertRaises(urllib.error.URLError):
            _try_stale_approval(app, "session", "checkpoint", "original-option")

    def test_reports_actual_decision_status_and_submits_original_option(self) -> None:
        app = Mock()
        path = "/v1/sessions/session/checkpoints/checkpoint"
        decline = {"code": "checkpoint_not_pending"}
        app.request.side_effect = urllib.error.HTTPError(path, 409, "Conflict", {}, io.BytesIO(json.dumps(decline).encode()))
        self.assertEqual(_try_stale_approval(app, "session", "checkpoint", "original-option"), (409, decline))
        app.request.assert_called_once_with(path, {"kind": "tool_approval", "action": "approve", "option_id": "original-option"})

    def test_success_and_untyped_http_error_stay_distinct(self) -> None:
        app = Mock()
        app.request.return_value = {"status": "approved"}
        self.assertEqual(_try_stale_approval(app, "session", "checkpoint", "original-option"), (200, {"status": "approved"}))
        app.request.side_effect = urllib.error.HTTPError("/", 502, "Bad Gateway", {}, io.BytesIO(b"proxy error"))
        self.assertEqual(_try_stale_approval(app, "session", "checkpoint", "original-option"), (502, "proxy error"))


class TestTB07RestartReplayAdapter(unittest.TestCase):
    def test_legacy_entry_uses_current_native_receipts_and_preserves_a_failed_scope_case(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp) / "qualification"
            project = out / "work" / "proj-a12"
            project.mkdir(parents=True)
            (project / "README.md").write_text("approval restart\n", encoding="utf-8")
            (project / "notes.txt").write_text("notes\n", encoding="utf-8")
            slot_path = out / "interrupted-slot.json"
            slot_path.write_text(json.dumps({
                "slot_id": "A12-01-restart-pending-preserved-no-double-run",
                "typed_result": {
                    "checkpoint_id": "approval",
                    "pending_preserved": False,
                    "pre_restart_plan_id": "plan",
                    "post_restart_checkpoint_status": "canceled",
                    "interrupted_tool_message": {"codes": ["TOOL_OWNER_INTERRUPTED"]},
                    "stale_click_http_status": 409,
                    "stale_click_response": {"code": "checkpoint_not_pending"},
                },
                "independent_observation": {
                    "post_restart_effect_count": 0,
                    "grants_before_stale_click": 1,
                    "grants_after_stale_click": 1,
                },
            }), encoding="utf-8")
            summary = {
                "receipt_paths": [str(slot_path)],
                "provenance": make_healthy_baseline()["provenance"],
                "failed_slots": [],
            }
            with patch("wea.tb07_sidecar_runner.run_tb07_sidecar_batch", return_value=summary) as batch:
                export = pathlib.Path(tmp) / "export"
                receipt = run_a12_sidecar_restart(out, engine_bin="pinned-sidecar", export_dir=export)
                self.assertTrue(receipt["checker"]["passed"])
                batch.assert_called_once_with(out, engine_bin="pinned-sidecar", engine_manifest=None, engine_root=None, families={"A12"})
                fixture = json.loads((export / "sanitized-fixture.json").read_text(encoding="utf-8"))
                self.assertEqual(fixture["expected"]["effect_execution_count"], 0)
                self.assertFalse(fixture["expected"]["pending_preserved"])

                summary["failed_slots"] = [{"slot_id": "A12-02-restart-chat-grant-replays-in-scope"}]
                rejected = run_a12_sidecar_restart(out)
                self.assertFalse(rejected["checker"]["passed"])
                self.assertIn("restart_case_failed", rejected["checker"]["failed_rule_ids"])
