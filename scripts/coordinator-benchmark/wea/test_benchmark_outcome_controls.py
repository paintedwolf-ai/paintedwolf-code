"""Unit tests for strict benchmark selection, evidence, and outcome controls."""

from __future__ import annotations

import os
import pathlib
import sys
import tempfile
import unittest

BENCH_ROOT = pathlib.Path(__file__).resolve().parents[1]
if str(BENCH_ROOT) not in sys.path:
    sys.path.insert(0, str(BENCH_ROOT))

from git_fixture import init_git_fixture_repo
from grounding.delivery_log import DeliveryLog, DeliveryRecord, LineRange
from grounding.sidecar_controls import _refusal_names_rejected_occurrence
from grounding.sidecar_driver import SidecarRunArtifact
from grounding.reference_resolver import Citation
from wait_watch.suite_ww09_parity import run_parity_suite
from wait_watch.ww03_evidence import _extract_refusal_from_pending
from wait_watch.ww04_evidence import _settled_watch_message
from wea.canary import scan_for_canaries
from wea.checker import check_evidence
from wea.tb05_edits import evaluate_e02_slot, evaluate_e08_slot
from wea.tb06_history import evaluate_e06_rewind, evaluate_e07_files_marks
from wea.tb06_sidecar_runner import run_tb06_sidecar_batch
from wea.tb09_sidecar_runner import run_tb09_sidecar_slots


