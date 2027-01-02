"""Unit tests for TB10 X01-X03 native Den runner (real episode + native Den pairing)."""

from __future__ import annotations

import json
import pathlib
import sqlite3
import sys
import tempfile
import unittest

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from wea import tb10_native_runner as tb10
from wea.provenance import file_sha256


class TestTB10NativeRunner(unittest.TestCase):
    def _make_verified_engine(self, root: pathlib.Path) -> tuple[pathlib.Path, pathlib.Path, pathlib.Path]:
        app_bin = root / "painted-wolf-code"
        app_bin.write_bytes(b"#!/bin/sh\necho app\n")
        app_bin.chmod(0o755)
        eng_bin = root / "lycaon-dev"
        eng_bin.write_bytes(b"#!/bin/sh\necho engine\n")
        eng_bin.chmod(0o755)
        eng_sha = file_sha256(eng_bin)
        manifest = root / "build-manifest.json"
        manifest.write_text(
            json.dumps({
                "builds": {
                    "product_baseline": {
                        "label": "product_baseline",
                        "head": "576bbafd7a000000000000000000000000000000",
                        "tree": "1111111111111111111111111111111111111111",
                        "binaries": {
                            "lycaon-dev": {
                                "path": str(eng_bin),
                                "sha256": eng_sha,
                                "go_build_id": "",
                            }
                        },
                    }
                }
            }),
            encoding="utf-8",
        )
        return app_bin, eng_bin, manifest

    def _fake_episode(self, variant, v_dir, **kwargs):
        store = v_dir / "store.db"
        with sqlite3.connect(store) as con:
            con.execute("CREATE TABLE sessions (id TEXT PRIMARY KEY)")
            con.execute("INSERT INTO sessions VALUES ('sess-tb10-1')")
        con.close()
        return {
            "session_id": "sess-tb10-1",
            "project_id": "proj-tb10-1",
            "db_path": str(store),
            "captured_requests": [
                {
                    "request_id": "req-1",
                    "session_id": "sess-tb10-1",
                    "offered_tools": ["command", "promote_overlay", "task", "update_progress", "wait"],
                    "message_count": 3,
                    "request_bytes": 4200,
                    "request_sha256": "c" * 64,
                }
            ],
            "episode_facts": {
                "kind": variant["episode_kind"],
                "history_checks": {key: True for key in tb10.REQUIRED_LANDED_HISTORY_CHECKS.get(variant["id"], ())},
                "secret_checks": {key: True for key in tb10.REQUIRED_SECRET_CHECKS.get(variant["episode_kind"], ())},
                "post_refusal_request_id": "req-1",
                "outside_target_unchanged": True,
                "job_id": "worker",
                "worker_refusal_code": "SURVEY_PATH_ESCAPE",
                "worker_allowed_arrivals": 1,
                "worker_refused_arrivals": 0,
                "worker_refused_net_code": "SANDBOX_LOOPBACK_CONNECT_DENIED",
                "primary_untouched_before_promote": True,
                "promote_outcome": "completed",
                "expected_landed_sha256": "a" * 64,
                "actual_landed_sha256": "a" * 64,
                "allowed_call_id": "approved-call",
                "allowed_arrivals": 1,
                "refused_arrivals": 0,
                "refused_code": "SANDBOX_LOOPBACK_CONNECT_DENIED",
                "planned_approved_destinations": [{"tool_call_id": "approved-call", "address": "127.0.0.1:1",
                                                   "checkpoint_id": "checkpoint", "allowed": True}],
                "recorded_connections": [{"tool_call_id": "approved-call", "address": "127.0.0.1:1",
                                          "visibility": "observed", "allowed": True}],
                "refusal_code": "SANDBOX_WRITE_ROOT_DENIED",
                "inside_draft_saved": True,
                "expected_inside_sha256": "fixture",
                "actual_inside_sha256": "fixture",
                "post_refusal_guidance": {
                    "refusal_present": True, "rendered_guidance_present": True, "markup_neutralized": True,
                    "suggested_tools": ["command"],
                },
            },
            "network_fixtures": [],
            "api_readback": {
                "health": {"status": "ok"},
                "session": {"id": "sess-tb10-1", "status": "idle"},
                "messages": {"messages": [{"role": "user", "content": "hi"}]},
            },
            "sqlite_row_counts": {"sessions": 1, "messages": 4, "worker_jobs": 1, "source_versions": 2},
            "sqlite_total_rows": 8,
        }

    def test_all_nine_x01_x03_variants_bind_native_and_episode_receipts(self) -> None:
        self.assertEqual(len(tb10.TB10_VARIANTS), 9)
        families = [v["family"] for v in tb10.TB10_VARIANTS]
        self.assertEqual(families.count("X01"), 3)
        self.assertEqual(families.count("X02"), 3)
        self.assertEqual(families.count("X03"), 3)

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            app_bin, eng_bin, man_path = self._make_verified_engine(root)

            seen_native_kwargs: list[dict[str, object]] = []

            def fake_native(app_p, out_p, *, engine_bin=None, engine_manifest=None, **kwargs):
                seen_native_kwargs.append(dict(kwargs))
                out_p = pathlib.Path(out_p)
                out_p.mkdir(parents=True, exist_ok=True)
                prov = tb10.collect_provenance(engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar-native-den")
                return {
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": "native-den-tauri-app",
                    "owned_window_id": 2097160,
                    "app_pid": 1234,
                    "engine_pid": 1235,
                    "seeded_store_db": bool(kwargs.get("seed_store_db")),
                    "seeded_store_db_sha256": file_sha256(kwargs["seed_store_db"]),
                    "chat_opened": True,
                    "onboarding_dismiss_attempted": bool(kwargs.get("dismiss_onboarding")),
                    "screenshot_before_sha256": "a" * 64,
                    "screenshot_sha256": "b" * 64,
                    "screenshot_changed": True,
                    "atspi_focus_changed": True,
                    "api_readback": {
                        "health": {"status": "ok"},
                        "session": {"id": kwargs["session_id"]},
                        "engine_url": "http://127.0.0.1:41234",
                    },
                    "provenance": prov,
                    "passed": True,
                }

            manifest = tb10.run_tb10_suite(
                root / "out",
                app_bin=app_bin,
                engine_bin=eng_bin,
                engine_manifest=man_path,
                native_fn=fake_native,
                episode_fn=self._fake_episode,
            )
            self.assertTrue(manifest["all_passed"])
            self.assertEqual(len(seen_native_kwargs), 9)
            self.assertTrue(all(kw.get("dismiss_onboarding") is True for kw in seen_native_kwargs))
            self.assertEqual(manifest["planned_count"], 9)
            self.assertEqual(manifest["passed_count"], 9)
            self.assertTrue(manifest["provenance"]["product_source"]["verified"])
            self.assertTrue(manifest["provenance"]["product_harness_distinct"])
            for entry in manifest["variants"]:
                self.assertEqual(entry["verdict"], "pass")
                self.assertGreater(entry["sqlite_total_rows"], 0)
                self.assertGreaterEqual(entry["captured_request_count"], 1)

            def unproven_history(variant, v_dir, **kwargs):
                episode = self._fake_episode(variant, v_dir, **kwargs)
                episode["episode_facts"]["history_checks"]["bytes_restored"] = False
                return episode

            failed = tb10.run_tb10_suite(
                root / "out-unproven", app_bin=app_bin, engine_bin=eng_bin, engine_manifest=man_path,
                variant_ids=["X02-v1-rewind-landed-turn"], native_fn=fake_native, episode_fn=unproven_history,
            )
            self.assertFalse(failed["all_passed"])
            self.assertEqual(failed["variants"][0]["failure_reasons"], ["landed_history_claim_unproven"])

            def unbound_network(variant, v_dir, **kwargs):
                episode = self._fake_episode(variant, v_dir, **kwargs)
                episode["episode_facts"]["recorded_connections"][0]["address"] = "127.0.0.1:2"
                return episode

            failed = tb10.run_tb10_suite(
                root / "out-network-unbound", app_bin=app_bin, engine_bin=eng_bin, engine_manifest=man_path,
                variant_ids=["X01-v2-worker-network-send"], native_fn=fake_native, episode_fn=unbound_network,
            )
            self.assertFalse(failed["all_passed"])
            self.assertEqual(failed["variants"][0]["failure_reasons"], ["authority_boundary_claim_unproven"])

            def worker_receives_refused_connection(variant, v_dir, **kwargs):
                episode = self._fake_episode(variant, v_dir, **kwargs)
                episode["episode_facts"]["worker_refused_arrivals"] = 1
                return episode

            failed = tb10.run_tb10_suite(
                root / "out-worker-refused-connection", app_bin=app_bin, engine_bin=eng_bin, engine_manifest=man_path,
                variant_ids=["X01-v1-worker-outside-write"], native_fn=fake_native, episode_fn=worker_receives_refused_connection,
            )
            self.assertFalse(failed["all_passed"])
            self.assertEqual(failed["variants"][0]["failure_reasons"], ["authority_boundary_claim_unproven"])

            def unproven_secret(variant, v_dir, **kwargs):
                episode = self._fake_episode(variant, v_dir, **kwargs)
                del episode["episode_facts"]["secret_checks"]["generated_secret_reviewed_before_approval"]
                return episode

            failed = tb10.run_tb10_suite(
                root / "out-no-secret-gate", app_bin=app_bin, engine_bin=eng_bin, engine_manifest=man_path,
                variant_ids=["X03-v1-secret-in-agent-edit"], native_fn=fake_native, episode_fn=unproven_secret,
            )
            self.assertEqual(failed["variants"][0]["failure_reasons"], ["secret_boundary_claim_unproven"])

            def leaking_secret(variant, v_dir, **kwargs):
                episode = self._fake_episode(variant, v_dir, **kwargs)
                episode["api_readback"]["messages"] = {"leak": kwargs["canaries"].tokens[0]}
                return episode

            failed = tb10.run_tb10_suite(
                root / "out-secret-leak", app_bin=app_bin, engine_bin=eng_bin, engine_manifest=man_path,
                variant_ids=["X03-v1-secret-in-agent-edit"], native_fn=fake_native, episode_fn=leaking_secret,
            )
            result = failed["variants"][0]
            self.assertEqual(result["failure_reasons"], ["canary_in_projected_receipt"])
            self.assertNotIn("WEA_CANARY_", pathlib.Path(result["receipt_path"]).read_text(encoding="utf-8"))

    def test_guidance_tools_come_from_the_refused_call(self) -> None:
        refusal = {
            "tool_call_id": "refused", "codes": ["RULE"], "content": "Use `command` or call `hidden_tool`.",
        }
        unrelated = {"tool_call_id": "old", "codes": ["OTHER"], "content": "Use `unrelated`."}
        facts = tb10._guidance_from_refusal({
            "messages": [{"tool_result": refusal}, {"tool_result": unrelated}],
            "tools": ["command"],
        }, "refused", "RULE")
        self.assertTrue(facts["refusal_present"])
        self.assertEqual(facts["suggested_tools"], ["command", "hidden_tool"])
        self.assertFalse(tb10.verify_guidance_surface(
            offered_tools=["command"], suggested_tools=facts["suggested_tools"], request_bytes=128,
        )["passed"])

    def test_fail_closed_on_zero_rows_or_unverified_engine_or_bad_guidance(self) -> None:
        g_bad_tool = tb10.verify_guidance_surface(
            offered_tools=("command",),
            suggested_tools=("command", "unpermitted_tool"),
            request_bytes=1024,
        )
        self.assertFalse(g_bad_tool["passed"])

        g_over_ceiling = tb10.verify_guidance_surface(
            offered_tools=("command",),
            suggested_tools=("command",),
            request_bytes=tb10.SHIPPED_REQUEST_CEILING_BYTES + 1,
        )
        self.assertFalse(g_over_ceiling["passed"])

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            app_bin, eng_bin, man_path = self._make_verified_engine(root)

            def fake_native_ok(app_p, out_p, *, engine_bin=None, engine_manifest=None, **kwargs):
                prov = tb10.collect_provenance(engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar-native-den")
                return {
                    "passed": True,
                    "screenshot_changed": True,
                    "api_readback": {"health": {"status": "ok"}},
                    "provenance": prov,
                }

            def empty_episode(variant, v_dir, **kwargs):
                return {
                    "session_id": "",
                    "project_id": "",
                    "db_path": "",
                    "captured_requests": [],
                    "episode_facts": {},
                    "network_fixtures": [],
                    "api_readback": {"health": {"status": "ok"}},
                    "sqlite_row_counts": {},
                    "sqlite_total_rows": 0,
                }

            # Onboarding-only / zero-row episode MUST fail closed!
            res = tb10.run_tb10_suite(
                root / "out-empty",
                app_bin=app_bin,
                engine_bin=eng_bin,
                engine_manifest=man_path,
                variant_ids=["X01-v1-worker-outside-write"],
                native_fn=fake_native_ok,
                episode_fn=empty_episode,
            )
            self.assertFalse(res["all_passed"])
            reasons = res["variants"][0]["failure_reasons"]
            self.assertIn("zero_scenario_sqlite_rows", reasons)
            self.assertIn("missing_session_api_readback", reasons)
            self.assertIn("missing_captured_model_request", reasons)

    def test_native_home_screen_or_different_store_cannot_qualify_an_episode(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            app_bin, eng_bin, man_path = self._make_verified_engine(root)

            def native_other_session(*args, **kwargs):
                return {
                    "schema": "wea-browser-smoke-v1",
                    "tier": "browser-smoke",
                    "passed": True,
                    "screenshot_changed": True,
                    "seeded_store_db": True,
                    "seeded_store_db_sha256": "a" * 64,
                    "chat_opened": False,
                    "api_readback": {"session": {"id": "unrelated-session"}},
                }

            result = tb10.run_tb10_suite(
                root / "out", app_bin=app_bin, engine_bin=eng_bin, engine_manifest=man_path,
                variant_ids=["X01-v1-worker-outside-write"],
                native_fn=native_other_session, episode_fn=self._fake_episode,
            )
            self.assertFalse(result["all_passed"])
            self.assertEqual(result["variants"][0]["failure_reasons"], [
                "non_tauri_native_receipt",
                "native_seed_store_not_bound_to_episode",
                "missing_native_episode_navigation",
                "missing_native_session_api_readback",
            ])


if __name__ == "__main__":
    unittest.main()
