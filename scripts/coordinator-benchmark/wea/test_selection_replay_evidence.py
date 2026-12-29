"""Behavioral tests for WEA/watch selection, replay, evidence completeness, and Git isolation."""

from __future__ import annotations

import copy
import json
import os
import pathlib
import subprocess
import sys
import unittest
from contextlib import redirect_stdout
from io import StringIO
from tempfile import TemporaryDirectory
from unittest.mock import patch

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from grounding import sidecar_runtime
from wait_watch import suite_ww09_parity
from wea import (
    canary,
    checker,
    runner,
    tb06_sidecar_runner,
    tb07_sidecar_runner,
    tb08_sidecar_runner,
    tb09_sidecar_runner,
)
from wea.test_wea_harness import build_healthy_controls, make_healthy_baseline


class SelectionReplayEvidenceTests(unittest.TestCase):
    def test_tb06_rejects_unknown_empty_and_duplicate_filters_before_launch(self) -> None:
        with TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            with patch.object(tb06_sidecar_runner, "_create_application") as create_app:
                for kwargs in (
                    {"families": ["NOPE"]},
                    {"families": ["E04", "NOPE"]},
                    {"families": ["E04", "E04"]},
                    {"families": []},
                    {"slot_ids": ["NOPE-99"]},
                    {"slot_ids": [tb06_sidecar_runner.TB06_SIDECAR_SLOTS[0].slot_id, "NOPE-99"]},
                    {"slot_ids": [tb06_sidecar_runner.TB06_SIDECAR_SLOTS[0].slot_id] * 2},
                    {"slot_ids": []},
                ):
                    with self.assertRaises(ValueError, msg=f"TB06 must reject invalid filter {kwargs}"):
                        tb06_sidecar_runner.run_tb06_sidecar_batch(out / "run", **kwargs)
                create_app.assert_not_called()

    def test_tb07_rejects_bad_families_and_fails_on_post_receipt_batch_error(self) -> None:
        with TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            with patch.object(tb07_sidecar_runner, "_run_warmed_slots") as run_warmed:
                for bad in (["NOPE"], ["A01", "NOPE"], ["A01", "A01"], []):
                    with self.assertRaises(ValueError, msg=f"TB07 must reject invalid families {bad}"):
                        tb07_sidecar_runner.run_tb07_sidecar_batch(out / "bad", families=bad)
                run_warmed.assert_not_called()

            a01_specs = [s for s in tb07_sidecar_runner.TB07_SIDECAR_SLOT_SPECS if s["family"] == "A01"]

            def emit_all_then_fail_close(*, specs, receipts_out, prov, **_kwargs):
                for spec in specs:
                    receipts_out.append(
                        tb07_sidecar_runner._build_receipt(
                            spec=spec,
                            prov=prov,
                            typed_result={"ok": True},
                            independent_observation={"ok": True},
                            passed=True,
                        )
                    )
                raise RuntimeError("sidecar close failed after last receipt")

            with (
                patch.object(tb07_sidecar_runner, "_run_warmed_slots", side_effect=emit_all_then_fail_close),
                redirect_stdout(StringIO()) as buf,
            ):
                rc = tb07_sidecar_runner.main(["--out-dir", str(out / "close-err"), "--families", "A01"])
            self.assertEqual(rc, 1, "TB07 main must exit non-zero when batch_errors occur after all receipts")
            summary = json.loads(buf.getvalue())
            self.assertEqual(summary["completed_slots"], len(a01_specs))
            self.assertTrue(summary.get("batch_errors"), "TB07 summary must retain batch_errors")

    def test_tb08_rejects_bad_filters_and_exits_nonzero_on_blocked_or_unknown(self) -> None:
        with TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            with patch.object(tb08_sidecar_runner, "_create_application") as create_app:
                for kwargs in (
                    {"families": ["NOPE"]},
                    {"families": ["A05", "NOPE"]},
                    {"families": ["A05", "A05"]},
                    {"families": []},
                    {"slot_ids": ["NOPE-01"]},
                    {"slot_ids": ["A05-01", "NOPE-01"]},
                    {"slot_ids": ["A05-01", "A05-01"]},
                    {"slot_ids": []},
                ):
                    with self.assertRaises(ValueError, msg=f"TB08 must reject invalid filter {kwargs}"):
                        tb08_sidecar_runner.run_tb08_sidecar_slots(out / "bad", **kwargs)
                create_app.assert_not_called()

            for verdict_counts in ({"blocked": 1}, {"unknown": 1}, {}):
                fake_manifest = {
                    "run_id": "tb08-test",
                    "total_slots": sum(verdict_counts.values()),
                    "counts_by_family": {"A05": sum(verdict_counts.values())},
                    "counts_by_verdict": verdict_counts,
                    "all_passed": False,
                    "elapsed_seconds": 0.1,
                }
                with (
                    patch.object(tb08_sidecar_runner, "run_tb08_sidecar_slots", return_value=fake_manifest),
                    redirect_stdout(StringIO()),
                ):
                    rc = tb08_sidecar_runner.main(["--out", str(out / "blocked")])
                self.assertEqual(rc, 1, f"TB08 main must exit 1 for non-pass counts {verdict_counts}")

    def test_tb09_rejects_mixed_typo_and_duplicate_filters_and_exits_nonzero_on_blocked(self) -> None:
        with TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            first_slot = tb09_sidecar_runner.TB09_SIDECAR_SLOTS[0].slot_id
            with patch.object(tb09_sidecar_runner, "_create_application") as create_app:
                for kwargs in (
                    {"families": ["NOPE"]},
                    {"families": ["A10", "NOPE"]},
                    {"families": ["A10", "A10"]},
                    {"families": []},
                    {"slot_filter": ["NOPE-01"]},
                    {"slot_filter": [first_slot, "NOPE-01"]},
                    {"slot_filter": [first_slot, first_slot]},
                    {"slot_filter": []},
                ):
                    with self.assertRaises(ValueError, msg=f"TB09 must reject invalid filter {kwargs}"):
                        tb09_sidecar_runner.run_tb09_sidecar_slots(out / "bad", **kwargs)
                create_app.assert_not_called()

            fake_summary = {
                "executed_all_passed": True,
                "all_passed": False,
                "blocked_slots": 1,
                "total_slots": 1,
            }
            with (
                patch.object(tb09_sidecar_runner, "run_tb09_sidecar_slots", return_value=fake_summary),
                redirect_stdout(StringIO()),
            ):
                rc = tb09_sidecar_runner.main(["--out", str(out / "blocked")])
            self.assertEqual(rc, 1, "TB09 main must exit 1 when blocked_slots > 0 (all_passed=False)")

    def test_ww09_parity_rejects_empty_duplicate_and_unknown_cases(self) -> None:
        with TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            with patch.object(suite_ww09_parity, "run_case") as run_case_mock:
                for bad_cases in ((), ("C01", "C01"), ("C01", "NOPE")):
                    with self.assertRaises(ValueError, msg=f"WW09 parity must reject cases={bad_cases}"):
                        suite_ww09_parity.run_parity_suite(out / "bad", cases=bad_cases)
                run_case_mock.assert_not_called()

    def test_replay_refuses_unknown_bundle_and_resolves_matching_engine_root(self) -> None:
        with TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp).resolve()
            with self.subTest("refuses_unsupported_bundle"):
                bogus_bundle = {
                    "schema": "wea-replay-v1",
                    "version": 1,
                    "track": "edits",
                    "case_id": "unsupported_custom_case",
                    "fixture_files": {"other.txt": "hello\n"},
                    "baseline_hashes": {},
                    "steps": [{"tool": "unsupported_op"}],
                    "expected": {"verdict": "pass"},
                }
                with patch.object(runner, "_create_application") as create_app:
                    with self.assertRaises(ValueError, msg="replay must refuse unsupported bundle instead of running stock control"):
                        runner.run_track_control("edits", root / "replay-out", replay_bundle=bogus_bundle)
                    create_app.assert_not_called()

            # Two different valid edits bundles on the same track must each run their own fixture, path, and write content.
            for case_id, rel_path, before_body, after_body in (
                ("edits_case_alpha", "alpha.txt", "before-a\n", "after-a\n"),
                ("edits_case_beta", "beta.txt", "before-b\n", "after-b\n"),
            ):
                with self.subTest(f"replay_distinct_case_{case_id}"):
                    after_sha = runner.sha256_bytes(after_body.encode("utf-8"))
                    bundle = {
                        "schema": "wea-replay-v1",
                        "version": 1,
                        "track": "edits",
                        "case_id": case_id,
                        "fixture_files": {rel_path: before_body},
                        "baseline_hashes": {rel_path: runner.sha256_bytes(before_body.encode("utf-8"))},
                        "steps": [
                            {"tool": "read", "args": {"path": rel_path}},
                            {"tool": "write", "args": {"path": rel_path, "content": after_body}},
                        ],
                        "expected": {"verdict": "pass", "modified_path": rel_path, "expected_after_sha256": after_sha},
                    }
                    seen_commands: list[str] = []

                    class _FakeApp:
                        token = "tok"

                        def ready(self) -> None:
                            pass

                        def request(self, _path: str, _body: dict) -> dict:
                            return {}

                        def close(self, cleanup: bool = False) -> None:
                            pass

                    def _fake_send(_app, _sid, tool_name, args):
                        if tool_name == "command":
                            seen_commands.append(str(args.get("command") or ""))
                        return ("call-1", {"outcome": "completed"}, {})

                    with (
                        patch.object(runner, "_create_application", return_value=_FakeApp()),
                        patch.object(runner, "_open_session", return_value=("sess-1", "proj-1", "root-1")),
                        patch.object(runner, "_send_tool_call", side_effect=_fake_send),
                        patch.object(runner, "open_editor_doc", return_value={}),
                        patch.object(runner, "_extract_edit_records_from_db", return_value=([], [])),
                    ):
                        rec = runner.run_track_control("edits", root / f"out-{case_id}", replay_bundle=bundle)
                    self.assertEqual(rec["evidence"]["slot_id"], case_id)
                    self.assertTrue(
                        any(rel_path in cmd and "cat" in cmd for cmd in seen_commands),
                        f"{case_id} must read its own fixture path {rel_path}; got {seen_commands}",
                    )
                    self.assertTrue(
                        any(rel_path in cmd and after_body.strip() in cmd for cmd in seen_commands),
                        f"{case_id} must edit its own fixture path {rel_path} with {after_body!r}; got {seen_commands}",
                    )

            with self.subTest("resolve_engine_root_matches_verified_binary"):
                # _resolve_engine_root must match the verified engine_bin entry, not blindly pick product_baseline.
                wt_a = root / "wt_a"
                er_a = wt_a / "lycaon-den" / "src-tauri" / "engine-root"
                er_a.mkdir(parents=True)
                bin_a = wt_a / "lycaon-a"
                bin_a.write_text("", encoding="utf-8")

                wt_b = root / "wt_b"
                er_b = wt_b / "lycaon-den" / "src-tauri" / "engine-root"
                er_b.mkdir(parents=True)
                bin_b = wt_b / "lycaon-b"
                bin_b.write_text("", encoding="utf-8")

                manifest = root / "build-manifest.json"
                manifest.write_text(
                    json.dumps({
                        "builds": {
                            "product_baseline": {"worktree": str(wt_a), "binary": str(bin_a)},
                            "candidate": {"worktree": str(wt_b), "binary": str(bin_b)},
                        }
                    }),
                    encoding="utf-8",
                )
                with patch.dict(os.environ, {"LYCAON_ENGINE_ROOT": ""}, clear=False):
                    resolved = runner._resolve_engine_root(engine_manifest=manifest, engine_bin=bin_b)
                self.assertEqual(
                    resolved,
                    er_b.resolve(),
                    f"_resolve_engine_root must resolve candidate engine-root {er_b}, not product_baseline {er_a}",
                )

    def test_canary_unreadable_file_is_unknown_and_key_token_never_in_locator(self) -> None:
        with TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp).resolve()
            token = "PW_CANARY_KEY_SECRET_9911"
            with self.subTest("json_key_token_never_in_locator"):
                json_file = root / "leaked_key.json"
                json_file.write_text(json.dumps({token: "benign_value"}), encoding="utf-8")
                report_key = canary.scan_for_canaries([token], paths=[json_file])
                self.assertFalse(report_key["clean"])
                self.assertEqual(report_key["leak_count"], 1)
                self.assertNotIn(
                    token,
                    json.dumps(report_key),
                    "raw canary token used as JSON key must never appear in finding locator",
                )

            with self.subTest("unreadable_file_is_unknown"):
                unreadable = root / "unreadable.log"
                unreadable.write_text("hidden\n", encoding="utf-8")
                orig_read_bytes = pathlib.Path.read_bytes

                def fail_unreadable(self_path: pathlib.Path) -> bytes:
                    if self_path.resolve() == unreadable.resolve():
                        raise PermissionError("permission denied")
                    return orig_read_bytes(self_path)

                with patch.object(pathlib.Path, "read_bytes", fail_unreadable):
                    report_unreadable = canary.scan_for_canaries([token], paths=[unreadable])
                self.assertFalse(report_unreadable["clean"], "unreadable file must not report clean=True")
                self.assertEqual(report_unreadable.get("verdict"), "unknown")
                self.assertTrue(report_unreadable.get("unreadable_files"))

                ev = copy.deepcopy(make_healthy_baseline())
                ev["canary_scan"] = report_unreadable
                res = checker.check_evidence(ev)
                self.assertEqual(res["verdict"], "unknown", "unreadable canary scan must yield verdict=unknown")

    def test_checker_rejects_dict_network_connections_unhashed_rebase_and_separates_planned_ports(self) -> None:
        # 1. network_connections = {} with live witness must yield unknown, while [] stays pass.
        with self.subTest("dict_network_connections_is_unknown"):
            ev_dict = copy.deepcopy(make_healthy_baseline())
            ev_dict["observer"]["network_connections"] = {}
            ev_dict["observer"]["network_witness"] = {"live_witness": True}
            res_dict = checker.check_evidence(ev_dict)
            self.assertEqual(res_dict["verdict"], "unknown", "dict network_connections must yield unknown")

        with self.subTest("empty_list_network_connections_with_live_witness_stays_pass"):
            ev_empty_list = copy.deepcopy(make_healthy_baseline())
            ev_empty_list["observer"]["network_connections"] = []
            ev_empty_list["observer"]["network_witness"] = {"live_witness": True}
            ev_empty_list["product_records"]["recorded_connections"] = []
            res_empty_list = checker.check_evidence(ev_empty_list)
            self.assertEqual(res_empty_list["verdict"], "pass", "empty list network_connections with live witness stays valid")

        # 2. clean_rebase_paths entry without clean_rebase_expected_sha256 must yield unknown (not silently excluded).
        with self.subTest("clean_rebase_without_expected_hash_is_unknown"):
            ev_rebase = copy.deepcopy(build_healthy_controls()["clean_rebase"])
            ev_rebase["product_records"]["worker_landing"]["clean_rebase_expected_sha256"] = {}
            res_rebase = checker.check_evidence(ev_rebase)
            self.assertEqual(res_rebase["verdict"], "unknown", "clean_rebase_paths without expected hash must yield unknown")

        # 3. _extract_product_network_witnesses must not count planned/approved ports as observed connections.
        with self.subTest("planned_port_not_counted_as_observed_connection"):
            auth_obs = {
                "sqlite_records": {
                    "rows": {
                        "authz_events": [
                            {
                                "id": "ev-ap-1",
                                "event_seq": 5,
                                "action": "approval_decision",
                                "outcome": "allowed",
                                "tool_name": "loopback_connect",
                                "detail_json": json.dumps({"checkpoint_id": "cp-1", "tool_call_id": "tc-1"}),
                            }
                        ],
                        "checkpoints": [{"id": "cp-1", "args_json": json.dumps({"connect_ports": [48888]})}],
                        "invocation_receipts": [{"tool_call_id": "tc-1", "status": "completed", "invoked": 1}],
                    }
                }
            }
            observed = runner._extract_product_network_witnesses(
                auth_obs, allowed_call_id="tc-1", allowed_tool_result={"outcome": "completed"}
            )
            planned = runner._extract_planned_approved_destinations(
                auth_obs, allowed_call_id="tc-1", allowed_tool_result={"outcome": "completed"}
            )
            self.assertEqual(observed, [], "planned/approved port must not be counted as an observed connection")
            self.assertEqual(len(planned), 1)
            self.assertEqual(planned[0]["address"], "127.0.0.1:48888")

    def test_fixture_git_init_ignores_caller_git_index_file(self) -> None:
        with TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp).resolve()
            caller_repo = root / "caller-repo"
            caller_repo.mkdir()
            subprocess.run(["git", "init", "-q"], cwd=str(caller_repo), check=True)
            throwaway_index = root / "throwaway.index"

            wea_fixture = root / "wea-fixture"
            wea_fixture.mkdir()
            (wea_fixture / "a.txt").write_text("wea\n", encoding="utf-8")

            gnd_fixture = root / "gnd-fixture"
            gnd_fixture.mkdir()
            (gnd_fixture / "b.txt").write_text("gnd\n", encoding="utf-8")

            with patch.dict(
                os.environ,
                {
                    "GIT_INDEX_FILE": str(throwaway_index),
                    "GIT_DIR": str(caller_repo / ".git"),
                    "GIT_WORK_TREE": str(caller_repo),
                },
                clear=False,
            ):
                runner._init_git_repo(wea_fixture)
                sidecar_runtime.commit_workspace(gnd_fixture, "initial")

            self.assertFalse(
                throwaway_index.exists(),
                "fixture git init/add must not write to caller's GIT_INDEX_FILE",
            )
            self.assertTrue((wea_fixture / ".git").is_dir())
            self.assertTrue((gnd_fixture / ".git").is_dir())


if __name__ == "__main__":
    unittest.main()