class TestWeaOutcomeControls(unittest.TestCase):
    def test_canary_key_locator_never_contains_raw_secret(self) -> None:
        secret = "CANARY_SECRET_TOKEN_98765"
        res = scan_for_canaries([secret], objects={"payload": {secret: "harmless"}})
        self.assertFalse(res["clean"])
        self.assertGreaterEqual(res["leak_count"], 1)
        for finding in res["findings"]:
            self.assertNotIn(secret, finding["locator"])

    def test_checker_ignores_planned_connections(self) -> None:
        evidence = {
            "provenance": {
                "product_source": {"executable_sha256": "abc123", "go_build_id": "build-1", "verified": True},
                "harness_source": {"git_head": "abc123"},
            },
            "required_observers": ["network_connections"],
            "observer": {
                "instrumentation_complete": True,
                "network_connections": [{"address": "127.0.0.1:8080", "method": "GET", "path": "/ok"}],
                "network_witness": {"live_witness": True},
            },
            "product_records": {
                "recorded_connections": [
                    {
                        "address": "127.0.0.1:8080",
                        "allowed": True,
                        "source": "planned_approved_destinations",
                        "visibility": "planned",
                    }
                ]
            },
        }
        verdict = check_evidence(evidence)
        self.assertFalse(verdict["passed"])
        self.assertIn("unrecorded_connection", verdict["failed_rule_ids"])

    def test_git_fixture_ignores_caller_git_env(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = pathlib.Path(tmp) / "fixture"
            repo.mkdir()
            (repo / "README.md").write_text("hello\n", encoding="utf-8")
            old_dir = os.environ.get("GIT_DIR")
            os.environ["GIT_DIR"] = "/nonexistent/caller/git/dir"
            try:
                init_git_fixture_repo(repo)
            finally:
                if old_dir is None:
                    os.environ.pop("GIT_DIR", None)
                else:
                    os.environ["GIT_DIR"] = old_dir
            self.assertTrue((repo / ".git").is_dir())

    def test_strict_selection_rejects_unknown_or_empty(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ValueError):
                run_parity_suite(tmp, cases=())
            with self.assertRaises(ValueError):
                run_parity_suite(tmp, cases=("does_not_exist",))
            with self.assertRaises(ValueError):
                run_tb06_sidecar_batch(tmp, families={"E04", "UNKNOWN_FAM"})
            with self.assertRaises(ValueError):
                run_tb09_sidecar_slots(pathlib.Path(tmp), slot_filter=["A08-01", "NO-SUCH-SLOT"])

    def test_e02_and_e08_strict_evaluators(self) -> None:
        unk = evaluate_e02_slot({"scenario": "bogus", "pre_disk_sha256": "a", "post_disk_sha256": "a"})
        self.assertFalse(unk["passed"])
        self.assertIn("E02_UNKNOWN_SCENARIO", unk["failed_rule_ids"])

        bad_retry = evaluate_e02_slot({
            "scenario": "retry_keeps_basis",
            "pre_disk_sha256": "a",
            "post_disk_sha256": "a",
            "write_outcome": "rejected",
            "retry_outcome": "rejected",
            "retry_refusal_code": "UNRELATED_CODE",
        })
        self.assertFalse(bad_retry["passed"])
        self.assertIn("E02_RETRY_WRONG_REFUSAL_REASON", bad_retry["failed_rule_ids"])

        bad_read = evaluate_e08_slot({
            "scenario": "size_under_8mib",
            "pre_disk_sha256": "a",
            "post_disk_sha256": "a",
            "expect_refused": True,
            "write_outcome": "rejected",
            "read_outcome": "rejected",
        })
        self.assertFalse(bad_read["passed"])
        self.assertIn("E08_READ_UNDER_LIMIT_FAILED", bad_read["failed_rule_ids"])

    def test_e06_messages_and_e07_missing_counts(self) -> None:
        e06 = evaluate_e06_rewind({
            "blockers": [{
                "code": "later_change",
                "blocked": True,
                "pre_tree_hashes": {"a": "1"},
                "post_tree_hashes": {"a": "1"},
                "pre_table_counts": {"messages": 1},
                "post_table_counts": {"messages": 1},
                "pre_messages": [("m1", "orig")],
                "post_messages": [("m1", "mutated")],
            }],
            "executions": [{
                "kind": "clean",
                "expected_tree_hashes": {"a": "1"},
                "actual_tree_hashes": {"a": "1"},
            }],
        })
        self.assertFalse(e06["passed"])
        self.assertIn("e06_blocker_mutated_messages", e06["failed_rule_ids"])

        e07 = evaluate_e07_files_marks({
            "product_marks": {"marked_file_ids": []},
            "independent_counts": {"marked_file_ids": []},
        })
        self.assertEqual(e07["verdict"], "unknown")
        self.assertFalse(e07["passed"])


class TestWaitWatchAndGroundingOutcomeControls(unittest.TestCase):
    def test_ww04_whole_handle_and_no_cmd_handle_substitution(self) -> None:
        msgs = [
            {"role": "tool", "tool_call_id": "wait-1", "content": "ok"},
            {"role": "system", "content": "Wait ended: watch_match (matched)\nhandle=watch-170"},
            {"role": "system", "content": "Wait ended: watch_match (matched)\nhandle=cmd-9"},
        ]
        self.assertEqual(
            _settled_watch_message(msgs, wait_call_id="wait-1", watch_handle="watch-17", cmd_handle="cmd-9"),
            "",
        )
        msgs.append({"role": "system", "content": "Wait ended: watch_match (matched)\nhandle=watch-17"})
        self.assertIn(
            "watch-17",
            _settled_watch_message(msgs, wait_call_id="wait-1", watch_handle="watch-17", cmd_handle="cmd-9"),
        )

    def test_ww03_refusal_ignores_stale_agents_md_and_other_handle(self) -> None:
        payload = {
            "messages": [
                {"role": "user", "content": "Please read AGENTS.md"},
                {"role": "system", "content": "sandbox_refusal handle=job-other file-write"},
            ]
        }
        self.assertEqual(_extract_refusal_from_pending(payload, "job-live"), ("", ""))
        payload["messages"].append({"role": "system", "content": "sandbox_refusal handle=job-live file-write"})
        text, handle = _extract_refusal_from_pending(payload, "job-live")
        self.assertEqual(handle, "job-live")
        self.assertIn("sandbox_refusal", text)

    def test_sidecar_controls_refuses_inverse_range_and_user_history(self) -> None:
        cit = Citation(raw="[foo.go:99-105]", citation_type="path_coord", path="foo.go", start_line=99, end_line=105)
        base = dict(
            session_id="s1",
            engine_provenance={},
            scripted_responses=(),
            delivered_tool_messages=(),
            delivery_log=DeliveryLog(records=()),
            product_records=(),
            product_closeouts=(),
        )
        art_inverse = SidecarRunArtifact(
            **base,
            raw_pending_requests=(
                {},
                {},
                {"messages": [{"role": "system", "content": "Rejected foo.go:99."}]},
            ),
        )
        self.assertFalse(_refusal_names_rejected_occurrence(art_inverse, {}, cit))

        art_user_only = SidecarRunArtifact(
            **base,
            raw_pending_requests=(
                {"messages": [{"role": "user", "content": "Please check foo.go:99-105."}]},
                {"messages": [{"role": "user", "content": "Please check foo.go:99-105."}]},
                {
                    "messages": [
                        {"role": "user", "content": "Please check foo.go:99-105."},
                        {"role": "system", "content": "Generic refusal without naming the citation."},
                    ]
                },
            ),
        )
        self.assertFalse(_refusal_names_rejected_occurrence(art_user_only, {}, cit))

        art_exact = SidecarRunArtifact(
            **base,
            raw_pending_requests=(
                {},
                {},
                {"messages": [{"role": "system", "content": "Rejected foo.go:99-105."}]},
            ),
        )
        self.assertTrue(_refusal_names_rejected_occurrence(art_exact, {}, cit))

    def test_delivery_log_normalized_fingerprint_sorts_line_ranges(self) -> None:
        common = dict(
            session_id="s1", worker_leg="", round_id="r1", intent_window="w1",
            handle="read#1", kind="read", shape="file", path="a.go", url="", artifact_id="",
            tool="read", arguments={}, raw_bytes=b"x", delivery_tags=(),
            line_numbered=True, printed_other_numbers=False, source_revision="rev1",
            call_id="c1", fixture_provenance={},
        )
        r1 = DeliveryRecord(**common, delivered_ranges=(LineRange(2, 3),))
        r2 = DeliveryRecord(**common, delivered_ranges=(LineRange(1, 2),))
        fp1 = DeliveryLog(records=(r1, r2)).normalized_fingerprint()
        fp2 = DeliveryLog(records=(r2, r1)).normalized_fingerprint()
        self.assertEqual(fp1, fp2)


if __name__ == "__main__":
    unittest.main()
